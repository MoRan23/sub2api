//go:build integration

package repository

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func qqFixture(t *testing.T) (*qqNotificationRepository, *accountRepository, *service.Account, int64) {
	t.Helper()
	_, ar, a := attributionFixture(t)
	ctx := context.Background()
	group := attributionActionGroup(t, "qq-monitored")
	require.NoError(t, ar.BindGroups(ctx, a.ID, []int64{group}))
	_, err := integrationDB.ExecContext(ctx, `TRUNCATE qq_notification_events,qq_notification_deliveries,qq_notification_states RESTART IDENTITY CASCADE; UPDATE settings SET value='{"version":0,"enabled":false,"routes":[]}' WHERE key='qq_notification_config'`)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = integrationDB.ExecContext(ctx, `TRUNCATE qq_notification_events,qq_notification_deliveries,qq_notification_states RESTART IDENTITY CASCADE; UPDATE settings SET value='{"version":0,"enabled":false,"routes":[]}' WHERE key='qq_notification_config'`)
	})
	r := &qqNotificationRepository{db: integrationDB}
	_, err = r.SaveConfig(ctx, service.QQNotificationConfig{Enabled: true, AutoDelete: true, Endpoint: "https://bot.invalid", AccessToken: "synthetic", Routes: []service.QQNotificationRoute{{ID: "main", Enabled: true, QQGroupID: "123456", GroupIDs: []int64{group}}, {ID: "duplicate", Enabled: true, QQGroupID: "123456", GroupIDs: []int64{group}}}}, 0)
	require.NoError(t, err)
	return r, ar, a, group
}

func qqSetExpiry(t *testing.T, id int64, at time.Time) {
	t.Helper()
	_, err := integrationDB.ExecContext(context.Background(), `UPDATE accounts SET extra=extra||jsonb_build_object('openai_short_term_enabled',true,'openai_expected_expires_at',$2::text) WHERE id=$1`, id, at.UTC().Format(time.RFC3339Nano))
	require.NoError(t, err)
}

func qqCountKind(t *testing.T, kind string) int {
	t.Helper()
	var n int
	require.NoError(t, integrationDB.QueryRow(`SELECT count(*) FROM qq_notification_events WHERE kind=$1`, kind).Scan(&n))
	return n
}

func TestQQExpiryContinuesSchedulingThenDeletesOnceWithCosts(t *testing.T) {
	ctx := context.Background()
	r, ar, a, _ := qqFixture(t)
	now := time.Now().UTC().Truncate(time.Second)
	expiry := now.Add(6 * time.Minute)
	qqSetExpiry(t, a.ID, expiry)
	user := mustCreateUser(t, integrationEntClient, &service.User{})
	key := mustCreateApiKey(t, integrationEntClient, &service.APIKey{UserID: user.ID})
	t.Cleanup(func() {
		_, _ = integrationDB.Exec(`DELETE FROM usage_logs WHERE account_id=$1;`, a.ID)
		_, _ = integrationDB.Exec(`DELETE FROM api_keys WHERE id=$1`, key.ID)
		_, _ = integrationDB.Exec(`DELETE FROM users WHERE id=$1`, user.ID)
	})
	_, err := integrationEntClient.UsageLog.Create().SetUserID(user.ID).SetAPIKeyID(key.ID).SetAccountID(a.ID).SetRequestID("qq-cost").SetModel("synthetic").SetActualCost(3).SetTotalCost(2).SetAccountRateMultiplier(0.5).SetCreatedAt(now.Add(-time.Minute)).Save(ctx)
	require.NoError(t, err)
	_, err = r.Reconcile(ctx, now, 200)
	require.NoError(t, err)
	require.Equal(t, 0, qqCountKind(t, "expiring"))
	_, err = r.Reconcile(ctx, now.Add(time.Minute), 200)
	require.NoError(t, err)
	_, err = r.Reconcile(ctx, now.Add(2*time.Minute), 200)
	require.NoError(t, err)
	require.Equal(t, 1, qqCountKind(t, "expiring"))
	_, err = r.Reconcile(ctx, expiry, 200)
	require.NoError(t, err)
	require.Equal(t, 1, qqCountKind(t, "expired_active"))
	current, err := ar.GetByID(ctx, a.ID)
	require.NoError(t, err)
	require.True(t, current.Schedulable)
	require.NoError(t, ar.SetError(ctx, a.ID, "synthetic error with private body"))
	deleted, err := r.Reconcile(ctx, expiry.Add(time.Minute), 200)
	require.NoError(t, err)
	require.Equal(t, []int64{a.ID}, deleted)
	deleted, err = r.Reconcile(ctx, expiry.Add(2*time.Minute), 200)
	require.NoError(t, err)
	require.Empty(t, deleted)
	require.Equal(t, 1, qqCountKind(t, "account_deleted"))
	var raw []byte
	require.NoError(t, integrationDB.QueryRow(`SELECT payload FROM qq_notification_events WHERE kind='account_deleted'`).Scan(&raw))
	var event service.QQNotificationEvent
	require.NoError(t, json.Unmarshal(raw, &event))
	require.Equal(t, 3.0, event.Costs.UserCost)
	require.Equal(t, 1.0, event.Costs.AccountCost)
	require.EqualValues(t, 1, event.Costs.Requests)
	require.NotContains(t, string(raw), "private body")
	var deliveries int
	require.NoError(t, integrationDB.QueryRow(`SELECT count(*) FROM qq_notification_deliveries d JOIN qq_notification_events e ON e.id=d.event_id WHERE e.kind='account_deleted'`).Scan(&deliveries))
	require.Equal(t, 1, deliveries, "two matching routes to the same QQ group merge")
}

