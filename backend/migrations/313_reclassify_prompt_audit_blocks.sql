-- Prompt-audit policy blocks are expected business restrictions, not SLA errors.
-- Parse only explicit local block codes; preserve the original response and log.
CREATE OR REPLACE FUNCTION pg_temp.is_prompt_audit_block(raw TEXT)
RETURNS BOOLEAN LANGUAGE plpgsql AS $$
DECLARE
    body JSONB;
BEGIN
    body := raw::JSONB;
    RETURN EXISTS (
        SELECT 1
        FROM unnest(ARRAY[
            'prompt_guard_blocked',
            'prompt_keyword_blocked',
            'prompt_cbrn_blocked',
            'prompt_combination_blocked'
        ]) AS codes(code)
        WHERE body #>> '{error,code}' = codes.code
           OR body #> '{error,details}' @> jsonb_build_array(jsonb_build_object(
               '@type', 'type.googleapis.com/google.rpc.ErrorInfo',
               'domain', 'sub2api.securityaudit',
               'reason', codes.code
           ))
    );
EXCEPTION WHEN data_exception THEN
    RETURN FALSE;
END;
$$;

CREATE TEMP TABLE prompt_audit_reclassified_errors ON COMMIT DROP AS
SELECT id, created_at, platform, group_id, is_count_tokens
FROM ops_error_logs
WHERE status_code = 403
  AND account_id IS NULL
  AND NOT is_business_limited
  AND COALESCE(error_owner, '') <> 'provider'
  AND upstream_status_code IS NULL
  AND NULLIF(BTRIM(upstream_error_message), '') IS NULL
  AND NULLIF(BTRIM(upstream_error_detail), '') IS NULL
  AND (upstream_errors IS NULL OR upstream_errors IN ('null'::JSONB, '[]'::JSONB))
  AND pg_temp.is_prompt_audit_block(error_body);

CREATE INDEX ON prompt_audit_reclassified_errors (created_at);
ANALYZE prompt_audit_reclassified_errors;

UPDATE ops_error_logs e
SET is_business_limited = TRUE
FROM prompt_audit_reclassified_errors changed
WHERE e.id = changed.id;

-- Transfer complete candidate counts only when the snapshot has enough SLA
-- errors. Leave incomplete snapshots intact rather than consume unrelated errors.
-- Preserve totals, latency/resource samples, and the original computation time.
CREATE TEMP TABLE prompt_audit_hourly_adjustments ON COMMIT DROP AS
SELECT m.id, m.bucket_start, m.platform, m.group_id, m.computed_at,
       COUNT(*) AS count
FROM ops_metrics_hourly m
JOIN prompt_audit_reclassified_errors e
  ON e.created_at >= m.bucket_start
 AND e.created_at < m.bucket_start + INTERVAL '1 hour'
 AND e.created_at <= m.computed_at
 AND (m.platform IS NULL OR m.platform = COALESCE(e.platform, 'unknown'))
 AND (m.group_id IS NULL OR m.group_id = e.group_id)
WHERE NOT e.is_count_tokens
GROUP BY m.id, m.bucket_start, m.platform, m.group_id, m.computed_at, m.error_count_sla
HAVING COUNT(*) <= m.error_count_sla;

UPDATE ops_metrics_hourly m
SET business_limited_count = m.business_limited_count + a.count,
    error_count_sla = m.error_count_sla - a.count
FROM prompt_audit_hourly_adjustments a
WHERE m.id = a.id;

-- Daily rows sum hourly snapshots. Only carry over an actual hourly adjustment
-- from the same dimension that was already available when the day was computed.
WITH adjustments AS (
    SELECT m.id, SUM(h.count) AS count
    FROM ops_metrics_daily m
    JOIN prompt_audit_hourly_adjustments h
      ON h.bucket_start >= (m.bucket_date::TIMESTAMP AT TIME ZONE 'UTC')
     AND h.bucket_start < ((m.bucket_date + 1)::TIMESTAMP AT TIME ZONE 'UTC')
     AND h.computed_at <= m.computed_at
     AND h.platform IS NOT DISTINCT FROM m.platform
     AND h.group_id IS NOT DISTINCT FROM m.group_id
    GROUP BY m.id, m.error_count_sla
    HAVING SUM(h.count) <= m.error_count_sla
)
UPDATE ops_metrics_daily m
SET business_limited_count = m.business_limited_count + a.count,
    error_count_sla = m.error_count_sla - a.count
FROM adjustments a
WHERE m.id = a.id;

WITH adjustments AS (
    SELECT m.id, COUNT(*) AS count
    FROM ops_system_metrics m
    JOIN prompt_audit_reclassified_errors e
      ON e.created_at >= m.created_at - m.window_minutes * INTERVAL '1 minute'
     AND e.created_at < m.created_at
     AND (m.platform IS NULL OR m.platform = e.platform)
     AND (m.group_id IS NULL OR m.group_id = e.group_id)
    WHERE NOT e.is_count_tokens
    GROUP BY m.id, m.error_count_sla
    HAVING COUNT(*) <= m.error_count_sla
)
UPDATE ops_system_metrics m
SET business_limited_count = m.business_limited_count + a.count,
    error_count_sla = m.error_count_sla - a.count
FROM adjustments a
WHERE m.id = a.id;

DROP TABLE prompt_audit_hourly_adjustments;
DROP TABLE prompt_audit_reclassified_errors;
DROP FUNCTION pg_temp.is_prompt_audit_block(TEXT);
