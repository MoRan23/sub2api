//go:build integration

package repository

import (
	"context"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func attributionExcludeGroups(t *testing.T, r *attributionRepository, ids ...int64) {
	t.Helper()
	c, err := r.Config(context.Background())
	require.NoError(t, err)
	c.ExcludedGroupIDs = append([]int64{}, ids...)
	_, err = r.SaveConfig(context.Background(), c)
	require.NoError(t, err)
}

func requireAttributionExcludedResult(t *testing.T, job *service.AttributionJob, status string) {
	t.Helper()
	require.Equal(t, status, job.Status)
	require.Equal(t, "record_only", job.Result.Action)
	require.Equal(t, "automatic_changes_excluded", job.Reason)
	require.Zero(t, job.Result.PassStreak)
	require.Empty(t, job.Result.AppliedTier)
	require.Nil(t, job.Result.GroupsBefore)
	require.Nil(t, job.Result.GroupsAfter)
	require.Nil(t, job.Result.SchedulingBefore)
	require.Nil(t, job.Result.SchedulingAfter)
	require.Empty(t, job.Result.Before)
	require.Empty(t, job.Result.After)
}

func TestAttributionExcludedGroupsPeriodicRecordsOnly(t *testing.T) {
	ctx := context.Background()
	_, accounts, account, primary := qqFixture(t)
	r := &attributionRepository{db: integrationDB}
	protected := attributionActionGroup(t, "protected-secondary")
	target := attributionActionGroup(t, "protected-action-target")
	require.NoError(t, accounts.BindGroups(ctx, account.ID, []int64{primary, protected}))
	c := attributionSetActions(t, r, []int64{target}, []int64{target})
	c.GroupPriority = []int64{primary, protected}
	c.ExcludedGroupIDs = []int64{protected}
	_, err := r.SaveConfig(ctx, c)
	require.NoError(t, err)
	_, err = integrationDB.ExecContext(ctx, `DELETE FROM scheduler_outbox WHERE account_id=$1`, account.ID)
	require.NoError(t, err)
	var callbacks int
	r.SetAccountChangedCallback(func(context.Context, int64) { callbacks++ })
	_, originalRevision, originalPause := attributionSchedulingState(t, account.ID)

	for _, status := range []string{"mismatch", "passed", "passed"} {
		_, err = integrationDB.ExecContext(ctx, `UPDATE model_attribution_state SET next_due_at=NOW()-interval '1 minute' WHERE account_id=$1`, account.ID)
		require.NoError(t, err)
		jobs, err := r.Enqueue(ctx, nil, false)
		require.NoError(t, err)
		require.Len(t, jobs, 1, "protected accounts must remain in the periodic queue")
		require.Equal(t, "scheduled", jobs[0].Source)
		require.Equal(t, primary, jobs[0].Snapshot.GroupID, "a lower-priority protected membership still wins over automatic actions")
		require.True(t, jobs[0].Snapshot.AutomaticChangesExcluded)
		job, err := r.Claim(ctx)
		require.NoError(t, err)
		require.NotNil(t, job)
		require.Equal(t, jobs[0].ID, job.ID)
		job.Status = status
		attributionSuccessfulProbeEvidence(job, "")
		job.Result.Analysis = &service.AttributionAnalysis{Prediction: "observed-model"}
		require.NoError(t, r.Finish(ctx, job))
		saved, err := r.Get(ctx, job.ID)
		require.NoError(t, err)
		requireAttributionExcludedResult(t, saved, status)
		require.Equal(t, "observed-model", saved.Result.Analysis.Prediction)
		require.Equal(t, 3, saved.Result.CompletedProbes)
	}

	require.Equal(t, account.Credentials["model_mapping"], attributionMapping(t, accounts, account.ID))
	attributionAssertGroups(t, accounts, account.ID, primary, protected)
	schedulable, revision, pause := attributionSchedulingState(t, account.ID)
	require.True(t, schedulable)
	require.Equal(t, originalRevision, revision)
	require.Equal(t, originalPause, pause)
	var verdict string
	var streak, outbox int
	require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT verdict,pass_streak FROM model_attribution_state WHERE account_id=$1`, account.ID).Scan(&verdict, &streak))
	require.Empty(t, verdict, "recording diagnostics must not consume first-result initialization")
	require.Zero(t, streak)
	require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT count(*) FROM scheduler_outbox WHERE account_id=$1`, account.ID).Scan(&outbox))
	require.Zero(t, outbox)
	require.Zero(t, callbacks)
	require.Zero(t, qqCountKind(t, "attribution_changed"))
	require.Equal(t, 1, qqCountKind(t, "attribution_mismatch"), "real detection alerts remain available")

	attributionExcludeGroups(t, r)
	firstApplicable := attributionRun(t, r, account.ID, "passed")
	require.Equal(t, "high", firstApplicable.Result.Action)
	require.Equal(t, 1, firstApplicable.Result.PassStreak)
	attributionAssertGroups(t, accounts, account.ID, target)
	require.Equal(t, 1, callbacks)
}

