# How it works: from raw trips to operator insights

This document follows the data from the City of Chicago API to the recommendations on the dashboard:
what each step does, which function does it, and the SQL behind the aggregations.

```mermaid
flowchart LR
  A[Socrata API<br/>m6dm-c72p] -->|FetchPage| B[job.process<br/>parse + dedupe + aggregate]
  B -->|upsertHourly| C[(area_hourly_insights<br/>area × date × hour)]
  C -->|refreshDaily| D[(area_daily_insights<br/>area × date)]
  C -->|RefreshWeekday| E[(area_weekday_hourly_insights<br/>area × weekday × hour)]
  E -->|RefreshWeekday| F[(area_weekday_insights<br/>area × weekday: 7 rows)]
  E & F & C & D -->|loadOpData| G[opData in memory]
  H[Open-Meteo live weather] -->|LiveClient.Get + Classify| I[analyze]
  J[chicago_seasons.json<br/>month → condition] --> G
  K[community_areas.json<br/>centroids] --> I
  G --> I -->|narrate| L[/api/operator<br/>React dashboard/]
```

There are two processes, both built from the same binary ([backend/main.go](../backend/main.go)):

| Command | What runs |
| --- | --- |
| `go run . -job [-limit N] [-runs N] [-year Y]` | the sync job: fetch → transform → store (stages 1–5) |
| `go run .` | the Gin API that reads the stored insights and computes recommendations (stages 6–9) |

Both connect to Postgres and run migrations first ([db.Migrate](../backend/internal/db/db.go:29)).
The server also backfills the weekday tables once if they are empty ([job.BackfillWeekday](../backend/internal/job/weekday.go:90)).

---

## Stage 1: Decide which page to fetch

**Function:** [job.NextWindow](../backend/internal/job/job.go:56), called by [Runner.runOnce](../backend/internal/job/job.go:119).

The dataset is paged as Socrata recommends: `$limit` + `$offset` with a stable `$order=:id`, so consecutive
pages neither overlap nor skip rows. The job reads the most recent **successful** run with the same job name:

```sql
SELECT "offset", "limit", rows_fetched FROM jobs
WHERE name = $1 AND status = 'success' ORDER BY id DESC LIMIT 1
```

- next `offset` = previous offset + rows that run actually received (= offset + limit for a full page; on a short
  last page it resumes exactly where the data ended)
- next `limit` = the `-limit` flag, else the previous limit, else 1000 (max 50,000)
- failed runs are ignored, so a failed page is retried
- `-year 2019` adds a `$where` on `trip_start_timestamp` and uses the job name `trips_sync_2019`, so each filter
  keeps its own offset sequence ([Options.Name](../backend/internal/job/job.go:32), [Options.Where](../backend/internal/job/job.go:39))

[Runner.Run](../backend/internal/job/job.go:88) takes a Postgres advisory lock (`pg_try_advisory_lock`) so two jobs
never run at once, then calls `runOnce` up to `-runs` times, stopping early when a page comes back empty.
`runOnce` inserts the `jobs` row as `running` before fetching and marks it `failed` with the error if anything goes wrong.

## Stage 2: Collect

**Function:** [socrata.Client.FetchPage](../backend/internal/socrata/client.go:36).

```
GET https://data.cityofchicago.org/resource/m6dm-c72p.json
    ?$select=trip_id,trip_start_timestamp,pickup_community_area,fare,tip
    &$order=:id&$limit=<limit>&$offset=<offset>[&$where=<year filter>]
```

Only the five columns the insights need are requested. An optional `SOCRATA_APP_TOKEN` is sent as `X-App-Token`.

## Stage 3: Transform each trip

**Functions:** [parse](../backend/internal/job/job.go:280), then the aggregation loop in [Runner.process](../backend/internal/job/job.go:173).

1. **Parse** each row:
   - area = `pickup_community_area` (1–77). Rows without one (trips starting outside Chicago, roughly 5–47%
     of a page) are skipped and counted in `rows_skipped`.
   - `trip_start_timestamp` is a Chicago-local "floating" time (`2018-11-01T08:45:00.000`), so the date and
     hour 0–23 are taken as-is, with no timezone conversion.
   - fare and tip are parsed to numbers; missing values stay null and don't count toward averages.
