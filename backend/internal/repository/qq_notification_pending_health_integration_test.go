//go:build integration

package repository

import (
	"context"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func qqPendingHealthState(t *testing.T, group int64) string {
	t.Helper()
	var state string
	require.NoError(t, integrationDB.QueryRow(`SELECT state FROM qq_notification_states WHERE scope='group' AND subject_id=$1`, group).Scan(&state))
	return state
}

func TestQQPendingHealthRechecksAfterCompletion(t *testing.T) {
	for _, tc := range []struct {
		pending, final string
	}{
		{"queued", "cancelled"},
		{"running", "passed"},
		{"running", "mismatch"},
		{"running", "failed"},
		{"running", "abnormal"},
		{"retry_wait", "cancelled"},
	} {
		t.Run(tc.pending+"_"+tc.final, func(t *testing.T) {
			ctx := context.Background()
			r, _, a, group := qqFixture(t)
			attribution := &attributionRepository{db: integrationDB}
			previous := attributionRun(t, attribution, a.ID, "passed")
			jobs, err := attribution.Enqueue(ctx, []int64{a.ID}, true)
			require.NoError(t, err)
			require.Len(t, jobs, 1)
			job := jobs[0]
			if tc.pending != "queued" {
				job, err = attribution.Claim(ctx)
				require.NoError(t, err)
				require.NotNil(t, job)
			}
			if tc.pending == "retry_wait" {
				job.Checkpoint = attributionRetryCheckpoint()
				ok, err := attribution.DeferRetry(ctx, job, time.Now().Add(time.Minute))
				require.NoError(t, err)
				require.True(t, ok)
			}
			now := time.Now().UTC()
			_, err = integrationDB.Exec(`UPDATE model_attribution_jobs SET finished_at=$2 WHERE id=$1`, previous.ID, now.Add(-21*time.Minute))
			require.NoError(t, err)
			qqCheckGroup(t, r, group, now)
			require.Equal(t, "healthy", qqPendingHealthState(t, group), "an old valid pass takes priority over pending work")
			_, err = integrationDB.Exec(`UPDATE model_attribution_jobs SET status='mismatch' WHERE id=$1`, previous.ID)
			require.NoError(t, err)
			qqCheckGroup(t, r, group, now)
			require.Equal(t, "checking", qqPendingHealthState(t, group))
			require.Zero(t, qqCountKind(t, "group_unavailable"))
			_, err = r.Reconcile(ctx, now, 200)
			require.NoError(t, err)
			if tc.final == "cancelled" {
				_, err = attribution.Cancel(ctx, job.ID)
				require.NoError(t, err)
			}
			if tc.final != "cancelled" {
				job.Status = tc.final
				attributionSuccessfulProbeEvidence(job, "")
				require.NoError(t, attribution.Finish(ctx, job))
			}
			_, err = r.Reconcile(ctx, time.Now().UTC(), 200)
			require.NoError(t, err)
			if tc.final == "passed" {
				require.Equal(t, "healthy", qqPendingHealthState(t, group))
				require.Zero(t, qqCountKind(t, "group_unavailable"))
				return
			}
			require.Equal(t, "shortage", qqPendingHealthState(t, group))
			require.Equal(t, 1, qqCountKind(t, "group_unavailable"))
			_, err = r.Reconcile(ctx, time.Now().UTC(), 200)
			require.NoError(t, err)
			require.Equal(t, 1, qqCountKind(t, "group_unavailable"))
		})
	}
}

func TestQQPendingHealthIgnoresUnavailableAccountsAndExpiredLeases(t *testing.T) {
	for _, tc := range []struct {
		name, update string
	}{
		{"scheduling_disabled", `UPDATE accounts SET schedulable=false WHERE id=$1`},
		{"account_error", `UPDATE accounts SET status='error' WHERE id=$1`},
		{"deleted", `UPDATE accounts SET deleted_at=NOW() WHERE id=$1`},
		{"authorization_rotated", `UPDATE account_openai_oauth_credentials SET authorization_generation=gen_random_uuid() WHERE account_id=$1`},
		{"lease_expired", `UPDATE model_attribution_jobs SET lease_until=NOW()-INTERVAL '1 second' WHERE account_id=$1`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, _, a, group := qqFixture(t)
			attributionClaimFor(t, &attributionRepository{db: integrationDB}, a.ID)
			_, err := integrationDB.Exec(tc.update, a.ID)
			require.NoError(t, err)
			qqCheckGroup(t, r, group, time.Now().UTC())
			require.Equal(t, "shortage", qqPendingHealthState(t, group))
			require.Equal(t, 1, qqCountKind(t, "group_unavailable"))
		})
	}
	t.Run("api_key", func(t *testing.T) {
		r, accounts, _, group := qqFixture(t)
		key := attributionAPIKeyAccount(t, accounts)
		require.NoError(t, accounts.BindGroups(context.Background(), key.ID, []int64{group}))
		attributionClaimFor(t, &attributionRepository{db: integrationDB}, key.ID)
		qqCheckGroup(t, r, group, time.Now().UTC())
		require.Equal(t, "shortage", qqPendingHealthState(t, group))
	})
}

