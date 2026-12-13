package job

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

type execer interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
	Query(context.Context, string, ...any) (pgx.Rows, error)
}

// RefreshWeekday recomputes the 7-per-area weekday rollups for the given
// (area, ISO weekday) pairs from area_hourly_insights / area_daily_insights.
func RefreshWeekday(ctx context.Context, q execer, areas, dows []int) error {
	if len(areas) == 0 {
		return nil
	}
	if _, err := q.Exec(ctx, `
WITH keys AS (SELECT DISTINCT * FROM unnest($1::int[], $2::int[]) AS k(community_area, dow))
INSERT INTO area_weekday_hourly_insights AS t
    (community_area, dow, hour, trip_count, fare_count, fare_sum, fare_min, fare_max,
     tip_count, tip_sum, tip_min, tip_max, updated_at)
SELECT h.community_area, k.dow, h.hour, SUM(h.trip_count), SUM(h.fare_count), SUM(h.fare_sum),
       MIN(h.fare_min), MAX(h.fare_max), SUM(h.tip_count), SUM(h.tip_sum), MIN(h.tip_min), MAX(h.tip_max), now()
FROM area_hourly_insights h
JOIN keys k ON k.community_area = h.community_area AND k.dow = EXTRACT(ISODOW FROM h.trip_date)
GROUP BY h.community_area, k.dow, h.hour
ON CONFLICT (community_area, dow, hour) DO UPDATE SET
    trip_count = EXCLUDED.trip_count, fare_count = EXCLUDED.fare_count, fare_sum = EXCLUDED.fare_sum,
    fare_min = EXCLUDED.fare_min, fare_max = EXCLUDED.fare_max, tip_count = EXCLUDED.tip_count,
    tip_sum = EXCLUDED.tip_sum, tip_min = EXCLUDED.tip_min, tip_max = EXCLUDED.tip_max, updated_at = now()`,
		areas, dows); err != nil {
		return fmt.Errorf("refresh weekday hourly: %w", err)
	}
	if _, err := q.Exec(ctx, `
WITH keys AS (SELECT DISTINCT * FROM unnest($1::int[], $2::int[]) AS k(community_area, dow)),
days AS (
    SELECT d.community_area, k.dow, COUNT(*) AS n
    FROM area_daily_insights d
    JOIN keys k ON k.community_area = d.community_area AND k.dow = EXTRACT(ISODOW FROM d.trip_date)
    GROUP BY d.community_area, k.dow
),
hours AS (
    SELECT k.community_area, k.dow, g.hour, COALESCE(w.trip_count, 0) AS trip_count
    FROM keys k CROSS JOIN generate_series(0, 23) AS g(hour)
    LEFT JOIN area_weekday_hourly_insights w
      ON w.community_area = k.community_area AND w.dow = k.dow AND w.hour = g.hour
),
peak AS (SELECT DISTINCT ON (community_area, dow) community_area, dow, hour FROM hours
         ORDER BY community_area, dow, trip_count DESC, hour),
low AS (SELECT DISTINCT ON (community_area, dow) community_area, dow, hour FROM hours
        ORDER BY community_area, dow, trip_count ASC, hour),
agg AS (
    SELECT w.community_area, w.dow, SUM(w.trip_count) AS trips, SUM(w.fare_count) AS fare_n, SUM(w.fare_sum) AS fare_sum,
           MAX(w.fare_max) AS fare_high, MIN(w.fare_min) AS fare_low,
           SUM(w.tip_count) AS tip_n, SUM(w.tip_sum) AS tip_sum, MAX(w.tip_max) AS tip_high, MIN(w.tip_min) AS tip_low
    FROM area_weekday_hourly_insights w
    JOIN keys k ON k.community_area = w.community_area AND k.dow = w.dow
    GROUP BY w.community_area, w.dow
)
INSERT INTO area_weekday_insights AS t
    (community_area, dow, day_type, days_observed, trip_count, trips_per_day, fare_count, fare_sum, avg_fare,
     fare_high, fare_low, tip_count, tip_sum, avg_tip, tip_high, tip_low, peak_hour, low_hour, updated_at)
SELECT a.community_area, a.dow, CASE WHEN a.dow >= 6 THEN 'weekend' ELSE 'weekday' END, d.n, a.trips,
       ROUND(a.trips::numeric / d.n, 2), a.fare_n, a.fare_sum, ROUND(a.fare_sum / NULLIF(a.fare_n, 0), 2),
       a.fare_high, a.fare_low, a.tip_n, a.tip_sum, ROUND(a.tip_sum / NULLIF(a.tip_n, 0), 2),
       a.tip_high, a.tip_low, p.hour, l.hour, now()
FROM agg a
JOIN days d ON d.community_area = a.community_area AND d.dow = a.dow
JOIN peak p ON p.community_area = a.community_area AND p.dow = a.dow
JOIN low  l ON l.community_area = a.community_area AND l.dow = a.dow
ON CONFLICT (community_area, dow) DO UPDATE SET
    day_type = EXCLUDED.day_type, days_observed = EXCLUDED.days_observed, trip_count = EXCLUDED.trip_count,
    trips_per_day = EXCLUDED.trips_per_day, fare_count = EXCLUDED.fare_count, fare_sum = EXCLUDED.fare_sum,
    avg_fare = EXCLUDED.avg_fare, fare_high = EXCLUDED.fare_high, fare_low = EXCLUDED.fare_low,
    tip_count = EXCLUDED.tip_count, tip_sum = EXCLUDED.tip_sum, avg_tip = EXCLUDED.avg_tip,
    tip_high = EXCLUDED.tip_high, tip_low = EXCLUDED.tip_low, peak_hour = EXCLUDED.peak_hour,
    low_hour = EXCLUDED.low_hour, updated_at = now()`, areas, dows); err != nil {
		return fmt.Errorf("refresh weekday insights: %w", err)
	}
	return nil
}

// BackfillWeekday builds the weekday rollups for data synced before they existed.
// It does nothing once they are populated.
func BackfillWeekday(ctx context.Context, q execer) error {
	rows, err := q.Query(ctx, `SELECT DISTINCT community_area, EXTRACT(ISODOW FROM trip_date)::int
		FROM area_daily_insights WHERE NOT EXISTS (SELECT 1 FROM area_weekday_insights)`)
	if err != nil {
		return err
	}
	var areas, dows []int
	for rows.Next() {
		var a, d int
		if err := rows.Scan(&a, &d); err != nil {
			rows.Close()
			return err
		}
		areas, dows = append(areas, a), append(dows, d)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	return RefreshWeekday(ctx, q, areas, dows)
}
