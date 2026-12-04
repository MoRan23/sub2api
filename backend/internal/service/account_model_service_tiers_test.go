package service

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/stretchr/testify/require"
)

func TestParseAccountModelServiceTiers(t *testing.T) {
	for _, tc := range []struct{ name, body, want string }{
		{"manifest", `{"models":[{"slug":"gpt-6-astra","display_name":"Astra","service_tiers":[{"id":"default"},{"id":"priority"},{"id":"ultrafast"},{"id":"priority"}],"base_instructions":"PRIVATE"}]}`, `{"models":[{"model":"gpt-6-astra","display_name":"Astra","service_tiers":[{"id":"default"},{"id":"priority"},{"id":"ultrafast"}]}]}`},
		{"model list", `{"data":[{"id":"custom-model","service_tiers":[{"id":"provider-tier"}]}]}`, `{"models":[{"model":"custom-model","display_name":"custom-model","service_tiers":[{"id":"provider-tier"}]}]}`},
		{"undeclared", `{"models":[{"slug":"a"},{"slug":"b","service_tiers":null},{"slug":"c","service_tiers":[]}]}`, `{"models":[{"model":"a","display_name":"a","service_tiers":[]},{"model":"b","display_name":"b","service_tiers":[]},{"model":"c","display_name":"c","service_tiers":[]}]}`},
		{"exact keys", `{"models":[{"slug":"a","SERVICE_TIERS":[{"id":"ultrafast"}]},{"slug":"b","service_tiers":[{"ID":"ultrafast"}]}]}`, `{"models":[{"model":"a","display_name":"a","service_tiers":[]},{"model":"b","display_name":"b","service_tiers":[]}]}`},
		{"conflicting duplicates", `{"models":[{"slug":"a","service_tiers":[{"id":"priority"},{"id":"ultrafast"}]},{"slug":"a","service_tiers":[{"id":"priority"}]}]}`, `{"models":[{"model":"a","display_name":"a","service_tiers":[{"id":"priority"}]}]}`},
		{"empty", `{"models":[]}`, `{"models":[]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, err := parseAccountModelServiceTiers([]byte(tc.body))
			require.NoError(t, err)
			body, err := json.Marshal(result)
			require.NoError(t, err)
			require.JSONEq(t, tc.want, string(body))
		})
	}
	for _, body := range []string{`{`, `null`, `{"models":null}`, `{"models":[{}]}`, `{"models":[{"slug":7}]}`, `{"models":[{"slug":"a","service_tiers":"ultrafast"}]}`} {
		_, err := parseAccountModelServiceTiers([]byte(body))
		require.Equal(t, http.StatusBadGateway, infraerrors.Code(err), body)
	}
}

func TestAccountModelServiceTiersUsesRawCachedCatalog(t *testing.T) {
	gateway, calls := tierCatalogService(`{"models":[{"slug":"gpt-6-astra"}]}`, make(http.Header))
	svc := &AccountTestService{openAIGatewayService: gateway}
	account := newCodexModelsAPIKeyTestAccount("https://upstream.example/v1")
	_, err := gateway.FetchCodexModelsManifest(context.Background(), account, "", "")
	require.NoError(t, err)
	gateway.openAIModelsCache.mu.Lock()
	for key, entry := range gateway.openAIModelsCache.entries {
		manifest := *entry.manifest
		manifest.Body = []byte(`{"models":[{"slug":"gpt-6-astra","service_tiers":[{"id":"ultrafast"}],"base_instructions":"PRIVATE"}]}`)
		entry.manifest = &manifest
		gateway.openAIModelsCache.entries[key] = entry
	}
	gateway.openAIModelsCache.mu.Unlock()
	result, err := svc.FetchAccountModelServiceTiers(context.Background(), account)
	require.NoError(t, err)
	require.Equal(t, []AccountModelServiceTiers{{Model: "gpt-6-astra", DisplayName: "gpt-6-astra", ServiceTiers: []AccountModelServiceTier{}}}, result.Models)
	require.EqualValues(t, 1, calls.Load())

	for _, missingSource := range []bool{false, true} {
		gateway.openAIModelsCache.mu.Lock()
		for key, entry := range gateway.openAIModelsCache.entries {
			manifest := *entry.manifest
			manifest.catalogDegraded = !missingSource
			if missingSource {
				manifest.upstreamSourceBody = nil
			}
			entry.manifest = &manifest
			gateway.openAIModelsCache.entries[key] = entry
		}
		gateway.openAIModelsCache.mu.Unlock()
		_, err := svc.FetchAccountModelServiceTiers(context.Background(), account)
		require.Equal(t, http.StatusBadGateway, infraerrors.Code(err))
	}
}