2. **Dedupe:** every trip id is recorded once. Only ids that were not already there come back, and only those get aggregated,
   so re-running a page never double counts:

   ```sql
   INSERT INTO processed_trips (trip_id, job_id)
   SELECT DISTINCT unnest($1::text[]), $2::bigint
   ON CONFLICT (trip_id) DO NOTHING RETURNING trip_id
   ```
3. **Aggregate in memory** into one bucket per (area, date, hour): trip count, and for fare and tip
   the count, sum, min and max (`hourAgg`).

Everything from here to the end of stage 5 runs in **one transaction** together with marking the job `success`.
Either the whole page lands in every table or none of it does.

## Stage 4: Hourly and daily insights

### Hourly: merge the page into running totals

**Function:** [upsertHourly](../backend/internal/job/job.go:319). Table: `area_hourly_insights`, key (area, date, hour).

The table stores **sums and counts, not averages**, so a new page can be merged into what is already there without
re-reading old trips. `LEAST`/`GREATEST` keep the running min/max (Postgres ignores NULLs in both):

```sql
INSERT INTO area_hourly_insights AS t
  (community_area, trip_date, hour, trip_count, fare_count, fare_sum, fare_min, fare_max,
   tip_count, tip_sum, tip_min, tip_max)
VALUES ($1, $2::date, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
ON CONFLICT (community_area, trip_date, hour) DO UPDATE SET
  trip_count = t.trip_count + EXCLUDED.trip_count,
  fare_count = t.fare_count + EXCLUDED.fare_count,
  fare_sum   = t.fare_sum + EXCLUDED.fare_sum,
  fare_min   = LEAST(t.fare_min, EXCLUDED.fare_min),
  fare_max   = GREATEST(t.fare_max, EXCLUDED.fare_max),
  tip_count  = t.tip_count + EXCLUDED.tip_count,
  tip_sum    = t.tip_sum + EXCLUDED.tip_sum,
  tip_min    = LEAST(t.tip_min, EXCLUDED.tip_min),
  tip_max    = GREATEST(t.tip_max, EXCLUDED.tip_max),
  updated_at = now()
```

One statement per bucket is queued in a `pgx.Batch` and sent in a single round trip.
Any average is then `fare_sum / fare_count`, which is exact no matter how many pages built it.

### Daily: recompute the day from its 24 hours

**Function:** [refreshDaily](../backend/internal/job/job.go:350). Table: `area_daily_insights`, key (area, date).

For every (area, date) the page touched, the day is rebuilt from its hourly rows:

```sql
WITH keys AS (                                  -- (area, date) pairs touched by this page
    SELECT * FROM unnest($1::int[], $2::date[]) AS k(community_area, trip_date)
),
hours AS (                                      -- all 24 hours per key; hours with no trips = 0
    SELECT k.community_area, k.trip_date, g.hour, COALESCE(h.trip_count, 0) AS trip_count
    FROM keys k
    CROSS JOIN generate_series(0, 23) AS g(hour)
    LEFT JOIN area_hourly_insights h
      ON h.community_area = k.community_area AND h.trip_date = k.trip_date AND h.hour = g.hour
),
peak AS (                                       -- busiest hour (ties → earliest)
    SELECT DISTINCT ON (community_area, trip_date) community_area, trip_date, hour, trip_count
    FROM hours ORDER BY community_area, trip_date, trip_count DESC, hour
),
low AS (                                        -- quietest hour (ties → earliest)
    SELECT DISTINCT ON (community_area, trip_date) community_area, trip_date, hour, trip_count
    FROM hours ORDER BY community_area, trip_date, trip_count ASC, hour
),
agg AS (                                        -- day totals from sums/counts
    SELECT h.community_area, h.trip_date,
           SUM(h.trip_count)                                        AS trip_count,
           ROUND(SUM(h.fare_sum) / NULLIF(SUM(h.fare_count), 0), 2) AS avg_fare,
           MAX(h.fare_max) AS fare_high, MIN(h.fare_min) AS fare_low,
           ROUND(SUM(h.tip_sum) / NULLIF(SUM(h.tip_count), 0), 2)   AS avg_tip,
           MAX(h.tip_max) AS tip_high, MIN(h.tip_min) AS tip_low,
           COUNT(*) AS hours_with_data
    FROM area_hourly_insights h
    JOIN keys k ON k.community_area = h.community_area AND k.trip_date = h.trip_date
    GROUP BY h.community_area, h.trip_date
)
INSERT INTO area_daily_insights AS d (...)
SELECT a.*, p.hour, p.trip_count, l.hour, l.trip_count, ...
FROM agg a JOIN peak p USING (...) JOIN low l USING (...)
ON CONFLICT (community_area, trip_date) DO UPDATE SET ...   -- overwrite with the fresh values
```

