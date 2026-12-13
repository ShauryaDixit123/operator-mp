# Copilot brief: a simple sync job that fills two tables

Paste **Part A** into Copilot. Parts B–D are the reference code and the
explanation of how the two stored tables become the full insights view.

---

## Part A — Prompt for Copilot

> Build a sync job in the Go backend (`backend/`, Gin + pgx/v5 + Postgres).
>
> **CLI:** `go run . -job [-limit N] [-runs N]`. Without `-job` the binary starts the HTTP server.
>
> **Source:** `https://data.cityofchicago.org/resource/m6dm-c72p.json`, paged with Socrata
> `$limit`, `$offset`, `$order=:id`, and `$select=trip_id,trip_start_timestamp,pickup_community_area,fare,tip`.
>
> **Paging rule:** next offset = offset of the last **successful** run + rows it fetched;
> limit = last limit (or `-limit`, default 1000, max 50000). Failed runs are ignored so the
> same page is retried. Hold `pg_try_advisory_lock(727001)` so only one job runs.
>
> **Store only two insight tables:**
> - `area_hourly_insights` — key (community_area, trip_date, hour)
> - `area_weekday_hourly_insights` — key (community_area, dow, hour), ISO dow 1=Mon … 7=Sun
>
> Both store `trip_count`, `fare_count/sum/min/max`, `tip_count/sum/min/max` — **sums and
> counts, never averages**. Each page is merged with additive upserts
> (`+` for counts/sums, `LEAST`/`GREATEST` for min/max).
>
> **Exactly-once:** insert every trip id into `processed_trips … ON CONFLICT DO NOTHING RETURNING trip_id`
> and aggregate only the ids that come back. Do the id insert, both upserts and marking the
> job `success` in **one transaction**. On error, roll back and mark the job `failed`.
>
> **Daily and weekday insights are SQL views** (`area_daily_insights`, `area_weekday_insights`)
> computed from the two tables; the job never writes them.
>
> Use the migrations and function signatures in Parts B and C of this file.

---

## Part B — Migrations (run in order, embedded with `//go:embed migrations/*.sql`)

`db.Migrate` keeps a `schema_migrations(version TEXT PRIMARY KEY)` table and applies each
file not yet recorded, in filename order, one transaction per file.

### `001_jobs.sql`

```sql
CREATE TABLE IF NOT EXISTS jobs (
    id            BIGSERIAL PRIMARY KEY,
    name          TEXT        NOT NULL,
    "offset"      BIGINT      NOT NULL,
    "limit"       INT         NOT NULL,
    status        TEXT        NOT NULL CHECK (status IN ('running', 'success', 'failed')),
    rows_fetched  INT         NOT NULL DEFAULT 0,
    rows_inserted INT         NOT NULL DEFAULT 0,
    rows_skipped  INT         NOT NULL DEFAULT 0,
    error         TEXT,
    started_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    finished_at   TIMESTAMPTZ
);
CREATE INDEX IF NOT EXISTS jobs_name_id_idx ON jobs (name, id DESC);

CREATE TABLE IF NOT EXISTS processed_trips (
    trip_id      TEXT PRIMARY KEY,
    job_id       BIGINT NOT NULL REFERENCES jobs (id),
    processed_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
```

### `002_hourly_tables.sql`

