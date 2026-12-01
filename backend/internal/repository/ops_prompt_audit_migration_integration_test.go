//go:build integration

package repository

import (
	"context"
	"fmt"
	"testing"

	dbmigrations "github.com/Wei-Shaw/sub2api/migrations"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestPromptAuditBlockMigrationPreservesLogsAndRepairsMetrics(t *testing.T) {
	ctx := context.Background()
	tx := testTx(t)
	schema := "prompt_audit_migration_" + uuid.NewString()
	_, err := tx.ExecContext(ctx, `CREATE SCHEMA "`+schema+`"; SET LOCAL search_path TO "`+schema+`"; SET LOCAL TIME ZONE 'Asia/Tokyo'`)
	require.NoError(t, err)
	for _, table := range []string{"ops_error_logs", "ops_metrics_hourly", "ops_metrics_daily", "ops_system_metrics"} {
		_, err = tx.ExecContext(ctx, "CREATE TABLE "+table+" (LIKE public."+table+" INCLUDING ALL)")
		require.NoError(t, err)
	}

	const blockBody = `{"error":{"type":"permission_error","code":"prompt_guard_blocked","message":"原有拦截提示"}}`
	fixtures := []struct {
		name        string
		body        string
		changes     string
		wantLimited bool
	}{
		{name: "guard", body: blockBody, wantLimited: true},
		{name: "keyword", body: `{"error":{"type":"permission_error","code":"prompt_keyword_blocked"}}`, changes: `upstream_errors='[]'::jsonb`, wantLimited: true},
		{name: "cbrn", body: `{"error":{"type":"permission_error","code":"prompt_cbrn_blocked"}}`, changes: `upstream_errors='null'::jsonb`, wantLimited: true},
		{name: "combination", body: `{"error":{"type":"api_error","code":"prompt_combination_blocked"}}`, changes: `error_type='api_error',error_phase='internal',error_owner='platform'`, wantLimited: true},
		{name: "google", body: `{"error":{"code":403,"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","domain":"sub2api.securityaudit","reason":"prompt_guard_blocked"}]}}`, changes: `platform=NULL,group_id=NULL`, wantLimited: true},
		{name: "count_tokens", body: blockBody, changes: `is_count_tokens=TRUE`, wantLimited: true},
		{name: "already_limited", body: blockBody, changes: `is_business_limited=TRUE`, wantLimited: true},
		{name: "window_start", body: blockBody, changes: `created_at='2034-01-01 23:59:00+00'`, wantLimited: true},
		{name: "window_end", body: blockBody, changes: `created_at='2034-01-02 00:00:00+00'`, wantLimited: true},
		{name: "before_window", body: blockBody, changes: `created_at='2034-01-01 23:58:59+00'`, wantLimited: true},
		{name: "before_hour", body: blockBody, changes: `created_at='2034-01-01 22:59:59+00'`, wantLimited: true},
		{name: "ordinary", body: `{"error":{"code":"permission_denied","message":"prompt_guard_blocked"}}`},
		{name: "unavailable", body: `{"error":{"code":"prompt_guard_unavailable"}}`, changes: `status_code=503`},
		{name: "invalid_response", body: `{"error":{"code":"prompt_guard_invalid_response"}}`, changes: `status_code=503`},
		{name: "block_code_503", body: blockBody, changes: `status_code=503`},
		{name: "upstream_account", body: blockBody, changes: `account_id=11`},
		{name: "upstream_owner", body: blockBody, changes: `error_owner='provider'`},
		{name: "upstream_status", body: blockBody, changes: `upstream_status_code=403`},
		{name: "upstream_status_zero", body: blockBody, changes: `upstream_status_code=0`},
		{name: "upstream_events", body: blockBody, changes: `upstream_errors='[{"status_code":403}]'::jsonb`},
		{name: "upstream_message", body: blockBody, changes: `upstream_error_message='provider failure'`},
		{name: "upstream_detail", body: blockBody, changes: `upstream_error_detail='provider body'`},
		{name: "bad_json", body: `{"error":{"code":"prompt_guard_blocked"`},
		{name: "json_null", body: `null`},
		{name: "body_sse", body: "event: error\ndata: " + blockBody + "\n\n"},
		{name: "google_other_domain", body: `{"error":{"code":403,"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","domain":"provider","reason":"prompt_guard_blocked"}]}}`},
		{name: "google_other_type", body: `{"error":{"code":403,"details":[{"@type":"other","domain":"sub2api.securityaudit","reason":"prompt_guard_blocked"}]}}`},
		{name: "google_object_details", body: `{"error":{"code":403,"details":{"@type":"type.googleapis.com/google.rpc.ErrorInfo","domain":"sub2api.securityaudit","reason":"prompt_guard_blocked"}}}`},
		{name: "code_prefix", body: `{"error":{"code":"prompt_guard_blocked_extra"}}`},
		{name: "incomplete_snapshot_real_error", body: `{"error":{"code":"provider_failure"}}`, changes: `status_code=502,error_owner='provider',account_id=11`},
		{name: "stale_hourly_real_error", body: `{"error":{"code":"provider_failure"}}`, changes: `created_at='2034-01-03 10:10:00+00',status_code=502,error_owner='provider',account_id=11`},
		{name: "stale_hourly_block", body: blockBody, changes: `created_at='2034-01-03 10:40:00+00'`, wantLimited: true},
		{name: "missing_hourly_real_error", body: `{"error":{"code":"provider_failure"}}`, changes: `created_at='2034-01-04 10:10:00+00',status_code=502,error_owner='provider',account_id=11`},
		{name: "missing_hourly_block", body: blockBody, changes: `created_at='2034-01-04 10:40:00+00'`, wantLimited: true},
		{name: "newer_hourly_real_error", body: `{"error":{"code":"provider_failure"}}`, changes: `created_at='2034-01-05 10:10:00+00',status_code=502,error_owner='provider',account_id=11`},
		{name: "newer_hourly_block", body: blockBody, changes: `created_at='2034-01-05 10:40:00+00'`, wantLimited: true},
	}
	ids := make(map[string]int64, len(fixtures))
	originalLogs := make(map[string]string, len(fixtures))
	for _, fixture := range fixtures {
		var id int64
		require.NoError(t, tx.QueryRowContext(ctx, `INSERT INTO ops_error_logs
			(request_id,created_at,platform,group_id,error_phase,error_type,error_owner,status_code,error_message,error_body)
			VALUES ($1,'2034-01-01 23:59:30+00','openai',7,'request','permission_error','client',403,'原有拦截提示',$2)
			RETURNING id`, fixture.name, fixture.body).Scan(&id))
		ids[fixture.name] = id
		if fixture.changes != "" {
			_, err = tx.ExecContext(ctx, "UPDATE ops_error_logs SET "+fixture.changes+" WHERE id=$1", id)
			require.NoError(t, err)
		}
		var snapshot string
		require.NoError(t, tx.QueryRowContext(ctx, `SELECT (to_jsonb(e)-'is_business_limited')::text FROM ops_error_logs e WHERE id=$1`, id).Scan(&snapshot))
		originalLogs[fixture.name] = snapshot
	}

	// Four block codes, one Google response, and the minute's left boundary belong
	// to the final minute. The preceding records affect only their wider buckets.
	// Hourly/group 7, daily/openai, and minute/group 7 snapshots contain a real
	// 502 but fewer SLA errors than block candidates; all must remain unchanged.
	// Days 3-5 retain a real 502: their hourly snapshot predates the block, is
	// missing, or was refreshed after the daily snapshot, respectively.
	_, err = tx.ExecContext(ctx, `
		INSERT INTO ops_metrics_hourly
			(id,bucket_start,platform,group_id,error_count_total,business_limited_count,error_count_sla,computed_at,duration_p50_ms)
		VALUES
			(1,'2034-01-01 23:00:00+00',NULL,NULL,18,3,15,'2034-01-02 01:00:00+00',123),
			(2,'2034-01-01 23:00:00+00','openai',NULL,18,3,15,'2034-01-02 01:00:00+00',123),
			(3,'2034-01-01 23:00:00+00','openai',7,5,3,2,'2034-01-02 01:00:00+00',123),
			(4,'2034-01-01 23:00:00+00','unknown',NULL,18,3,15,'2034-01-02 01:00:00+00',123),
			(5,'2034-01-01 23:00:00+00','anthropic',NULL,18,3,15,'2034-01-02 01:00:00+00',123),
			(6,'2034-01-01 23:00:00+00','openai',8,18,3,15,'2034-01-02 01:00:00+00',123),
			(7,'2034-01-02 00:00:00+00',NULL,NULL,18,3,15,'2034-01-02 01:00:00+00',123),
			(8,'2034-01-03 10:00:00+00',NULL,NULL,1,0,1,'2034-01-03 10:30:00+00',123),
			(9,'2034-01-05 10:00:00+00',NULL,NULL,2,0,2,'2034-01-05 12:00:00+00',123);
		INSERT INTO ops_metrics_daily
			(id,bucket_date,platform,group_id,error_count_total,business_limited_count,error_count_sla,computed_at,duration_p50_ms)
		VALUES
			(1,'2034-01-01',NULL,NULL,18,3,15,'2034-01-02 01:00:00+00',123),
			(2,'2034-01-01','openai',NULL,4,3,1,'2034-01-02 01:00:00+00',123),
			(3,'2034-01-01','openai',7,18,3,15,'2034-01-02 01:00:00+00',123),
			(4,'2034-01-01','unknown',NULL,18,3,15,'2034-01-02 01:00:00+00',123),
			(5,'2034-01-01','anthropic',NULL,18,3,15,'2034-01-02 01:00:00+00',123),
			(6,'2034-01-02',NULL,NULL,18,3,15,'2034-01-02 01:00:00+00',123),
			(7,'2034-01-03',NULL,NULL,1,0,1,'2034-01-03 11:00:00+00',123),
			(8,'2034-01-04',NULL,NULL,1,0,1,'2034-01-04 11:00:00+00',123),
			(9,'2034-01-05',NULL,NULL,1,0,1,'2034-01-05 11:00:00+00',123);
		INSERT INTO ops_system_metrics
			(id,created_at,window_minutes,platform,group_id,error_count_total,business_limited_count,error_count_sla,cpu_usage_percent)
		VALUES
			(1,'2034-01-02 00:00:00+00',1,NULL,NULL,18,3,15,12.5),
			(2,'2034-01-02 00:00:00+00',1,'openai',NULL,18,3,15,12.5),
			(3,'2034-01-02 00:00:00+00',1,'openai',7,4,3,1,12.5),
			(4,'2034-01-02 00:00:00+00',1,'unknown',NULL,18,3,15,12.5),
			(5,'2034-01-02 00:00:00+00',2,NULL,NULL,18,3,15,12.5),
			(6,'2034-01-02 00:00:00+00',1,'openai',8,18,3,15,12.5),
			(7,'2034-01-02 00:01:00+00',1,NULL,NULL,18,3,15,12.5),
			(8,'2034-01-01 23:59:00+00',1,NULL,NULL,18,3,15,12.5);
	`)
	require.NoError(t, err)

	metricCases := []struct {
		table string
		want  string
	}{
		{"ops_metrics_hourly", `[[1,10,8],[2,9,9],[3,3,2],[4,4,14],[5,3,15],[6,3,15],[7,4,14],[8,0,1],[9,1,1]]`},
		{"ops_metrics_daily", `[[1,10,8],[2,3,1],[3,3,15],[4,4,14],[5,3,15],[6,4,14],[7,0,1],[8,0,1],[9,0,1]]`},
		{"ops_system_metrics", `[[1,9,9],[2,8,10],[3,3,1],[4,3,15],[5,10,8],[6,3,15],[7,4,14],[8,4,14]]`},
	}
	originalMetrics := make(map[string]string, len(metricCases))
	for _, metric := range metricCases {
		var snapshot string
		require.NoError(t, tx.QueryRowContext(ctx, `SELECT jsonb_agg(to_jsonb(m)-'business_limited_count'-'error_count_sla' ORDER BY id)::text FROM `+metric.table+` m`).Scan(&snapshot))
		originalMetrics[metric.table] = snapshot
	}

	migration, err := dbmigrations.FS.ReadFile("313_reclassify_prompt_audit_blocks.sql")
	require.NoError(t, err)
	for pass := range 2 {
		t.Run(fmt.Sprintf("migration_pass_%d", pass+1), func(t *testing.T) {
			_, err = tx.ExecContext(ctx, string(migration))
			require.NoError(t, err)
			var logCount int
			require.NoError(t, tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM ops_error_logs").Scan(&logCount))
			require.Equal(t, len(fixtures), logCount)
			for _, fixture := range fixtures {
				var limited bool
				var snapshot string
				require.NoError(t, tx.QueryRowContext(ctx, `SELECT is_business_limited,(to_jsonb(e)-'is_business_limited')::text
					FROM ops_error_logs e WHERE id=$1`, ids[fixture.name]).Scan(&limited, &snapshot))
				require.Equal(t, fixture.wantLimited, limited, fixture.name)
				require.JSONEq(t, originalLogs[fixture.name], snapshot, fixture.name)
			}
			for _, metric := range metricCases {
				var counts, snapshot string
				require.NoError(t, tx.QueryRowContext(ctx, `SELECT
					jsonb_agg(jsonb_build_array(id,business_limited_count,error_count_sla) ORDER BY id)::text,
					jsonb_agg(to_jsonb(m)-'business_limited_count'-'error_count_sla' ORDER BY id)::text
					FROM `+metric.table+` m`).Scan(&counts, &snapshot))
				require.JSONEq(t, metric.want, counts, metric.table)
				require.JSONEq(t, originalMetrics[metric.table], snapshot, metric.table)
			}
		})
	}
}
