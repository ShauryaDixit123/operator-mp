# Setup: database → migrations → data → backend → frontend → dashboard

Formulas behind every number: [FORMULAS.md](FORMULAS.md).

## 1. Prerequisites

| Tool | Version | Check |
|---|---|---|
| Docker (with Compose) | any recent | `docker --version` |
| Go | 1.23+ (go.mod asks for 1.26.10; Go downloads that toolchain automatically) | `go version` |
| Node.js + npm | 20+ | `node -v` |

All commands run from the project root unless a step says otherwise.

## 2. Start the database

```bash
make db
```

This runs `docker compose up -d`, which starts **Postgres 16** as container `trip-insights-pg`:

| Setting | Value |
|---|---|
| Host / port | `localhost:5440` (container port 5432) |
| User / password / database | `insights` / `insights` / `insights` |
| Data | Docker volume `pgdata` (survives restarts) |

Wait until it is healthy:

```bash
docker compose ps
```

The `STATUS` column should say `healthy`. To open a SQL shell:

```bash
docker exec -it trip-insights-pg psql -U insights -d insights
```

## 3. Configure (optional)

The backend reads environment variables; the defaults already match docker-compose, so nothing is
required. The variables are listed in `backend/.env.example`. The file is **not** loaded automatically:
export the ones you change before running.

| Variable | Default | Purpose |
|---|---|---|
| `DATABASE_URL` | `postgres://insights:insights@localhost:5440/insights?sslmode=disable` | Postgres connection |
| `PORT` | `8080` | API port |
| `CORS_ORIGIN` | `http://localhost:5173` | origin allowed to call the API |
| `SOCRATA_URL` | `https://data.cityofchicago.org/resource/m6dm-c72p.json` | trips dataset |
| `SOCRATA_APP_TOKEN` | empty | optional; raises Socrata's rate limit |
| `WEATHER_URL` | `https://api.open-meteo.com/v1/forecast` | live weather |

## 4. Run the migrations

There is no separate migrate command. **Every start of the binary** (API server, `-job` or `-backtest`)
runs `db.Migrate` first:

1. Creates `schema_migrations` if it is missing.
2. Applies each file in `backend/internal/db/migrations/` in name order, skipping any already recorded.
   Each file runs in its own transaction and is recorded on success.
3. Runs `job.BackfillWeekday`, which fills the weekday tables from existing daily rows if they are empty.

| File | Creates |
|---|---|
| `001_init.sql` | `jobs`, `processed_trips`, `area_hourly_insights`, `area_daily_insights` |
| `002_weekday_insights.sql` | `area_weekday_insights`, `area_weekday_hourly_insights` |

The first job run in the next step applies them. To check:

```bash
docker exec trip-insights-pg psql -U insights -d insights -c "SELECT version, applied_at FROM schema_migrations"
```

## 5. Fill the tables with the sync job

```bash
make job ARGS="-runs 20 -limit 5000"
```

This fetches 20 pages of 5,000 trips from Socrata (sorted by `:id`). Flags:

