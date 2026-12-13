-- Day-of-week rollups: every date that fell on a Monday becomes one Monday row
-- for the area, and so on, so each area has (at most) 7 rows.
-- Recomputed by the sync job from area_hourly_insights for each (area, weekday) it touches.
CREATE TABLE IF NOT EXISTS area_weekday_insights (
    community_area  INT      NOT NULL,
    dow             SMALLINT NOT NULL CHECK (dow BETWEEN 1 AND 7), -- ISO: 1 = Monday ... 7 = Sunday
    day_type        TEXT     NOT NULL CHECK (day_type IN ('weekday', 'weekend')),
    days_observed   INT      NOT NULL, -- distinct dates with trips
    trip_count      INT      NOT NULL,
    trips_per_day   NUMERIC(12, 2) NOT NULL,
    fare_count      INT      NOT NULL,
    fare_sum        NUMERIC(16, 2) NOT NULL,
    avg_fare        NUMERIC(10, 2),
    fare_high       NUMERIC(10, 2),
    fare_low        NUMERIC(10, 2),
    tip_count       INT      NOT NULL,
    tip_sum         NUMERIC(16, 2) NOT NULL,
    avg_tip         NUMERIC(10, 2),
    tip_high        NUMERIC(10, 2),
    tip_low         NUMERIC(10, 2),
    peak_hour       SMALLINT NOT NULL,
    low_hour        SMALLINT NOT NULL,
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (community_area, dow)
);

-- The same rollup per hour of that weekday (area x weekday x 24 hours): drives
-- "what usually happens at this time on this day" and upcoming-surge checks.
CREATE TABLE IF NOT EXISTS area_weekday_hourly_insights (
    community_area INT      NOT NULL,
    dow            SMALLINT NOT NULL CHECK (dow BETWEEN 1 AND 7),
    hour           SMALLINT NOT NULL CHECK (hour BETWEEN 0 AND 23),
    trip_count     INT      NOT NULL,
    fare_count     INT      NOT NULL,
    fare_sum       NUMERIC(16, 2) NOT NULL,
    fare_min       NUMERIC(10, 2),
    fare_max       NUMERIC(10, 2),
    tip_count      INT      NOT NULL,
    tip_sum        NUMERIC(16, 2) NOT NULL,
    tip_min        NUMERIC(10, 2),
    tip_max        NUMERIC(10, 2),
    updated_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (community_area, dow, hour)
);
