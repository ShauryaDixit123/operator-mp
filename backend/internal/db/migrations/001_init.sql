-- One row per job run. "offset"/"limit" are the Socrata $offset/$limit used.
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

-- Trip ids already folded into insights, so re-running a page never double counts.
CREATE TABLE IF NOT EXISTS processed_trips (
    trip_id      TEXT PRIMARY KEY,
    job_id       BIGINT NOT NULL REFERENCES jobs (id),
    processed_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- Running aggregates per pickup community area, date and hour (0-23).
-- Sums/counts (not averages) are stored so batches can be merged incrementally.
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
CREATE INDEX IF NOT EXISTS area_hourly_date_idx ON area_hourly_insights (trip_date);

-- Day-level answers for an area, recomputed from the 24 hourly rows whenever they change.
CREATE TABLE IF NOT EXISTS area_daily_insights (
    community_area  INT      NOT NULL,
    trip_date       DATE     NOT NULL,
    trip_count      INT      NOT NULL,
    avg_fare        NUMERIC(10, 2),
    fare_high       NUMERIC(10, 2),
    fare_low        NUMERIC(10, 2),
    avg_tip         NUMERIC(10, 2),
    tip_high        NUMERIC(10, 2),
    tip_low         NUMERIC(10, 2),
    peak_hour       SMALLINT NOT NULL,
    peak_hour_trips INT      NOT NULL,
    low_hour        SMALLINT NOT NULL,
    low_hour_trips  INT      NOT NULL,
    hours_with_data SMALLINT NOT NULL,
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (community_area, trip_date)
);
CREATE INDEX IF NOT EXISTS area_daily_date_idx ON area_daily_insights (trip_date);
