-- Keep overall failures/SLA intact; request-error cards and alerts have their own scope.
ALTER TABLE ops_metrics_hourly
    ADD COLUMN IF NOT EXISTS request_error_count BIGINT NOT NULL DEFAULT 0;
ALTER TABLE ops_metrics_daily
    ADD COLUMN IF NOT EXISTS request_error_count BIGINT NOT NULL DEFAULT 0;

-- Read retained details once, without copying response bodies. Previously purged
-- details cannot reconstruct this new classification and contribute no new count.
CREATE TEMP TABLE ops_request_error_backfill ON COMMIT DROP AS
SELECT created_at, COALESCE(platform, 'unknown') AS platform, group_id
FROM ops_error_logs
WHERE is_count_tokens = FALSE
  AND NOT is_business_limited
  AND (COALESCE(status_code, 0) >= 400 OR error_type = 'cyber_policy')
  AND NOT (COALESCE(error_phase, '') IN ('upstream', 'account_auth')
           AND (COALESCE(error_owner, '') = 'provider' OR LOWER(COALESCE(error_owner, '')) = 'provider'))
  AND created_at >= LEAST(
      (SELECT MIN(bucket_start) FROM ops_metrics_hourly),
      (SELECT MIN(bucket_date)::TIMESTAMP AT TIME ZONE 'UTC' FROM ops_metrics_daily)
  )
  AND created_at < GREATEST(
      (SELECT MAX(bucket_start) + INTERVAL '1 hour' FROM ops_metrics_hourly),
      (SELECT (MAX(bucket_date) + 1)::TIMESTAMP AT TIME ZONE 'UTC' FROM ops_metrics_daily)
  );
CREATE INDEX ON ops_request_error_backfill (created_at);
ANALYZE ops_request_error_backfill;

-- Respect each snapshot's cutoff and dimensions. Do not change traffic, SLA,
-- upstream counts, token/latency samples, or computed_at when backfilling.
WITH counts AS (
    SELECT m.id, COUNT(e.created_at) AS count
    FROM ops_metrics_hourly m
    LEFT JOIN ops_request_error_backfill e
      ON e.created_at >= m.bucket_start
     AND e.created_at < m.bucket_start + INTERVAL '1 hour'
     AND e.created_at <= m.computed_at
     AND (m.platform IS NULL OR m.platform = e.platform)
     AND (m.group_id IS NULL OR m.group_id = e.group_id)
    GROUP BY m.id
)
UPDATE ops_metrics_hourly m
SET request_error_count = c.count
FROM counts c
WHERE m.id = c.id AND m.request_error_count IS DISTINCT FROM c.count;

WITH counts AS (
    SELECT m.id, COUNT(e.created_at) AS count
    FROM ops_metrics_daily m
    LEFT JOIN ops_request_error_backfill e
      ON e.created_at >= (m.bucket_date::TIMESTAMP AT TIME ZONE 'UTC')
     AND e.created_at < ((m.bucket_date + 1)::TIMESTAMP AT TIME ZONE 'UTC')
     AND e.created_at <= m.computed_at
     AND (m.platform IS NULL OR m.platform = e.platform)
     AND (m.group_id IS NULL OR m.group_id = e.group_id)
    GROUP BY m.id
)
UPDATE ops_metrics_daily m
SET request_error_count = c.count
FROM counts c
WHERE m.id = c.id AND m.request_error_count IS DISTINCT FROM c.count;

DROP TABLE ops_request_error_backfill;
