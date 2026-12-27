package repository

import (
	"context"
	"database/sql"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

// Platform is derived from group/account (usage_logs has no provider column on upstream schema).
const channelMonitorV2PlatformSQL = `lower(` + usageLogEffectivePlatformExpr + `)`
const channelMonitorV2ModelSQL = `COALESCE(NULLIF(TRIM(ul.requested_model), ''), NULLIF(TRIM(ul.model), ''), 'unknown')`

// Use the same identity on the usage and ops sides without trusting the ID to be
// globally unique. Both API key and group remain part of every comparison.
const channelMonitorV2UsageRequestIdentitySQL = `(CASE WHEN left(ul.request_id, 7) = 'client:' OR left(ul.request_id, 6) = 'local:' THEN ul.request_id ELSE 'local:' || NULLIF(ul.request_id, '') END)`
const channelMonitorV2ErrorRequestIdentitySQL = `(CASE WHEN NULLIF(current_error.client_request_id, '') IS NOT NULL THEN 'client:' || current_error.client_request_id ELSE 'local:' || NULLIF(current_error.request_id, '') END)`

// This predicate is monitor-specific. Billing and legacy financial statistics
// deliberately retain their own success rules. Recovered 2xx error-log rows
// must be selected before filtering final failures.
const channelMonitorV2AcceptedUsageFilterUL = `
COALESCE(ul.request_type, 0) NOT IN (4, 6)
AND ul.grok_safety_rejection IS NULL
AND NOT EXISTS (
 SELECT 1 FROM (
  SELECT current_error.status_code, current_error.error_type
  FROM ops_error_logs current_error
  WHERE current_error.api_key_id = ul.api_key_id
    AND COALESCE(current_error.group_id, 0) = COALESCE(ul.group_id, 0)
    AND ` + channelMonitorV2ErrorRequestIdentitySQL + ` = ` + channelMonitorV2UsageRequestIdentitySQL + `
    AND NULLIF(ul.request_id, '') IS NOT NULL
    AND current_error.created_at >= ul.created_at - INTERVAL '90 minutes'
    AND current_error.created_at < ul.created_at + INTERVAL '90 minutes'
    AND NOT current_error.is_count_tokens
  ORDER BY current_error.created_at DESC, current_error.id DESC LIMIT 1
 ) terminal_error
 WHERE COALESCE(terminal_error.status_code, 0) >= 400 OR terminal_error.error_type = 'cyber_policy'
)`

// Tiered retention balances UI windows against storage:
//
//	1m facts  → short (late writes + rebuild rollups)
//	5m/1h/12h/1d rollups → longer, aligned to 90m / 24h / 7d / 30d(+audit)
//
// Backfill writes short-lived 1m rows to build retained rollups. Bounded cleanup
// after commit removes expired rows, except the unfinished day at the frontier.
const (
	channelMonitorV2RetentionUser1m      = 3 * 24 * time.Hour
	channelMonitorV2RetentionMetrics1m   = 7 * 24 * time.Hour
	channelMonitorV2RetentionError1m     = 7 * 24 * time.Hour
	channelMonitorV2RetentionHistogram1m = 7 * 24 * time.Hour
	channelMonitorV2RetentionRollup5m    = 7 * 24 * time.Hour  // bucket_seconds=300
	channelMonitorV2RetentionRollup1h    = 30 * 24 * time.Hour // 3600
	channelMonitorV2RetentionRollup12h   = 45 * 24 * time.Hour // 43200
	channelMonitorV2RetentionRollup1d    = 90 * 24 * time.Hour // 86400
	channelMonitorV2RetentionMax         = channelMonitorV2RetentionRollup1d
)

// channelMonitorV2MaxRetention is the longest stored window (1d rollup). Used to
// clamp recompute/backfill so we never scan older than product history needs.
func channelMonitorV2MaxRetention() time.Duration {
	return channelMonitorV2RetentionMax
}

func channelMonitorV2RetentionCutoff(now time.Time, retention time.Duration) time.Time {
	return now.UTC().Truncate(time.Minute).Add(-retention)
}

type channelMonitorV2RetentionRule struct {
	table         string
	retention     time.Duration
	bucketSeconds int // 0 = fact table (no bucket_seconds column)
}

// channelMonitorV2RetentionRules is ordered coarse→fine for predictable prune plans.
var channelMonitorV2RetentionRules = []channelMonitorV2RetentionRule{
	{table: "channel_monitor_v2_user_metrics_1m", retention: channelMonitorV2RetentionUser1m},
	{table: "channel_monitor_v2_metrics_1m", retention: channelMonitorV2RetentionMetrics1m},
	{table: "channel_monitor_v2_error_metrics_1m", retention: channelMonitorV2RetentionError1m},
	{table: "channel_monitor_v2_latency_histograms_1m", retention: channelMonitorV2RetentionHistogram1m},
	{table: "channel_monitor_v2_metrics_rollup", retention: channelMonitorV2RetentionRollup5m, bucketSeconds: 300},
	{table: "channel_monitor_v2_user_metrics_rollup", retention: channelMonitorV2RetentionRollup5m, bucketSeconds: 300},
	{table: "channel_monitor_v2_error_metrics_rollup", retention: channelMonitorV2RetentionRollup5m, bucketSeconds: 300},
	{table: "channel_monitor_v2_latency_histograms_rollup", retention: channelMonitorV2RetentionRollup5m, bucketSeconds: 300},
	{table: "channel_monitor_v2_metrics_rollup", retention: channelMonitorV2RetentionRollup1h, bucketSeconds: 3600},
	{table: "channel_monitor_v2_user_metrics_rollup", retention: channelMonitorV2RetentionRollup1h, bucketSeconds: 3600},
	{table: "channel_monitor_v2_error_metrics_rollup", retention: channelMonitorV2RetentionRollup1h, bucketSeconds: 3600},
	{table: "channel_monitor_v2_latency_histograms_rollup", retention: channelMonitorV2RetentionRollup1h, bucketSeconds: 3600},
	{table: "channel_monitor_v2_metrics_rollup", retention: channelMonitorV2RetentionRollup12h, bucketSeconds: 43200},
	{table: "channel_monitor_v2_user_metrics_rollup", retention: channelMonitorV2RetentionRollup12h, bucketSeconds: 43200},
	{table: "channel_monitor_v2_error_metrics_rollup", retention: channelMonitorV2RetentionRollup12h, bucketSeconds: 43200},
	{table: "channel_monitor_v2_latency_histograms_rollup", retention: channelMonitorV2RetentionRollup12h, bucketSeconds: 43200},
	{table: "channel_monitor_v2_metrics_rollup", retention: channelMonitorV2RetentionRollup1d, bucketSeconds: 86400},
	{table: "channel_monitor_v2_user_metrics_rollup", retention: channelMonitorV2RetentionRollup1d, bucketSeconds: 86400},
	{table: "channel_monitor_v2_error_metrics_rollup", retention: channelMonitorV2RetentionRollup1d, bucketSeconds: 86400},
	{table: "channel_monitor_v2_latency_histograms_rollup", retention: channelMonitorV2RetentionRollup1d, bucketSeconds: 86400},
}

const channelMonitorV2PruneBatchSize = 1000

var channelMonitorV2PruneRound atomic.Uint64

func (r *channelMonitorV2Repository) pruneChannelMonitorV2Retention(ctx context.Context, now time.Time) error {
	// Only the reconstructed portion of the frontier's unfinished UTC day is
	// needed by subsequent chunks. Completed days already have durable rollups.
	var backfillCursor, sourceStart sql.NullTime
	if err := r.db.QueryRowContext(ctx, `SELECT backfill_cursor, availability_source_start FROM channel_monitor_v2_watermarks WHERE id = 1`).Scan(&backfillCursor, &sourceStart); err != nil {
		return err
	}
	protectStart, protectEnd := channelMonitorV2ProtectedFrontier(now, backfillCursor, sourceStart)
	// Rotate the first table between calls; a large backlog in one tier cannot
	// consume every cleanup budget before later tiers are visited. Repeat only
	// full batches, keeping each statement small while draining more than the
	// incoming row rate whenever the two-second budget permits.
	first := int((channelMonitorV2PruneRound.Add(1) - 1) % uint64(len(channelMonitorV2RetentionRules)))
	pending := make([]bool, len(channelMonitorV2RetentionRules))
	for i := range pending {
		pending[i] = true
	}
	var firstErr error
	for remaining := len(pending); remaining > 0; {
		for offset := range pending {
			i := (first + offset) % len(pending)
			if !pending[i] {
				continue
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			rule := channelMonitorV2RetentionRules[i]
			cutoff := channelMonitorV2RetentionCutoff(now, rule.retention)
			var err error
			var result sql.Result
			// A bounded TID array permits direct tuple lookup. IN (subquery)
			// can instead choose a hash join that rescans the entire target table.
			if rule.bucketSeconds == 0 {
				result, err = r.execChannelMonitorV2PruneBatch(ctx, fmt.Sprintf(`DELETE FROM %s WHERE ctid = ANY(ARRAY(
SELECT ctid FROM %s WHERE bucket_start < $1
AND NOT (bucket_start >= $2 AND bucket_start < $3)
ORDER BY bucket_start LIMIT $4))`, rule.table, rule.table), cutoff, protectStart, protectEnd, channelMonitorV2PruneBatchSize)
			} else {
				result, err = r.execChannelMonitorV2PruneBatch(ctx,
					fmt.Sprintf(`DELETE FROM %s WHERE ctid = ANY(ARRAY(SELECT ctid FROM %s
WHERE bucket_seconds = $1 AND bucket_start < $2 ORDER BY bucket_start LIMIT $3))`, rule.table, rule.table),
					rule.bucketSeconds, cutoff, channelMonitorV2PruneBatchSize,
				)
			}
			if err != nil {
				if firstErr == nil {
					firstErr = fmt.Errorf("prune %s (bucket_seconds=%d): %w", rule.table, rule.bucketSeconds, err)
				}
				pending[i] = false
				remaining--
				continue
			}
			rows, err := result.RowsAffected()
			if err != nil || rows < channelMonitorV2PruneBatchSize {
				pending[i] = false
				remaining--
			}
		}
	}
	return firstErr
}

func (r *channelMonitorV2Repository) execChannelMonitorV2PruneBatch(ctx context.Context, query string, args ...any) (sql.Result, error) {
	batchCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	return r.db.ExecContext(batchCtx, query, args...)
}

func channelMonitorV2ProtectedFrontier(now time.Time, cursor, source sql.NullTime) (time.Time, time.Time) {
	floor := channelMonitorV2RetentionCutoff(now, channelMonitorV2RetentionMax)
	if source.Valid && source.Time.After(floor) {
		floor = source.Time
	}
	if !cursor.Valid || !cursor.Time.After(floor) {
		return time.Unix(0, 0), time.Unix(0, 0)
	}
	start := cursor.Time.UTC()
	day := start.Truncate(24 * time.Hour)
	if start.Equal(day) {
		return start, start
	}
	return start, day.Add(24 * time.Hour)
}

func (r *channelMonitorV2Repository) RecomputeRange(ctx context.Context, start, end time.Time) (err error) {
	start = start.UTC().Truncate(time.Minute)
	end = end.UTC().Truncate(time.Minute)
	now := time.Now().UTC().Truncate(time.Minute)
	// Clamp to longest rollup TTL so backfill does not scan beyond product history.
	maxCutoff := channelMonitorV2RetentionCutoff(now, channelMonitorV2MaxRetention())
	if start.Before(maxCutoff) {
		start = maxCutoff
	}
	watermark, err := r.GetAggregationWatermark(ctx)
	if err != nil {
		return err
	}
	if watermark.AvailabilitySourceStart.After(start) {
		start = watermark.AvailabilitySourceStart
	}
	if !start.Before(end) {
		if watermark.AggregationVersion >= service.ChannelMonitorV2AvailabilitySchemaVersion && watermark.AggregationVersion < service.ChannelMonitorV2AggregationVersion && !watermark.AvailabilitySourceStart.Before(now) {
			// Empty retained sources cannot reconstruct old aggregates. Commit the
			// precision epoch without rewriting facts or claiming newer data, so
			// subsequent rounds can aggregate new writes instead of reseeding forever.
			_, err = r.db.ExecContext(ctx, `UPDATE channel_monitor_v2_watermarks
SET aggregation_version = 3, backfill_cursor = $1,
    availability_source_start = GREATEST(availability_source_start, $1), updated_at = NOW()
WHERE id = 1 AND aggregation_version >= 2 AND aggregation_version < 3`, watermark.AvailabilitySourceStart)
			return err
		}
		return nil
	}
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()

	// Rewrite minute facts only. Rollups use their own complete-bucket bounds
	// below; deleting them here would remove coarse buckets skipped this round.
	for _, table := range []string{
		"channel_monitor_v2_latency_histograms_1m",
		"channel_monitor_v2_error_metrics_1m",
		"channel_monitor_v2_user_metrics_1m",
		"channel_monitor_v2_metrics_1m",
	} {
		if _, err = tx.ExecContext(ctx, fmt.Sprintf("DELETE FROM %s WHERE bucket_start >= $1 AND bucket_start < $2", table), start, end); err != nil {
			return err
		}
	}

	if _, err = tx.ExecContext(ctx, channelMonitorV2UsageAggregationSQL, start, end); err != nil {
		return fmt.Errorf("aggregate channel monitor v2 usage facts: %w", err)
	}
	if _, err = tx.ExecContext(ctx, channelMonitorV2ErrorAggregationSQL, start, end); err != nil {
		return fmt.Errorf("aggregate channel monitor v2 errors: %w", err)
	}
	// Minute facts before the precision cursor may already have been pruned.
	// Keep old coarse buckets until every minute in them has been reconstructed;
	// availability coverage remains broader and is not a fine-fact coverage claim.
	rollupSourceStart := start
	continuous := watermark.AggregationVersion >= service.ChannelMonitorV2AggregationVersion && !watermark.BackfillCursor.IsZero() && !watermark.DataThrough.IsZero() && !start.After(watermark.DataThrough) && !end.Before(watermark.BackfillCursor)
	if continuous && watermark.BackfillCursor.Before(rollupSourceStart) {
		rollupSourceStart = watermark.BackfillCursor
	}
	if watermark.AvailabilitySourceStart.After(rollupSourceStart) {
		rollupSourceStart = watermark.AvailabilitySourceStart
	}
	refreshingRecent := continuous && !start.Before(watermark.BackfillCursor)
	if err = r.recomputeFixedRollups(ctx, tx, start, end, rollupSourceStart, refreshingRecent); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, channelMonitorV2WatermarkSQL, start, end, watermark.AvailabilitySourceStart); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	// Cleanup is bounded and independent of publishing progress. A timeout must
	// never roll back a successfully rebuilt chunk or cause it to be replayed.
	cleanupCtx, cleanupCancel := context.WithTimeout(ctx, 2*time.Second)
	defer cleanupCancel()
	if cleanupErr := r.pruneChannelMonitorV2Retention(cleanupCtx, now); cleanupErr != nil {
		logger.LegacyPrintf("service.channel_monitor_v2", "[ChannelMonitorV2] bounded retention cleanup deferred: %v", cleanupErr)
	}
	return nil
}

const channelMonitorV2AcceptedUsageCTE = `WITH accepted_usage AS MATERIALIZED (
 SELECT ul.id, ul.api_key_id, ul.user_id, ul.group_id, ul.account_id,
        ul.request_id, ul.request_type, ul.requested_model, ul.model, ul.created_at,
        ul.input_tokens, ul.output_tokens, ul.cache_creation_tokens, ul.cache_read_tokens,
        ul.first_token_ms, ul.duration_ms
 FROM usage_logs ul
 WHERE ul.created_at >= $1 AND ul.created_at < $2 AND ` + channelMonitorV2AcceptedUsageFilterUL + `
)
`

const channelMonitorV2UsageMetricsSQL = channelMonitorV2AcceptedUsageCTE + channelMonitorV2UsageMetricsInsertSQL
const channelMonitorV2UsageMetricsInsertSQL = `
INSERT INTO channel_monitor_v2_metrics_1m (
  bucket_start, platform, group_id, model, success_requests,
  input_tokens, output_tokens, cache_creation_tokens, cache_read_tokens,
  ttft_sum_ms, ttft_count, duration_sum_ms, duration_count, computed_at,
  availability_error_requests, aggregation_version
)
SELECT date_trunc('minute', ul.created_at), %s, COALESCE(ul.group_id, 0), %s,
       COUNT(DISTINCT (ul.api_key_id, COALESCE(NULLIF(ul.request_id, ''), 'usage:' || ul.id::text))),
       COALESCE(SUM(ul.input_tokens), 0), COALESCE(SUM(ul.output_tokens), 0),
       COALESCE(SUM(ul.cache_creation_tokens), 0), COALESCE(SUM(ul.cache_read_tokens), 0),
       COALESCE(SUM(ul.first_token_ms), 0), COUNT(ul.first_token_ms),
	       COALESCE(SUM(ul.duration_ms), 0), COUNT(ul.duration_ms), NOW(), 0, 3
FROM accepted_usage ul
LEFT JOIN groups g ON g.id = ul.group_id
LEFT JOIN accounts a ON a.id = ul.account_id
WHERE ul.created_at >= $1 AND ul.created_at < $2
GROUP BY 1, 2, 3, 4`

const channelMonitorV2UserMetricsSQL = channelMonitorV2AcceptedUsageCTE + channelMonitorV2UserMetricsInsertSQL
const channelMonitorV2UserMetricsInsertSQL = `
INSERT INTO channel_monitor_v2_user_metrics_1m (
  bucket_start, platform, group_id, model, user_id, success_requests,
  input_tokens, output_tokens, cache_creation_tokens, cache_read_tokens,
  ttft_sum_ms, ttft_count, duration_sum_ms, duration_count, computed_at,
  availability_error_requests, aggregation_version
)
SELECT date_trunc('minute', ul.created_at), %s, COALESCE(ul.group_id, 0), %s, ul.user_id,
       COUNT(DISTINCT (ul.api_key_id, COALESCE(NULLIF(ul.request_id, ''), 'usage:' || ul.id::text))),
       COALESCE(SUM(ul.input_tokens), 0), COALESCE(SUM(ul.output_tokens), 0),
       COALESCE(SUM(ul.cache_creation_tokens), 0), COALESCE(SUM(ul.cache_read_tokens), 0),
       COALESCE(SUM(ul.first_token_ms), 0), COUNT(ul.first_token_ms),
	       COALESCE(SUM(ul.duration_ms), 0), COUNT(ul.duration_ms), NOW(), 0, 3
FROM accepted_usage ul
LEFT JOIN groups g ON g.id = ul.group_id
LEFT JOIN accounts a ON a.id = ul.account_id
WHERE ul.created_at >= $1 AND ul.created_at < $2 AND ul.user_id IS NOT NULL
GROUP BY 1, 2, 3, 4, 5`

const channelMonitorV2HistogramSQL = channelMonitorV2AcceptedUsageCTE + channelMonitorV2HistogramInsertSQL
const channelMonitorV2HistogramInsertSQL = `
INSERT INTO channel_monitor_v2_latency_histograms_1m (
  bucket_start, platform, group_id, model, user_id, metric, upper_bound_ms, sample_count
)
SELECT date_trunc('minute', ul.created_at), %s, COALESCE(ul.group_id, 0), %s,
       audience.user_id, latency.metric, %s, COUNT(*)
FROM accepted_usage ul
LEFT JOIN groups g ON g.id = ul.group_id
LEFT JOIN accounts a ON a.id = ul.account_id
CROSS JOIN LATERAL (VALUES (0::bigint), (ul.user_id)) audience(user_id)
CROSS JOIN LATERAL (VALUES ('ttft'::text, ul.first_token_ms), ('duration'::text, ul.duration_ms)) latency(metric, value_ms)
WHERE ul.created_at >= $1 AND ul.created_at < $2
  AND audience.user_id IS NOT NULL AND latency.value_ms IS NOT NULL AND latency.value_ms >= 0
GROUP BY 1, 2, 3, 4, 5, 6, 7`

// All three outputs share one accepted-usage scan and final-outcome lookup.
// Data-modifying CTEs execute once even without RETURNING or a consumer.
var channelMonitorV2UsageAggregationSQL = channelMonitorV2AcceptedUsageCTE + ", metric_rows AS (" +
	fmt.Sprintf(channelMonitorV2UsageMetricsInsertSQL, channelMonitorV2PlatformSQL, channelMonitorV2ModelSQL) +
	"), user_rows AS (" + fmt.Sprintf(channelMonitorV2UserMetricsInsertSQL, channelMonitorV2PlatformSQL, channelMonitorV2ModelSQL) + ") " +
	fmt.Sprintf(channelMonitorV2HistogramInsertSQL, channelMonitorV2PlatformSQL, channelMonitorV2ModelSQL, channelMonitorV2MetricHistogramBoundSQL("latency.metric", "latency.value_ms"))

func channelMonitorV2MetricHistogramBoundSQL(metric, column string) string {
	return "CASE WHEN " + metric + " = 'ttft' THEN " + channelMonitorV2TTFTHistogramBoundSQL(column) +
		" ELSE " + channelMonitorV2HistogramBoundSQL(column) + " END"
}

// TTFT uses bounded, finer upper-bound buckets. Integer division rounds upward
// without floating-point error; cast before adding so even int32 inputs are safe.
// Keep source milliseconds through 10s, then use 10ms/50ms/100ms/1s steps.
// Existing coarse histogram rows remain valid upper bounds during incremental
// refresh/backfill, and duration retains its original bucket scheme below.
func channelMonitorV2TTFTHistogramBoundSQL(column string) string {
	value := "CAST(" + column + " AS bigint)"
	return `CASE
	WHEN ` + column + ` = 0 THEN 0
	WHEN ` + column + ` <= 10000 THEN ` + value + `
	WHEN ` + column + ` <= 30000 THEN ((` + value + ` + 9) / 10) * 10
	WHEN ` + column + ` <= 60000 THEN ((` + value + ` + 49) / 50) * 50
	WHEN ` + column + ` <= 120000 THEN ((` + value + ` + 99) / 100) * 100
	WHEN ` + column + ` <= 600000 THEN ((` + value + ` + 999) / 1000) * 1000
ELSE 2147483647 END`
}

func channelMonitorV2HistogramBoundSQL(column string) string {
	return `CASE
WHEN ` + column + ` <= 50 THEN 50 WHEN ` + column + ` <= 100 THEN 100
WHEN ` + column + ` <= 250 THEN 250 WHEN ` + column + ` <= 500 THEN 500
WHEN ` + column + ` <= 1000 THEN 1000 WHEN ` + column + ` <= 2000 THEN 2000
WHEN ` + column + ` <= 3000 THEN 3000 WHEN ` + column + ` <= 5000 THEN 5000
WHEN ` + column + ` <= 8000 THEN 8000 WHEN ` + column + ` <= 10000 THEN 10000
WHEN ` + column + ` <= 15000 THEN 15000 WHEN ` + column + ` <= 30000 THEN 30000
WHEN ` + column + ` <= 60000 THEN 60000 WHEN ` + column + ` <= 120000 THEN 120000
WHEN ` + column + ` <= 300000 THEN 300000 WHEN ` + column + ` <= 600000 THEN 600000
ELSE 2147483647 END`
}

// Error dedup lookback: request_id branch is bounded by chunk start minus 90
// minutes so candidate_ids never forces a full-history scan of ops_error_logs.
const channelMonitorV2ErrorAggregationSQL = `
WITH dedup AS (
  WITH candidate_ids AS MATERIALIZED (
    SELECT DISTINCT api_key_id, COALESCE(group_id, 0) AS group_id,
      ` + channelMonitorV2ErrorRequestIdentitySQL + ` AS request_identity
    FROM ops_error_logs current_error
    WHERE created_at >= $1 AND created_at < $2
      AND NULLIF(` + channelMonitorV2ErrorRequestIdentitySQL + `, '') IS NOT NULL
  )
  SELECT DISTINCT ON (current_error.api_key_id, COALESCE(current_error.group_id, 0), COALESCE(NULLIF(` + channelMonitorV2ErrorRequestIdentitySQL + `, ''), 'error:' || current_error.id::text))
    date_trunc('minute', current_error.created_at) AS bucket_start,
    -- Composite groups are a routing layer: resolve the concrete account
    -- platform (mirrors usageLogEffectivePlatformExpr on the usage side) so
    -- error facts share the usage facts' platform key. Before selection there
    -- is no concrete platform; retain composite for the internal group view.
    lower(CASE
      WHEN g.platform = 'composite' THEN COALESCE(NULLIF(TRIM(a.platform), ''), NULLIF(NULLIF(lower(TRIM(current_error.platform)), ''), 'composite'), 'composite')
      ELSE COALESCE(NULLIF(TRIM(current_error.platform), ''), 'unknown')
    END) AS platform,
    COALESCE(current_error.group_id, 0) AS group_id,
    COALESCE(NULLIF(TRIM(current_error.requested_model), ''), NULLIF(TRIM(current_error.model), ''), 'unknown') AS model,
    current_error.user_id, current_error.error_type, current_error.error_owner, current_error.error_phase, COALESCE(current_error.status_code, 0) AS status_code,
    COALESCE(current_error.upstream_status_code, 0) AS upstream_status_code,
    lower(CONCAT_WS(' ', current_error.error_type, current_error.error_source, current_error.error_message, current_error.upstream_error_message, current_error.upstream_error_detail, current_error.error_body)) AS text,
    (CASE WHEN jsonb_typeof(current_error.upstream_errors) = 'array' THEN jsonb_array_length(current_error.upstream_errors) > 0 ELSE FALSE END
      OR current_error.error_owner = 'provider' OR current_error.upstream_status_code IS NOT NULL) AS upstream_affected,
    CASE WHEN jsonb_typeof(current_error.upstream_errors) = 'array' THEN jsonb_array_length(current_error.upstream_errors) ELSE 0 END AS upstream_attempts
  FROM ops_error_logs current_error
  LEFT JOIN groups g ON g.id = current_error.group_id
  LEFT JOIN accounts a ON a.id = current_error.account_id
  WHERE (
      (NULLIF(` + channelMonitorV2ErrorRequestIdentitySQL + `, '') IS NULL AND current_error.created_at >= $1 AND current_error.created_at < $2)
      OR (
        EXISTS (SELECT 1 FROM candidate_ids candidate
          WHERE candidate.api_key_id IS NOT DISTINCT FROM current_error.api_key_id
            AND candidate.group_id = COALESCE(current_error.group_id, 0)
            AND candidate.request_identity = ` + channelMonitorV2ErrorRequestIdentitySQL + `)
        AND current_error.created_at >= $1 - INTERVAL '90 minutes'
        AND current_error.created_at < $2 + INTERVAL '90 minutes'
      )
    )
    AND NOT current_error.is_count_tokens
  ORDER BY current_error.api_key_id, COALESCE(current_error.group_id, 0), COALESCE(NULLIF(` + channelMonitorV2ErrorRequestIdentitySQL + `, ''), 'error:' || current_error.id::text), current_error.created_at DESC, current_error.id DESC
), classified AS (
  SELECT *, CASE
    -- Keep in lockstep with service.ClassifyChannelMonitorV2Error needles.
    WHEN error_type = 'cyber_policy' OR text LIKE ANY(ARRAY['%content policy%','%content_policy%','%safety policy%','%moderation%','%blocked keyword%']) THEN 'content_policy'
    WHEN status_code = 401 OR upstream_status_code = 401 OR text LIKE ANY(ARRAY['%unauthorized%','%invalid api key%','%invalid_api_key%','%authentication%','%api_key_disabled%']) THEN 'authentication'
    WHEN text LIKE ANY(ARRAY['%context window%','%context length%','%maximum prompt length%','%too many tokens%','%max_tokens%']) THEN 'context_limit'
    WHEN text LIKE ANY(ARRAY['%failed to deserialize%','%missing required parameter%','%invalid request%','%invalid_request%','%tool_choice%']) THEN 'invalid_request'
    WHEN text LIKE ANY(ARRAY['%does not support the requested model%','%not supported by any configured account%','%model not supported%','%unsupported model%']) THEN 'model_unsupported'
    WHEN text LIKE ANY(ARRAY['%group not allowed%','%group_not_allowed%','%group access%']) THEN 'group_access'
    WHEN text LIKE ANY(ARRAY['%run out of credits%','%insufficient balance%','%insufficient account balance%','%insufficient quota%','%subscription%','%quota exceeded%','%billing hard limit%']) THEN 'quota_or_balance'
    WHEN text LIKE ANY(ARRAY['%no available accounts%','%no healthy account%','%no healthy upstream account%','%failover budget exhausted%','%account pool%']) THEN 'account_pool_unavailable'
    WHEN status_code = 429 OR upstream_status_code = 429 OR text LIKE ANY(ARRAY['%rate limit%','%rate_limit%','%high demand%','%overloaded%','%concurrency limit%','%capacity%']) THEN 'rate_or_capacity'
    WHEN status_code IN (408,504) OR text LIKE ANY(ARRAY['%timeout%','%deadline exceeded%','%error code: 524%','%gateway time-out%','%gateway timeout%']) THEN 'timeout'
    WHEN text LIKE ANY(ARRAY['%transport%','%stream_read_error%','%connection reset%','%connection refused%','%tls%','%http2%','%missing terminal event%','%unexpected eof%']) THEN 'transport_or_stream'
    WHEN status_code = 403 OR upstream_status_code = 403 THEN 'upstream_forbidden'
    WHEN status_code = 404 OR upstream_status_code = 404 THEN 'not_found'
    WHEN status_code = 499 OR text LIKE ANY(ARRAY['%client cancelled%','%client canceled%','%context canceled%']) THEN 'client_cancelled'
    WHEN upstream_status_code >= 500 OR (error_owner = 'provider' AND status_code >= 500) THEN 'upstream_5xx'
    WHEN status_code >= 500 OR error_type = 'internal' OR error_owner = 'system' THEN 'internal'
    ELSE 'other' END AS category
  FROM dedup
  WHERE bucket_start >= $1 AND bucket_start < $2
    AND (status_code >= 400 OR error_type = 'cyber_policy')
), availability AS (
  SELECT *, CASE
    WHEN category = 'content_policy' OR text LIKE ANY(ARRAY['%safety_review_rejected%','%prompt_keyword_blocked%','%prompt_jailbreak_blocked%','%prompt_combination_blocked%','%prompt_cbrn_blocked%','%content_filter%','%content policy%','%safety policy%']) THEN FALSE
    WHEN status_code = 499 OR text LIKE ANY(ARRAY['%client cancelled%','%client canceled%','%context canceled%']) THEN FALSE
    WHEN error_phase IN ('routing', 'account_auth', 'network') OR category = 'account_pool_unavailable' THEN TRUE
    WHEN error_owner = 'client' AND error_phase IN ('request', 'auth') THEN FALSE
    WHEN category IN ('rate_or_capacity', 'timeout', 'transport_or_stream') THEN TRUE
    WHEN category IN ('authentication', 'quota_or_balance', 'upstream_forbidden') THEN error_owner = 'provider' OR error_phase = 'upstream' OR upstream_status_code >= 400
    WHEN category IN ('context_limit', 'invalid_request', 'model_unsupported', 'group_access', 'not_found') THEN FALSE
    WHEN status_code >= 500 OR upstream_status_code >= 500 OR error_owner IN ('provider', 'system') THEN TRUE
    WHEN error_owner = 'client' OR error_phase IN ('request', 'auth') THEN FALSE
    ELSE TRUE END AS availability_error
  FROM classified
), metric_rows AS (
  INSERT INTO channel_monitor_v2_metrics_1m (bucket_start, platform, group_id, model, error_requests, upstream_affected_requests, upstream_attempt_count, computed_at, availability_error_requests, aggregation_version)
  SELECT bucket_start, platform, group_id, model, COUNT(*), COUNT(*) FILTER (WHERE upstream_affected), SUM(upstream_attempts), NOW(), COUNT(*) FILTER (WHERE availability_error), 3
  FROM availability GROUP BY 1,2,3,4
  ON CONFLICT (bucket_start, platform, group_id, model) DO UPDATE SET
    error_requests = EXCLUDED.error_requests, upstream_affected_requests = EXCLUDED.upstream_affected_requests,
    upstream_attempt_count = EXCLUDED.upstream_attempt_count, computed_at = NOW(),
    availability_error_requests = EXCLUDED.availability_error_requests, aggregation_version = 3
), user_rows AS (
  INSERT INTO channel_monitor_v2_user_metrics_1m (bucket_start, platform, group_id, model, user_id, error_requests, computed_at, availability_error_requests, aggregation_version)
  SELECT bucket_start, platform, group_id, model, user_id, COUNT(*), NOW(), COUNT(*) FILTER (WHERE availability_error), 3
  FROM availability WHERE user_id IS NOT NULL GROUP BY 1,2,3,4,5
  ON CONFLICT (bucket_start, platform, group_id, model, user_id) DO UPDATE SET error_requests = EXCLUDED.error_requests, computed_at = NOW(), availability_error_requests = EXCLUDED.availability_error_requests, aggregation_version = 3
)
INSERT INTO channel_monitor_v2_error_metrics_1m (bucket_start, platform, group_id, model, error_category, taxonomy_version, error_requests)
SELECT bucket_start, platform, group_id, model, category, 1, COUNT(*) FROM classified GROUP BY 1,2,3,4,5
ON CONFLICT (bucket_start, platform, group_id, model, error_category, taxonomy_version)
DO UPDATE SET error_requests = EXCLUDED.error_requests`

// Floor matches channelMonitorV2RetentionMax (90d). Keep the INTERVAL literal in
// sync when changing channelMonitorV2RetentionRollup1d.
//
// Coverage starts track how far back recompute has walked ($1 = chunk start), not
// "min(source_log.created_at)". Using global min(ops_error_logs) pins
// error_coverage_start to the first real error forever and collapses UI windows
// when errors only exist in a recent slice (common on first upgrade).
const channelMonitorV2WatermarkSQL = `
INSERT INTO channel_monitor_v2_watermarks (id, usage_coverage_start, error_coverage_start, data_through, last_successful_at, backfill_cursor, updated_at, aggregation_version, availability_coverage_start, availability_source_start)
VALUES (
  1,
  $1,
  $1,
  $2, NOW(), $1, NOW(), 3, $1, $3
)
ON CONFLICT (id) DO UPDATE SET
  usage_coverage_start = GREATEST(
    date_trunc('minute', NOW()) - INTERVAL '90 days',
    LEAST(COALESCE(channel_monitor_v2_watermarks.usage_coverage_start, EXCLUDED.usage_coverage_start), EXCLUDED.usage_coverage_start)
  ),
  error_coverage_start = GREATEST(
    date_trunc('minute', NOW()) - INTERVAL '90 days',
    LEAST(COALESCE(channel_monitor_v2_watermarks.error_coverage_start, EXCLUDED.error_coverage_start), EXCLUDED.error_coverage_start)
  ),
  data_through = GREATEST(COALESCE(channel_monitor_v2_watermarks.data_through, EXCLUDED.data_through), EXCLUDED.data_through),
  last_successful_at = NOW(),
  backfill_cursor = CASE
    WHEN channel_monitor_v2_watermarks.aggregation_version < 3 OR EXCLUDED.usage_coverage_start > channel_monitor_v2_watermarks.data_through THEN EXCLUDED.backfill_cursor
    WHEN channel_monitor_v2_watermarks.backfill_cursor IS NULL OR EXCLUDED.data_through >= channel_monitor_v2_watermarks.backfill_cursor THEN LEAST(COALESCE(channel_monitor_v2_watermarks.backfill_cursor, EXCLUDED.backfill_cursor), EXCLUDED.backfill_cursor)
    ELSE channel_monitor_v2_watermarks.backfill_cursor END,
  availability_coverage_start = CASE
    WHEN channel_monitor_v2_watermarks.aggregation_version < 2 OR EXCLUDED.usage_coverage_start > channel_monitor_v2_watermarks.data_through THEN EXCLUDED.availability_coverage_start
    WHEN EXCLUDED.data_through >= channel_monitor_v2_watermarks.availability_coverage_start THEN LEAST(COALESCE(channel_monitor_v2_watermarks.availability_coverage_start, EXCLUDED.availability_coverage_start), EXCLUDED.availability_coverage_start)
    ELSE channel_monitor_v2_watermarks.availability_coverage_start END,
  availability_source_start = CASE
    WHEN channel_monitor_v2_watermarks.aggregation_version >= 2 AND channel_monitor_v2_watermarks.aggregation_version < 3
      THEN GREATEST(channel_monitor_v2_watermarks.availability_source_start, EXCLUDED.availability_source_start)
    ELSE COALESCE(channel_monitor_v2_watermarks.availability_source_start, EXCLUDED.availability_source_start) END,
  aggregation_version = 3,
  updated_at = NOW()`

var channelMonitorV2FixedRollupSeconds = []int{300, 3600, 43200, 86400}

func (r *channelMonitorV2Repository) recomputeFixedRollups(ctx context.Context, tx *sql.Tx, start, end, sourceStart time.Time, refreshingRecent bool) error {
	now := time.Now().UTC().Truncate(time.Minute)
	for _, seconds := range channelMonitorV2FixedRollupSeconds {
		// Historical replay only writes tiers still useful at the current time.
		// The shared bounds round this floor up to a complete retained bucket.
		retainedFrom := channelMonitorV2RetentionCutoff(now, channelMonitorV2RollupRetention(seconds))
		tierSourceStart := sourceStart
		if retainedFrom.After(tierSourceStart) {
			tierSourceStart = retainedFrom
		}
		if !end.After(tierSourceStart) {
			continue
		}
		// Coarse buckets are immutable between boundaries during the normal
		// trailing refresh. Historical backfills and boundary-crossing windows
		// still rebuild them; this avoids repeatedly regrouping the full current
		// day/user table every few minutes.
		if refreshingRecent && seconds >= 43200 && end.Sub(start) < time.Duration(seconds)*time.Second && sameFixedRollupBucket(start, end, seconds) {
			continue
		}
		interval := fmt.Sprintf("%d seconds", seconds)
		for _, table := range []string{
			"channel_monitor_v2_latency_histograms_rollup",
			"channel_monitor_v2_error_metrics_rollup",
			"channel_monitor_v2_user_metrics_rollup",
			"channel_monitor_v2_metrics_rollup",
		} {
			if _, err := tx.ExecContext(ctx, fmt.Sprintf(channelMonitorV2FixedRollupDeleteSQL, table), interval, seconds, start, end, tierSourceStart); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, channelMonitorV2MetricsRollupSQL, interval, seconds, start, end, tierSourceStart); err != nil {
			return fmt.Errorf("roll up channel monitor v2 metrics %ds: %w", seconds, err)
		}
		if _, err := tx.ExecContext(ctx, channelMonitorV2UserMetricsRollupSQL, interval, seconds, start, end, tierSourceStart); err != nil {
			return fmt.Errorf("roll up channel monitor v2 user metrics %ds: %w", seconds, err)
		}
		if _, err := tx.ExecContext(ctx, channelMonitorV2HistogramRollupSQL, interval, seconds, start, end, tierSourceStart); err != nil {
			return fmt.Errorf("roll up channel monitor v2 histograms %ds: %w", seconds, err)
		}
		if _, err := tx.ExecContext(ctx, channelMonitorV2ErrorRollupSQL, interval, seconds, start, end, tierSourceStart); err != nil {
			return fmt.Errorf("roll up channel monitor v2 errors %ds: %w", seconds, err)
		}
	}
	return nil
}

func channelMonitorV2RollupRetention(seconds int) time.Duration {
	switch seconds {
	case 300:
		return channelMonitorV2RetentionRollup5m
	case 3600:
		return channelMonitorV2RetentionRollup1h
	case 43200:
		return channelMonitorV2RetentionRollup12h
	default:
		return channelMonitorV2RetentionRollup1d
	}
}

func sameFixedRollupBucket(start, end time.Time, seconds int) bool {
	if !end.After(start) {
		return true
	}
	interval := time.Duration(seconds) * time.Second
	return start.Truncate(interval).Equal(end.Add(-time.Nanosecond).Truncate(interval))
}

// PostgreSQL interprets a TIMESTAMPTZ literal without an explicit offset in
// the current session timezone. Keep date_bin's origin fixed in UTC so bucket
// boundaries do not shift when the database session runs in Asia/Shanghai (or
// any other non-UTC timezone).
const channelMonitorV2DateBinOrigin = "TIMESTAMPTZ '1970-01-01 00:00:00+00'"

func channelMonitorV2DateBinExpr(column string) string {
	return "date_bin($1::interval," + column + "," + channelMonitorV2DateBinOrigin + ")"
}

const channelMonitorV2FixedRollupBoundsSQL = `
WITH bounds AS (
  SELECT
    GREATEST(date_bin($1::interval, $3::timestamptz, ` + channelMonitorV2DateBinOrigin + `),
      date_bin($1::interval, $5::timestamptz, ` + channelMonitorV2DateBinOrigin + `)
      + CASE WHEN $5::timestamptz = date_bin($1::interval, $5::timestamptz, ` + channelMonitorV2DateBinOrigin + `)
             THEN INTERVAL '0 seconds' ELSE $1::interval END) AS start_at,
    date_bin($1::interval, $4::timestamptz - INTERVAL '1 microsecond', ` + channelMonitorV2DateBinOrigin + `) + $1::interval AS end_at
)`

const channelMonitorV2FixedRollupDeleteSQL = channelMonitorV2FixedRollupBoundsSQL + `
DELETE FROM %s
USING bounds
WHERE bucket_seconds = $2::integer
  AND bucket_start >= bounds.start_at
  AND bucket_start < bounds.end_at`

const channelMonitorV2MetricsRollupSQL = `
INSERT INTO channel_monitor_v2_metrics_rollup (
  bucket_start, bucket_seconds, platform, group_id, model, success_requests, error_requests,
  upstream_affected_requests, upstream_attempt_count, input_tokens, output_tokens,
  cache_creation_tokens, cache_read_tokens, ttft_sum_ms, ttft_count, duration_sum_ms,
  duration_count, computed_at, availability_error_requests, aggregation_version
)
` + channelMonitorV2FixedRollupBoundsSQL + `
SELECT date_bin($1::interval, m.bucket_start, ` + channelMonitorV2DateBinOrigin + `), $2::integer,
       platform, group_id, model, SUM(success_requests), SUM(error_requests),
       SUM(upstream_affected_requests), SUM(upstream_attempt_count), SUM(input_tokens),
       SUM(output_tokens), SUM(cache_creation_tokens), SUM(cache_read_tokens),
       SUM(ttft_sum_ms), SUM(ttft_count), SUM(duration_sum_ms), SUM(duration_count), NOW(),
       CASE WHEN BOOL_AND(aggregation_version >= 2 AND availability_error_requests IS NOT NULL) THEN SUM(availability_error_requests) END,
       MIN(aggregation_version)
FROM channel_monitor_v2_metrics_1m m, bounds
WHERE m.bucket_start >= bounds.start_at AND m.bucket_start < bounds.end_at
GROUP BY 1, 2, 3, 4, 5`

const channelMonitorV2UserMetricsRollupSQL = `
INSERT INTO channel_monitor_v2_user_metrics_rollup (
  bucket_start, bucket_seconds, platform, group_id, model, user_id, success_requests,
  error_requests, input_tokens, output_tokens, cache_creation_tokens, cache_read_tokens,
  ttft_sum_ms, ttft_count, duration_sum_ms, duration_count, computed_at, availability_error_requests, aggregation_version
)
` + channelMonitorV2FixedRollupBoundsSQL + `
SELECT date_bin($1::interval, m.bucket_start, ` + channelMonitorV2DateBinOrigin + `), $2::integer,
       platform, group_id, model, user_id, SUM(success_requests), SUM(error_requests),
       SUM(input_tokens), SUM(output_tokens), SUM(cache_creation_tokens), SUM(cache_read_tokens),
       SUM(ttft_sum_ms), SUM(ttft_count), SUM(duration_sum_ms), SUM(duration_count), NOW(),
       CASE WHEN BOOL_AND(aggregation_version >= 2 AND availability_error_requests IS NOT NULL) THEN SUM(availability_error_requests) END,
       MIN(aggregation_version)
FROM channel_monitor_v2_user_metrics_1m m, bounds
WHERE m.bucket_start >= bounds.start_at AND m.bucket_start < bounds.end_at
GROUP BY 1, 2, 3, 4, 5, 6`

const channelMonitorV2HistogramRollupSQL = `
INSERT INTO channel_monitor_v2_latency_histograms_rollup (
  bucket_start, bucket_seconds, platform, group_id, model, user_id, metric, upper_bound_ms, sample_count
)
` + channelMonitorV2FixedRollupBoundsSQL + `
SELECT date_bin($1::interval, h.bucket_start, ` + channelMonitorV2DateBinOrigin + `), $2::integer,
       platform, group_id, model, user_id, metric, upper_bound_ms, SUM(sample_count)
FROM channel_monitor_v2_latency_histograms_1m h, bounds
WHERE h.bucket_start >= bounds.start_at AND h.bucket_start < bounds.end_at
GROUP BY 1, 2, 3, 4, 5, 6, 7, 8`

const channelMonitorV2ErrorRollupSQL = `
INSERT INTO channel_monitor_v2_error_metrics_rollup (
  bucket_start, bucket_seconds, platform, group_id, model, error_category, taxonomy_version, error_requests
)
` + channelMonitorV2FixedRollupBoundsSQL + `
SELECT date_bin($1::interval, e.bucket_start, ` + channelMonitorV2DateBinOrigin + `), $2::integer,
       platform, group_id, model, error_category, taxonomy_version, SUM(error_requests)
FROM channel_monitor_v2_error_metrics_1m e, bounds
WHERE e.bucket_start >= bounds.start_at AND e.bucket_start < bounds.end_at
GROUP BY 1, 2, 3, 4, 5, 6, 7`
