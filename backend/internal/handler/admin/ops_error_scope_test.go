package admin

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type opsErrorScopeCaptureRepo struct {
	service.OpsRepository
	filter *service.OpsErrorLogFilter
}

func (r *opsErrorScopeCaptureRepo) ListErrorLogs(_ context.Context, filter *service.OpsErrorLogFilter) (*service.OpsErrorLogList, error) {
	r.filter = filter
	return &service.OpsErrorLogList{Errors: []*service.OpsErrorLog{}, Page: filter.Page, PageSize: filter.PageSize}, nil
}

func TestOpsErrorHandlers_ListScopes(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct {
		name            string
		handler         func(*OpsHandler, *gin.Context)
		query           string
		excludeUpstream bool
		recovered       bool
	}{
		{
			name:            "request errors exclude upstream",
			handler:         (*OpsHandler).ListRequestErrors,
			excludeUpstream: true,
		},
		{
			name:            "request filters cannot restore upstream rows",
			handler:         (*OpsHandler).ListRequestErrors,
			query:           "&phase=upstream&error_owner=provider&view=all",
			excludeUpstream: true,
		},
		{
			name:    "generic history retains upstream failures",
			handler: (*OpsHandler).GetErrorLogs,
		},
		{
			name:      "upstream includes recovered provider errors",
			handler:   (*OpsHandler).ListUpstreamErrors,
			recovered: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := &opsErrorScopeCaptureRepo{}
			handler := NewOpsHandler(service.NewOpsService(repo, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil))
			recorder := httptest.NewRecorder()
			ctx, _ := gin.CreateTestContext(recorder)
			ctx.Request = httptest.NewRequest(http.MethodGet, "/errors?page=2&page_size=10"+tc.query, nil)

			tc.handler(handler, ctx)

			require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
			require.NotNil(t, repo.filter)
			require.Equal(t, tc.excludeUpstream, repo.filter.ExcludeUpstreamErrors)
			require.Equal(t, tc.recovered, repo.filter.IncludeRecoveredUpstream)
			require.Equal(t, 2, repo.filter.Page)
			require.Equal(t, 10, repo.filter.PageSize)
			if tc.recovered {
				require.Equal(t, "provider", repo.filter.Owner)
				require.Equal(t, []string{"upstream", "account_auth"}, repo.filter.ErrorPhasesAny)
			}
		})
	}
}
