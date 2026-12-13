# Chicago Rideshare Insights

- `frontend/`: React + TypeScript (Vite)
- `backend/`: Go + Gin API, plus a CLI sync job in the same binary
- Postgres 16 via `docker-compose.yml` (host port 5440)

## Run

```bash
make db          # Postgres
make backend     # API on http://localhost:8080 (migrations run on start)
make frontend    # UI on http://localhost:5173
make job         # fetch the next page of trips into insights
```

Config comes from env vars (see `backend/.env.example`); the defaults match docker-compose.

## Sync job

```bash
cd backend
go run . -job                          # one page
go run . -job -runs 20 -limit 5000     # 20 consecutive pages of 5000
go run . -job -year 2019 -runs 100     # only trips from 2019 (own offset sequence)
```

Pagination follows Socrata's guidance: `$limit` + `$offset` with a stable `$order=:id`.
Every run inserts a row in `jobs` (`offset`, `limit`, `status`, row counts). When triggered,
the job reads the last **successful** run for the same job name and picks:

- `offset` = previous offset + rows that run actually received (= offset + limit for a full page)
- `limit` = `-limit` flag if given, else the previous limit, else 1000 (max 50000)

Failed runs are ignored, so a failed page is retried next time. An advisory lock stops two runs at once.

## Insights model

Trips are attributed to their **pickup community area** and the local date/hour of
`trip_start_timestamp`. Trips without a pickup area (outside Chicago) are skipped.

- `area_hourly_insights` (area, date, hour 0–23): trip count, fare/tip sums, counts, min, max.
  Sums and counts are stored, not averages, so each page merges into what is already there.
- `area_daily_insights` (area, date): average fare and tip, fare high/low, tip high/low,
  peak (high demand) hour and low demand hour. Recomputed from the 24 hourly rows each time a page touches that day.
- `processed_trips`: trip ids already counted, so re-running a page never double counts.

Days fill in gradually as more pages are synced. Until a day is fully loaded its numbers are partial,
and hours with no trips yet count as 0 when picking the low demand hour.

See [docs/HOW_IT_WORKS.md](docs/HOW_IT_WORKS.md) for the full pipeline: each stage, the function that runs it, and the SQL.

Full setup guide: [docs/SETUP.md](docs/SETUP.md). Formulas: [docs/FORMULAS.md](docs/FORMULAS.md). Accuracy on past data: [docs/BACKTEST.md](docs/BACKTEST.md). Run `./bin/trip-insights -backtest` (add `-no-holidays` to skip holidays) or `go test ./internal/api/` from `backend/`.

## Day-wise insights (stored)

Every past date is folded into its weekday, so each area has 7 rows:

- `area_weekday_insights` (area, weekday 1–7): days seen, trips/day, avg/high/low fare and tip, busiest and quietest hour.
- `area_weekday_hourly_insights` (area, weekday, hour): the same per hour, used for "what usually happens now".

The sync job refreshes the rows a batch touches. On first start after upgrading they are backfilled from `area_hourly_insights`.

## Operator insights

`GET /api/operator` ranks every area; `GET /api/operator/areas/:area` explains one area.
Both accept `?at=YYYY-MM-DDTHH:MM` (Chicago time) to plan ahead; default is now.
All rules use past data for the same weekday and hour:

| Insight                 | Rule                                                                                                                                                |
| ----------------------- | --------------------------------------------------------------------------------------------------------------------------------------------------- |
| Demand index            | expected trips this hour on this weekday ÷ the area's average trips per hour                                                                        |
| Weather index           | area trips/day under today's weather condition ÷ area trips/day overall                                                                             |
| Fare change             | `(demand index × weather index − 1) × 20`, rounded to 5%, clamped to −15%…+25%; hold under ±5%                                                      |
| Upcoming surge          | one of the next 3 hours expects ≥ 25% more trips than now, ≥ 1.2× a normal hour and ≥ 5 trips                                                       |
| Opportunity (this hour) | earnings index × demand index × weather index, where earnings index = area (avg fare + avg tip) ÷ city (avg fare + avg tip), same weekday, hour ± 1 |
| Move drivers            | opportunity ≥ 1.3, earnings index ≥ 1.05 and demand × weather ≥ 1.2 → ask drivers in areas within 5 km that score lower to move in                  |

Slots with fewer than 10 past trips or under 2 expected trips this hour are held rather than repriced.
Thresholds are constants at the top of `backend/internal/api/operator.go`.

**Weather.** Live conditions come from Open-Meteo (no API key; cached 10 minutes, falls back to the
month's assumed condition if unreachable). Past trips have no weather, so
`backend/internal/weather/chicago_seasons.json` assigns each month an assumed condition
(cold: Nov–Mar, summer: Apr–Jun, monsoon: Jul–Sep, autumn: Oct). Live weather is mapped onto the
same conditions: snow or ≤ 5°C → cold, rain/storms → monsoon, ≥ 20°C → summer, otherwise autumn.

**Area locations.** `backend/internal/geo/community_areas.json` has the 77 community area names and
centroids, generated from the City of Chicago community area boundaries (igwz-8jzy); distances are
between centroids.

## API

| Endpoint                                                       | Description                                                           |
| -------------------------------------------------------------- | --------------------------------------------------------------------- |
| `GET /api/health`                                              | API + DB status                                                       |
| `GET /api/jobs?name=trips_sync`                                | recent runs and the next offset/limit                                 |
| `GET /api/areas`                                               | areas that have insights                                              |
| `GET /api/insights/daily?area=8&from=2019-01-01&to=2019-12-31` | day-level insights                                                    |
| `GET /api/insights/hourly?area=8&date=2019-01-01`              | 24 hourly rows                                                        |
| `GET /api/operator?at=`                                        | recommendations for every area, most actionable first                 |
| `GET /api/operator/areas/8?at=`                                | one area: insights, opportunity breakdown, typical-day hourly profile |
| `GET /api/insights/weekdays?area=8`                            | the area's 7 stored day-wise rows                                     |
| `GET /api/weather/live`                                        | live Chicago weather and next hours, mapped to conditions             |
| `GET /api/weather`                                             | the month → weather condition table                                   |

## Screenshots

![Chicago Rideshare Insights screenshot 1](./samples/Screenshot%202026-12-13%20at%2010.49.02%E2%80%AFPM.png)

![Chicago Rideshare Insights screenshot 2](./samples/Screenshot%202026-12-13%20at%2010.49.34%E2%80%AFPM.png)

![Chicago Rideshare Insights screenshot 3](./samples/Screenshot%202026-12-13%20at%2010.49.43%E2%80%AFPM.png)
