//go:build integration

package repository

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	dbmigrations "github.com/Wei-Shaw/sub2api/migrations"
	"github.com/stretchr/testify/require"
)

func TestGroupDeepSeekToolPricesConcurrentUpdates(t *testing.T) {
	ctx := context.Background()
	repo := newGroupRepositoryWithSQL(integrationEntClient, integrationDB)
	configured := &service.Group{Name: fmt.Sprintf("deepseek-prices-%d", time.Now().UnixNano()), Platform: service.PlatformDeepseek, Status: service.StatusActive, RateMultiplier: 1, SubscriptionType: service.SubscriptionTypeStandard}
	require.NoError(t, repo.Create(ctx, configured))
	t.Cleanup(func() { _, _ = integrationDB.ExecContext(ctx, "DELETE FROM groups WHERE id=$1", configured.ID) })
	searchSnapshot, err := repo.GetByIDLite(ctx, configured.ID)
	require.NoError(t, err)
	fetchSnapshot, err := repo.GetByIDLite(ctx, configured.ID)
	require.NoError(t, err)
	staleSnapshot, err := repo.GetByIDLite(ctx, configured.ID)
	require.NoError(t, err)
	search, fetch := 0.12345678, 0.0
	enabled := true
	searchSnapshot.DeepSeekCyberCatalogOverrideUpdate = &enabled
	searchSnapshot.DeepSeekToolPricesUpdate = &service.GroupDeepSeekToolPricesUpdate{Search: &search}
	fetchSnapshot.DeepSeekToolPricesUpdate = &service.GroupDeepSeekToolPricesUpdate{Fetch: &fetch}
	start := make(chan struct{})
	errs := make([]error, 2)
	var wg sync.WaitGroup
	for i, snapshot := range []*service.Group{searchSnapshot, fetchSnapshot} {
		wg.Add(1)
		go func() { defer wg.Done(); <-start; errs[i] = repo.Update(ctx, snapshot) }()
	}
	close(start)
	wg.Wait()
	require.NoError(t, errs[0])
	require.NoError(t, errs[1])
	staleSnapshot.Name += "-stale"
	require.NoError(t, repo.Update(ctx, staleSnapshot))
	stored, err := repo.GetByIDLite(ctx, configured.ID)
	require.NoError(t, err)
	require.True(t, stored.DeepSeekCyberCatalogOverride)
	require.Equal(t, search, stored.GetDeepSeekSearchPricePer1K())
	require.NotNil(t, stored.DeepSeekFetchPricePer1K)
	require.Equal(t, fetch, stored.GetDeepSeekFetchPricePer1K())
}

func (s *APIKeyRepoSuite) TestDeepSeekToolPricesAuthSelect() {
	user := s.mustCreateUser("deepseek-prices-auth@test.com")
	group, err := s.client.Group.Create().SetName("deepseek-prices-auth").SetPlatform(service.PlatformDeepseek).
		SetDeepseekSearchPricePer1k(3.12345678).SetDeepseekFetchPricePer1k(0).SetDeepseekCyberCatalogOverride(true).Save(s.ctx)
	s.Require().NoError(err)
	key := &service.APIKey{UserID: user.ID, GroupID: &group.ID, Key: "sk-deepseek-prices-auth", Name: "deepseek", Status: service.StatusActive}
	s.Require().NoError(s.repo.Create(s.ctx, key))
	got, err := s.repo.GetByKeyForAuth(s.ctx, key.Key)
	s.Require().NoError(err)
	s.Require().NotNil(got.Group)
	s.True(got.Group.DeepSeekCyberCatalogOverride)
	s.Equal(3.12345678, got.Group.GetDeepSeekSearchPricePer1K())
	s.Require().NotNil(got.Group.DeepSeekFetchPricePer1K)
	s.Equal(0.0, got.Group.GetDeepSeekFetchPricePer1K())
}

func TestMigration310DeepSeekToolPricesReapply(t *testing.T) {
	ctx := context.Background()
	tx := testTx(t)
	_, err := tx.ExecContext(ctx, `CREATE TEMP TABLE groups (id bigint PRIMARY KEY); INSERT INTO groups (id) VALUES (1)`)
	require.NoError(t, err)
	body, err := dbmigrations.FS.ReadFile("310_group_deepseek_tool_prices.sql")
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, string(body))
	require.NoError(t, err)
	var search, fetch *float64
	require.NoError(t, tx.QueryRowContext(ctx, `SELECT deepseek_search_price_per_1k, deepseek_fetch_price_per_1k FROM groups WHERE id=1`).Scan(&search, &fetch))
	require.Nil(t, search)
	require.Nil(t, fetch)
	_, err = tx.ExecContext(ctx, `UPDATE groups SET deepseek_search_price_per_1k=1.23456789, deepseek_fetch_price_per_1k=0 WHERE id=1`)
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, string(body))
	require.NoError(t, err)
	require.NoError(t, tx.QueryRowContext(ctx, `SELECT deepseek_search_price_per_1k, deepseek_fetch_price_per_1k FROM groups WHERE id=1`).Scan(&search, &fetch))
	require.Equal(t, 1.23456789, *search)
	require.Equal(t, 0.0, *fetch)
}

func TestMigration312DeepSeekCyberCatalogOverrideReapply(t *testing.T) {
	ctx := context.Background()
	tx := testTx(t)
	_, err := tx.ExecContext(ctx, `CREATE TEMP TABLE groups (id bigint PRIMARY KEY); INSERT INTO groups (id) VALUES (1)`)
	require.NoError(t, err)
	body, err := dbmigrations.FS.ReadFile("312_group_deepseek_cyber_catalog_override.sql")
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, string(body))
	require.NoError(t, err)
	var enabled bool
	require.NoError(t, tx.QueryRowContext(ctx, `SELECT deepseek_cyber_catalog_override FROM groups WHERE id=1`).Scan(&enabled))
	require.False(t, enabled)
	_, err = tx.ExecContext(ctx, `UPDATE groups SET deepseek_cyber_catalog_override=true WHERE id=1`)
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, string(body))
	require.NoError(t, err)
	require.NoError(t, tx.QueryRowContext(ctx, `SELECT deepseek_cyber_catalog_override FROM groups WHERE id=1`).Scan(&enabled))
	require.True(t, enabled)
}
