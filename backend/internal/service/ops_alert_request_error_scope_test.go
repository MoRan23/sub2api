//go:build unit

package service

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestOpsAlertRequestErrorRateExcludesUpstreamFailures(t *testing.T) {
	t.Parallel()
	start := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	end := start.Add(5 * time.Minute)
	groupID := int64(7)
	for _, test := range []struct {
		name          string
		overview      OpsDashboardOverview
		requestMetric float64
		wantBreached  bool
	}{
		{
			name: "upstream-only failures do not fire request alerts",
			overview: OpsDashboardOverview{
				SuccessCount: 800, ErrorCountTotal: 200, ErrorCountSLA: 200,
				RequestCountSLA: 1000, RequestErrorCount: 0, ErrorRate: 0,
				SLA: 0.8, UpstreamErrorRate: 0.2,
			},
		},
		{
			name: "request failures can still fire request alerts",
			overview: OpsDashboardOverview{
				SuccessCount: 790, ErrorCountTotal: 210, ErrorCountSLA: 210,
				RequestCountSLA: 1000, RequestErrorCount: 10, ErrorRate: 0.01,
				SLA: 0.79, UpstreamErrorRate: 0.2,
			},
			requestMetric: 1,
			wantBreached:  true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			repo := &opsAlertRequestScopeRepo{t: t, overview: &test.overview, start: start, end: end, groupID: groupID}
			evaluator := &OpsAlertEvaluatorService{opsRepo: repo}
			requestRule := &OpsAlertRule{MetricType: "error_rate", Operator: ">", Threshold: 0.5}
			requestValue, ok := evaluator.computeRuleMetric(context.Background(), requestRule, nil, start, end, PlatformOpenAI, &groupID)
			require.True(t, ok)
			require.InDelta(t, test.requestMetric, requestValue, 1e-9)
			require.Equal(t, test.wantBreached, compareMetric(requestValue, requestRule.Operator, requestRule.Threshold))

			upstreamRule := &OpsAlertRule{MetricType: "upstream_error_rate", Operator: ">", Threshold: 10}
			upstreamValue, ok := evaluator.computeRuleMetric(context.Background(), upstreamRule, nil, start, end, PlatformOpenAI, &groupID)
			require.True(t, ok)
			require.InDelta(t, 20.0, upstreamValue, 1e-9)
			require.True(t, compareMetric(upstreamValue, upstreamRule.Operator, upstreamRule.Threshold))
		})
	}
}

type opsAlertRequestScopeRepo struct {
	OpsRepository
	t          *testing.T
	overview   *OpsDashboardOverview
	start, end time.Time
	groupID    int64
}

func (r *opsAlertRequestScopeRepo) GetDashboardOverview(_ context.Context, filter *OpsDashboardFilter) (*OpsDashboardOverview, error) {
	r.t.Helper()
	require.Equal(r.t, OpsQueryModeRaw, filter.QueryMode)
	require.Equal(r.t, r.start, filter.StartTime)
	require.Equal(r.t, r.end, filter.EndTime)
	require.Equal(r.t, PlatformOpenAI, filter.Platform)
	require.Equal(r.t, &r.groupID, filter.GroupID)
	return r.overview, nil
}
