//go:build unit

package admin

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/adminaccess"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestAccountHandlerModelServiceTiers(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct {
		name, id, platform, kind string
		upstreamStatus, status   int
	}{
		{"success", "7", service.PlatformOpenAI, service.AccountTypeAPIKey, 200, 200},
		{"invalid ID", "invalid", service.PlatformOpenAI, service.AccountTypeAPIKey, 200, 400},
		{"negative ID", "-1", service.PlatformOpenAI, service.AccountTypeAPIKey, 200, 400},
		{"wrong platform", "7", service.PlatformAnthropic, service.AccountTypeAPIKey, 200, 400},
		{"setup token", "7", service.PlatformOpenAI, service.AccountTypeSetupToken, 200, 400},
		{"upstream error redacted", "7", service.PlatformOpenAI, service.AccountTypeAPIKey, 502, 502},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.Config{Security: config.SecurityConfig{URLAllowlist: config.URLAllowlistConfig{Enabled: false}}}
			upstream := &syncUpstreamHTTPUpstream{resp: &http.Response{StatusCode: tc.upstreamStatus, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"models":[{"slug":"model","service_tiers":[{"id":"priority"}],"base_instructions":"PRIVATE_PROMPT"}],"error":"PRIVATE_TOKEN"}`))}}
			gateway := service.NewOpenAIGatewayService(nil, nil, nil, nil, nil, nil, nil, cfg, nil, nil, nil, nil, nil, upstream, nil, nil, nil, nil, nil, nil, nil, nil)
			accountTest := &service.AccountTestService{}
			accountTest.SetOpenAIGatewayService(gateway)
			account := service.Account{ID: 7, Platform: tc.platform, Type: tc.kind}
			require.NoError(t, json.Unmarshal([]byte(`{"api_key":"test-key","base_url":"https://upstream.example/v1"}`), &account.Credentials))
			h := &AccountHandler{adminService: &availableModelsAdminService{stubAdminService: newStubAdminService(), account: account}, accountTestService: accountTest}
			router := gin.New()
			router.GET("/accounts/:id/model-service-tiers", h.GetModelServiceTiers)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/accounts/"+tc.id+"/model-service-tiers", nil))
			require.Equal(t, tc.status, rec.Code, rec.Body.String())
			require.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
			require.NotContains(t, rec.Body.String(), "PRIVATE")
			if tc.status == http.StatusOK {
				require.JSONEq(t, `{"code":0,"message":"success","data":{"models":[{"model":"model","display_name":"model","service_tiers":[{"id":"priority"}]}]}}`, rec.Body.String())
			}
		})
	}
}

func TestScopedAdminModelServiceTiersChecksAccountScope(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct {
		name, permission, kind, platform string
		group                            int64
		status                           int
	}{
		{"authorized", "accounts.read", service.AccountTypeOAuth, service.PlatformOpenAI, 1, 503},
		{"wrong permission", "accounts.identity.read", service.AccountTypeOAuth, service.PlatformOpenAI, 1, 404},
		{"foreign group", "accounts.read", service.AccountTypeOAuth, service.PlatformOpenAI, 2, 404},
		{"wrong account type", "accounts.read", service.AccountTypeAPIKey, service.PlatformOpenAI, 1, 404},
		{"wrong platform", "accounts.read", service.AccountTypeOAuth, service.PlatformAnthropic, 1, 404},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := &AccountHandler{adminService: &scopedRefreshIdentityService{}}
			router := gin.New()
			router.Use(func(c *gin.Context) {
				policy := adminaccess.Policy{Rules: []adminaccess.Rule{{Permissions: []string{tc.permission}, GroupIDs: []int64{tc.group}, AccountTypes: []string{tc.kind}, Platforms: []string{tc.platform}}}}
				c.Request = c.Request.WithContext(adminaccess.WithPrincipal(context.Background(), &adminaccess.Principal{Policy: policy}))
			})
			router.Use(h.ScopedAdminKeyAccounts)
			router.GET("/api/v1/admin/accounts/:id/model-service-tiers", func(*gin.Context) { t.Fatal("must use scoped responder") })
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/admin/accounts/7/model-service-tiers", nil))
			require.Equal(t, tc.status, rec.Code, rec.Body.String())
			if tc.status == http.StatusServiceUnavailable {
				require.Contains(t, rec.Body.String(), "Model service tier lookup is unavailable")
				require.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
			}
		})
	}
}