func TestQQErrorTriggerRollbackAndRepeatedState(t *testing.T) {
	ctx := context.Background()
	_, ar, a, _ := qqFixture(t)
	tx, err := integrationDB.BeginTx(ctx, nil)
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, `UPDATE accounts SET status='error' WHERE id=$1`, a.ID)
	require.NoError(t, err)
	require.NoError(t, tx.Rollback())
	require.Equal(t, 0, qqCountKind(t, "account_error"))
	require.NoError(t, ar.SetError(ctx, a.ID, "one"))
	require.NoError(t, ar.SetError(ctx, a.ID, "two"))
	require.Equal(t, 1, qqCountKind(t, "account_error"))
	_, err = integrationDB.ExecContext(ctx, `UPDATE accounts SET status='active' WHERE id=$1`, a.ID)
	require.NoError(t, err)
	require.NoError(t, ar.SetError(ctx, a.ID, "three"))
	require.Equal(t, 2, qqCountKind(t, "account_error"))
}

func TestQQDeliveryLeaseFencingAndConfigCancellation(t *testing.T) {
	ctx := context.Background()
	r, ar, a, _ := qqFixture(t)
	now := time.Now().UTC()
	require.NoError(t, ar.SetError(ctx, a.ID, "error"))
	_, err := r.Reconcile(ctx, now, 200)
	require.NoError(t, err)
	first, err := r.Claim(ctx, now.Add(time.Second), time.Minute)
	require.NoError(t, err)
	require.NotNil(t, first)
	current, err := r.IsCurrent(ctx, first, now.Add(2*time.Second))
	require.NoError(t, err)
	require.NotNil(t, current)
	second, err := r.Claim(ctx, now.Add(2*time.Minute), time.Minute)
	require.NoError(t, err)
	require.NotNil(t, second)
	require.Greater(t, second.ClaimVersion, first.ClaimVersion)
	require.ErrorIs(t, r.Complete(ctx, first.ID, first.ClaimVersion, "old", now.Add(2*time.Minute)), service.ErrQQNotificationClaimLost)
	cfg, err := r.GetConfig(ctx)
	require.NoError(t, err)
	cfg.Enabled = false
	_, err = r.SaveConfig(ctx, *cfg, cfg.Version)
	require.NoError(t, err)
	current, err = r.IsCurrent(ctx, second, now.Add(2*time.Minute))
	require.NoError(t, err)
	require.Nil(t, current)
	var status string
	require.NoError(t, integrationDB.QueryRow(`SELECT status FROM qq_notification_deliveries WHERE id=$1`, second.ID).Scan(&status))
	require.Equal(t, "cancelled", status)
}