func TestQQPendingHealthUsesShadowOwnJob(t *testing.T) {
	ctx := context.Background()
	r, accounts, parent, group := qqFixture(t)
	attribution := &attributionRepository{db: integrationDB}
	require.NoError(t, accounts.BindGroups(ctx, parent.ID, nil))
	var shadowID int64
	require.NoError(t, integrationDB.QueryRow(`INSERT INTO accounts(name,platform,type,status,schedulable,concurrency,credentials,extra,parent_account_id,quota_dimension)
	 VALUES('qq-pending-shadow','openai','oauth','active',true,1,'{}','{}',$1,'spark') RETURNING id`, parent.ID).Scan(&shadowID))
	t.Cleanup(func() { _, _ = integrationDB.Exec(`DELETE FROM accounts WHERE id=$1`, shadowID) })
	require.NoError(t, accounts.BindGroups(ctx, shadowID, []int64{group}))
	_, err := attribution.Enqueue(ctx, []int64{parent.ID}, true)
	require.NoError(t, err)
	qqCheckGroup(t, r, group, time.Now().UTC())
	require.Equal(t, "shortage", qqPendingHealthState(t, group), "a parent's pending job is not a shadow's pending job")
	_, err = attribution.Enqueue(ctx, []int64{shadowID}, true, service.AttributionProbeOptions{Model: "gpt-6.1-sol"})
	require.NoError(t, err)
	qqCheckGroup(t, r, group, time.Now().UTC())
	require.Equal(t, "checking", qqPendingHealthState(t, group))
	_, err = integrationDB.Exec(`UPDATE accounts SET schedulable=false WHERE id=$1`, parent.ID)
	require.NoError(t, err)
	qqCheckGroup(t, r, group, time.Now().UTC())
	require.Equal(t, "checking", qqPendingHealthState(t, group), "independent Spark scheduling remains available")
	require.NoError(t, accounts.SetError(ctx, parent.ID, "authorization unavailable"))
	qqCheckGroup(t, r, group, time.Now().UTC())
	require.Equal(t, "shortage", qqPendingHealthState(t, group))
}

func TestQQPendingHealthDeliveryRechecksAndDefersSameOutage(t *testing.T) {
	for _, final := range []string{"failed", "passed"} {
		t.Run(final, func(t *testing.T) {
			ctx := context.Background()
			r, _, a, group := qqFixture(t)
			attribution := &attributionRepository{db: integrationDB}
			now := time.Now().UTC()
			qqCheckGroup(t, r, group, now)
			_, err := r.Reconcile(ctx, now, 200)
			require.NoError(t, err)
			delivery, err := r.Claim(ctx, now, time.Minute)
			require.NoError(t, err)
			require.NotNil(t, delivery)
			require.Equal(t, "group_unavailable", delivery.Event.Kind)
			job := attributionClaimFor(t, attribution, a.ID)
			checkAt := time.Now().UTC()
			cfg, err := r.IsCurrent(ctx, delivery, checkAt)
			require.NoError(t, err)
			require.Nil(t, cfg, "a job started after queueing must prevent the send")
			var status string
			var attempts int
			var next time.Time
			require.NoError(t, integrationDB.QueryRow(`SELECT status,attempts,next_attempt_at FROM qq_notification_deliveries WHERE id=$1`, delivery.ID).Scan(&status, &attempts, &next))
			require.Equal(t, "pending", status)
			require.Zero(t, attempts, "waiting for attribution is not a failed delivery attempt")
			require.WithinDuration(t, checkAt.Add(30*time.Second), next, time.Microsecond)
			require.Equal(t, "checking", qqPendingHealthState(t, group))
			job.Status = final
			attributionSuccessfulProbeEvidence(job, "")
			require.NoError(t, attribution.Finish(ctx, job))
			resumed, err := r.Claim(ctx, next, time.Minute)
			require.NoError(t, err)
			require.NotNil(t, resumed)
			require.Equal(t, delivery.ID, resumed.ID)
			cfg, err = r.IsCurrent(ctx, resumed, next)
			require.NoError(t, err)
			if final == "passed" {
				require.Nil(t, cfg)
				require.NoError(t, integrationDB.QueryRow(`SELECT status FROM qq_notification_deliveries WHERE id=$1`, delivery.ID).Scan(&status))
				require.Equal(t, "cancelled", status)
				require.Equal(t, "healthy", qqPendingHealthState(t, group))
				return
			}
			require.NotNil(t, cfg)
			require.NoError(t, r.Complete(ctx, resumed.ID, resumed.ClaimVersion, "synthetic-message", next))
			require.Equal(t, 1, qqCountKind(t, "group_unavailable"))
			job = attributionClaimFor(t, attribution, a.ID)
			qqCheckGroup(t, r, group, time.Now().UTC())
			require.Equal(t, "checking", qqPendingHealthState(t, group))
			job.Status = "failed"
			require.NoError(t, attribution.Finish(ctx, job))
			_, err = r.Reconcile(ctx, time.Now().UTC(), 200)
			require.NoError(t, err)
			require.Equal(t, "shortage", qqPendingHealthState(t, group))
			require.Equal(t, 1, qqCountKind(t, "group_unavailable"), "another failed test is the same continuous outage")
		})
	}
}

