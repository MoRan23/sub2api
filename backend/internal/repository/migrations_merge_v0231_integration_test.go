//go:build integration

package repository

import (
	"context"
	"io/fs"
	"testing"
	"testing/fstest"
	"time"

	dbmigrations "github.com/Wei-Shaw/sub2api/migrations"
	"github.com/stretchr/testify/require"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
)

func TestMergeV0231ImagePricingUpgradeAndRestart(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	container, err := tcpostgres.Run(ctx, selectDockerImage(ctx, postgresImageTag),
		tcpostgres.WithDatabase("merge_v0231_upgrade"), tcpostgres.WithUsername("postgres"),
		tcpostgres.WithPassword("postgres"), tcpostgres.BasicWaitStrategies())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, container.Terminate(context.Background())) })
	dsn, err := container.ConnectionString(ctx, "sslmode=disable", "TimeZone=UTC")
	require.NoError(t, err)
	db, err := openSQLWithRetry(ctx, dsn, 30*time.Second)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	const incoming = "253_group_image_price_8k.sql"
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
	require.NotContains(t, before, incoming)
	const local = "253_openai_codex_state_short_lifetime.sql"
	require.Contains(t, before, local)
	require.Contains(t, before, "317_multimodal_platform.sql")
	var id int64
	require.NoError(t, db.QueryRowContext(ctx, `INSERT INTO groups
		(name, platform, rate_multiplier, image_rate_independent, image_rate_multiplier,
		 video_rate_independent, video_rate_multiplier, image_price_4k)
		VALUES ('merge-v0231','multimodal',0.1,true,0.3,true,0.4,3.125) RETURNING id`).Scan(&id))

	require.NoError(t, ApplyMigrations(ctx, db))
	after := mergeV028MigrationLedger(t, db)
	require.Len(t, after, len(before)+1)
	require.Contains(t, after, incoming)
	for name, entry := range before {
		require.Equal(t, entry, after[name], "existing migration must not replay: %s", name)
	}
	var preserved bool
	require.NoError(t, db.QueryRowContext(ctx, `SELECT image_price_8k IS NULL AND image_price_4k=3.125
		AND image_rate_independent AND video_rate_independent AND rate_multiplier=0.1
		AND image_rate_multiplier=0.3 AND video_rate_multiplier=0.4 FROM groups WHERE id=$1`, id).Scan(&preserved))
	require.True(t, preserved)
	_, err = db.ExecContext(ctx, "UPDATE groups SET image_price_8k=1.23456789 WHERE id=$1", id)
	require.NoError(t, err)
	require.NoError(t, ApplyMigrations(ctx, db))
	require.Equal(t, after, mergeV028MigrationLedger(t, db))
	var price string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT image_price_8k::text FROM groups WHERE id=$1", id).Scan(&price))
	require.Equal(t, "1.23456789", price)

	fresh := mergeV028MigrationLedger(t, integrationDB)
	require.Contains(t, fresh, local)
	require.Contains(t, fresh, incoming)
	require.NoError(t, ApplyMigrations(ctx, integrationDB))
	require.Equal(t, fresh, mergeV028MigrationLedger(t, integrationDB))
}
