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

func TestQQHealthLatestVerdictBoundaryAndOutageRecovery(t *testing.T) {
	r, _, a, group := qqFixture(t)
	ar := &attributionRepository{db: integrationDB}
	j := attributionRun(t, ar, a.ID, "passed")
	now := time.Now().UTC().Truncate(time.Second)
	_, err := integrationDB.Exec(`UPDATE model_attribution_jobs SET finished_at=$2 WHERE id=$1`, j.ID, now.Add(-15*time.Minute))
	require.NoError(t, err)
	qqCheckGroup(t, r, group, now)
	require.Equal(t, 0, qqCountKind(t, "group_unavailable"))
	qqCheckGroup(t, r, group, now.Add(time.Microsecond))
	qqCheckGroup(t, r, group, now.Add(time.Second))
	require.Equal(t, 1, qqCountKind(t, "group_unavailable"))
	_, err = integrationDB.Exec(`UPDATE model_attribution_jobs SET finished_at=$2 WHERE id=$1`, j.ID, now)
	require.NoError(t, err)
	qqCheckGroup(t, r, group, now)
	// A stale job can finish after the current authorization's pass; it must not displace it.
	_, err = integrationDB.Exec(`INSERT INTO model_attribution_jobs(account_id,account_name,source,status,snapshot,authorization_digest,fence_digest,result,finished_at)
	 VALUES($1,'synthetic','manual','failed','{}','','','{"action":"stale"}',$2)`, a.ID, now.Add(time.Second))
	require.NoError(t, err)
	qqCheckGroup(t, r, group, now.Add(2*time.Second))
	require.Equal(t, 1, qqCountKind(t, "group_unavailable"))
	// A more recent cancelled job does not erase a valid pass.
	_, err = integrationDB.Exec(`INSERT INTO model_attribution_jobs(account_id,account_name,source,status,snapshot,authorization_digest,fence_digest,finished_at)
	 VALUES($1,'synthetic','manual','cancelled','{}','','',$2)`, a.ID, now.Add(time.Second))
	require.NoError(t, err)
	qqCheckGroup(t, r, group, now.Add(2*time.Second))
	require.Equal(t, 1, qqCountKind(t, "group_unavailable"))
	// An execution failure is a valid latest result, so the older pass cannot win.
	_, err = integrationDB.Exec(`UPDATE model_attribution_jobs SET status='failed' WHERE account_id=$1 AND status='cancelled'`, a.ID)
	require.NoError(t, err)
	qqCheckGroup(t, r, group, now.Add(2*time.Second))
	require.Equal(t, 2, qqCountKind(t, "group_unavailable"))
}

func TestQQHealthRequiresOAuthSchedulingAndCurrentAuthorization(t *testing.T) {
	r, ar, a, group := qqFixture(t)
	attribution := &attributionRepository{db: integrationDB}
	attributionRun(t, attribution, a.ID, "passed")
	qqCheckGroup(t, r, group, time.Now().UTC())
	require.Equal(t, 0, qqCountKind(t, "group_unavailable"))
	_, err := integrationDB.Exec(`UPDATE accounts SET schedulable=false WHERE id=$1`, a.ID)
	require.NoError(t, err)
	qqCheckGroup(t, r, group, time.Now().UTC())
	require.Equal(t, 1, qqCountKind(t, "group_unavailable"))
	_, err = integrationDB.Exec(`UPDATE accounts SET schedulable=true WHERE id=$1`, a.ID)
	require.NoError(t, err)
	qqCheckGroup(t, r, group, time.Now().UTC())
	_, err = integrationDB.Exec(`UPDATE account_openai_oauth_credentials SET authorization_generation=gen_random_uuid() WHERE account_id=$1`, a.ID)
	require.NoError(t, err)
	qqCheckGroup(t, r, group, time.Now().UTC())
	require.Equal(t, 2, qqCountKind(t, "group_unavailable"))
	// API Key passes neither notify nor satisfy the OAuth replenishment rule.
	key := attributionAPIKeyAccount(t, ar)
	require.NoError(t, ar.BindGroups(context.Background(), key.ID, []int64{group}))
	attributionRun(t, attribution, key.ID, "passed")
	qqCheckGroup(t, r, group, time.Now().UTC())
	require.Equal(t, 2, qqCountKind(t, "group_unavailable"))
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