func TestQQPendingHealthDeliveryRechecksOldPassAfterNonVerdictRuns(t *testing.T) {
	ctx := context.Background()
	r, _, a, group := qqFixture(t)
	now := time.Now().UTC()
	qqCheckGroup(t, r, group, now)
	_, err := r.Reconcile(ctx, now, 200)
	require.NoError(t, err)
	delivery, err := r.Claim(ctx, now, time.Minute)
	require.NoError(t, err)
	require.NotNil(t, delivery)
	require.Equal(t, "group_unavailable", delivery.Event.Kind)
	attribution := &attributionRepository{db: integrationDB}
	passed := attributionRun(t, attribution, a.ID, "passed")
	_, err = integrationDB.Exec(`UPDATE model_attribution_jobs SET finished_at=$2 WHERE id=$1`, passed.ID, now.Add(-21*time.Minute))
	require.NoError(t, err)
	for i, status := range []string{"skipped", "cancelled", "failed", "abnormal"} {
		job := attributionRun(t, attribution, a.ID, status)
		_, err := integrationDB.Exec(`UPDATE model_attribution_jobs SET finished_at=$2 WHERE id=$1`, job.ID, now.Add(time.Duration(i-4)*5*time.Minute))
		require.NoError(t, err)
	}
	cfg, err := r.IsCurrent(ctx, delivery, now)
	require.NoError(t, err)
	require.Nil(t, cfg, "the last effective pass must cancel the queued shortage alert")
	require.Equal(t, "healthy", qqPendingHealthState(t, group))
	var status string
	require.NoError(t, integrationDB.QueryRow(`SELECT status FROM qq_notification_deliveries WHERE id=$1`, delivery.ID).Scan(&status))
	require.Equal(t, "cancelled", status)
}

func TestQQPendingHealthDeliverySeesPassCompletedAfterCheckStarted(t *testing.T) {
	ctx := context.Background()
	r, _, a, group := qqFixture(t)
	now := time.Now().UTC()
	qqCheckGroup(t, r, group, now)
	_, err := r.Reconcile(ctx, now, 200)
	require.NoError(t, err)
	delivery, err := r.Claim(ctx, now, time.Minute)
	require.NoError(t, err)
	require.NotNil(t, delivery)
	job := attributionRun(t, &attributionRepository{db: integrationDB}, a.ID, "passed")
	_, err = integrationDB.Exec(`UPDATE model_attribution_jobs SET finished_at=$2 WHERE id=$1`, job.ID, now.Add(time.Second))
	require.NoError(t, err)
	cfg, err := r.IsCurrent(ctx, delivery, now)
	require.NoError(t, err)
	require.Nil(t, cfg, "a pass completed while the delivery waited must cancel the shortage alert")
	require.Equal(t, "healthy", qqPendingHealthState(t, group))
	var status string
	require.NoError(t, integrationDB.QueryRow(`SELECT status FROM qq_notification_deliveries WHERE id=$1`, delivery.ID).Scan(&status))
	require.Equal(t, "cancelled", status)
}
