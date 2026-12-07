-- Telemetry preference on users (default OFF) and bounded-retention telemetry tables:
--   * telemetry_events: 7-day raw event retention (deduplicated by (namespace, event_id))
--   * telemetry_hourly: 90-day hourly rollup counters
-- Additive-only migration: backward compatible with v0.31.0.

ALTER TABLE users
    ADD COLUMN IF NOT EXISTS telemetry_enabled boolean NOT NULL DEFAULT false,
    ADD COLUMN IF NOT EXISTS telemetry_updated_at timestamptz;

CREATE TABLE IF NOT EXISTS telemetry_events (
    namespace text NOT NULL,
    event_id text NOT NULL,
    device_id text NOT NULL DEFAULT '',
    ts timestamptz NOT NULL,
    grp text NOT NULL,
    path text NOT NULL DEFAULT '',
    dir text NOT NULL DEFAULT '',
    os text NOT NULL DEFAULT '',
    ver text NOT NULL DEFAULT '',
    relay_id text NOT NULL DEFAULT '',
    err_stage text NOT NULL DEFAULT '',
    err_code text NOT NULL DEFAULT '',
    payload jsonb NOT NULL,
    PRIMARY KEY (namespace, event_id)
);

CREATE INDEX IF NOT EXISTS telemetry_events_ts_idx
    ON telemetry_events (ts);

CREATE INDEX IF NOT EXISTS telemetry_events_ns_grp_ts_idx
    ON telemetry_events (namespace, grp, ts DESC);

CREATE TABLE IF NOT EXISTS telemetry_hourly (
    bucket_hour timestamptz NOT NULL,
    namespace text NOT NULL,
    grp text NOT NULL,
    path text NOT NULL DEFAULT '',
    dir text NOT NULL DEFAULT '',
    relay_id text NOT NULL DEFAULT '',
    err_code text NOT NULL DEFAULT '',
    count bigint NOT NULL DEFAULT 0,
    ok_count bigint NOT NULL DEFAULT 0,
    bytes_raw bigint NOT NULL DEFAULT 0,
    bytes_wire bigint NOT NULL DEFAULT 0,
    duration_ms_sum bigint NOT NULL DEFAULT 0,
    hedge_sent bigint NOT NULL DEFAULT 0,
    hedge_won bigint NOT NULL DEFAULT 0,
    lan_attempted bigint NOT NULL DEFAULT 0,
    lan_ok bigint NOT NULL DEFAULT 0,
    PRIMARY KEY (bucket_hour, namespace, grp, path, dir, relay_id, err_code)
);

CREATE INDEX IF NOT EXISTS telemetry_hourly_bucket_idx
    ON telemetry_hourly (bucket_hour);

CREATE INDEX IF NOT EXISTS telemetry_hourly_ns_bucket_idx
    ON telemetry_hourly (namespace, bucket_hour);