```sql
CREATE TABLE IF NOT EXISTS area_hourly_insights (
    community_area INT      NOT NULL,
    trip_date      DATE     NOT NULL,
    hour           SMALLINT NOT NULL CHECK (hour BETWEEN 0 AND 23),
    trip_count     INT      NOT NULL DEFAULT 0,
    fare_count     INT      NOT NULL DEFAULT 0,
    fare_sum       NUMERIC(14, 2) NOT NULL DEFAULT 0,
    fare_min       NUMERIC(10, 2),
    fare_max       NUMERIC(10, 2),
    tip_count      INT      NOT NULL DEFAULT 0,
    tip_sum        NUMERIC(14, 2) NOT NULL DEFAULT 0,
    tip_min        NUMERIC(10, 2),
    tip_max        NUMERIC(10, 2),
    updated_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (community_area, trip_date, hour)
);

CREATE TABLE IF NOT EXISTS area_weekday_hourly_insights (
    community_area INT      NOT NULL,
    dow            SMALLINT NOT NULL CHECK (dow BETWEEN 1 AND 7),
    hour           SMALLINT NOT NULL CHECK (hour BETWEEN 0 AND 23),
    trip_count     INT      NOT NULL DEFAULT 0,
    fare_count     INT      NOT NULL DEFAULT 0,
    fare_sum       NUMERIC(16, 2) NOT NULL DEFAULT 0,
    fare_min       NUMERIC(10, 2),
    fare_max       NUMERIC(10, 2),
    tip_count      INT      NOT NULL DEFAULT 0,
    tip_sum        NUMERIC(16, 2) NOT NULL DEFAULT 0,
    tip_min        NUMERIC(10, 2),
    tip_max        NUMERIC(10, 2),
    updated_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (community_area, dow, hour)
);
```

### `003_insight_views.sql`

```sql
-- One row per area per calendar date, derived from its (up to) 24 hourly rows.
CREATE OR REPLACE VIEW area_daily_insights AS
WITH day_keys AS (
    SELECT DISTINCT community_area, trip_date FROM area_hourly_insights
),
hours AS (                                  -- all 24 hours, empty hours = 0 trips
    SELECT k.community_area, k.trip_date, g.hour, COALESCE(h.trip_count, 0) AS trip_count
    FROM day_keys k
    CROSS JOIN generate_series(0, 23) AS g(hour)
    LEFT JOIN area_hourly_insights h
      ON h.community_area = k.community_area AND h.trip_date = k.trip_date AND h.hour = g.hour
),
peak AS (
    SELECT DISTINCT ON (community_area, trip_date) community_area, trip_date, hour, trip_count
    FROM hours ORDER BY community_area, trip_date, trip_count DESC, hour
),
low AS (
    SELECT DISTINCT ON (community_area, trip_date) community_area, trip_date, hour, trip_count
    FROM hours ORDER BY community_area, trip_date, trip_count ASC, hour
),
agg AS (
    SELECT community_area, trip_date,
           SUM(trip_count) AS trip_count,
           ROUND(SUM(fare_sum) / NULLIF(SUM(fare_count), 0), 2) AS avg_fare,
           MAX(fare_max) AS fare_high, MIN(fare_min) AS fare_low,
           ROUND(SUM(tip_sum) / NULLIF(SUM(tip_count), 0), 2) AS avg_tip,
           MAX(tip_max) AS tip_high, MIN(tip_min) AS tip_low,
           COUNT(*) AS hours_with_data
    FROM area_hourly_insights
    GROUP BY community_area, trip_date
)
SELECT a.community_area, a.trip_date, a.trip_count,
       a.avg_fare, a.fare_high, a.fare_low, a.avg_tip, a.tip_high, a.tip_low,
       p.hour AS peak_hour, p.trip_count AS peak_hour_trips,
       l.hour AS low_hour,  l.trip_count AS low_hour_trips,
       a.hours_with_data
FROM agg a
JOIN peak p ON p.community_area = a.community_area AND p.trip_date = a.trip_date
JOIN low  l ON l.community_area = a.community_area AND l.trip_date = a.trip_date;

-- One row per area per weekday (7 per area): all Mondays folded together, etc.
CREATE OR REPLACE VIEW area_weekday_insights AS
WITH days AS (                              -- how many distinct dates of that weekday we have
    SELECT community_area,
           EXTRACT(ISODOW FROM trip_date)::smallint AS dow,
           COUNT(DISTINCT trip_date)                AS days_observed
    FROM area_hourly_insights
    GROUP BY 1, 2
),
hours AS (
    SELECT d.community_area, d.dow, g.hour, COALESCE(w.trip_count, 0) AS trip_count
    FROM days d
    CROSS JOIN generate_series(0, 23) AS g(hour)
    LEFT JOIN area_weekday_hourly_insights w
      ON w.community_area = d.community_area AND w.dow = d.dow AND w.hour = g.hour
),
peak AS (
    SELECT DISTINCT ON (community_area, dow) community_area, dow, hour
    FROM hours ORDER BY community_area, dow, trip_count DESC, hour
),
low AS (
    SELECT DISTINCT ON (community_area, dow) community_area, dow, hour
    FROM hours ORDER BY community_area, dow, trip_count ASC, hour
),
agg AS (
    SELECT community_area, dow,
           SUM(trip_count) AS trip_count,
           SUM(fare_count) AS fare_count, SUM(fare_sum) AS fare_sum,
           MAX(fare_max) AS fare_high, MIN(fare_min) AS fare_low,
           SUM(tip_count) AS tip_count, SUM(tip_sum) AS tip_sum,
           MAX(tip_max) AS tip_high, MIN(tip_min) AS tip_low
    FROM area_weekday_hourly_insights
    GROUP BY community_area, dow
)
SELECT a.community_area, a.dow,
       CASE WHEN a.dow >= 6 THEN 'weekend' ELSE 'weekday' END AS day_type,
       d.days_observed,
       a.trip_count,
       ROUND(a.trip_count::numeric / d.days_observed, 2) AS trips_per_day,
       a.fare_count, a.fare_sum,
       ROUND(a.fare_sum / NULLIF(a.fare_count, 0), 2)   AS avg_fare,
       a.fare_high, a.fare_low,
       a.tip_count, a.tip_sum,
       ROUND(a.tip_sum / NULLIF(a.tip_count, 0), 2)     AS avg_tip,
       a.tip_high, a.tip_low,
       p.hour AS peak_hour, l.hour AS low_hour
FROM agg a
JOIN days d ON d.community_area = a.community_area AND d.dow = a.dow
JOIN peak p ON p.community_area = a.community_area AND p.dow = a.dow
JOIN low  l ON l.community_area = a.community_area AND l.dow = a.dow;
```

