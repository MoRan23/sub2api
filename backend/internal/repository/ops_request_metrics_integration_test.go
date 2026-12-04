//go:build integration

package repository

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestOpsRequestErrorMetricsMatchDetails(t *testing.T) {
	ctx := context.Background()
	client := testEntClient(t)
	user := mustCreateUser(t, client, &service.User{})
	key := mustCreateApiKey(t, client, &service.APIKey{UserID: user.ID})
	account := mustCreateAccount(t, client, &service.Account{Name: "request-error-metrics", Platform: service.PlatformOpenAI})
	group := mustCreateGroup(t, client, &service.Group{Name: "request-error-metrics", Platform: service.PlatformOpenAI})
	start := time.Date(2020, 6, 17, 0, 30, 0, 0, time.UTC)
	end := start.Add(3 * time.Hour)
	t.Cleanup(func() {
		_, _ = integrationDB.ExecContext(ctx, "DELETE FROM ops_error_logs WHERE group_id=$1", group.ID)
		_, _ = integrationDB.ExecContext(ctx, "DELETE FROM usage_logs WHERE user_id=$1", user.ID)
		_, _ = integrationDB.ExecContext(ctx, "DELETE FROM ops_metrics_hourly WHERE bucket_start >= $1 AND bucket_start < $2", start.Truncate(time.Hour), end)
		_, _ = integrationDB.ExecContext(ctx, "DELETE FROM ops_metrics_daily WHERE bucket_date=$1", start.Format("2006-01-02"))
		_, _ = integrationDB.ExecContext(ctx, "DELETE FROM api_keys WHERE id=$1", key.ID)
		_, _ = integrationDB.ExecContext(ctx, "DELETE FROM accounts WHERE id=$1", account.ID)
		_, _ = integrationDB.ExecContext(ctx, "DELETE FROM groups WHERE id=$1", group.ID)
		_, _ = integrationDB.ExecContext(ctx, "DELETE FROM users WHERE id=$1", user.ID)
	})

	fixtures := []struct {
		name, owner, phase, errorType string
		status, upstreamStatus        int
		businessLimited, countTokens  bool
	}{
		{name: "internal", owner: "platform", phase: "internal", status: 500},
		{name: "client", owner: "client", phase: "request", status: 400},
		{name: "upstream", owner: "provider", phase: "upstream", status: 502},
		{name: "account_auth", owner: "provider", phase: "account_auth", status: 401},
		{name: "network", owner: "provider", phase: "network", status: 502},
		{name: "owner_case", owner: "Provider", phase: "upstream", status: 503},
		{name: "rate_limited", owner: "provider", phase: "upstream", status: 429},
		{name: "overloaded", owner: "provider", phase: "upstream", status: 529},
		{name: "business", owner: "client", phase: "request", status: 429, businessLimited: true},
		{name: "recovered", owner: "provider", phase: "upstream", status: 200, upstreamStatus: 503},
		{name: "cyber_stream", owner: "platform", phase: "request", status: 200, errorType: "cyber_policy"},
		{name: "probe", owner: "platform", phase: "internal", status: 500, countTokens: true},
		{name: "non_error", owner: "client", phase: "request", status: 200},
	}
	// Exercise the raw head, a complete hourly bucket, and the raw tail.
	for batch, at := range []time.Time{start.Add(time.Minute), start.Add(time.Hour), end.Add(-time.Minute)} {
		_, err := integrationDB.ExecContext(ctx, `INSERT INTO usage_logs
			(user_id,api_key_id,account_id,group_id,request_id,model,input_tokens,output_tokens,duration_ms,created_at)
			VALUES ($1,$2,$3,$4,$5,'gpt-test',100,20,1000,$6)`,
			user.ID, key.ID, account.ID, group.ID, fmt.Sprintf("request-error-%d-%d", user.ID, batch), at)
		require.NoError(t, err)
		for _, fixture := range fixtures {
			_, err = integrationDB.ExecContext(ctx, `INSERT INTO ops_error_logs
				(request_id,created_at,platform,group_id,error_owner,error_phase,error_type,status_code,upstream_status_code,is_business_limited,is_count_tokens,error_message)
				VALUES ($1,$2,'openai',$3,$4,$5,$6,$7,NULLIF($8,0),$9,$10,'request scope regression')`,
				fmt.Sprintf("request-error-%d-%d-%s", user.ID, batch, fixture.name), at, group.ID,
				fixture.owner, fixture.phase, fixture.errorType, fixture.status, fixture.upstreamStatus, fixture.businessLimited, fixture.countTokens)
			require.NoError(t, err)
		}
	}

	repo := NewOpsRepository(integrationDB).(*opsRepository)
	details, err := repo.ListErrorLogs(ctx, &service.OpsErrorLogFilter{
		StartTime: &start, EndTime: &end, Platform: service.PlatformOpenAI, GroupID: &group.ID,
		View: "errors", ExcludeUpstreamErrors: true, ExcludeCountTokens: true, PageSize: 100,
	})
	require.NoError(t, err)
	require.Equal(t, 12, details.Total)
	filter := &service.OpsDashboardFilter{StartTime: start, EndTime: end, Platform: service.PlatformOpenAI, GroupID: &group.ID}
	assertMetrics := func(mode service.OpsQueryMode) {
		t.Helper()
		filter.QueryMode = mode
		overview, err := repo.GetDashboardOverview(ctx, filter)
		require.NoError(t, err)
		require.EqualValues(t, details.Total, overview.RequestErrorCount)
		require.EqualValues(t, 3, overview.SuccessCount)
		require.EqualValues(t, 27, overview.ErrorCountTotal)
		require.EqualValues(t, 3, overview.BusinessLimitedCount)
		require.EqualValues(t, 24, overview.ErrorCountSLA)
		require.EqualValues(t, 30, overview.RequestCountTotal)
		require.EqualValues(t, 27, overview.RequestCountSLA)
		require.InDelta(t, 0.1111, overview.SLA, 1e-9)
		require.InDelta(t, 0.4444, overview.ErrorRate, 1e-9)
		require.EqualValues(t, 12, overview.UpstreamErrorCountExcl429529)
		require.EqualValues(t, 3, overview.Upstream429Count)
		require.EqualValues(t, 3, overview.Upstream529Count)
		require.InDelta(t, 0.4444, overview.UpstreamErrorRate, 1e-9)
		require.EqualValues(t, 360, overview.TokenConsumed)

		trend, err := repo.GetErrorTrend(ctx, filter, 3600)
		require.NoError(t, err)
		var requestErrors, allErrors, slaErrors, upstreamErrors int64
		for _, point := range trend.Points {
			requestErrors += point.RequestErrorCount
			allErrors += point.ErrorCountTotal
			slaErrors += point.ErrorCountSLA
			upstreamErrors += point.UpstreamErrorCountExcl429529
		}
		require.Equal(t, overview.RequestErrorCount, requestErrors)
		require.Equal(t, overview.ErrorCountTotal, allErrors)
		require.Equal(t, overview.ErrorCountSLA, slaErrors)
		require.Equal(t, overview.UpstreamErrorCountExcl429529, upstreamErrors)

		distribution, err := repo.GetErrorDistribution(ctx, filter)
		require.NoError(t, err)
		require.EqualValues(t, 15, distribution.Total)
		var distributionRequestErrors, distributionLimited int64
		requestErrorsByStatus := make(map[int]int64, len(distribution.Items))
		for _, item := range distribution.Items {
			distributionRequestErrors += item.SLA
			distributionLimited += item.BusinessLimited
			requestErrorsByStatus[item.StatusCode] = item.SLA
		}
		require.Equal(t, overview.RequestErrorCount, distributionRequestErrors)
		require.Equal(t, overview.BusinessLimitedCount, distributionLimited)
		require.Equal(t, map[int]int64{200: 3, 400: 3, 429: 0, 500: 3, 502: 3}, requestErrorsByStatus)
	}
	assertMetrics(service.OpsQueryModeRaw)
	assertMetrics(service.OpsQueryModeAuto)
	require.NoError(t, repo.UpsertHourlyMetrics(ctx, start.Truncate(time.Hour), end.Add(time.Hour).Truncate(time.Hour)))
	assertMetrics(service.OpsQueryModePreagg)
	assertMetrics(service.OpsQueryModeAuto)
	require.NoError(t, repo.UpsertDailyMetrics(ctx, start.Truncate(24*time.Hour), start.Truncate(24*time.Hour).Add(24*time.Hour)))
	var dailyRequestErrors, dailySLAErrors int64
	require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT request_error_count,error_count_sla FROM ops_metrics_daily WHERE bucket_date=$1 AND platform='openai' AND group_id=$2`,
		start.Format("2006-01-02"), group.ID).Scan(&dailyRequestErrors, &dailySLAErrors))
	require.EqualValues(t, 12, dailyRequestErrors)
	require.EqualValues(t, 24, dailySLAErrors)

	// A window containing only upstream errors must not recreate request errors
	// through a raw head/tail, hourly aggregation, or an automatic query fallback.
	_, err = integrationDB.ExecContext(ctx, `DELETE FROM ops_error_logs WHERE group_id=$1 AND NOT
		(LOWER(error_owner)='provider' AND error_phase IN ('upstream','account_auth'))`, group.ID)
	require.NoError(t, err)
	require.NoError(t, repo.UpsertHourlyMetrics(ctx, start.Truncate(time.Hour), end.Add(time.Hour).Truncate(time.Hour)))
	for _, mode := range []service.OpsQueryMode{service.OpsQueryModeRaw, service.OpsQueryModePreagg, service.OpsQueryModeAuto} {
		filter.QueryMode = mode
		overview, err := repo.GetDashboardOverview(ctx, filter)
		require.NoError(t, err)
		require.Zero(t, overview.RequestErrorCount)
		require.Zero(t, overview.ErrorRate)
		require.Positive(t, overview.ErrorCountSLA)
		require.Positive(t, overview.UpstreamErrorRate)
		distribution, err := repo.GetErrorDistribution(ctx, filter)
		require.NoError(t, err)
		require.Zero(t, distribution.Total)
		require.Empty(t, distribution.Items)
	}
}
