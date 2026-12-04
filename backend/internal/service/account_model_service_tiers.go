package service

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
)

type AccountModelServiceTier struct {
	ID string `json:"id"`
}

type AccountModelServiceTiers struct {
	Model        string                    `json:"model"`
	DisplayName  string                    `json:"display_name"`
	ServiceTiers []AccountModelServiceTier `json:"service_tiers"`
}

type AccountModelServiceTiersResponse struct {
	Models []AccountModelServiceTiers `json:"models"`
}

func (s *AccountTestService) FetchAccountModelServiceTiers(ctx context.Context, account *Account) (*AccountModelServiceTiersResponse, error) {
	if account == nil || account.Platform != PlatformOpenAI || (!account.IsOpenAIOAuth() && !account.IsOpenAIApiKey()) {
		return nil, infraerrors.BadRequest("ACCOUNT_MODEL_SERVICE_TIERS_UNSUPPORTED", "Model service tiers require an OpenAI OAuth or API Key account")
	}
	if s == nil || s.openAIGatewayService == nil {
		return nil, infraerrors.New(http.StatusServiceUnavailable, "ACCOUNT_MODEL_SERVICE_TIERS_UNAVAILABLE", "Model service tier lookup is unavailable")
	}
	manifest, err := s.openAIGatewayService.fetchCodexModelsManifest(ctx, account, "", "", true)
	if err != nil {
		return nil, infraerrors.New(http.StatusBadGateway, "ACCOUNT_MODEL_SERVICE_TIERS_FETCH_FAILED", "Failed to query upstream model service tiers")
	}
	if manifest == nil || manifest.catalogDegraded || len(manifest.upstreamSourceBody) == 0 {
		return nil, infraerrors.New(http.StatusBadGateway, "ACCOUNT_MODEL_SERVICE_TIERS_CATALOG_UNAVAILABLE", "The upstream model catalog is unavailable")
	}
	// Only the raw source contains account capability evidence; Body may contain
	// locally completed metadata intended for client catalog compatibility.
	return parseAccountModelServiceTiers(manifest.upstreamSourceBody)
}

func parseAccountModelServiceTiers(body []byte) (*AccountModelServiceTiersResponse, error) {
	invalid := infraerrors.New(http.StatusBadGateway, "ACCOUNT_MODEL_SERVICE_TIERS_INVALID", "The upstream model service tier catalog is invalid")
	var envelope map[string]json.RawMessage
	if json.Unmarshal(body, &envelope) != nil {
		return nil, invalid
	}
	field, idField := "models", "slug"
	if _, exists := envelope[field]; !exists {
		field, idField = "data", "id"
	}
	_, entries, err := modelCatalogEntries(body, field)
	if err != nil {
		return nil, invalid
	}
	result := &AccountModelServiceTiersResponse{Models: make([]AccountModelServiceTiers, 0, len(entries))}
	modelIndexes := make(map[string]int, len(entries))
	for _, raw := range entries {
		var entry map[string]json.RawMessage
		var model, displayName string
		if json.Unmarshal(raw, &entry) != nil || json.Unmarshal(entry[idField], &model) != nil || strings.TrimSpace(model) == "" {
			return nil, invalid
		}
		model = strings.TrimSpace(model)
		if name, exists := entry["display_name"]; exists && json.Unmarshal(name, &displayName) != nil {
			return nil, invalid
		}
		if strings.TrimSpace(displayName) == "" {
			displayName = model
		}
		var rawTiers []map[string]json.RawMessage
		if tiers, exists := entry["service_tiers"]; exists && json.Unmarshal(tiers, &rawTiers) != nil {
			return nil, invalid
		}
		tiers := make([]AccountModelServiceTier, 0, len(rawTiers))
		for _, rawTier := range rawTiers {
			var id string
			if json.Unmarshal(rawTier["id"], &id) != nil || strings.TrimSpace(id) == "" {
				continue
			}
			tier := AccountModelServiceTier{ID: id}
			if !slices.Contains(tiers, tier) {
				tiers = append(tiers, tier)
			}
		}
		if index, exists := modelIndexes[model]; exists {
			// Match forced-tier checks: conflicting duplicate models cannot grant a tier.
			result.Models[index].ServiceTiers = slices.DeleteFunc(result.Models[index].ServiceTiers, func(tier AccountModelServiceTier) bool {
				return !slices.Contains(tiers, tier)
			})
			continue
		}
		modelIndexes[model] = len(result.Models)
		result.Models = append(result.Models, AccountModelServiceTiers{Model: model, DisplayName: displayName, ServiceTiers: tiers})
	}
	return result, nil
}
