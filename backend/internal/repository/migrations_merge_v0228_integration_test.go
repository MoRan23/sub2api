//go:build integration

package repository

import (
	"context"
	"database/sql"
	"io/fs"
	"testing"
	"testing/fstest"
	"time"

	dbmigrations "github.com/Wei-Shaw/sub2api/migrations"
	"github.com/stretchr/testify/require"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
)

const mergeV0228Migration = "243_ollama_cloud_channel_monitor_provider.sql"

func TestMergeV0228FreshInstallAndRestart(t *testing.T) {
	ctx := context.Background()
	before := mergeV028MigrationLedger(t, integrationDB)
	for _, name := range []string{
		"243_gemini_cached_contents.sql", mergeV0228Migration, "243_openai_codex_state.sql",
	} {
		require.Contains(t, before, name)
	}
	requireMergeV0228ProviderConstraints(t, integrationDB)
	for range 2 {
		require.NoError(t, ApplyMigrations(ctx, integrationDB))
		require.Equal(t, before, mergeV028MigrationLedger(t, integrationDB))
	}
}

func TestMergeV0228CurrentStateUpgradeAndReplay(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	container, err := tcpostgres.Run(ctx, selectDockerImage(ctx, postgresImageTag),
		tcpostgres.WithDatabase("merge_v0228_upgrade"), tcpostgres.WithUsername("postgres"),
		tcpostgres.WithPassword("postgres"), tcpostgres.BasicWaitStrategies())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, container.Terminate(context.Background())) })
	dsn, err := container.ConnectionString(ctx, "sslmode=disable", "TimeZone=UTC")
	require.NoError(t, err)
	db, err := openSQLWithRetry(ctx, dsn, 30*time.Second)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	// The deployed fork already contains every migration except this filename,
	// including migrations numbered above 243 and both local 243 migrations.
	baseline := fstest.MapFS{}
	files, err := fs.Glob(dbmigrations.FS, "*.sql")
	require.NoError(t, err)
	for _, name := range files {
		if name == mergeV0228Migration {
			continue
		}
		body, err := dbmigrations.FS.ReadFile(name)
		require.NoError(t, err)
		baseline[name] = &fstest.MapFile{Data: body}
	}
	require.NoError(t, applyMigrationsFS(ctx, db, baseline))
	before := mergeV028MigrationLedger(t, db)
	require.NotContains(t, before, mergeV0228Migration)
	require.Contains(t, before, "243_gemini_cached_contents.sql")
	require.Contains(t, before, "243_openai_codex_state.sql")

	var userID, monitorID, templateID int64
	require.NoError(t, db.QueryRowContext(ctx, `INSERT INTO users
		(email,password_hash,balance,gift_balance) VALUES ('merge-v0228@example.test','fixture',12.25,7.75)
		RETURNING id`).Scan(&userID))
	require.NoError(t, db.QueryRowContext(ctx, `INSERT INTO channel_monitor_request_templates
		(name,provider,extra_headers,body_override_mode,body_override)
		VALUES ('preserved-template','opencode_go','{"X-Fixture":"preserved"}','merge','{"temperature":0.2}')
		RETURNING id`).Scan(&templateID))
	require.NoError(t, db.QueryRowContext(ctx, `INSERT INTO channel_monitors
		(name,provider,endpoint,api_key_encrypted,primary_model,interval_seconds,created_by,template_id)
		VALUES ('preserved-monitor','opencode_go','https://example.test','fixture','fixture-model',60,$1,$2)
		RETURNING id`, userID, templateID).Scan(&monitorID))

	fixtures := []struct {
		table string
		id    int64
	}{{"users", userID}, {"channel_monitors", monitorID}, {"channel_monitor_request_templates", templateID}}
	snapshots := make([]string, len(fixtures))
	for i, fixture := range fixtures {
		require.NoError(t, db.QueryRowContext(ctx, `SELECT row_to_json(r)::text FROM `+fixture.table+` r WHERE id=$1`, fixture.id).Scan(&snapshots[i]))
	}
	require.NoError(t, ApplyMigrations(ctx, db))
	after := mergeV028MigrationLedger(t, db)
	require.Len(t, after, len(before)+1)
	for name, entry := range before {
		require.Equal(t, entry, after[name], "published migration must retain its checksum and applied_at: %s", name)
	}
	requireMergeV0228ProviderConstraints(t, db)

	// Exercise both database constraints, then restore the fixtures for the
	// replay comparison. The new provider is accepted and unknown ones fail.
	for _, fixture := range fixtures[1:] {
		_, err = db.ExecContext(ctx, `UPDATE `+fixture.table+` SET provider='ollama_cloud' WHERE id=$1`, fixture.id)
		require.NoError(t, err)
		_, err = db.ExecContext(ctx, `UPDATE `+fixture.table+` SET provider='typesafe' WHERE id=$1`, fixture.id)
		require.ErrorContains(t, err, fixture.table+"_provider_check")
		_, err = db.ExecContext(ctx, `UPDATE `+fixture.table+` SET provider='opencode_go' WHERE id=$1`, fixture.id)
		require.NoError(t, err)
	}
	body, err := dbmigrations.FS.ReadFile(mergeV0228Migration)
	require.NoError(t, err)
	for range 2 {
		_, err = db.ExecContext(ctx, string(body))
		require.NoError(t, err)
		require.NoError(t, ApplyMigrations(ctx, db))
		require.Equal(t, after, mergeV028MigrationLedger(t, db))
		requireMergeV0228ProviderConstraints(t, db)
		for i, fixture := range fixtures {
			var got string
			require.NoError(t, db.QueryRowContext(ctx, `SELECT row_to_json(r)::text FROM `+fixture.table+` r WHERE id=$1`, fixture.id).Scan(&got))
			require.JSONEq(t, snapshots[i], got, fixture.table)
		}
	}
}

func requireMergeV0228ProviderConstraints(t *testing.T, db *sql.DB) {
	t.Helper()
	for _, table := range []string{"channel_monitors", "channel_monitor_request_templates"} {
		var definition string
		var validated bool
		require.NoError(t, db.QueryRow(`SELECT pg_get_constraintdef(oid), convalidated FROM pg_constraint
			WHERE conrelid=$1::regclass AND conname=$2`, table, table+"_provider_check").Scan(&definition, &validated))
		require.True(t, validated)
		for _, provider := range []string{"openai", "anthropic", "gemini", "grok", "antigravity", "kimi", "zhipu", "deepseek", "minimax", "opencode_go", "ollama_cloud"} {
			require.Contains(t, definition, "'"+provider+"'")
		}
		require.NotContains(t, definition, "typesafe")
	}
	var platformChecks int
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM pg_constraint WHERE conname IN
		('user_platform_quotas_platform_check','composite_model_routes_target_platform_check')`).Scan(&platformChecks))
	require.Zero(t, platformChecks, "migration 242 platform CHECK removals must remain in effect")
}