Points worth noting:
- `generate_series(0, 23)` + `LEFT JOIN` makes hours with no trips count as 0, so the quiet hour can be one with no trips.
- `DISTINCT ON (...) ORDER BY ..., trip_count DESC, hour` is Postgres's "first row per group": one statement
  picks the busiest (or quietest) hour of every key at once.
- `NULLIF(..., 0)` avoids dividing by zero when an hour has trips but no fares.

## Stage 5: Day-of-week ("day-wise") insights

**Function:** [RefreshWeekday](../backend/internal/job/weekday.go:18), called by [refreshWeekdayFor](../backend/internal/job/job.go:416)
with the (area, ISO weekday) pairs the page touched. ISO weekday: 1 = Monday … 7 = Sunday.

Every date that fell on a Monday becomes part of one Monday row for that area, so each area has at most 7 rows.
Two statements, because the second reads what the first wrote.

**5a. Hourly profile per weekday** → `area_weekday_hourly_insights` (area, weekday, hour):

```sql
WITH keys AS (SELECT DISTINCT * FROM unnest($1::int[], $2::int[]) AS k(community_area, dow))
INSERT INTO area_weekday_hourly_insights AS t (...)
SELECT h.community_area, k.dow, h.hour,
       SUM(h.trip_count), SUM(h.fare_count), SUM(h.fare_sum), MIN(h.fare_min), MAX(h.fare_max),
       SUM(h.tip_count),  SUM(h.tip_sum),   MIN(h.tip_min),  MAX(h.tip_max), now()
FROM area_hourly_insights h
JOIN keys k ON k.community_area = h.community_area
           AND k.dow = EXTRACT(ISODOW FROM h.trip_date)     -- fold every date into its weekday
GROUP BY h.community_area, k.dow, h.hour
ON CONFLICT (community_area, dow, hour) DO UPDATE SET ...   -- overwrite
```

**5b. One row per weekday** → `area_weekday_insights` (area, weekday):

```sql
WITH keys AS (...),
days AS (                    -- how many distinct dates of this weekday the area has trips on
    SELECT d.community_area, k.dow, COUNT(*) AS n
    FROM area_daily_insights d
    JOIN keys k ON k.community_area = d.community_area AND k.dow = EXTRACT(ISODOW FROM d.trip_date)
    GROUP BY d.community_area, k.dow
),
hours AS (...generate_series(0,23) LEFT JOIN area_weekday_hourly_insights...),
peak AS (...DISTINCT ON ... trip_count DESC...),
low  AS (...DISTINCT ON ... trip_count ASC...),
agg  AS (SELECT area, dow, SUM(trip_count), SUM(fare_count), SUM(fare_sum), MAX(fare_max), MIN(fare_min),
                SUM(tip_count), SUM(tip_sum), MAX(tip_max), MIN(tip_min)
         FROM area_weekday_hourly_insights JOIN keys ... GROUP BY area, dow)
INSERT INTO area_weekday_insights (..., day_type, days_observed, trips_per_day, avg_fare, ...)
SELECT a.community_area, a.dow,
       CASE WHEN a.dow >= 6 THEN 'weekend' ELSE 'weekday' END,
       d.n, a.trips, ROUND(a.trips::numeric / d.n, 2),
       ..., ROUND(a.fare_sum / NULLIF(a.fare_n, 0), 2), ..., p.hour, l.hour
FROM agg a JOIN days d ... JOIN peak p ... JOIN low l ...
ON CONFLICT (community_area, dow) DO UPDATE SET ...
```

`days_observed` is what turns totals into "per day" figures: trips per day = trips ÷ number of Mondays seen.
Rebuilding all 77 × 7 rows takes about 0.5 s, so the job rebuilds them from scratch rather than updating them piece by piece.

The 7 rows are served at `GET /api/insights/weekdays?area=8` ([Server.weekdays](../backend/internal/api/operator.go:692)).

