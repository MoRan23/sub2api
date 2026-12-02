//go:build integration

package repository

import (
	"context"
	"database/sql"
	"os"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func qqRateLimitFixture(t *testing.T) (*qqNotificationRepository, *accountRepository, *service.Account, int64) {
	t.Helper()
	r, accounts, account, group := qqFixture(t)
	attributionRun(t, &attributionRepository{db: integrationDB}, account.ID, "passed")
	_, err := r.Reconcile(context.Background(), time.Now().UTC(), 200)
	require.NoError(t, err)
	require.Equal(t, "healthy", qqPendingHealthState(t, group))
	_, err = integrationDB.Exec(`TRUNCATE qq_notification_events RESTART IDENTITY CASCADE`)
	require.NoError(t, err)
	return r, accounts, account, group
}

func TestQQRateLimitHealthOnlyNotifiesWhenEveryPassedAccountIsUnavailable(t *testing.T) {
	ctx := context.Background()
	r, accounts, first, group := qqRateLimitFixture(t)
	second := &service.Account{Name: "qq-rate-limit-second", Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth, Status: service.StatusActive, Schedulable: true, Concurrency: 1, Credentials: oauthOSTestGrant("synthetic-second")}
	require.NoError(t, accounts.Create(ctx, second))
	t.Cleanup(func() { _, _ = integrationDB.Exec(`DELETE FROM accounts WHERE id=$1`, second.ID) })
	require.NoError(t, accounts.BindGroups(ctx, second.ID, []int64{group}))
	attributionRun(t, &attributionRepository{db: integrationDB}, second.ID, "passed")
	now := time.Now().UTC().Truncate(time.Second)
	_, err := r.Reconcile(ctx, now, 200)
	require.NoError(t, err)

	require.NoError(t, accounts.SetRateLimited(ctx, first.ID, now.Add(time.Minute)))
	_, err = r.Reconcile(ctx, now, 200)
	require.NoError(t, err)
	require.Equal(t, "healthy", qqPendingHealthState(t, group))
	require.Zero(t, qqCountKind(t, "group_unavailable"))

	require.NoError(t, accounts.SetRateLimited(ctx, second.ID, now.Add(time.Minute)))
	_, err = r.Reconcile(ctx, now, 200)
	require.NoError(t, err)
	require.Equal(t, "shortage", qqPendingHealthState(t, group))
	require.Equal(t, 1, qqCountKind(t, "group_unavailable"))

	before := qqCountKind(t, "account_availability_changed")
	require.NoError(t, accounts.SetRateLimited(ctx, second.ID, now.Add(2*time.Minute)))
	require.Equal(t, before, qqCountKind(t, "account_availability_changed"), "extending an existing block must not enqueue another check")
	_, err = r.Reconcile(ctx, now, 200)
	require.NoError(t, err)
	_, err = integrationDB.Exec(`UPDATE accounts SET rate_limit_reset_at=rate_limit_reset_at WHERE id=$1`, second.ID)
	require.NoError(t, err)
	require.Equal(t, before, qqCountKind(t, "account_availability_changed"), "writing the same reset time must not enqueue another check")
	_, err = r.Reconcile(ctx, now, 200)
	require.NoError(t, err)
	require.Equal(t, 1, qqCountKind(t, "group_unavailable"), "extending an ongoing outage must not duplicate its alert")
	var internalDeliveries int
	require.NoError(t, integrationDB.QueryRow(`SELECT count(*) FROM qq_notification_deliveries d JOIN qq_notification_events e ON e.id=d.event_id WHERE e.kind='account_availability_changed'`).Scan(&internalDeliveries))
	require.Zero(t, internalDeliveries)

	_, err = r.Reconcile(ctx, now.Add(3*time.Minute), 200)
	require.NoError(t, err)
	require.Equal(t, "healthy", qqPendingHealthState(t, group), "natural reset expiry is recovery without an account write")
	// Advance persisted limits past PostgreSQL's clock before re-arming them.
	_, err = integrationDB.Exec(`UPDATE accounts SET rate_limit_reset_at=$1 WHERE id IN ($2,$3)`, now.Add(-time.Minute), first.ID, second.ID)
	require.NoError(t, err)
	for _, account := range []*service.Account{first, second} {
		require.NoError(t, accounts.SetRateLimited(ctx, account.ID, now.Add(5*time.Minute)))
	}
	_, err = r.Reconcile(ctx, now.Add(3*time.Minute), 200)
	require.NoError(t, err)
	require.Equal(t, "shortage", qqPendingHealthState(t, group))
	require.Equal(t, 2, qqCountKind(t, "group_unavailable"), "a new outage after recovery must notify again")
}

func TestQQRateLimitHealthClearedBeforeDeliveryCancelsShortage(t *testing.T) {
	ctx := context.Background()
	r, accounts, account, group := qqRateLimitFixture(t)
	now := time.Now().UTC()
	require.NoError(t, accounts.SetRateLimited(ctx, account.ID, now.Add(time.Hour)))
	for range 2 {
		_, err := r.Reconcile(ctx, now, 200)
		require.NoError(t, err)
	}
	delivery, err := r.Claim(ctx, now, time.Minute)
	require.NoError(t, err)
	require.NotNil(t, delivery)
	require.Equal(t, "group_unavailable", delivery.Event.Kind)
	require.NoError(t, accounts.ClearRateLimit(ctx, account.ID))
	cfg, err := r.IsCurrent(ctx, delivery, now)
	require.NoError(t, err)
	require.Nil(t, cfg)
	require.Equal(t, "healthy", qqPendingHealthState(t, group))
	var state string
	require.NoError(t, integrationDB.QueryRow(`SELECT status FROM qq_notification_deliveries WHERE id=$1`, delivery.ID).Scan(&state))
	require.Equal(t, "cancelled", state)
}

func TestQQRateLimitHealthFiltersUnmonitoredChanges(t *testing.T) {
	for _, scenario := range []string{"disabled", "unmonitored", "route_disabled", "api_key", "deleted", "already_expired"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			r, accounts, account, group := qqRateLimitFixture(t)
			cfg, err := r.GetConfig(ctx)
			require.NoError(t, err)
			if scenario == "disabled" {
				cfg.Enabled = false
			}
			if scenario == "unmonitored" {
				cfg.Routes = []service.QQNotificationRoute{}
			}
			if scenario == "route_disabled" {
				for i := range cfg.Routes {
					cfg.Routes[i].Enabled = false
				}
			}
			_, err = r.SaveConfig(ctx, *cfg, cfg.Version)
			require.NoError(t, err)
			if scenario == "api_key" {
				account = attributionAPIKeyAccount(t, accounts)
				require.NoError(t, accounts.BindGroups(ctx, account.ID, []int64{group}))
			}
			if scenario == "deleted" {
				_, err = integrationDB.Exec(`UPDATE accounts SET deleted_at=NOW() WHERE id=$1`, account.ID)
				require.NoError(t, err)
			}
			resetAt := time.Now().Add(time.Hour)
			if scenario == "already_expired" {
				resetAt = time.Now().Add(-time.Minute)
			}
			require.NoError(t, accounts.SetRateLimited(ctx, account.ID, resetAt))
			require.Zero(t, qqCountKind(t, "account_availability_changed"))
		})
	}
}