func TestQQConfigCASAndExpiryReschedule(t *testing.T) {
	ctx := context.Background()
	r, _, a, _ := qqFixture(t)
	now := time.Now().UTC().Truncate(time.Second)
	c, err := r.GetConfig(ctx)
	require.NoError(t, err)
	_, err = r.SaveConfig(ctx, *c, c.Version-1)
	require.ErrorIs(t, err, service.ErrQQNotificationConfigConflict)
	qqSetExpiry(t, a.ID, now.Add(4*time.Minute))
	_, err = r.Reconcile(ctx, now, 200)
	require.NoError(t, err)
	d, err := r.Claim(ctx, now.Add(time.Second), time.Minute)
	require.NoError(t, err)
	require.NotNil(t, d)
	qqSetExpiry(t, a.ID, now.Add(time.Hour))
	current, err := r.IsCurrent(ctx, d, now.Add(2*time.Second))
	require.NoError(t, err)
	require.Nil(t, current)
	_, err = r.Reconcile(ctx, now.Add(10*time.Minute), 200)
	require.NoError(t, err)
	var deleted bool
	require.NoError(t, integrationDB.QueryRow(`SELECT deleted_at IS NOT NULL FROM accounts WHERE id=$1`, a.ID).Scan(&deleted))
	require.False(t, deleted)
}

func TestQQDeleteReportFailureRollsBack(t *testing.T) {
	ctx := context.Background()
	r, ar, a, _ := qqFixture(t)
	now := time.Now().UTC()
	qqSetExpiry(t, a.ID, now.Add(-time.Minute))
	require.NoError(t, ar.SetError(ctx, a.ID, "error"))
	name := fmt.Sprintf("qq_test_fail_%d", a.ID)
	_, err := integrationDB.Exec(`CREATE FUNCTION ` + name + `() RETURNS trigger LANGUAGE plpgsql AS $$BEGIN IF NEW.kind='account_deleted' THEN RAISE EXCEPTION 'synthetic report failure'; END IF; RETURN NEW; END$$; CREATE TRIGGER ` + name + ` BEFORE INSERT ON qq_notification_events FOR EACH ROW EXECUTE FUNCTION ` + name + `()`)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = integrationDB.Exec(`DROP TRIGGER IF EXISTS ` + name + ` ON qq_notification_events; DROP FUNCTION IF EXISTS ` + name + `()`)
	})
	_, err = r.Reconcile(ctx, now, 200)
	require.Error(t, err)
	current, err := ar.GetByID(ctx, a.ID)
	require.NoError(t, err)
	require.Equal(t, "error", current.Status)
	require.NotEmpty(t, current.GroupIDs)
	require.Equal(t, 0, qqCountKind(t, "account_deleted"))
}

func TestQQDeleteCascadesOnlyOwnedShadowsAndHonorsRecovery(t *testing.T) {
	ctx := context.Background()
	r, ar, parent, group := qqFixture(t)
	var shadow, unrelated int64
	require.NoError(t, integrationDB.QueryRow(`INSERT INTO accounts(name,platform,type,status,schedulable,concurrency,credentials,extra,parent_account_id,quota_dimension)
 VALUES('qq-delete-shadow','openai','oauth','active',true,1,'{}','{}',$1,'spark') RETURNING id`, parent.ID).Scan(&shadow))
	require.NoError(t, integrationDB.QueryRow(`INSERT INTO accounts(name,platform,type,status,schedulable,concurrency,credentials,extra)
 VALUES('qq-unrelated','openai','oauth','active',true,1,'{}','{}') RETURNING id`).Scan(&unrelated))
	t.Cleanup(func() { _, _ = integrationDB.Exec(`DELETE FROM accounts WHERE id IN ($1,$2)`, shadow, unrelated) })
	require.NoError(t, ar.BindGroups(ctx, shadow, []int64{group}))
	require.NoError(t, ar.BindGroups(ctx, unrelated, []int64{group}))
	now := time.Now().UTC()
	qqSetExpiry(t, parent.ID, now.Add(-time.Minute))
	require.NoError(t, ar.SetError(ctx, parent.ID, "expired"))
	_, err := integrationDB.Exec(`UPDATE accounts SET status='active',schedulable=true WHERE id=$1`, parent.ID)
	require.NoError(t, err)
	deleted, err := r.Reconcile(ctx, now, 200)
	require.NoError(t, err)
	require.Empty(t, deleted, "administrator recovery wins over queued error")
	require.NoError(t, ar.SetError(ctx, parent.ID, "expired again"))
	deleted, err = r.Reconcile(ctx, now.Add(time.Second), 200)
	require.NoError(t, err)
	require.ElementsMatch(t, []int64{parent.ID, shadow}, deleted)
	_, err = ar.GetByID(ctx, unrelated)
	require.NoError(t, err)
}