---

## Stage 6: Load insights for the operator view

**Function:** [Server.loadOpData](../backend/internal/api/operator.go:85). Runs on each `/api/operator` request and loads everything into memory (about 14k rows):

| Query | Builds | Used for |
| --- | --- | --- |
| `SELECT area, dow, hour, trip_count, fare_count, fare_sum, tip_count, tip_sum FROM area_weekday_hourly_insights` | `wh[area][dow][hour]`, and `city[dow][hour]` as the sum over all areas | expected trips, fare/tip per time slot, city baseline |
| `SELECT area, dow, days_observed FROM area_weekday_insights` | `days[area][dow]` | turning totals into per-day figures |
| `SELECT area, EXTRACT(MONTH FROM trip_date), SUM(trip_count), SUM(fare_*), SUM(tip_*) FROM area_hourly_insights GROUP BY 1, 2` | `month[area][m]` | weather relation (months map to conditions) |
| `SELECT area, EXTRACT(MONTH FROM trip_date), COUNT(*) FROM area_daily_insights GROUP BY 1, 2` | `monthDays[area][m]` | trips/day under each condition |

## Stage 7: Weather

**Past trips** have no weather. [chicago_seasons.json](../backend/internal/weather/chicago_seasons.json)
assigns each month an assumed condition (cold: Nov–Mar, summer: Apr–Jun, monsoon: Jul–Sep, autumn: Oct),
read by [Table.ForMonth](../backend/internal/weather/weather.go:50).

**Live weather:** [LiveClient.Get](../backend/internal/weather/live.go:57) calls Open-Meteo
(`current` + next hours for Chicago) and caches the result for 10 minutes. If the call fails, it serves the last
good reading or, with none, the month's assumed condition. [Classify](../backend/internal/weather/live.go:147)
maps the live reading onto the same conditions so it can be compared with history:

| Live reading | Condition |
| --- | --- |
| snow (WMO codes 71–77, 85–86) or ≤ 5 °C | cold |
| rain, drizzle, showers, thunderstorm | monsoon |
| ≥ 20 °C | summer |
| otherwise | autumn |

**Weather relation:** [opData.weatherImpact](../backend/internal/api/operator.go:378) for an area and condition C:

```
weather demand index = (trips in C-months / days in C-months) ÷ (all trips / all days)
weather fare index   = avg fare in C-months ÷ avg fare overall      (same for tips)
```

If the area has no trips in C's months yet, the index is unknown and treated as 1.0 (neutral).

## Stage 8: Calculate the insights for one area

**Function:** [Server.analyze](../backend/internal/api/operator.go:447), using these helpers on `opData`.
Time is "now" in Chicago, or `?at=` to plan ahead ([requestTime](../backend/internal/api/operator.go:341)).
Weekday `D`, hour `H`.

| Helper | Formula |
| --- | --- |
| [expected](../backend/internal/api/operator.go:174)`(area, D, H)` | trips in (D, H) ÷ days_observed(D): expected trips this hour |
| [normalHour](../backend/internal/api/operator.go:185)`(area)` | all trips ÷ all days observed ÷ 24: an ordinary hour for this area |
| [window](../backend/internal/api/operator.go:205)`(area, D, H)` | sums for hours H−1…H+1 (wrapping across midnight via [shift](../backend/internal/api/operator.go:236)); area 0 = whole city |
| [opportunity](../backend/internal/api/operator.go:406) | see below |

### 8a. Fare: raise, lower or hold

```
demand index  = expected(D, H) ÷ normalHour
weather index = weather demand index for the live condition (1.0 if unknown)
fare change % = clamp( round_to_5( (demand index × weather index − 1) × 20 ), −15, +25 )
action        = increase if ≥ +5, decrease if ≤ −5, else hold
```

The fare is held, not repriced, when the slot is thin: fewer than 2 past days of this weekday, fewer than 10 past trips
in (D, H), or fewer than 2 expected trips this hour.

### 8b. Upcoming surge

For each of the next 3 hours (crossing midnight into the next weekday if needed), compute expected trips.
A surge is flagged at the busiest of those hours that:
- expects at least 25% more trips than now,
- is at least 1.2× a normal hour,
- and expects at least 5 trips.

### 8c. Move drivers (this hour only)

This is based on **now**: the current hour's demand, live weather, and past fares **and** tips together.

