package job

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"trip-insights/backend/internal/socrata"
)

const (
	DefaultLimit = 1000
	MaxLimit     = 50000  // Socrata SODA 2.1 max page size
	lockKey      = 727001 // pg advisory lock id: one sync job at a time
)

// Options for one invocation of the sync job.
type Options struct {
	Limit int // 0 = reuse previous run's limit (or DefaultLimit)
	Runs  int // number of consecutive pages to fetch
	Year  int // 0 = whole dataset; otherwise only trips that started in that year
}

// Name is the job key. Each filter keeps its own offset sequence, because an
// offset only means something relative to the same query.
func (o Options) Name() string {
	if o.Year > 0 {
		return fmt.Sprintf("trips_sync_%d", o.Year)
	}
	return "trips_sync"
}

func (o Options) Where() string {
	if o.Year == 0 {
		return ""
	}
	return fmt.Sprintf("trip_start_timestamp >= '%d-01-01T00:00:00' AND trip_start_timestamp < '%d-01-01T00:00:00'", o.Year, o.Year+1)
}

type Next struct {
	Offset int64 `json:"offset"`
	Limit  int   `json:"limit"`
}

// NextWindow decides the next offset/limit from the last successful run:
// next offset = previous offset + rows the previous run actually received
// (equals offset+limit for a full page; on a short last page it resumes exactly
// where the data ended instead of skipping ahead). Failed runs are ignored, so
// a failed page is retried.
func NextWindow(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, name string, limitOverride int) (Next, error) {
	var prevOffset int64
	var prevLimit, prevFetched int
	err := q.QueryRow(ctx, `SELECT "offset", "limit", rows_fetched FROM jobs
		WHERE name = $1 AND status = 'success' ORDER BY id DESC LIMIT 1`, name).
		Scan(&prevOffset, &prevLimit, &prevFetched)
	next := Next{Offset: 0, Limit: DefaultLimit}
	switch {
	case errors.Is(err, pgx.ErrNoRows):
	case err != nil:
		return Next{}, err
	default:
		next.Offset = prevOffset + int64(prevFetched)
		next.Limit = prevLimit
	}
	if limitOverride > 0 {
		next.Limit = limitOverride
	}
	if next.Limit > MaxLimit {
		next.Limit = MaxLimit
	}
	return next, nil
}

type Runner struct {
	Pool   *pgxpool.Pool
	Client *socrata.Client
}

// Run executes opts.Runs pages back to back, stopping early at the end of the data.
func (r *Runner) Run(ctx context.Context, opts Options) error {
	conn, err := r.Pool.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()
	var locked bool
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, lockKey).Scan(&locked); err != nil {
		return err
	}
	if !locked {
		return errors.New("another sync job is already running")
	}
	defer conn.Exec(context.Background(), `SELECT pg_advisory_unlock($1)`, lockKey)

	if opts.Runs < 1 {
		opts.Runs = 1
	}
	for i := 0; i < opts.Runs; i++ {
		fetched, err := r.runOnce(ctx, opts)
		if err != nil {
			return err
		}
		if fetched == 0 {
			log.Printf("[%s] no more rows; dataset fully synced for this filter", opts.Name())
			break
		}
	}
	return nil
}

func (r *Runner) runOnce(ctx context.Context, opts Options) (int, error) {
	name := opts.Name()
	next, err := NextWindow(ctx, r.Pool, name, opts.Limit)
	if err != nil {
		return 0, fmt.Errorf("compute next window: %w", err)
	}

	var jobID int64
	if err := r.Pool.QueryRow(ctx, `INSERT INTO jobs (name, "offset", "limit", status)
		VALUES ($1, $2, $3, 'running') RETURNING id`, name, next.Offset, next.Limit).Scan(&jobID); err != nil {
		return 0, fmt.Errorf("create job row: %w", err)
	}
	log.Printf("[%s] job #%d started: offset=%d limit=%d", name, jobID, next.Offset, next.Limit)
	start := time.Now()

	stats, err := r.process(ctx, jobID, next, opts.Where())
	if err != nil {
		// Use a fresh context so the failure is recorded even if ctx was cancelled.
		_, _ = r.Pool.Exec(context.Background(), `UPDATE jobs SET status = 'failed', error = $2,
			rows_fetched = $3, finished_at = now() WHERE id = $1`, jobID, err.Error(), stats.fetched)
		log.Printf("[%s] job #%d failed: %v", name, jobID, err)
		return 0, err
	}
	log.Printf("[%s] job #%d done in %s: fetched=%d inserted=%d skipped=%d next_offset=%d",
		name, jobID, time.Since(start).Round(time.Millisecond), stats.fetched, stats.inserted, stats.skipped,
		next.Offset+int64(stats.fetched))
	return stats.fetched, nil
}