> These views keep the same names and columns as the tables the current job writes, so the
> API code that reads them does not change. Tested against the current database: 0 differing
> rows (4,532 daily, 539 weekday).

---

## Part C — Go functions

### Flow

```
main.go  -job ─► job.Runner.Run ─► (advisory lock) ─► runOnce × N
runOnce  ─► NextWindow ─► INSERT jobs(running) ─► process
process  ─► socrata FetchPage ─► parse ─► BEGIN
         ─► INSERT processed_trips … RETURNING (new ids only)
         ─► aggregate(new trips) ─► upsertHourly + upsertWeekdayHourly
         ─► UPDATE jobs success ─► COMMIT
```

### `internal/socrata/client.go`

```go
type Trip struct {
	TripID              string `json:"trip_id"`
	TripStartTimestamp  string `json:"trip_start_timestamp"`  // "2018-11-01T08:45:00.000", Chicago local
	PickupCommunityArea string `json:"pickup_community_area"` // "" when outside Chicago
	Fare                string `json:"fare"`
	Tip                 string `json:"tip"`
}

// FetchPage: GET {BaseURL}?$select=trip_id,trip_start_timestamp,pickup_community_area,fare,tip
//            &$order=:id&$limit={limit}&$offset={offset}
// Send X-App-Token if configured; non-200 → error.
func (c *Client) FetchPage(ctx context.Context, offset int64, limit int) ([]Trip, error)
```

### `internal/job/window.go`

