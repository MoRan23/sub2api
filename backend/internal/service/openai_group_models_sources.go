package service

import (
	"encoding/json"
	"strings"
)

type openAIGroupSourceDescriptor struct {
	modelID string
	raw     json.RawMessage
	fields  map[string]json.RawMessage
}

// Each descriptor stays scoped to a public name authorized by its own source.
// A model available through another account must not borrow a disallowed entry.
func indexAutomaticOpenAIGroupSources(group *Group, sources []pinnedOpenAIModelsResult, audio map[int64]map[string]bool) ([]string, map[string]openAIGroupSourceDescriptor, map[string]json.RawMessage, error) {
	if len(sources) == 0 {
		return nil, nil, nil, nil
	}
	var ids []string
	descriptors := make(map[string]openAIGroupSourceDescriptor)
	standard := make(map[string]json.RawMessage)
	for _, source := range sources {
		raw := source.response.upstreamSourceBody
		_, native, err := modelCatalogEntries(raw, "models")
		complete := err == nil
		if !complete {
			_, native, err = modelCatalogEntries(raw, "data")
		}
		if err != nil {
			return nil, nil, nil, err
		}
		byID := make(map[string]openAIGroupSourceDescriptor, len(native))
		audio[source.account.ID] = make(map[string]bool)
		for _, entry := range native {
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(entry, &fields); err != nil {
				return nil, nil, nil, err
			}
			idField := "id"
			if complete {
				idField = "slug"
			}
			var id string
			if json.Unmarshal(fields[idField], &id) != nil || strings.TrimSpace(id) == "" {
				continue
			}
			id = strings.TrimSpace(id)
			if _, exists := byID[id]; exists {
				continue
			}
			if supported, declared := catalogModelAudioDeclaration(entry); declared {
				audio[source.account.ID][id] = supported
			}
			if complete {
				byID[id] = openAIGroupSourceDescriptor{modelID: id, raw: entry}
				continue
			}
			for _, key := range []string{"id", "object", "created", "owned_by", "slug"} {
				delete(fields, key)
			}
			if len(fields) > 0 {
				byID[id] = openAIGroupSourceDescriptor{modelID: id, fields: fields}
			}
		}
		_, authorized, err := modelCatalogEntries(source.response.Body, "data")
		if err != nil {
			return nil, nil, nil, err
		}
		for _, entry := range authorized {
			var name struct {
				ID string `json:"id"`
			}
			if json.Unmarshal(entry, &name) != nil || !openAIGroupCatalogCanRoute(group, []Account{*source.account}, name.ID) {
				continue
			}
			if _, exists := standard[name.ID]; !exists {
				ids = append(ids, name.ID)
				standard[name.ID] = entry
			}
			target := openAIGroupCatalogMetadataTarget(group, []Account{*source.account}, name.ID)
			descriptor, exists := byID[name.ID]
			if !exists {
				descriptor, exists = byID[target]
			}
			if !exists {
				continue
			}
			previous, selected := descriptors[name.ID]
			if !selected || (previous.modelID != name.ID && descriptor.modelID == name.ID) {
				descriptors[name.ID] = descriptor
			}
		}
	}
	return ids, descriptors, standard, nil
}
