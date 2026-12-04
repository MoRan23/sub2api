//go:build integration

package repository

import (
	"context"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func qqCheckGroup(t *testing.T, r *qqNotificationRepository, groupID int64, now time.Time) {
	t.Helper()
	ctx := context.Background()
	cfg, err := r.GetConfig(ctx)
	require.NoError(t, err)
	tx, err := integrationDB.BeginTx(ctx, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback() })
	require.NoError(t, qqReconcileHealth(ctx, tx, *cfg, now, []int64{groupID}))
	require.NoError(t, tx.Commit())
}

func TestQQHealthLatestEffectiveVerdictAndOutageRecovery(t *testing.T) {
	for _, nonVerdict := range []string{"skipped", "cancelled", "failed", "abnormal"} {
		t.Run(nonVerdict, func(t *testing.T) {
			r, _, a, group := qqFixture(t)
			attribution := &attributionRepository{db: integrationDB}
			passed := attributionRun(t, attribution, a.ID, "passed")
			now := time.Now().UTC()
			_, err := integrationDB.Exec(`UPDATE model_attribution_jobs SET finished_at=$2 WHERE id=$1`, passed.ID, now.Add(-21*time.Minute))
			require.NoError(t, err)
			qqCheckGroup(t, r, group, now)
			require.Equal(t, "healthy", qqPendingHealthState(t, group))
			require.Zero(t, qqCountKind(t, "group_unavailable"))
			for i, status := range []string{nonVerdict, nonVerdict} {
				job := attributionRun(t, attribution, a.ID, status)
				_, err := integrationDB.Exec(`UPDATE model_attribution_jobs SET finished_at=$2 WHERE id=$1`, job.ID, now.Add(time.Duration(i-3)*5*time.Minute))
				require.NoError(t, err)
				qqCheckGroup(t, r, group, now)
				require.Equal(t, "healthy", qqPendingHealthState(t, group))
				require.Zero(t, qqCountKind(t, "group_unavailable"))
			}
			// A stale job must not displace the current authorization's pass.
			_, err = integrationDB.Exec(`INSERT INTO model_attribution_jobs(account_id,account_name,source,status,snapshot,authorization_digest,fence_digest,result,finished_at)
			 VALUES($1,'synthetic','manual','mismatch','{}','','','{"action":"stale"}',$2)`, a.ID, now.Add(time.Second))
			require.NoError(t, err)
			qqCheckGroup(t, r, group, now.Add(2*time.Second))
			require.Equal(t, "healthy", qqPendingHealthState(t, group))
			require.Zero(t, qqCountKind(t, "group_unavailable"))
			attributionRun(t, attribution, a.ID, "mismatch")
			attributionRun(t, attribution, a.ID, nonVerdict)
			qqCheckGroup(t, r, group, now.Add(2*time.Second))
			require.Equal(t, "shortage", qqPendingHealthState(t, group), "a newer effective failure supersedes the old pass")
			require.Equal(t, 1, qqCountKind(t, "group_unavailable"))
			qqCheckGroup(t, r, group, now.Add(3*time.Second))
			require.Equal(t, 1, qqCountKind(t, "group_unavailable"))
			attributionRun(t, attribution, a.ID, "passed")
			qqCheckGroup(t, r, group, now.Add(3*time.Second))
			require.Equal(t, "healthy", qqPendingHealthState(t, group))
			attributionRun(t, attribution, a.ID, "mismatch")
			qqCheckGroup(t, r, group, now.Add(3*time.Second))
			require.Equal(t, "shortage", qqPendingHealthState(t, group))
			require.Equal(t, 2, qqCountKind(t, "group_unavailable"))
		})
	}
}