```go
const (
	JobName      = "trips_sync"
	DefaultLimit = 1000
	MaxLimit     = 50000
	lockKey      = 727001
)

type Window struct{ Offset int64; Limit int }

// NextWindow: last successful run → offset + rows_fetched. No run yet → offset 0.
func NextWindow(ctx context.Context, db *pgxpool.Pool, limitOverride int) (Window, error) {
	w := Window{Limit: DefaultLimit}
	var off int64
	var lim, fetched int
	err := db.QueryRow(ctx, `SELECT "offset", "limit", rows_fetched FROM jobs
		WHERE name = $1 AND status = 'success' ORDER BY id DESC LIMIT 1`, JobName).Scan(&off, &lim, &fetched)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
	case err != nil:
		return w, err
	default:
		w.Offset, w.Limit = off+int64(fetched), lim
	}
	if limitOverride > 0 {
		w.Limit = limitOverride
	}
	w.Limit = min(w.Limit, MaxLimit)
	return w, nil
}
```

### `internal/job/aggregate.go`

```go
type hourKey struct {
	Area int
	Date string // YYYY-MM-DD
	Hour int
}

type dowKey struct{ Area, Dow, Hour int } // Dow: 1=Mon … 7=Sun

type parsedTrip struct {
	ID        string
	Area      int
	Start     time.Time
	Fare, Tip *float64 // nil = missing, not 0
}

type agg struct {
	Trips                     int
	FareN                     int
	FareSum, FareMin, FareMax float64
	TipN                      int
	TipSum, TipMin, TipMax    float64
}

// parse drops trips with no id, no pickup area or an unparsable timestamp.
func parse(t socrata.Trip) (parsedTrip, bool) {
	area, err := strconv.Atoi(t.PickupCommunityArea)
	if t.TripID == "" || err != nil {
		return parsedTrip{}, false
	}
	start, err := time.Parse("2006-01-02T15:04:05.000", t.TripStartTimestamp)
	if err != nil {
		return parsedTrip{}, false
	}
	return parsedTrip{ID: t.TripID, Area: area, Start: start, Fare: num(t.Fare), Tip: num(t.Tip)}, true
}

func num(s string) *float64 {
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return nil
	}
	return &v
}

func isoDow(t time.Time) int {
	if d := int(t.Weekday()); d != 0 {
		return d
	}
	return 7 // Go's Sunday=0 → ISO 7, matching Postgres EXTRACT(ISODOW)
}

func (a *agg) add(fare, tip *float64) {
	a.Trips++
	if fare != nil {
		f := *fare
		if a.FareN == 0 || f < a.FareMin { a.FareMin = f }
		if a.FareN == 0 || f > a.FareMax { a.FareMax = f }
		a.FareN++
		a.FareSum += f
	}
	if tip != nil {
		t := *tip
		if a.TipN == 0 || t < a.TipMin { a.TipMin = t }
		if a.TipN == 0 || t > a.TipMax { a.TipMax = t }
		a.TipN++
		a.TipSum += t
	}
}

// args returns the 9 value columns in table order; min/max are NULL when there were no values.
func (a *agg) args() []any {
	nullable := func(n int, v float64) *float64 { if n == 0 { return nil }; return &v }
	return []any{a.Trips,
		a.FareN, a.FareSum, nullable(a.FareN, a.FareMin), nullable(a.FareN, a.FareMax),
		a.TipN, a.TipSum, nullable(a.TipN, a.TipMin), nullable(a.TipN, a.TipMax)}
}

func bucket[K comparable](m map[K]*agg, k K) *agg {
	if m[k] == nil {
		m[k] = &agg{}
	}
	return m[k]
}

// aggregate folds one page of new trips into both grains at once.
func aggregate(trips []parsedTrip) (map[hourKey]*agg, map[dowKey]*agg) {
	hourly, weekly := map[hourKey]*agg{}, map[dowKey]*agg{}
	for _, t := range trips {
		h := t.Start.Hour()
		bucket(hourly, hourKey{t.Area, t.Start.Format("2006-01-02"), h}).add(t.Fare, t.Tip)
		bucket(weekly, dowKey{t.Area, isoDow(t.Start), h}).add(t.Fare, t.Tip)
	}
	return hourly, weekly
}
```

### `internal/job/upsert.go`