func TestAttributionExcludedGroupsPreserveScheduling(t *testing.T) {
	for _, initiallyPaused := range []bool{false, true} {
		t.Run(map[bool]string{false: "keep_enabled", true: "keep_owned_pause"}[initiallyPaused], func(t *testing.T) {
			ctx := context.Background()
			r, accounts, account := attributionFixture(t)
			group := attributionActionGroup(t, "protected-scheduling")
			require.NoError(t, accounts.BindGroups(ctx, account.ID, []int64{group}))
			attributionSetScheduleMode(t, account.ID, true)
			if initiallyPaused {
				require.Equal(t, "schedule_paused", attributionRun(t, r, account.ID, "mismatch").Result.Action)
				require.Equal(t, 1, attributionRun(t, r, account.ID, "passed").Result.PassStreak)
			}
			before, revision, pause := attributionSchedulingState(t, account.ID)
			attributionExcludeGroups(t, r, group)
			var callbacks, initialOutbox, afterOutbox int
			r.SetAccountChangedCallback(func(context.Context, int64) { callbacks++ })
			require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT count(*) FROM scheduler_outbox WHERE account_id=$1`, account.ID).Scan(&initialOutbox))
			for _, status := range []string{"mismatch", "passed", "passed"} {
				requireAttributionExcludedResult(t, attributionRun(t, r, account.ID, status), status)
			}
			after, currentRevision, currentPause := attributionSchedulingState(t, account.ID)
			require.Equal(t, before, after)
			require.Equal(t, revision, currentRevision)
			require.Equal(t, pause, currentPause)
			require.Equal(t, account.Credentials["model_mapping"], attributionMapping(t, accounts, account.ID))
			attributionAssertGroups(t, accounts, account.ID, group)
			require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT count(*) FROM scheduler_outbox WHERE account_id=$1`, account.ID).Scan(&afterOutbox))
			require.Equal(t, initialOutbox, afterOutbox)
			require.Zero(t, callbacks)

			attributionExcludeGroups(t, r)
			if initiallyPaused {
				require.Equal(t, "awaiting_confirmation", attributionRun(t, r, account.ID, "passed").Result.Action)
				require.Equal(t, "schedule_resumed", attributionRun(t, r, account.ID, "passed").Result.Action)
				return
			}
			require.Equal(t, "schedule_paused", attributionRun(t, r, account.ID, "mismatch").Result.Action)
		})
	}
}

