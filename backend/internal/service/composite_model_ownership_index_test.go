package service

import (
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/domain"
)

type compositeOwnershipIndex map[string]CompositeModelOwnership

func buildCompositeOwnershipIndex(accounts []Account) (compositeOwnershipIndex, int64) {
	index := make(compositeOwnershipIndex)
	var size int64
	for _, account := range accounts {
		if hasEmptyEngineModelCatalog(&account) {
			continue
		}
		for model, target := range stringMappingFromRaw(account.Credentials["model_mapping"]) {
			if strings.TrimSpace(target) == "" {
				continue
			}
			value, exists := index[model]
			if !exists {
				value.TargetPlatform = account.Platform
				value.Matched = true
				size += int64(len(model)+len(account.Platform)) + 96
			} else if value.TargetPlatform != account.Platform {
				value.TargetPlatform = ""
				value.Matched = false
				value.Ambiguous = true
			}
			value.OpenAIGatewayOAuthClaimed = value.OpenAIGatewayOAuthClaimed || (account.IsOAuth() && domain.UsesOpenAIGateway(account.Platform))
			index[model] = value
		}
	}
	return index, size
}
