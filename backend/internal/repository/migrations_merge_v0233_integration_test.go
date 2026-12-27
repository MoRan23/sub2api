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

func TestMergeV0233ImageUsageFreshUpgradeAndRestart(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	container, err := tcpostgres.Run(ctx, selectDockerImage(ctx, postgresImageTag),
		tcpostgres.WithDatabase("merge_v0233_upgrade"), tcpostgres.WithUsername("postgres"),
		tcpostgres.WithPassword("postgres"), tcpostgres.BasicWaitStrategies())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, container.Terminate(context.Background())) })
	dsn, err := container.ConnectionString(ctx, "sslmode=disable", "TimeZone=UTC")
	require.NoError(t, err)
	db, err := openSQLWithRetry(ctx, dsn, 30*time.Second)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	const incoming = "254_allow_8k_image_usage.sql"
	const reconcile = "319_preserve_8k_and_multimodal_image_usage.sql"
	baseline := fstest.MapFS{}
	files, err := fs.Glob(dbmigrations.FS, "*.sql")
	require.NoError(t, err)
	for _, name := range files {
		if name == incoming || name == reconcile {
			continue
		}
		body, readErr := dbmigrations.FS.ReadFile(name)
		require.NoError(t, readErr)
		baseline[name] = &fstest.MapFile{Data: body}
	}
	require.NoError(t, applyMigrationsFS(ctx, db, baseline))
	before := mergeV028MigrationLedger(t, db)
	require.Contains(t, before, "317_multimodal_platform.sql")
	require.NoError(t, ApplyMigrations(ctx, db))
	after := mergeV028MigrationLedger(t, db)
	require.Len(t, after, len(before)+2)
	for name, entry := range before {
		require.Equal(t, entry, after[name], name)
	}

	for _, instance := range []*sql.DB{db, integrationDB} {
		ledger := mergeV028MigrationLedger(t, instance)
		require.Contains(t, ledger, incoming)
		require.Contains(t, ledger, reconcile)
		require.NoError(t, ApplyMigrations(ctx, instance))
		require.Equal(t, ledger, mergeV028MigrationLedger(t, instance))
		requireMergeV0233ImageUsage(t, instance)
	}
}

func requireMergeV0233ImageUsage(t *testing.T, db *sql.DB) {
	t.Helper()
	ctx := t.Context()
	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback()
	// Copy the live check into a temporary table without unrelated keys or triggers.
	var check string
	require.NoError(t, tx.QueryRowContext(ctx, `SELECT pg_get_constraintdef(oid) FROM pg_constraint
		WHERE conrelid='usage_logs'::regclass AND conname='usage_logs_image_billing_size_check'`).Scan(&check))
	_, err = tx.ExecContext(ctx, `CREATE TEMP TABLE merge_v0233_sizes
		(billing_mode text, image_count integer, video_count integer, image_size text)`)
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, "ALTER TABLE merge_v0233_sizes ADD CONSTRAINT sizes "+check)
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, `INSERT INTO merge_v0233_sizes VALUES
		('token',1,0,'1K'), ('token',1,0,'2K'), ('token',1,0,'4K'), ('token',1,0,'8K'),
		('token',2,0,'mixed'), ('per_image',1,0,'1.5K'), ('video',1,0,NULL), ('token',1,1,NULL)`)
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, `INSERT INTO merge_v0233_sizes VALUES ('token',1,0,'1.5K')`)
	require.ErrorContains(t, err, "sizes")
}
