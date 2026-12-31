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

func TestMergeV0234AlertSilencesFreshUpgradeAndRestart(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	container, err := tcpostgres.Run(ctx, selectDockerImage(ctx, postgresImageTag),
		tcpostgres.WithDatabase("merge_v0234_upgrade"), tcpostgres.WithUsername("postgres"),
		tcpostgres.WithPassword("postgres"), tcpostgres.BasicWaitStrategies())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, container.Terminate(context.Background())) })
	dsn, err := container.ConnectionString(ctx, "sslmode=disable", "TimeZone=UTC")
	require.NoError(t, err)
	db, err := openSQLWithRetry(ctx, dsn, 30*time.Second)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	const incoming = "255_recreate_ops_alert_silences.sql"
	baseline := fstest.MapFS{}
	files, err := fs.Glob(dbmigrations.FS, "*.sql")
	require.NoError(t, err)
	for _, name := range files {
		if name == incoming {
			continue
		}
		body, readErr := dbmigrations.FS.ReadFile(name)
		require.NoError(t, readErr)
		baseline[name] = &fstest.MapFile{Data: body}
	}
	require.NoError(t, applyMigrationsFS(ctx, db, baseline))
	before := mergeV028MigrationLedger(t, db)
	const local = "255_openai_oauth_shared_credentials.sql"
	require.Contains(t, before, local)
	require.Contains(t, before, "319_preserve_8k_and_multimodal_image_usage.sql")
	require.NotContains(t, before, incoming)
	var missing bool
	require.NoError(t, db.QueryRowContext(ctx, `SELECT to_regclass('ops_alert_silences') IS NULL`).Scan(&missing))
	require.True(t, missing)

	require.NoError(t, ApplyMigrations(ctx, db))
	after := mergeV028MigrationLedger(t, db)
	require.Len(t, after, len(before)+1)
	for name, entry := range before {
		require.Equal(t, entry, after[name], name)
	}

	for _, instance := range []*sql.DB{db, integrationDB} {
		ledger := mergeV028MigrationLedger(t, instance)
		require.Contains(t, ledger, local)
		require.Contains(t, ledger, incoming)
		var indexed bool
		require.NoError(t, instance.QueryRowContext(ctx, `SELECT to_regclass('idx_ops_alert_silences_lookup') IS NOT NULL`).Scan(&indexed))
		require.True(t, indexed)
		var id int64
		require.NoError(t, instance.QueryRowContext(ctx, `INSERT INTO ops_alert_silences (rule_id, platform, until, reason)
			VALUES (9234, 'openai', NOW() + INTERVAL '1 hour', 'merge-v0234') RETURNING id`).Scan(&id))
		t.Cleanup(func() { _, _ = instance.Exec(`DELETE FROM ops_alert_silences WHERE id = $1`, id) })
		require.NoError(t, ApplyMigrations(ctx, instance))
		require.Equal(t, ledger, mergeV028MigrationLedger(t, instance))
		var reason string
		require.NoError(t, instance.QueryRowContext(ctx, `SELECT reason FROM ops_alert_silences WHERE id = $1`, id).Scan(&reason))
		require.Equal(t, "merge-v0234", reason)
	}
}