func TestQQHealthRetainsLatestEffectiveVerdictAfterHistoryPruning(t *testing.T) {
	for _, terminal := range []string{"passed", "mismatch"} {
		t.Run(terminal, func(t *testing.T) {
			ctx := context.Background()
			r, _, a, group := qqFixture(t)
			attribution := &attributionRepository{db: integrationDB}
			obsolete := attributionRun(t, attribution, a.ID, "passed")
			latest := attributionRun(t, attribution, a.ID, terminal)
			now := time.Now().UTC()
			_, err := integrationDB.Exec(`UPDATE model_attribution_jobs SET finished_at=$2 WHERE id=$1`, obsolete.ID, now.Add(-8*time.Hour))
			require.NoError(t, err)
			_, err = integrationDB.Exec(`UPDATE model_attribution_jobs SET finished_at=$2 WHERE id=$1`, latest.ID, now.Add(-6*time.Hour))
			require.NoError(t, err)
			var staleID int64
			require.NoError(t, integrationDB.QueryRow(`INSERT INTO model_attribution_jobs(account_id,account_name,source,status,snapshot,authorization_digest,fence_digest,result,finished_at)
			 SELECT account_id,account_name,'manual','mismatch',snapshot,authorization_digest,fence_digest,'{"action":"stale"}',$2
			 FROM model_attribution_jobs WHERE id=$1 RETURNING id`, latest.ID, now.Add(-5*time.Hour)).Scan(&staleID))
			_, err = integrationDB.Exec(`INSERT INTO model_attribution_jobs(account_id,account_name,source,status,snapshot,authorization_digest,fence_digest,finished_at)
			 SELECT j.account_id,j.account_name,'manual',invalid.status,j.snapshot,j.authorization_digest,j.fence_digest,$2
			 FROM model_attribution_jobs j CROSS JOIN generate_series(1,26) rounds CROSS JOIN (VALUES ('skipped'),('cancelled'),('failed'),('abnormal')) invalid(status)
			 WHERE j.id=$1`, latest.ID, now.Add(-4*time.Hour))
			require.NoError(t, err)
			tx, err := integrationDB.BeginTx(ctx, nil)
			require.NoError(t, err)
			defer tx.Rollback()
			require.NoError(t, pruneAttribution(ctx, tx, a.ID))
			require.NoError(t, tx.Commit())
			var retained, obsoleteCount, staleCount int
			require.NoError(t, integrationDB.QueryRow(`SELECT count(*) FILTER(WHERE id=$1),count(*) FILTER(WHERE id=$2),count(*) FILTER(WHERE id=$3)
			 FROM model_attribution_jobs WHERE account_id=$4`, latest.ID, obsolete.ID, staleID, a.ID).Scan(&retained, &obsoleteCount, &staleCount))
			require.Equal(t, 1, retained, "retain the latest effective verdict beyond the history window")
			require.Zero(t, obsoleteCount)
			require.Zero(t, staleCount, "a stale result must not become the retained verdict")
			qqCheckGroup(t, r, group, now)
			if terminal == "passed" {
				require.Equal(t, "healthy", qqPendingHealthState(t, group))
				require.Zero(t, qqCountKind(t, "group_unavailable"))
				return
			}
			require.Equal(t, "shortage", qqPendingHealthState(t, group))
			require.Equal(t, 1, qqCountKind(t, "group_unavailable"))
		})
	}
}

func TestQQHealthRequiresOAuthSchedulingAndCurrentAuthorization(t *testing.T) {
	r, ar, a, group := qqFixture(t)
	attribution := &attributionRepository{db: integrationDB}
	attributionRun(t, attribution, a.ID, "passed")
	attributionRun(t, attribution, a.ID, "abnormal")
	qqCheckGroup(t, r, group, time.Now().UTC())
	require.Equal(t, 0, qqCountKind(t, "group_unavailable"))
	_, err := integrationDB.Exec(`UPDATE accounts SET schedulable=false WHERE id=$1`, a.ID)
	require.NoError(t, err)
	qqCheckGroup(t, r, group, time.Now().UTC())
	require.Equal(t, 1, qqCountKind(t, "group_unavailable"))
	_, err = integrationDB.Exec(`UPDATE accounts SET schedulable=true WHERE id=$1`, a.ID)
	require.NoError(t, err)
	qqCheckGroup(t, r, group, time.Now().UTC())
	require.NoError(t, ar.SetError(context.Background(), a.ID, "synthetic authorization error"))
	qqCheckGroup(t, r, group, time.Now().UTC())
	require.Equal(t, 2, qqCountKind(t, "group_unavailable"), "an old pass must not mask an actual account error")
	_, err = integrationDB.Exec(`UPDATE accounts SET status='active',schedulable=true WHERE id=$1`, a.ID)
	require.NoError(t, err)
	qqCheckGroup(t, r, group, time.Now().UTC())
	_, err = integrationDB.Exec(`UPDATE account_openai_oauth_credentials SET authorization_generation=gen_random_uuid() WHERE account_id=$1`, a.ID)
	require.NoError(t, err)
	qqCheckGroup(t, r, group, time.Now().UTC())
	require.Equal(t, 3, qqCountKind(t, "group_unavailable"))
	// API Key passes neither notify nor satisfy the OAuth replenishment rule.
	key := attributionAPIKeyAccount(t, ar)
	require.NoError(t, ar.BindGroups(context.Background(), key.ID, []int64{group}))
	attributionRun(t, attribution, key.ID, "passed")
	qqCheckGroup(t, r, group, time.Now().UTC())
	require.Equal(t, 3, qqCountKind(t, "group_unavailable"))
	var keyEvents int
	require.NoError(t, integrationDB.QueryRow(`SELECT count(*) FROM qq_notification_events WHERE account_id=$1`, key.ID).Scan(&keyEvents))
	require.Zero(t, keyEvents)
}