```go
const valueCols = `trip_count, fare_count, fare_sum, fare_min, fare_max, tip_count, tip_sum, tip_min, tip_max`

// mergeSet adds a page's partial totals onto the stored row.
// LEAST/GREATEST ignore NULL, so a page with no fares keeps the stored min/max.
const mergeSet = `
	trip_count = t.trip_count + EXCLUDED.trip_count,
	fare_count = t.fare_count + EXCLUDED.fare_count,
	fare_sum   = t.fare_sum   + EXCLUDED.fare_sum,
	fare_min   = LEAST(t.fare_min, EXCLUDED.fare_min),
	fare_max   = GREATEST(t.fare_max, EXCLUDED.fare_max),
	tip_count  = t.tip_count  + EXCLUDED.tip_count,
	tip_sum    = t.tip_sum    + EXCLUDED.tip_sum,
	tip_min    = LEAST(t.tip_min, EXCLUDED.tip_min),
	tip_max    = GREATEST(t.tip_max, EXCLUDED.tip_max),
	updated_at = now()`

func upsertHourly(ctx context.Context, tx pgx.Tx, m map[hourKey]*agg) error {
	b := &pgx.Batch{}
	for k, a := range m {
		b.Queue(`INSERT INTO area_hourly_insights AS t (community_area, trip_date, hour, `+valueCols+`)
			VALUES ($1, $2::date, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
			ON CONFLICT (community_area, trip_date, hour) DO UPDATE SET `+mergeSet,
			append([]any{k.Area, k.Date, k.Hour}, a.args()...)...)
	}
	return tx.SendBatch(ctx, b).Close()
}

func upsertWeekdayHourly(ctx context.Context, tx pgx.Tx, m map[dowKey]*agg) error {
	b := &pgx.Batch{}
	for k, a := range m {
		b.Queue(`INSERT INTO area_weekday_hourly_insights AS t (community_area, dow, hour, `+valueCols+`)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
			ON CONFLICT (community_area, dow, hour) DO UPDATE SET `+mergeSet,
			append([]any{k.Area, k.Dow, k.Hour}, a.args()...)...)
	}
	return tx.SendBatch(ctx, b).Close()
}
```

### `internal/job/runner.go`

```go
type Runner struct {
	DB     *pgxpool.Pool
	Client *socrata.Client
}

func (r *Runner) Run(ctx context.Context, limit, runs int) error {
	conn, err := r.DB.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()
	var ok bool
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, lockKey).Scan(&ok); err != nil {
		return err
	}
	if !ok {
		return errors.New("another sync job is running")
	}
	defer conn.Exec(context.Background(), `SELECT pg_advisory_unlock($1)`, lockKey)

	for i := 0; i < max(runs, 1); i++ {
		fetched, err := r.runOnce(ctx, limit)
		if err != nil {
			return err
		}
		if fetched == 0 {
			break // end of dataset
		}
	}
	return nil
}

func (r *Runner) runOnce(ctx context.Context, limit int) (int, error) {
	w, err := NextWindow(ctx, r.DB, limit)
	if err != nil {
		return 0, err
	}
	var jobID int64
	if err := r.DB.QueryRow(ctx, `INSERT INTO jobs (name, "offset", "limit", status)
		VALUES ($1, $2, $3, 'running') RETURNING id`, JobName, w.Offset, w.Limit).Scan(&jobID); err != nil {
		return 0, err
	}
	fetched, err := r.process(ctx, jobID, w)
	if err != nil {
		r.DB.Exec(context.Background(), `UPDATE jobs SET status = 'failed', error = $2, finished_at = now()
			WHERE id = $1`, jobID, err.Error())
		return 0, err
	}
	return fetched, nil
}

func (r *Runner) process(ctx context.Context, jobID int64, w Window) (int, error) {
	raw, err := r.Client.FetchPage(ctx, w.Offset, w.Limit)
	if err != nil {
		return 0, err
	}
	var parsed []parsedTrip
	ids := []string{}
	for _, t := range raw {
		if p, ok := parse(t); ok {
			parsed = append(parsed, p)
			ids = append(ids, p.ID)
		}
	}

	tx, err := r.DB.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx) // no-op after Commit

	// Exactly-once: only ids never seen before come back.
	rows, err := tx.Query(ctx, `INSERT INTO processed_trips (trip_id, job_id)
		SELECT DISTINCT unnest($1::text[]), $2::bigint
		ON CONFLICT (trip_id) DO NOTHING RETURNING trip_id`, ids, jobID)
	if err != nil {
		return 0, err
	}
	newIDs, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return 0, err
	}
	isNew := make(map[string]bool, len(newIDs))
	for _, id := range newIDs {
		isNew[id] = true
	}
	var fresh []parsedTrip
	for _, p := range parsed {
		if isNew[p.ID] {
			fresh = append(fresh, p)
			delete(isNew, p.ID) // same id twice in one page counts once
		}
	}

	hourly, weekly := aggregate(fresh)
	if err := upsertHourly(ctx, tx, hourly); err != nil {
		return 0, fmt.Errorf("upsert hourly: %w", err)
	}
	if err := upsertWeekdayHourly(ctx, tx, weekly); err != nil {
		return 0, fmt.Errorf("upsert weekday hourly: %w", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE jobs SET status = 'success', rows_fetched = $2, rows_inserted = $3,
		rows_skipped = $4, finished_at = now() WHERE id = $1`,
		jobID, len(raw), len(fresh), len(raw)-len(fresh)); err != nil {
		return 0, err
	}
	return len(raw), tx.Commit(ctx)
}
```

### `main.go` (job part)

```go
jobMode := flag.Bool("job", false, "run the sync job instead of the server")
limit := flag.Int("limit", 0, "page size (0 = previous run's)")
runs := flag.Int("runs", 1, "pages to fetch in this invocation")
flag.Parse()