func TestQQRateLimitHealthEventRollsBackWithAccountUpdate(t *testing.T) {
	ctx := context.Background()
	_, accounts, account, _ := qqRateLimitFixture(t)
	tx, err := integrationDB.BeginTx(ctx, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback() })
	_, err = tx.Exec(`UPDATE accounts SET rate_limit_reset_at=NOW()+INTERVAL '1 hour' WHERE id=$1`, account.ID)
	require.NoError(t, err)
	var count int
	require.NoError(t, tx.QueryRow(`SELECT count(*) FROM qq_notification_events WHERE kind='account_availability_changed'`).Scan(&count))
	require.Equal(t, 1, count)
	require.NoError(t, tx.Rollback())
	require.Zero(t, qqCountKind(t, "account_availability_changed"))
	current, err := accounts.GetByID(ctx, account.ID)
	require.NoError(t, err)
	require.Nil(t, current.RateLimitResetAt)
}

func TestQQRateLimitHealthConfigurationCatchesExistingLimit(t *testing.T) {
	for _, scenario := range []string{"enable", "add_route"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			r, accounts, account, group := qqRateLimitFixture(t)
			cfg, err := r.GetConfig(ctx)
			require.NoError(t, err)
			routes := cfg.Routes
			if scenario == "enable" {
				cfg.Enabled = false
			}
			if scenario == "add_route" {
				cfg.Routes = []service.QQNotificationRoute{}
			}
			cfg, err = r.SaveConfig(ctx, *cfg, cfg.Version)
			require.NoError(t, err)
			now := time.Now().UTC()
			require.NoError(t, accounts.SetRateLimited(ctx, account.ID, now.Add(time.Hour)))
			require.Zero(t, qqCountKind(t, "account_availability_changed"))
			cfg.Enabled = true
			cfg.Routes = routes
			cfg, err = r.SaveConfig(ctx, *cfg, cfg.Version)
			require.NoError(t, err)
			require.Equal(t, 1, qqCountKind(t, "account_availability_changed"))
			_, err = r.Reconcile(ctx, now, 200)
			require.NoError(t, err)
			require.Equal(t, "shortage", qqPendingHealthState(t, group))
			require.Equal(t, 1, qqCountKind(t, "group_unavailable"))
			_, err = r.SaveConfig(ctx, *cfg, cfg.Version)
			require.NoError(t, err)
			_, err = r.Reconcile(ctx, now, 200)
			require.NoError(t, err)
			require.Equal(t, 1, qqCountKind(t, "group_unavailable"))
		})
	}
}

