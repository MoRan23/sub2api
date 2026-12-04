//go:build integration

package repository

import (
	"context"
	"testing"

	dbmigrations "github.com/Wei-Shaw/sub2api/migrations"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestOpsRequestErrorMigrationBackfillsSnapshots(t *testing.T) {
	ctx := context.Background()
	tx := testTx(t)
	schema := "request_error_migration_" + uuid.NewString()
	_, err := tx.ExecContext(ctx, `CREATE SCHEMA "`+schema+`"; SET LOCAL search_path TO "`+schema+`"; SET LOCAL TIME ZONE 'Asia/Tokyo'`)
	require.NoError(t, err)
	for _, table := range []string{"ops_error_logs", "ops_metrics_hourly", "ops_metrics_daily"} {
		_, err = tx.ExecContext(ctx, "CREATE TABLE "+table+" (LIKE public."+table+" INCLUDING ALL)")
		require.NoError(t, err)
	}
	_, err = tx.ExecContext(ctx, `
		ALTER TABLE ops_metrics_hourly DROP COLUMN request_error_count;
		ALTER TABLE ops_metrics_daily DROP COLUMN request_error_count;
		INSERT INTO ops_error_logs (created_at, platform, group_id, error_phase, error_type, error_owner, status_code, is_business_limited, is_count_tokens)
		VALUES
		 ('2034-01-01 12:00:00+00','openai',7,'internal','internal_error','platform',500,FALSE,FALSE),
		 ('2034-01-01 12:05:00+00','openai',7,'upstream','api_error','provider',502,FALSE,FALSE),
		 ('2034-01-01 12:06:00+00','openai',7,'account_auth','auth_error','PROVIDER',401,FALSE,FALSE),
		 ('2034-01-01 12:10:00+00','openai',7,'network','network_error','provider',502,FALSE,FALSE),
		 ('2034-01-01 12:15:00+00','openai',7,'request','invalid_request_error','client',400,FALSE,FALSE),
		 ('2034-01-01 12:17:00+00','openai',7,'request','prompt_guard_blocked','client',403,TRUE,FALSE),
		 ('2034-01-01 12:18:00+00','openai',7,'request','invalid_request_error','client',400,FALSE,TRUE),
		 ('2034-01-01 12:19:00+00','openai',7,'upstream','api_error','provider',200,FALSE,FALSE),
		 ('2034-01-01 12:20:00+00','openai',7,'request','cyber_policy','platform',200,FALSE,FALSE),
		 ('2034-01-01 12:22:00+00','openai',8,'internal','internal_error','platform',500,FALSE,FALSE),
		 ('2034-01-01 12:25:00+00',NULL,NULL,'internal','internal_error',NULL,500,FALSE,FALSE),
		 ('2034-01-01 12:26:00+00','openai',7,'upstream','api_error',NULL,502,FALSE,FALSE),
		 ('2034-01-01 12:40:00+00','openai',7,'internal','internal_error','platform',500,FALSE,FALSE),
		 ('2034-01-01 13:00:00+00','openai',7,'internal','internal_error','platform',500,FALSE,FALSE);
		INSERT INTO ops_metrics_hourly
		 (id,bucket_start,platform,group_id,success_count,error_count_total,business_limited_count,error_count_sla,token_consumed,duration_avg_ms,computed_at)
		VALUES
		 (1,'2034-01-01 12:00:00+00',NULL,NULL,900,922,41,881,987654,12.5,'2034-01-01 12:30:00+00'),
		 (2,'2034-01-01 12:00:00+00','openai',NULL,900,922,41,881,987654,12.5,'2034-01-01 12:30:00+00'),
		 (3,'2034-01-01 12:00:00+00','openai',7,900,922,41,881,987654,12.5,'2034-01-01 12:30:00+00'),
		 (4,'2034-01-01 12:00:00+00','openai',8,900,922,41,881,987654,12.5,'2034-01-01 12:30:00+00'),
		 (5,'2034-01-01 12:00:00+00','unknown',NULL,900,922,41,881,987654,12.5,'2034-01-01 12:30:00+00'),
		 (6,'2034-01-01 12:00:00+00','anthropic',NULL,900,922,41,881,987654,12.5,'2034-01-01 12:30:00+00'),
		 (7,'2034-01-01 13:00:00+00',NULL,NULL,900,922,41,881,987654,12.5,'2034-01-01 14:00:00+00'),
		 (8,'2033-01-01 12:00:00+00',NULL,NULL,900,922,41,881,987654,12.5,'2033-01-01 14:00:00+00');
		INSERT INTO ops_metrics_daily
		 (id,bucket_date,platform,group_id,success_count,error_count_total,business_limited_count,error_count_sla,token_consumed,computed_at)
		VALUES
		 (1,'2034-01-01',NULL,NULL,900,922,41,881,987654,'2034-01-01 12:30:00+00'),
		 (2,'2034-01-01','openai',7,900,922,41,881,987654,'2034-01-01 12:30:00+00'),
		 (3,'2034-01-01','openai',NULL,900,922,41,881,987654,'2034-01-02 01:00:00+00'),
		 (4,'2034-01-01','unknown',NULL,900,922,41,881,987654,'2034-01-02 01:00:00+00'),
		 (5,'2033-01-01',NULL,NULL,900,922,41,881,987654,'2033-01-02 01:00:00+00');
	`)
	require.NoError(t, err)

	original := make(map[string]string)
	for _, table := range []string{"ops_error_logs", "ops_metrics_hourly", "ops_metrics_daily"} {
		var snapshot string
		require.NoError(t, tx.QueryRowContext(ctx, "SELECT jsonb_agg(to_jsonb(m) ORDER BY id)::text FROM "+table+" m").Scan(&snapshot))
		original[table] = snapshot
	}
	migration, err := dbmigrations.FS.ReadFile("315_ops_request_error_counts.sql")
	require.NoError(t, err)
	for range 2 {
		_, err = tx.ExecContext(ctx, string(migration))
		require.NoError(t, err)
		for _, metric := range []struct {
			table string
			want  string
		}{
			{"ops_metrics_hourly", `[[1,7],[2,6],[3,5],[4,1],[5,1],[6,0],[7,1],[8,0]]`},
			{"ops_metrics_daily", `[[1,7],[2,5],[3,8],[4,1],[5,0]]`},
		} {
			var counts, snapshot string
			require.NoError(t, tx.QueryRowContext(ctx, `SELECT
				jsonb_agg(jsonb_build_array(id,request_error_count) ORDER BY id)::text,
				jsonb_agg(to_jsonb(m)-'request_error_count' ORDER BY id)::text
				FROM `+metric.table+` m`).Scan(&counts, &snapshot))
			require.JSONEq(t, metric.want, counts, metric.table)
			require.JSONEq(t, original[metric.table], snapshot, metric.table)
		}
		var logs string
		require.NoError(t, tx.QueryRowContext(ctx, "SELECT jsonb_agg(to_jsonb(m) ORDER BY id)::text FROM ops_error_logs m").Scan(&logs))
		require.JSONEq(t, original["ops_error_logs"], logs)
	}
}