func TestQQHealthAttributionHookChangesOnceAndIgnoresStale(t *testing.T) {
	_, _, a, _ := qqFixture(t)
	r := &attributionRepository{db: integrationDB}
	first := attributionRun(t, r, a.ID, "passed")
	require.Equal(t, 1, qqCountKind(t, "attribution_changed"))
	require.NoError(t, r.Finish(context.Background(), first))
	require.Equal(t, 1, qqCountKind(t, "attribution_changed"))
	attributionRun(t, r, a.ID, "passed")
	require.Equal(t, 1, qqCountKind(t, "attribution_changed"))
	attributionRun(t, r, a.ID, "mismatch")
	require.Equal(t, 2, qqCountKind(t, "attribution_changed"))
	// A second mismatch changes no account configuration but still requests a health check.
	attributionRun(t, r, a.ID, "mismatch")
	require.Equal(t, 1, qqCountKind(t, "attribution_mismatch"))
	ctx := context.Background()
	_, err := r.Enqueue(ctx, []int64{a.ID}, true)
	require.NoError(t, err)
	j, err := r.Claim(ctx)
	require.NoError(t, err)
	require.NotNil(t, j)
	j.Status = "mismatch"
	attributionSuccessfulProbeEvidence(j, "")
	_, err = integrationDB.Exec(`UPDATE account_openai_oauth_credentials SET authorization_generation=gen_random_uuid() WHERE account_id=$1`, a.ID)
	require.NoError(t, err)
	require.NoError(t, r.Finish(ctx, j))
	require.Equal(t, 2, qqCountKind(t, "attribution_changed"))
	require.Equal(t, 1, qqCountKind(t, "attribution_mismatch"))
}