func TestQQRateLimitHealthTemporaryBlocks(t *testing.T) {
	for _, field := range []string{"temp_unschedulable_until", "overload_until"} {
		t.Run(field, func(t *testing.T) {
			ctx := context.Background()
			r, _, account, group := qqRateLimitFixture(t)
			now := time.Now().UTC()
			_, err := integrationDB.Exec(`UPDATE accounts SET `+field+`=$2 WHERE id=$1`, account.ID, now.Add(time.Hour))
			require.NoError(t, err)
			_, err = r.Reconcile(ctx, now, 200)
			require.NoError(t, err)
			require.Equal(t, "shortage", qqPendingHealthState(t, group))
			require.Equal(t, 1, qqCountKind(t, "group_unavailable"))
			_, err = integrationDB.Exec(`UPDATE accounts SET `+field+`=NULL WHERE id=$1`, account.ID)
			require.NoError(t, err)
			_, err = r.Reconcile(ctx, now, 200)
			require.NoError(t, err)
			require.Equal(t, "healthy", qqPendingHealthState(t, group))
		})
	}
}

func TestQQRateLimitMigrationBackfillsAndPreservesPendingReports(t *testing.T) {
	ctx := context.Background()
	r, accounts, account, group := qqRateLimitFixture(t)
	now := time.Now().UTC()
	require.NoError(t, accounts.SetRateLimited(ctx, account.ID, now.Add(time.Hour)))
	_, err := integrationDB.Exec(`DELETE FROM qq_notification_events WHERE kind='account_availability_changed'`)
	require.NoError(t, err)
	var eventID, deliveryID int64
	require.NoError(t, integrationDB.QueryRow(`INSERT INTO qq_notification_events(dedup_key,kind,group_ids,payload) VALUES('preserve-test','test',ARRAY[$1::bigint],'{}') RETURNING id`, group).Scan(&eventID))
	require.NoError(t, integrationDB.QueryRow(`INSERT INTO qq_notification_deliveries(event_id,qq_group_id,route_ids) VALUES($1,'123456',ARRAY['main']) RETURNING id`, eventID).Scan(&deliveryID))
	before, err := r.GetConfig(ctx)
	require.NoError(t, err)
	migration, err := os.ReadFile("../../migrations/314_qq_rate_limit_health.sql")
	require.NoError(t, err)
	for range 2 {
		_, err = integrationDB.ExecContext(ctx, string(migration))
		require.NoError(t, err)
	}
	after, err := r.GetConfig(ctx)
	require.NoError(t, err)
	require.Equal(t, before, after)
	var state string
	require.NoError(t, integrationDB.QueryRow(`SELECT status FROM qq_notification_deliveries WHERE id=$1 AND event_id=$2`, deliveryID, eventID).Scan(&state))
	require.Equal(t, "pending", state)
	require.Equal(t, 1, qqCountKind(t, "account_availability_changed"), "replaying the backfill must not duplicate its queued check")
	_, err = r.Reconcile(ctx, now, 200)
	require.NoError(t, err)
	require.Equal(t, "shortage", qqPendingHealthState(t, group))
	require.Equal(t, 1, qqCountKind(t, "group_unavailable"))
}

