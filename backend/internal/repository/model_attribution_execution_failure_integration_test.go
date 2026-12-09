//go:build integration

package repository

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func attributionRunExecutionFailure(t *testing.T, r *attributionRepository, id int64) *service.AttributionJob {
	t.Helper()
	j := attributionClaimFor(t, r, id)
	j.Status, j.Reason = "failed", "timeout"
	require.NoError(t, r.Finish(context.Background(), j))
	saved, err := r.Get(context.Background(), j.ID)
	require.NoError(t, err)
	return saved
}

func TestAttributionExecutionFailuresDowngradeOAuth(t *testing.T) {
	r, ar, a := attributionFixture(t)
	require.Equal(t, "high", attributionRun(t, r, a.ID, "passed").Result.Action)
	high := attributionMapping(t, ar, a.ID)
	for streak := 1; streak <= 2; streak++ {
		j := attributionRunExecutionFailure(t, r, a.ID)
		require.Equal(t, "failed", j.Status)
		require.Equal(t, streak, j.Result.ExecutionFailureStreak)
		require.False(t, j.Result.ExecutionFailureAsMismatch)
		require.Equal(t, "none", j.Result.Action)
		require.Equal(t, high, attributionMapping(t, ar, a.ID))
	}
	third := attributionRunExecutionFailure(t, r, a.ID)
	require.Equal(t, "mismatch", third.Status)
	require.Equal(t, "timeout", third.Reason)
	require.Equal(t, 3, third.Result.ExecutionFailureStreak)
	require.True(t, third.Result.ExecutionFailureAsMismatch)
	require.Empty(t, third.Result.Daybreak, "execution failures need no successful probe evidence")
	require.Equal(t, "low", third.Result.Action)
	require.Equal(t, "low", third.Result.AppliedTier)
	require.Equal(t, "low", attributionMapping(t, ar, a.ID)["low"])
	fourth := attributionRunExecutionFailure(t, r, a.ID)
	require.Equal(t, "mismatch", fourth.Status)
	require.Equal(t, 4, fourth.Result.ExecutionFailureStreak)
	require.True(t, fourth.Result.ExecutionFailureAsMismatch)
	require.Equal(t, "unchanged", fourth.Result.Action)
	require.Equal(t, "awaiting_confirmation", attributionRun(t, r, a.ID, "passed").Result.Action)
	require.Equal(t, "high", attributionRun(t, r, a.ID, "passed").Result.Action)
}

func TestAttributionExecutionFailuresResetOnOtherResults(t *testing.T) {
	for _, status := range []string{"passed", "mismatch", "abnormal", "skipped", "cancelled"} {
		t.Run(status, func(t *testing.T) {
			r, _, a := attributionFixture(t)
			attributionRunExecutionFailure(t, r, a.ID)
			attributionRunExecutionFailure(t, r, a.ID)
			interruption := attributionRun(t, r, a.ID, status)
			require.Zero(t, interruption.Result.ExecutionFailureStreak)
			require.False(t, interruption.Result.ExecutionFailureAsMismatch)
			j := attributionRunExecutionFailure(t, r, a.ID)
			require.Equal(t, "failed", j.Status)
			require.Equal(t, 1, j.Result.ExecutionFailureStreak)
		})
	}
}