func TestQQHealthAttributionPreservesUnchangedGroups(t *testing.T) {
	for _, interruption := range []string{"abnormal", "skipped", "failed", "cancelled"} {
		t.Run(interruption, func(t *testing.T) {
			ctx := context.Background()
			_, accounts, account, group := qqFixture(t)
			second := attributionActionGroup(t, "qq-unchanged-membership")
			require.NoError(t, accounts.BindGroups(ctx, account.ID, []int64{second, group}))
			_, err := integrationDB.ExecContext(ctx, `UPDATE account_groups SET priority=priority*10 WHERE account_id=$1`, account.ID)
			require.NoError(t, err)
			_, err = integrationDB.ExecContext(ctx, `UPDATE accounts SET credentials=jsonb_set(credentials,'{model_mapping}','{"high":"high","high2":"high2"}'::jsonb) WHERE id=$1`, account.ID)
			require.NoError(t, err)
			_, err = integrationDB.ExecContext(ctx, `DELETE FROM scheduler_outbox WHERE account_id=$1`, account.ID)
			require.NoError(t, err)
			changes := 0
			r := &attributionRepository{db: integrationDB, onAccountChanged: func(context.Context, int64) { changes++ }}
			cfg, err := r.Config(ctx)
			require.NoError(t, err)
			high, low := []int64{group, second}, []int64{group}
			cfg.Default.HighGroupIDs, cfg.Default.LowGroupIDs = &high, &low
			cfg.Default.LowModels = cfg.Default.HighModels
			_, err = r.SaveConfig(ctx, cfg)
			require.NoError(t, err)
			before, err := accounts.GetByID(ctx, account.ID)
			require.NoError(t, err)

			first := attributionRun(t, r, account.ID, "passed")
			require.Equal(t, "unchanged", first.Result.Action)
			require.Equal(t, before.GroupIDs, *first.Result.GroupsBefore)
			require.Equal(t, before.GroupIDs, *first.Result.GroupsAfter)
			attributionRun(t, r, account.ID, interruption)
			require.Equal(t, "awaiting_confirmation", attributionRun(t, r, account.ID, "passed").Result.Action)
			confirmed := attributionRun(t, r, account.ID, "passed")
			require.Equal(t, "unchanged", confirmed.Result.Action)
			require.Equal(t, 2, confirmed.Result.PassStreak)
			require.Equal(t, before.GroupIDs, *confirmed.Result.GroupsBefore)
			require.Equal(t, before.GroupIDs, *confirmed.Result.GroupsAfter)
			after, err := accounts.GetByID(ctx, account.ID)
			require.NoError(t, err)
			require.Equal(t, before.GroupIDs, after.GroupIDs)
			require.Equal(t, before.AccountGroups, after.AccountGroups, "keep binding creation time, priority and order")
			require.Equal(t, before.UpdatedAt, after.UpdatedAt)
			require.Zero(t, changes, "no account cache invalidation callback")
			require.Zero(t, qqCountKind(t, "attribution_changed"))
			var outbox int
			require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT count(*) FROM scheduler_outbox WHERE account_id=$1`, account.ID).Scan(&outbox))
			require.Zero(t, outbox)

			removed := attributionRun(t, r, account.ID, "mismatch")
			require.Equal(t, "low", removed.Result.Action)
			require.Equal(t, removed.Result.Before, removed.Result.After, "only group membership changed")
			require.Equal(t, low, *removed.Result.GroupsAfter)
			attributionAssertGroups(t, accounts, account.ID, group)
			require.Equal(t, 1, changes)
			require.Equal(t, 1, qqCountKind(t, "attribution_changed"))
			require.Equal(t, "awaiting_confirmation", attributionRun(t, r, account.ID, "passed").Result.Action)
			added := attributionRun(t, r, account.ID, "passed")
			require.Equal(t, "high", added.Result.Action)
			require.Equal(t, added.Result.Before, added.Result.After)
			attributionAssertGroups(t, accounts, account.ID, group, second)
			require.Equal(t, 2, changes)
			require.Equal(t, 2, qqCountKind(t, "attribution_changed"))
			require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT count(*) FROM scheduler_outbox WHERE account_id=$1`, account.ID).Scan(&outbox))
			require.Equal(t, 2, outbox)
		})
	}
}