func TestQQRateLimitHealthShadowUsesParentTemporaryBlock(t *testing.T) {
	for _, scenario := range []string{"transition", "enable", "migration"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			r, accounts, parent, group := qqFixture(t)
			require.NoError(t, accounts.BindGroups(ctx, parent.ID, []int64{}))
			var shadowID int64
			require.NoError(t, integrationDB.QueryRow(`INSERT INTO accounts(name,platform,type,status,schedulable,concurrency,credentials,extra,parent_account_id,quota_dimension)
			 VALUES('qq-limited-shadow','openai','oauth','active',true,1,'{}','{}',$1,'spark') RETURNING id`, parent.ID).Scan(&shadowID))
			t.Cleanup(func() { _, _ = integrationDB.Exec(`DELETE FROM accounts WHERE id=$1`, shadowID) })
			require.NoError(t, accounts.BindGroups(ctx, shadowID, []int64{group}))
			now := time.Now().UTC()
			require.NoError(t, accounts.SetRateLimited(ctx, parent.ID, now.Add(time.Hour)))
			attributionRun(t, &attributionRepository{db: integrationDB}, shadowID, "passed")
			_, err := r.Reconcile(ctx, now, 200)
			require.NoError(t, err)
			require.Equal(t, "healthy", qqPendingHealthState(t, group), "the parent's quota alone must not block an independent shadow")
			_, err = integrationDB.Exec(`TRUNCATE qq_notification_events RESTART IDENTITY CASCADE`)
			require.NoError(t, err)
			cfg, err := r.GetConfig(ctx)
			require.NoError(t, err)
			if scenario == "enable" {
				cfg.Enabled = false
				cfg, err = r.SaveConfig(ctx, *cfg, cfg.Version)
				require.NoError(t, err)
			}
			require.NoError(t, accounts.SetTempUnschedulable(ctx, parent.ID, now.Add(time.Minute), "synthetic temporary block"))
			if scenario == "enable" {
				require.Zero(t, qqCountKind(t, "account_availability_changed"))
				cfg.Enabled = true
				_, err = r.SaveConfig(ctx, *cfg, cfg.Version)
				require.NoError(t, err)
			}
			if scenario == "migration" {
				_, err = integrationDB.Exec(`DELETE FROM qq_notification_events WHERE kind='account_availability_changed'`)
				require.NoError(t, err)
				migration, err := os.ReadFile("../../migrations/314_qq_rate_limit_health.sql")
				require.NoError(t, err)
				_, err = integrationDB.ExecContext(ctx, string(migration))
				require.NoError(t, err)
			}
			require.Equal(t, 1, qqCountKind(t, "account_availability_changed"))
			_, err = r.Reconcile(ctx, now, 200)
			require.NoError(t, err)
			require.Equal(t, "shortage", qqPendingHealthState(t, group))
			require.Equal(t, 1, qqCountKind(t, "group_unavailable"))
			require.NoError(t, accounts.ClearTempUnschedulable(ctx, parent.ID))
			_, err = r.Reconcile(ctx, now, 200)
			require.NoError(t, err)
			require.Equal(t, "healthy", qqPendingHealthState(t, group))
		})
	}
}