pool := db.Connect(ctx, cfg.DatabaseURL)
db.Migrate(ctx, pool)
if *jobMode {
	r := &job.Runner{DB: pool, Client: socrata.New(cfg.SocrataURL, cfg.SocrataAppToken)}
	if err := r.Run(ctx, *limit, *runs); err != nil { log.Fatal(err) }
	return
}
// …start Gin server
```

### Repair query (optional)

The weekday table is a pure function of the hourly one, so it can always be rebuilt:

```sql
TRUNCATE area_weekday_hourly_insights;
INSERT INTO area_weekday_hourly_insights
    (community_area, dow, hour, trip_count, fare_count, fare_sum, fare_min, fare_max,
     tip_count, tip_sum, tip_min, tip_max)
SELECT community_area, EXTRACT(ISODOW FROM trip_date)::smallint, hour,
       SUM(trip_count), SUM(fare_count), SUM(fare_sum), MIN(fare_min), MAX(fare_max),
       SUM(tip_count),  SUM(tip_sum),  MIN(tip_min),  MAX(tip_max)
FROM area_hourly_insights
GROUP BY 1, 2, 3;
```

---

## Part D — How the data becomes the full insights view

### 1. One trip → two buckets

A trip `{area 8, start 2018-11-05 17:12, fare 9.25, tip 2.00}` is added to:

| Table | Key | Effect |
|---|---|---|
| `area_hourly_insights` | (8, 2018-11-05, 17) | that date's 17:00 hour |
| `area_weekday_hourly_insights` | (8, 1 = Monday, 17) | "every Monday at 17:00" |

Both get `trip_count +1`, `fare_count +1`, `fare_sum +9.25`, min/max compared, same for tip.

### 2. Why sums and counts, not averages

Pages arrive in any order and the same hour can be split across pages. Two partial
averages can't be merged (avg(10, 20) ≠ the average of 1 trip at 10 and 9 trips at 20),
but sums and counts just add:

```
page 1: 31 trips, fare_sum 287.50     page 2: 4 trips, fare_sum 40.00
stored: 35 trips, fare_sum 327.50  →  avg_fare = 327.50 / 35 = 9.36
```

Min and max merge with `LEAST` / `GREATEST`. Averages are only computed at read time,
as `SUM(fare_sum) / SUM(fare_count)`. That's a weighted average, so a busy hour counts
more than a quiet one.

### 3. Why each trip is counted exactly once

Additive upserts are not idempotent: replaying a page would double every number.
`processed_trips` stops that. The page's ids are inserted with `ON CONFLICT DO NOTHING
RETURNING`, and only the ids returned (the new ones) are aggregated. The id insert,
both upserts and `status = 'success'` are in one transaction. So either everything
lands or nothing does. A failed page leaves no ids behind and is retried cleanly from
the same offset.

### 4. Deriving the daily view (`area_daily_insights`)

For each (area, date) in the hourly table:

| Output | How it is computed |
|---|---|
| `trip_count` | `SUM(trip_count)` over its hours |
| `avg_fare`, `avg_tip` | `SUM(*_sum) / NULLIF(SUM(*_count), 0)` |
| `fare_high/low`, `tip_high/low` | `MAX(*_max)`, `MIN(*_min)` |
| `peak_hour`, `low_hour` | `generate_series(0,23)` LEFT JOIN gives all 24 hours, with an empty hour as 0 trips. `DISTINCT ON … ORDER BY trip_count DESC/ASC, hour` keeps the busiest or quietest hour, ties going to the earliest. |
| `hours_with_data` | `COUNT(*)` of real hourly rows |

### 5. Deriving the weekday view (`area_weekday_insights`)

For each (area, dow), from `area_weekday_hourly_insights`:

| Output | How it is computed |
|---|---|
| `days_observed` | `COUNT(DISTINCT trip_date)` in the **hourly** table where `ISODOW(trip_date) = dow`. This is the only number that needs the date-level table: the weekday table no longer knows how many Mondays went into it. |
| `trip_count` | `SUM(trip_count)` over its 24 hours |
| `trips_per_day` | `trip_count / days_observed` |
| `avg_fare`, `avg_tip`, highs, lows | Same as daily, over the weekday's hours |
| `peak_hour`, `low_hour` | Same 24-hour `DISTINCT ON` method on the combined weekday profile |
| `day_type` | `dow >= 6` → weekend |

Worked example (area 8, Mondays at 17:00, real data): nine Mondays, with 31 + 51 + 45 +
30 + 45 + 28 + 42 + 29 + 2 trips, stored as one row of **303 trips, fare_sum 2457.50**.
The view divides by 9 Mondays, so a typical Monday at 17:00 expects 303 ÷ 9 ≈ **33.7
trips**, at an average fare of 2457.50 ÷ 303 = **$8.11**.

### 6. What the operator dashboard needs from them

| Dashboard number | Source |
|---|---|
| Expected trips at hour H on weekday D | `weekday_hourly.trip_count / weekday.days_observed` |
| Area's normal hour | `SUM(trip_count) / SUM(days_observed) / 24`, over all 7 weekday rows of the area |
| Demand index | expected(D, H) ÷ normal hour |
| Upcoming surge | expected for H+1…H+3 vs H |
| Fare / tip index (H±1) | `SUM(fare_sum)/SUM(fare_count)` over hours H-1..H+1 for the area vs all areas |
| Weather index | trips per day under a condition (hourly table grouped by month) vs overall |

### 7. Trade-offs of using views

- **No double bookkeeping:** the job writes two tables, and the derived ones are always consistent.
- **Cost is paid on read:** the views recompute everything each query. On the current data
  (46k hourly rows), the daily view takes about 70 ms and the weekday view about 30 ms.
  A full year with all 77 areas is at most 77 × 365 × 24 ≈ 675k hourly rows. If that gets
  slow, use `CREATE MATERIALIZED VIEW` with a unique index on the key, and run
  `REFRESH MATERIALIZED VIEW CONCURRENTLY …` at the end of each job.
- **Partial days:** a date only partly synced counts as a full observed day until the
  rest arrives, which drags `trips_per_day` down for that weekday.
