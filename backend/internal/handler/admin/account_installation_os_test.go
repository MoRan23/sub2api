package admin

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type osInstallationAdminStub struct {
	stubAdminService
	selectedOS string
	profiles   *service.OpenAIOAuthOSProfiles
}

func (s *osInstallationAdminStub) RegenerateOpenAIInstallationIDForOS(_ context.Context, _ int64, osFamily string) (*service.OpenAIOAuthOSProfiles, error) {
	s.selectedOS = osFamily
	return s.profiles, nil
}

func TestRegenerateInstallationIDSelectsOneOSAndReturnsProfiles(t *testing.T) {
	gin.SetMode(gin.TestMode)
	service.SetCodexCanonicalUserAgentResolver(func() string {
		return "codex-tui/0.174.0 (Ubuntu 24.4.0; x86_64) xterm-256color"
	})
	t.Cleanup(func() { service.SetCodexCanonicalUserAgentResolver(nil) })
	profiles := &service.OpenAIOAuthOSProfiles{DefaultOS: "macos", Profiles: map[string]service.OpenAIOAuthOSProfile{
		"macos": {
			OSFamily: "macos", InstallationID: "11111111-2222-4333-8444-555555555555",
			UserAgent:     "codex-tui/0.170.0 (Mac OS 26.6.2; arm64) iTerm.app/3.7.0",
			SyncSessionID: "019141aa-1111-7000-8000-000000000001",
		},
	}}
	before := service.CloneOpenAIOAuthOSProfiles(profiles)
	for _, test := range []struct {
		name, body, selectedOS, installationID string
	}{
		{"explicit OS", `{"os":"macos"}`, "macos", profiles.Profiles["macos"].InstallationID},
		{"legacy default OS", `{}`, "", "00000000-0000-4000-8000-000000000000"},
	} {
		t.Run(test.name, func(t *testing.T) {
			admin := &osInstallationAdminStub{
				profiles: profiles,
				stubAdminService: stubAdminService{getAccountResult: &service.Account{
					ID: 71, Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth, OpenAIOAuthOSProfiles: profiles,
				}},
			}
			router := gin.New()
			router.POST("/accounts/:id/installation-id/regenerate", (&AccountHandler{adminService: admin}).RegenerateInstallationID)
			response := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodPost, "/accounts/71/installation-id/regenerate", strings.NewReader(test.body))
			request.Header.Set("Content-Type", "application/json")
			router.ServeHTTP(response, request)
			require.Equal(t, http.StatusOK, response.Code)
			require.Equal(t, test.selectedOS, admin.selectedOS)
			var payload struct {
				Data struct {
					OS             string                         `json:"os"`
					InstallationID string                         `json:"installation_id"`
					Profiles       *service.OpenAIOAuthOSProfiles `json:"openai_oauth_os_profiles"`
				} `json:"data"`
			}
			require.NoError(t, json.Unmarshal(response.Body.Bytes(), &payload))
			require.Equal(t, "macos", payload.Data.OS)
			require.Equal(t, test.installationID, payload.Data.InstallationID)
			projected := payload.Data.Profiles.Profiles["macos"]
			require.Equal(t, "codex-tui/0.174.0 (Mac OS 26.6.2; arm64) iTerm.app/3.7.0 (codex-tui; 0.174.0)", projected.UserAgent)
			projected.UserAgent = profiles.Profiles["macos"].UserAgent
			require.Equal(t, profiles.Profiles["macos"], projected)
			require.Equal(t, before, profiles)
		})
	}
}

func TestRegenerateInstallationIDRejectsUnknownOSAndKeepsLegacyEmptyBody(t *testing.T) {
	gin.SetMode(gin.TestMode)
	admin := &osInstallationAdminStub{}
	router := gin.New()
	router.POST("/accounts/:id/installation-id/regenerate", (&AccountHandler{adminService: admin}).RegenerateInstallationID)
	for _, body := range []string{`{"os":"android"}`, `{"os":""}`, `{`} {
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/accounts/71/installation-id/regenerate", strings.NewReader(body)))
		require.Equal(t, http.StatusBadRequest, response.Code, body)
	}
	require.Empty(t, admin.selectedOS)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/accounts/71/installation-id/regenerate", nil))
	require.Equal(t, http.StatusOK, response.Code)
	require.Contains(t, response.Body.String(), "00000000-0000-4000-8000-000000000000")
}