type stats struct{ fetched, inserted, skipped int }

type hourKey struct {
	area int
	date string // YYYY-MM-DD
	hour int
}

type hourAgg struct {
	trips                     int
	fareN                     int
	fareSum, fareMin, fareMax float64
	tipN                      int
	tipSum, tipMin, tipMax    float64
}

type parsedTrip struct {
	id   string
	key  hourKey
	fare *float64
	tip  *float64
}

// process fetches one page and, in a single transaction, folds new trips into
// hourly insights, refreshes the affected daily insights and marks the job done.
func (r *Runner) process(ctx context.Context, jobID int64, next Next, where string) (stats, error) {
	var s stats
	trips, err := r.Client.FetchPage(ctx, next.Offset, next.Limit, where)
	if err != nil {
		return s, err
	}
	s.fetched = len(trips)

	parsed := make([]parsedTrip, 0, len(trips))
	for _, t := range trips {
		p, ok := parse(t)
		if !ok {
			s.skipped++ // no pickup area (outside Chicago) or bad timestamp
			continue
		}
		parsed = append(parsed, p)
	}

	tx, err := r.Pool.Begin(ctx)
	if err != nil {
		return s, err
	}
	defer tx.Rollback(ctx)

	// Record trip ids; only ids that were not seen before get aggregated.
	newIDs := map[string]bool{}
	if len(parsed) > 0 {
		ids := make([]string, len(parsed))
		for i, p := range parsed {
			ids[i] = p.id
		}
		rows, err := tx.Query(ctx, `INSERT INTO processed_trips (trip_id, job_id)
			SELECT DISTINCT unnest($1::text[]), $2::bigint ON CONFLICT (trip_id) DO NOTHING RETURNING trip_id`, ids, jobID)
		if err != nil {
			return s, fmt.Errorf("record trip ids: %w", err)
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return s, err
			}
			newIDs[id] = true
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return s, err
		}
	}

	aggs := map[hourKey]*hourAgg{}
	for _, p := range parsed {
		if !newIDs[p.id] {
			s.skipped++ // already processed by an earlier run
			continue
		}
		delete(newIDs, p.id) // guard against duplicate ids within one page
		s.inserted++
		a := aggs[p.key]
		if a == nil {
			a = &hourAgg{}
			aggs[p.key] = a
		}
		a.trips++
		if p.fare != nil {
			f := *p.fare
			if a.fareN == 0 || f < a.fareMin {
				a.fareMin = f
			}
			if a.fareN == 0 || f > a.fareMax {
				a.fareMax = f
			}
			a.fareN++
			a.fareSum += f
		}
		if p.tip != nil {
			t := *p.tip
			if a.tipN == 0 || t < a.tipMin {
				a.tipMin = t
			}
			if a.tipN == 0 || t > a.tipMax {
				a.tipMax = t
			}
			a.tipN++
			a.tipSum += t
		}
	}

	if len(aggs) > 0 {
		if err := upsertHourly(ctx, tx, aggs); err != nil {
			return s, err
		}
		if err := refreshDaily(ctx, tx, aggs); err != nil {
			return s, err
		}
		if err := refreshWeekdayFor(ctx, tx, aggs); err != nil {
			return s, err
		}
	}

	if _, err := tx.Exec(ctx, `UPDATE jobs SET status = 'success', rows_fetched = $2, rows_inserted = $3,
		rows_skipped = $4, finished_at = now() WHERE id = $1`, jobID, s.fetched, s.inserted, s.skipped); err != nil {
		return s, err
	}
	return s, tx.Commit(ctx)
}

func parse(t socrata.Trip) (parsedTrip, bool) {
	if t.TripID == "" || t.PickupCommunityArea == "" {
		return parsedTrip{}, false
	}
	area, err := strconv.Atoi(t.PickupCommunityArea)
	if err != nil {
		return parsedTrip{}, false
	}
	// Timestamps are Chicago local "floating" times, e.g. 2018-11-01T08:45:00.000.
	ts, err := time.Parse("2006-01-02T15:04:05.000", t.TripStartTimestamp)
	if err != nil {
		return parsedTrip{}, false
	}
	return parsedTrip{
		id:   t.TripID,
		key:  hourKey{area: area, date: ts.Format("2006-01-02"), hour: ts.Hour()},
		fare: parseNum(t.Fare),
		tip:  parseNum(t.Tip),
	}, true
}

func parseNum(s string) *float64 {
	if s == "" {
		return nil
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return nil
	}
	return &v
}

func nullable(n int, v float64) *float64 {
	if n == 0 {
		return nil
	}
	return &v
}