func TestQQEnableCatchesExistingEarlyErrorOnce(t *testing.T) {
	ctx := context.Background()
	r, ar, a, _ := qqFixture(t)
	cfg, err := r.GetConfig(ctx)
	require.NoError(t, err)
	cfg.Enabled = false
	cfg, err = r.SaveConfig(ctx, *cfg, cfg.Version)
	require.NoError(t, err)
	now := time.Now().UTC()
	qqSetExpiry(t, a.ID, now.Add(time.Hour))
	require.NoError(t, ar.SetError(ctx, a.ID, "already erroneous before monitoring"))
	require.Equal(t, 0, qqCountKind(t, "account_error"))
	cfg.Enabled = true
	_, err = r.SaveConfig(ctx, *cfg, cfg.Version)
	require.NoError(t, err)
	_, err = r.Reconcile(ctx, now, 200)
	require.NoError(t, err)
	_, err = r.Reconcile(ctx, now.Add(time.Minute), 200)
	require.NoError(t, err)
	require.Equal(t, 1, qqCountKind(t, "account_error"))
	require.Equal(t, 1, qqCountKind(t, "group_unavailable"))
	_, err = ar.GetByID(ctx, a.ID)
	require.NoError(t, err, "expected expiry has not arrived")
}

func TestQQConcurrentWorkersClaimOnlyOnce(t *testing.T) {
	ctx := context.Background()
	r, ar, a, _ := qqFixture(t)
	now := time.Now().UTC()
	require.NoError(t, ar.SetError(ctx, a.ID, "synthetic"))
	_, err := r.Reconcile(ctx, now, 200)
	require.NoError(t, err)
	type claimResult struct {
		delivery *service.QQNotificationDelivery
		err      error
	}
	start := make(chan struct{})
	results := make(chan claimResult, 2)
	for range 2 {
		go func() {
			<-start
			d, err := r.Claim(ctx, now.Add(time.Second), time.Minute)
			results <- claimResult{d, err}
		}()
	}
	close(start)
	claimed := 0
	for range 2 {
		result := <-results
		require.NoError(t, result.err)
		if result.delivery != nil {
			claimed++
		}
	}
	require.Equal(t, 1, claimed)
}

func TestQQConcurrentRenewalAndDisabledCleanupProtectAccount(t *testing.T) {
	ctx := context.Background()
	r, ar, a, _ := qqFixture(t)
	now := time.Now().UTC()
	qqSetExpiry(t, a.ID, now.Add(-time.Minute))
	require.NoError(t, ar.SetError(ctx, a.ID, "expired"))
	admin, err := integrationDB.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer admin.Rollback()
	_, err = admin.ExecContext(ctx, `UPDATE accounts SET extra=jsonb_set(extra,'{openai_expected_expires_at}',to_jsonb($2::text)) WHERE id=$1`, a.ID, now.Add(time.Hour).Format(time.RFC3339Nano))
	require.NoError(t, err)
	deleted, err := r.Reconcile(ctx, now, 200)
	require.NoError(t, err)
	require.Empty(t, deleted, "skip the account while an administrator holds its update lock")
	require.NoError(t, admin.Commit())
	deleted, err = r.Reconcile(ctx, now.Add(time.Second), 200)
	require.NoError(t, err)
	require.Empty(t, deleted)
	cfg, err := r.GetConfig(ctx)
	require.NoError(t, err)
	cfg.Enabled = false
	_, err = r.SaveConfig(ctx, *cfg, cfg.Version)
	require.NoError(t, err)
	qqSetExpiry(t, a.ID, now.Add(-time.Minute))
	deleted, err = r.Reconcile(ctx, now.Add(2*time.Second), 200)
	require.NoError(t, err)
	require.Empty(t, deleted)
	_, err = ar.GetByID(ctx, a.ID)
	require.NoError(t, err)
}

func TestQQMigrationReplayPreservesConfigurationAndPendingReports(t *testing.T) {
	ctx := context.Background()
	r, ar, a, _ := qqFixture(t)
	require.NoError(t, ar.SetError(ctx, a.ID, "synthetic"))
	before, err := r.GetConfig(ctx)
	require.NoError(t, err)
	migration, err := os.ReadFile("../../migrations/309_qq_notifications.sql")
	require.NoError(t, err)
	_, err = integrationDB.ExecContext(ctx, string(migration))
	require.NoError(t, err)
	after, err := r.GetConfig(ctx)
	require.NoError(t, err)
	require.Equal(t, before, after)
	require.Equal(t, 1, qqCountKind(t, "account_error"))
}