func TestAttributionExecutionFailuresScheduleAndRecover(t *testing.T) {
	ctx := context.Background()
	r, _, a := attributionFixture(t)
	attributionSetScheduleMode(t, a.ID, true)
	for streak := 1; streak <= 4; streak++ {
		_, err := integrationDB.ExecContext(ctx, `UPDATE model_attribution_state SET next_due_at=NOW()-interval '1 minute' WHERE account_id=$1`, a.ID)
		require.NoError(t, err)
		jobs, err := r.Enqueue(ctx, nil, false)
		require.NoError(t, err)
		require.Len(t, jobs, 1, "periodic checks continue after an attribution-owned pause")
		j, err := r.Claim(ctx)
		require.NoError(t, err)
		require.NotNil(t, j)
		j.Status, j.Reason = "failed", "upstream_http_502"
		require.NoError(t, r.Finish(ctx, j))
		require.Equal(t, streak, j.Result.ExecutionFailureStreak)
		require.Equal(t, streak >= 3, j.Result.ExecutionFailureAsMismatch)
		schedulable, _, _ := attributionSchedulingState(t, a.ID)
		require.Equal(t, streak < 3, schedulable)
		if streak == 3 {
			require.Equal(t, "schedule_paused", j.Result.Action)
		}
		if streak == 4 {
			require.Equal(t, "schedule_already_paused", j.Result.Action)
		}
	}
	require.Equal(t, "awaiting_confirmation", attributionRun(t, r, a.ID, "passed").Result.Action)
	require.Equal(t, "schedule_resumed", attributionRun(t, r, a.ID, "passed").Result.Action)
}

func TestAttributionExecutionFailuresKeepProtectionAndAPIKeyBehavior(t *testing.T) {
	for _, mode := range []string{"protected_replace", "protected_schedule", "apikey", "abnormal"} {
		t.Run(mode, func(t *testing.T) {
			r, ar, a := attributionFixture(t)
			if mode == "apikey" {
				a = attributionAPIKeyAccount(t, ar)
				_, err := integrationDB.ExecContext(context.Background(), `UPDATE accounts SET extra=extra||'{"openai_api_key_auto_attribution_enabled":true}'::jsonb WHERE id=$1`, a.ID)
				require.NoError(t, err)
			}
			if mode == "protected_replace" || mode == "protected_schedule" {
				group := attributionActionGroup(t, "execution-failure-protected")
				require.NoError(t, ar.BindGroups(context.Background(), a.ID, []int64{group}))
				attributionExcludeGroups(t, r, group)
				attributionSetScheduleMode(t, a.ID, mode == "protected_schedule")
			}
			before := attributionMapping(t, ar, a.ID)
			for streak := 1; streak <= 4; streak++ {
				if mode == "abnormal" {
					j := attributionRun(t, r, a.ID, "abnormal")
					require.Equal(t, "abnormal", j.Status)
					require.Zero(t, j.Result.ExecutionFailureStreak)
					continue
				}
				j := attributionRunExecutionFailure(t, r, a.ID)
				if mode == "apikey" {
					require.Equal(t, "failed", j.Status)
					require.Zero(t, j.Result.ExecutionFailureStreak)
					continue
				}
				require.Equal(t, streak, j.Result.ExecutionFailureStreak)
				if streak >= 3 {
					requireAttributionExcludedResult(t, j, "mismatch")
					require.True(t, j.Result.ExecutionFailureAsMismatch)
				}
			}
			require.Equal(t, before, attributionMapping(t, ar, a.ID))
			schedulable, _, _ := attributionSchedulingState(t, a.ID)
			require.True(t, schedulable)
		})
	}
}

func TestAttributionExecutionFailuresBaselineChanges(t *testing.T) {
	for _, change := range []string{"authorization", "policy", "daybreak"} {
		t.Run(change, func(t *testing.T) {
			ctx := context.Background()
			r, ar, a := attributionFixture(t)
			attributionRunExecutionFailure(t, r, a.ID)
			attributionRunExecutionFailure(t, r, a.ID)
			j := attributionClaimFor(t, r, a.ID)
			switch change {
			case "authorization":
				_, err := integrationDB.ExecContext(ctx, `UPDATE account_openai_oauth_credentials SET authorization_generation=$2 WHERE account_id=$1`, a.ID, uuid.NewString())
				require.NoError(t, err)
			case "policy":
				c, err := r.Config(ctx)
				require.NoError(t, err)
				c.Default.Model = "gpt-6.2-sol"
				_, err = r.SaveConfig(ctx, c)
				require.NoError(t, err)
			case "daybreak":
				_, err := integrationDB.ExecContext(ctx, `UPDATE accounts SET extra=extra||'{"openai_daybreak_blue_enabled":true}'::jsonb WHERE id=$1`, a.ID)
				require.NoError(t, err)
			}
			j.Status = "failed"
			require.NoError(t, r.Finish(ctx, j))
			require.Equal(t, a.Credentials["model_mapping"], attributionMapping(t, ar, a.ID))
			next := attributionRunExecutionFailure(t, r, a.ID)
			require.Equal(t, "failed", next.Status)
			require.Equal(t, 1, next.Result.ExecutionFailureStreak)
		})
	}
}