```
fare index     = area avg fare ÷ city avg fare     (weekday D, hours H−1…H+1)
tip index      = area avg tip  ÷ city avg tip
earnings index = (area avg fare + area avg tip) ÷ (city avg fare + city avg tip)
demand index   = expected(D, H) ÷ normalHour
weather index  = as above
opportunity    = earnings index × demand index × weather index        (1.0 = ordinary)
```

Recommend moving drivers **to** the area when all of these hold:
- enough volume now (same thresholds as 8a, plus at least 30 fares and tips in the window);
- opportunity ≥ 1.3;
- earnings index ≥ 1.05, so fare plus tip per trip beats the city (high tips alone are not enough);
- demand index × weather index ≥ 1.2, so it is actually busy right now.

Then [geo.Areas.Within](../backend/internal/geo/geo.go:58) finds the areas whose centroid is within 5 km
(Haversine distance between centroids, [Haversine](../backend/internal/geo/geo.go:76)). Each gets its own
opportunity score for the same hour, and **only areas scoring lower are listed** as places to move drivers from,
weakest first. If no other area lies within 5 km (O'Hare), or all nearby areas score as well or better, no move is suggested.

Centroids come from [community_areas.json](../backend/internal/geo/community_areas.json), generated once from the
City of Chicago community area boundaries (dataset `igwz-8jzy`).

**Worked example**, Hyde Park (area 41), Friday 15:00, checked against SQL:

| Input | Value |
| --- | --- |
| fare index (14:00–16:00, vs city) | 1.33 |
| tip index | 1.79 |
| earnings index (fare + tip) | 1.35 |
| expected trips 15:00 / normal hour | 3.8 / 1.8 → demand index 2.16 |
| weather index (cold, the only season synced) | 1.0 |
| **opportunity** | 1.35 × 2.16 × 1.0 = **2.92** → move drivers in from Woodlawn, Kenwood, … |
| fare | (2.16 × 1.0 − 1) × 20 = 23 → round to 25 → **raise 25%** |

### 8d. Weather change

If a forecast hour maps to a different condition than now, the area's weather demand index for that condition is
reported (for example "demand in rain is usually 12% above normal here"), or flagged as unknown when there is no history yet.

### 8e. Wording and ranking

[narrate](../backend/internal/api/operator.go:576) turns the numbers into the insight cards (title + reason).
[operatorOverview](../backend/internal/api/operator.go:640) runs `analyze` for every area and sorts:
areas with an action first (raise fare, surge or move drivers), then by expected trips this hour.

## Stage 9: Dashboard

[frontend/src/App.tsx](../frontend/src/App.tsx) calls:
- `GET /api/operator?at=` for the all-areas action list, refreshed every 5 minutes in live mode;
- `GET /api/operator/areas/:area?at=` for one area: insight cards, the typical-day profile with the next 3 hours
  and surge highlighted, and the opportunity breakdown with the areas to move drivers from.

---

## Thresholds

All live as constants at the top of [operator.go](../backend/internal/api/operator.go).

| Constant | Value | Meaning |
| --- | --- | --- |
| `nearbyKM` | 5 | radius for moving drivers |
| `minDaysConfident` | 2 | past days of this weekday needed |
| `minSlotTrips` | 10 | past trips in this weekday + hour needed |
| `minExpectedAct` | 2 | expected trips this hour before acting |
| `minTripsForPrice` | 30 | fares/tips in the ±1 h window before comparing with the city |
| `fareSensitivity` | 20 | % fare change per 1.0 of demand above normal |
| `maxIncreasePct` / `maxDecreasePct` | +25 / −15 | fare change limits |
| `surgeVsNow` / `surgeVsNormal` / `minSurgeTrips` | 1.25 / 1.2 / 5 | surge rule |
| `moveMinScore` / `moveMinEarnings` / `moveMinDemand` | 1.3 / 1.05 / 1.2 | move-drivers rule |

## Limitations

- **Weather history is assumed by month.** Until trips from summer, monsoon and autumn months are synced,
  every weather index is 1.0 (neutral) and weather does not change any recommendation.
- **Distances are between area centroids**, not driver positions; "within 5 km" means centroid to centroid.
- **Expected trips are averages of past days** of the same weekday. Holidays and one-off events are averaged in, not modelled.