func upsertHourly(ctx context.Context, tx pgx.Tx, aggs map[hourKey]*hourAgg) error {
	batch := &pgx.Batch{}
	for k, a := range aggs {
		batch.Queue(`INSERT INTO area_hourly_insights AS t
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
				updated_at = now()`,
			k.area, k.date, k.hour, a.trips,
			a.fareN, a.fareSum, nullable(a.fareN, a.fareMin), nullable(a.fareN, a.fareMax),
			a.tipN, a.tipSum, nullable(a.tipN, a.tipMin), nullable(a.tipN, a.tipMax))
	}
	if err := tx.SendBatch(ctx, batch).Close(); err != nil {
		return fmt.Errorf("upsert hourly insights: %w", err)
	}
	return nil
}

// refreshDaily recomputes the day-level answers for every (area, date) touched
// by this batch from its 24 hourly rows. Hours with no trips yet count as 0
// trips when picking the low-demand hour.
func refreshDaily(ctx context.Context, tx pgx.Tx, aggs map[hourKey]*hourAgg) error {
	seen := map[[2]string]bool{}
	var areas []int
	var dates []string
	for k := range aggs {
		key := [2]string{strconv.Itoa(k.area), k.date}
		if seen[key] {
			continue
		}
		seen[key] = true
		areas = append(areas, k.area)
		dates = append(dates, k.date)
	}
	_, err := tx.Exec(ctx, `
WITH keys AS (
    SELECT * FROM unnest($1::int[], $2::date[]) AS k(community_area, trip_date)
),
hours AS (
    SELECT k.community_area, k.trip_date, g.hour, COALESCE(h.trip_count, 0) AS trip_count
    FROM keys k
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
    SELECT h.community_area, h.trip_date,
           SUM(h.trip_count)                                     AS trip_count,
           ROUND(SUM(h.fare_sum) / NULLIF(SUM(h.fare_count), 0), 2) AS avg_fare,
           MAX(h.fare_max) AS fare_high, MIN(h.fare_min) AS fare_low,
           ROUND(SUM(h.tip_sum) / NULLIF(SUM(h.tip_count), 0), 2)   AS avg_tip,
           MAX(h.tip_max) AS tip_high, MIN(h.tip_min) AS tip_low,
           COUNT(*) AS hours_with_data
    FROM area_hourly_insights h
    JOIN keys k ON k.community_area = h.community_area AND k.trip_date = h.trip_date
    GROUP BY h.community_area, h.trip_date
)
INSERT INTO area_daily_insights AS d
    (community_area, trip_date, trip_count, avg_fare, fare_high, fare_low, avg_tip, tip_high, tip_low,
     peak_hour, peak_hour_trips, low_hour, low_hour_trips, hours_with_data, updated_at)
SELECT a.community_area, a.trip_date, a.trip_count, a.avg_fare, a.fare_high, a.fare_low,
       a.avg_tip, a.tip_high, a.tip_low, p.hour, p.trip_count, l.hour, l.trip_count, a.hours_with_data, now()
FROM agg a
JOIN peak p ON p.community_area = a.community_area AND p.trip_date = a.trip_date
JOIN low  l ON l.community_area = a.community_area AND l.trip_date = a.trip_date
ON CONFLICT (community_area, trip_date) DO UPDATE SET
    trip_count = EXCLUDED.trip_count, avg_fare = EXCLUDED.avg_fare,
    fare_high = EXCLUDED.fare_high, fare_low = EXCLUDED.fare_low,
    avg_tip = EXCLUDED.avg_tip, tip_high = EXCLUDED.tip_high, tip_low = EXCLUDED.tip_low,
    peak_hour = EXCLUDED.peak_hour, peak_hour_trips = EXCLUDED.peak_hour_trips,
    low_hour = EXCLUDED.low_hour, low_hour_trips = EXCLUDED.low_hour_trips,
    hours_with_data = EXCLUDED.hours_with_data, updated_at = now()`, areas, dates)
	if err != nil {
		return fmt.Errorf("refresh daily insights: %w", err)
	}
	return nil
}

// refreshWeekdayFor refreshes the weekday rollups of every (area, weekday) the batch touched.
func refreshWeekdayFor(ctx context.Context, tx pgx.Tx, aggs map[hourKey]*hourAgg) error {
	seen := map[[2]int]bool{}
	var areas, dows []int
	for k := range aggs {
		d, err := time.Parse("2006-01-02", k.date)
		if err != nil {
			return err
		}
		dow := int(d.Weekday())
		if dow == 0 {
			dow = 7
		}
		key := [2]int{k.area, dow}
		if !seen[key] {
			seen[key] = true
			areas, dows = append(areas, k.area), append(dows, dow)
		}
	}
	return RefreshWeekday(ctx, tx, areas, dows)
}