func TestAttributionExcludedGroupsChangesDuringJob(t *testing.T) {
	for _, test := range []struct{ phase, change string }{
		{"queued", "add_config"},
		{"running", "add_config"},
		{"running", "add_membership"},
		{"retry_wait", "remove_config"},
		{"queued", "remove_membership"},
	} {
		t.Run(test.phase+"/"+test.change, func(t *testing.T) {
			phase, change := test.phase, test.change
			ctx := context.Background()
			r, accounts, account := attributionFixture(t)
			group := attributionActionGroup(t, "protected-during-job")
			if change != "add_membership" {
				require.NoError(t, accounts.BindGroups(ctx, account.ID, []int64{group}))
			}
			if change != "add_config" {
				attributionExcludeGroups(t, r, group)
			}
			initiallyExcluded := change == "remove_config" || change == "remove_membership"
			jobs, err := r.Enqueue(ctx, []int64{account.ID}, true)
			require.NoError(t, err)
			require.Len(t, jobs, 1)
			job := jobs[0]
			require.Equal(t, initiallyExcluded, job.Snapshot.AutomaticChangesExcluded)
			if phase != "queued" {
				job, err = r.Claim(ctx)
				require.NoError(t, err)
				require.NotNil(t, job)
			}
			if phase == "retry_wait" {
				job.Checkpoint = attributionRetryCheckpoint()
				ok, err := r.DeferRetry(ctx, job, time.Now().Add(-time.Second))
				require.NoError(t, err)
				require.True(t, ok)
			}
			switch change {
			case "add_config":
				attributionExcludeGroups(t, r, group)
			case "remove_config":
				attributionExcludeGroups(t, r)
			case "add_membership":
				require.NoError(t, accounts.BindGroups(ctx, account.ID, []int64{group}))
			case "remove_membership":
				require.NoError(t, accounts.BindGroups(ctx, account.ID, []int64{}))
			}
			if phase != "running" {
				r = &attributionRepository{db: integrationDB}
				job, err = r.Claim(ctx)
				require.NoError(t, err)
				require.NotNil(t, job)
			}
			valid, err := r.Validate(ctx, job)
			require.NoError(t, err)
			require.True(t, valid, "protection changes must not interrupt inference")
			require.Equal(t, initiallyExcluded, job.Snapshot.AutomaticChangesExcluded)
			job.Status = "passed"
			attributionSuccessfulProbeEvidence(job, "")
			require.NoError(t, r.Finish(ctx, job))
			requireAttributionExcludedResult(t, job, "passed")
			require.Equal(t, account.Credentials["model_mapping"], attributionMapping(t, accounts, account.ID))
			if initiallyExcluded {
				require.Equal(t, "high", attributionRun(t, r, account.ID, "passed").Result.Action, "only a new unprotected job may apply its result")
			}
		})
	}
}

func TestAttributionExcludedGroupsAPIKeyAuthorization(t *testing.T) {
	for _, test := range []struct {
		name                 string
		manual, changeAPIKey bool
	}{{"manual", true, false}, {"scheduled", false, false}, {"authorization_changed", true, true}} {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			r, accounts, oauth := attributionFixture(t)
			require.NoError(t, accounts.SetSchedulable(ctx, oauth.ID, false))
			account := attributionAPIKeyAccount(t, accounts)
			attributionSetAutomatic(t, account.ID, true)
			group := attributionActionGroup(t, "protected-api-key")
			require.NoError(t, accounts.BindGroups(ctx, account.ID, []int64{group}))
			attributionExcludeGroups(t, r, group)
			jobs, err := r.Enqueue(ctx, []int64{account.ID}, test.manual)
			require.NoError(t, err)
			require.Len(t, jobs, 1)
			require.Equal(t, map[bool]string{true: "manual", false: "scheduled"}[test.manual], jobs[0].Source)
			job, err := r.Claim(ctx)
			require.NoError(t, err)
			require.NotNil(t, job)
			require.Equal(t, jobs[0].ID, job.ID)
			if test.changeAPIKey {
				_, err = integrationDB.ExecContext(ctx, `UPDATE accounts SET credentials=jsonb_set(credentials,'{api_key}','"changed-api-key"'::jsonb) WHERE id=$1`, account.ID)
				require.NoError(t, err)
			}
			job.Status = "passed"
			attributionSuccessfulProbeEvidence(job, "")
			require.NoError(t, r.Finish(ctx, job))
			require.Equal(t, account.Credentials["model_mapping"], attributionMapping(t, accounts, account.ID))
			attributionAssertGroups(t, accounts, account.ID, group)
			if test.changeAPIKey {
				require.Equal(t, "failed", job.Status)
				require.Equal(t, "authorization_changed", job.Reason)
				return
			}
			requireAttributionExcludedResult(t, job, "passed")
		})
	}
}

func TestAttributionExcludedGroupsConfigRoundTripAndValidation(t *testing.T) {
	ctx := context.Background()
	r, _, _ := attributionFixture(t)
	group := attributionActionGroup(t, "protected-config")
	attributionExcludeGroups(t, r, group)
	c, err := r.Config(ctx)
	require.NoError(t, err)
	require.Equal(t, []int64{group}, c.ExcludedGroupIDs)
	_, err = integrationDB.ExecContext(ctx, `UPDATE groups SET deleted_at=NOW() WHERE id=$1`, group)
	require.NoError(t, err)
	_, err = r.SaveConfig(ctx, c)
	require.ErrorIs(t, err, service.ErrAttributionInvalid)
	c.ExcludedGroupIDs = []int64{9223372036854775807}
	_, err = r.SaveConfig(ctx, c)
	require.ErrorIs(t, err, service.ErrAttributionInvalid)
}