func TestQQHealthShadowUsesOwnVerdictAndParentCredentialAvailability(t *testing.T) {
	ctx := context.Background()
	r, accounts, parent, group := qqFixture(t)
	attribution := &attributionRepository{db: integrationDB}
	attributionRun(t, attribution, parent.ID, "passed")
	require.NoError(t, accounts.BindGroups(ctx, parent.ID, nil))
	var shadowID int64
	require.NoError(t, integrationDB.QueryRow(`INSERT INTO accounts(name,platform,type,status,schedulable,concurrency,credentials,extra,parent_account_id,quota_dimension)
	 VALUES('qq-shadow','openai','oauth','active',true,1,'{}','{}',$1,'spark') RETURNING id`, parent.ID).Scan(&shadowID))
	t.Cleanup(func() { _, _ = integrationDB.Exec(`DELETE FROM accounts WHERE id=$1`, shadowID) })
	require.NoError(t, accounts.BindGroups(ctx, shadowID, []int64{group}))
	qqCheckGroup(t, r, group, time.Now().UTC())
	require.Equal(t, 1, qqCountKind(t, "group_unavailable"), "parent pass is not a shadow pass")
	_, err := attribution.Enqueue(ctx, []int64{shadowID}, true, service.AttributionProbeOptions{Model: "gpt-6.1-sol"})
	require.NoError(t, err)
	j, err := attribution.Claim(ctx)
	require.NoError(t, err)
	require.NotNil(t, j)
	j.Status = "passed"
	attributionSuccessfulProbeEvidence(j, "")
	require.NoError(t, attribution.Finish(ctx, j))
	qqCheckGroup(t, r, group, time.Now().UTC())
	var state string
	require.NoError(t, integrationDB.QueryRow(`SELECT state FROM qq_notification_states WHERE scope='group' AND subject_id=$1`, group).Scan(&state))
	require.Equal(t, "healthy", state)
	_, err = integrationDB.Exec(`UPDATE accounts SET schedulable=false,rate_limit_reset_at=NOW()+INTERVAL '1 hour' WHERE id=$1`, parent.ID)
	require.NoError(t, err)
	qqCheckGroup(t, r, group, time.Now().UTC())
	require.Equal(t, 1, qqCountKind(t, "group_unavailable"), "parent scheduling and global quota do not block independent Spark routing")
	require.NoError(t, accounts.SetError(ctx, parent.ID, "authorization unavailable"))
	qqCheckGroup(t, r, group, time.Now().UTC())
	require.Equal(t, 2, qqCountKind(t, "group_unavailable"))
}

func TestQQGroupShortageAlertsMergePerRecipient(t *testing.T) {
	for _, tc := range []struct {
		name       string
		secondQQID string
	}{
		{name: "same recipient", secondQQID: "123456"},
		{name: "different recipients", secondQQID: "654321"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			r, accounts, account, firstGroup := qqFixture(t)
			secondGroup := attributionActionGroup(t, "qq-monitored-second")
			groups := []int64{firstGroup, secondGroup}
			require.NoError(t, accounts.BindGroups(ctx, account.ID, groups))

			config, err := r.GetConfig(ctx)
			require.NoError(t, err)
			config.Routes = []service.QQNotificationRoute{
				{ID: "first", Enabled: true, QQGroupID: "123456", GroupIDs: []int64{firstGroup}},
				{ID: "second", Enabled: true, QQGroupID: tc.secondQQID, GroupIDs: []int64{secondGroup}},
			}
			config, err = r.SaveConfig(ctx, *config, config.Version)
			require.NoError(t, err)

			now := time.Now().UTC()
			tx, err := integrationDB.BeginTx(ctx, nil)
			require.NoError(t, err)
			require.NoError(t, qqReconcileHealth(ctx, tx, *config, now, groups))
			require.NoError(t, tx.Commit())

			_, err = r.Reconcile(ctx, now, 200)
			require.NoError(t, err)

			wantGroups := map[string][]int64{"123456": {firstGroup}}
			wantNames := map[string][]string{"123456": {"qq-monitored"}}
			if tc.secondQQID == "123456" {
				wantGroups["123456"] = groups
				wantNames["123456"] = []string{"qq-monitored", "qq-monitored-second"}
			}
			if tc.secondQQID != "123456" {
				wantGroups["654321"] = []int64{secondGroup}
				wantNames["654321"] = []string{"qq-monitored-second"}
			}

			deliveries := map[string][]*service.QQNotificationDelivery{}
			for range len(wantGroups) + 1 {
				delivery, err := r.Claim(ctx, now, time.Minute)
				require.NoError(t, err)
				if delivery == nil {
					break
				}
				deliveries[delivery.QQGroupID] = append(deliveries[delivery.QQGroupID], delivery)
			}

			require.Len(t, deliveries, len(wantGroups))
			for qqGroupID, expectedGroups := range wantGroups {
				require.Len(t, deliveries[qqGroupID], 1)
				delivery := deliveries[qqGroupID][0]
				require.ElementsMatch(t, expectedGroups, delivery.Event.GroupIDs)
				require.ElementsMatch(t, wantNames[qqGroupID], delivery.Event.GroupNames)
			}

			extra, err := r.Claim(ctx, now, time.Minute)
			require.NoError(t, err)
			require.Nil(t, extra, "one shortage message per recipient should be queued")
		})
	}
}