func TestAttributionExecutionFailuresRecoverExpiredClaims(t *testing.T) {
	ctx := context.Background()
	r, ar, a := attributionFixture(t)
	for streak := 1; streak <= 3; streak++ {
		j := attributionClaimFor(t, r, a.ID)
		_, err := integrationDB.ExecContext(ctx, `UPDATE model_attribution_jobs SET lease_until=NOW()-interval '1 second' WHERE id=$1`, j.ID)
		require.NoError(t, err)
		next, err := r.Claim(ctx)
		require.NoError(t, err)
		require.Nil(t, next)
		got, err := r.Get(ctx, j.ID)
		require.NoError(t, err)
		require.Equal(t, "interrupted", got.Reason)
		require.Equal(t, streak, got.Result.ExecutionFailureStreak)
		require.Equal(t, streak == 3, got.Result.ExecutionFailureAsMismatch)
		// A late worker cannot turn the recovered failure into a pass.
		j.Status = "passed"
		attributionSuccessfulProbeEvidence(j, "")
		require.NoError(t, r.Finish(ctx, j))
		again, err := r.Get(ctx, j.ID)
		require.NoError(t, err)
		require.Equal(t, got.Status, again.Status)
		require.Equal(t, got.Result, again.Result)
	}
	require.Equal(t, "low", attributionMapping(t, ar, a.ID)["low"])
}

func TestAttributionExecutionFailuresConcurrentFinish(t *testing.T) {
	ctx := context.Background()
	r, _, a := attributionFixture(t)
	attributionRunExecutionFailure(t, r, a.ID)
	attributionRunExecutionFailure(t, r, a.ID)
	j := attributionClaimFor(t, r, a.ID)
	j.Status, j.Reason = "failed", "timeout"
	var callbacks atomic.Int32
	r.SetAccountChangedCallback(func(context.Context, int64) { callbacks.Add(1) })
	var wg sync.WaitGroup
	results := make(chan error, 2)
	for range 2 {
		copy := *j
		wg.Add(1)
		go func() {
			defer wg.Done()
			results <- r.Finish(ctx, &copy)
		}()
	}
	wg.Wait()
	close(results)
	for err := range results {
		require.NoError(t, err)
	}
	got, err := r.Get(ctx, j.ID)
	require.NoError(t, err)
	require.Equal(t, "mismatch", got.Status)
	require.Equal(t, 3, got.Result.ExecutionFailureStreak)
	require.EqualValues(t, 1, callbacks.Load())
}

func TestAttributionExecutionFailuresRecoveryReadsLatestResult(t *testing.T) {
	ctx := context.Background()
	r, _, a := attributionFixture(t)
	j := attributionClaimFor(t, r, a.ID)
	// A checkpoint can commit after recovery discovers the expired job.
	_, err := integrationDB.ExecContext(ctx, `UPDATE model_attribution_jobs SET lease_until=NOW()-interval '1 second',result=jsonb_set(result,'{duration_ms}','321') WHERE id=$1`, j.ID)
	require.NoError(t, err)
	require.NoError(t, r.finish(ctx, j, true))
	got, err := r.Get(ctx, j.ID)
	require.NoError(t, err)
	require.EqualValues(t, 321, got.Result.DurationMS)
	require.Equal(t, 1, got.Result.ExecutionFailureStreak)
	require.NoError(t, r.finish(ctx, j, true))
	again, err := r.Get(ctx, j.ID)
	require.NoError(t, err)
	require.Equal(t, got.Result, again.Result)
}