func TestQQRateLimitHealthConcurrentEnableSeesUncommittedLimit(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	r, _, account, group := qqRateLimitFixture(t)
	cfg, err := r.GetConfig(ctx)
	require.NoError(t, err)
	cfg.Enabled = false
	cfg, err = r.SaveConfig(ctx, *cfg, cfg.Version)
	require.NoError(t, err)

	limited, err := integrationDB.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer limited.Rollback()
	var limitedPID int
	require.NoError(t, limited.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&limitedPID))
	_, err = limited.ExecContext(ctx, `UPDATE accounts SET rate_limit_reset_at=NOW()+INTERVAL '1 hour' WHERE id=$1`, account.ID)
	require.NoError(t, err)
	require.Zero(t, qqCountKind(t, "account_availability_changed"))

	configDB, err := sql.Open("postgres", integrationDSN)
	require.NoError(t, err)
	t.Cleanup(func() { _ = configDB.Close() })
	configDB.SetMaxOpenConns(1)
	var configPID int
	require.NoError(t, configDB.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&configPID))
	configRepo := &qqNotificationRepository{db: configDB}
	cfg.Enabled = true
	finished := make(chan error, 1)
	go func() {
		_, err := configRepo.SaveConfig(ctx, *cfg, cfg.Version)
		finished <- err
	}()

	completed := false
	var saveErr error
	require.Eventually(t, func() bool {
		select {
		case saveErr = <-finished:
			completed = true
			return true
		default:
		}
		var blocked bool
		err := integrationDB.QueryRowContext(ctx, `SELECT $1::integer=ANY(pg_blocking_pids($2))`, limitedPID, configPID).Scan(&blocked)
		require.NoError(t, err)
		return blocked
	}, 5*time.Second, 10*time.Millisecond, "config save must either finish or wait for the controlled account transaction")
	require.NoError(t, limited.Commit())
	if !completed {
		saveErr = <-finished
	}
	require.NoError(t, saveErr)
	for range 2 {
		_, err = r.Reconcile(ctx, time.Now().UTC(), 200)
		require.NoError(t, err)
	}
	require.Equal(t, "shortage", qqPendingHealthState(t, group))
	require.Equal(t, 1, qqCountKind(t, "group_unavailable"))
}

func TestQQRateLimitLegacyShortageDeliveryRemainsCurrent(t *testing.T) {
	ctx := context.Background()
	r, accounts, account, group := qqRateLimitFixture(t)
	now := time.Now().UTC()
	require.NoError(t, accounts.SetRateLimited(ctx, account.ID, now.Add(time.Hour)))
	for range 2 {
		_, err := r.Reconcile(ctx, now, 200)
		require.NoError(t, err)
	}

	_, err := integrationDB.ExecContext(ctx, `UPDATE qq_notification_events e
	 SET dedup_key='shortage:'||s.subject_id||':'||s.generation,
	     payload=e.payload-'group_generations'-'target_qq_group_id'
	 FROM qq_notification_states s
	 WHERE e.kind='group_unavailable'
	 AND s.scope='group' AND s.subject_id=$1 AND s.state='shortage'`, group)
	require.NoError(t, err)

	delivery, err := r.Claim(ctx, now, time.Minute)
	require.NoError(t, err)
	require.NotNil(t, delivery)
	require.Empty(t, delivery.Event.GroupGenerations)
	require.Empty(t, delivery.Event.TargetQQGroupID)

	cfg, err := r.IsCurrent(ctx, delivery, now)
	require.NoError(t, err)
	require.NotNil(t, cfg, "legacy shortage deliveries remain valid while their generation is active")
}