| Flag | Meaning |
|---|---|
| `-runs N` | pages to fetch in a row (default 1) |
| `-limit N` | rows per page (default: the last run's limit, else 1,000; max 50,000) |
| `-year YYYY` | only trips that started in that year; keeps its own offset |

Each page is written in **one transaction**, in this order ([FORMULAS.md](FORMULAS.md) sections 1–3 give the formulas):

```
jobs row (running) → processed_trips (skip trips already counted)
  → area_hourly_insights   (add counts and sums, LEAST/GREATEST min and max)
  → area_daily_insights    (recompute the touched days from their 24 hours)
  → area_weekday_hourly_insights → area_weekday_insights (recompute touched area-weekdays)
  → jobs row (success, rows fetched)
```

Re-running is safe: the next run continues from the last **successful** offset, failed pages are retried,
and `processed_trips` stops any trip being counted twice. Check progress:

```bash
docker exec trip-insights-pg psql -U insights -d insights -c "SELECT id, \"offset\", \"limit\", status, rows_fetched FROM jobs ORDER BY id DESC LIMIT 5"
```

```bash
docker exec trip-insights-pg psql -U insights -d insights -c "SELECT count(*) AS hourly_rows, count(DISTINCT trip_date) AS dates, sum(trip_count) AS trips FROM area_hourly_insights"
```

The operator rules need at least **2 past days** per weekday ([FORMULAS.md](FORMULAS.md) section 5), so sync enough pages that each
weekday is covered more than once. More pages make the same dates denser, which lowers the error in [FORMULAS.md](FORMULAS.md) section 9.

## 6. Start the backend

```bash
make backend
```

This runs `go run .` in `backend/`: it migrates (step 4), loads the weather table and community-area
centroids, and serves the Gin API on **http://localhost:8080**. Leave it running. In another terminal:

```bash
curl -s localhost:8080/api/health
```

```bash
curl -s "localhost:8080/api/operator" | head -c 600
```

The first should report the database as up; the second returns the ranked area recommendations.
All endpoints are listed in the README's API table.

## 7. Start the frontend

First time only:

```bash
cd frontend && npm install
```

Then, from the project root:

```bash
make frontend
```

Vite serves the React app on **http://localhost:5173** and proxies every `/api/...` request to
`http://localhost:8080`, so the browser talks to one origin. To point at another API:

| Situation | Set |
|---|---|
| Dev server, API elsewhere | `VITE_API_PROXY=http://host:port` before `npm run dev` |
| Built app (`npm run build`, served from `frontend/dist`) | `VITE_API_URL=http://host:port` at build time, and `CORS_ORIGIN` on the backend to the app's origin |

## 8. See the data on the dashboard

Open **http://localhost:5173**. Section numbers below refer to [FORMULAS.md](FORMULAS.md). The page calls these endpoints (`frontend/src/api.ts`):

| Dashboard part | Endpoint | Built from |
|---|---|---|
| Context bar: day, hour, weekday/weekend, live weather | `/api/operator?at=` (its `now` and `weather` fields) | clock + Open-Meteo, mapped to a condition (4.6) |
| "What to do now, by area": fare change, surge, move drivers | `/api/operator?at=` | weekday-hour tables → section 6 rules, ranked (6.5) |
| Area detail: opportunity breakdown, typical-day profile | `/api/operator/areas/:area?at=` | sections 4.1–4.7 for one area |
| Sync status | `/api/health`, `/api/jobs` | `jobs` table |

Pick a future time to plan ahead; it is sent as `?at=YYYY-MM-DDTHH:MM` (Chicago time).
Areas without enough history show as held or refused (section 5), not repriced.

## 9. Check accuracy (optional)

From `backend/`:

```bash
./bin/trip-insights -backtest > ../docs/BACKTEST_RESULTS.md
```

```bash
go test ./internal/api/
```

Build the binary first with `make build` (or `go build -o bin/trip-insights .` in `backend/`).
The two database tests skip themselves with `-short` or when Postgres is not reachable.

## 10. Troubleshooting

| Symptom | Cause and fix |
|---|---|
| `database: ping database: ... connection refused` | Postgres is not up: run `make db` and wait for `healthy` |
| Port 5440 or 8080 already in use | Stop the other process, or change the compose port / `PORT` (and `DATABASE_URL` / `VITE_API_PROXY` with it) |
| `job: ... 429` or slow fetches | Socrata rate limit: set `SOCRATA_APP_TOKEN` or use a smaller `-limit` |
| Dashboard shows no areas or "not enough history" | Not enough synced days: run more job pages (step 5) |
| Browser shows CORS errors | Only with a built app: set `CORS_ORIGIN` to the page's origin |
| Live weather missing | Open-Meteo unreachable: the API falls back to the month's assumed condition |
| Start from scratch | `docker compose down -v` deletes the `pgdata` volume and **all synced data**; then start again from step 2 |
