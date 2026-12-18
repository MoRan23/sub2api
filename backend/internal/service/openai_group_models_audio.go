package service

import (
	"encoding/json"
	"strings"
)

// Raw entries stay scoped to the account which returned them. A public
// descriptor is a presentation template, never an API key declaration.
type groupModelDeclarations map[int64]map[string]json.RawMessage

// A nil index asks only for the mapped descriptor name (standard catalog).
func (live groupModelDeclarations) forModel(group *Group, accounts []Account, publicID string) (string, codexModelMetadataOverride) {
	routed := codexModelRoutingAccountIDs(group, publicID)
	var descriptorTarget string
	var candidates []UpstreamModelMetadata
	var audio codexAudioDeclarations
	var disabled map[string]json.RawMessage
	for i := range accounts {
		account := &accounts[i]
		if !account.IsOpenAI() || (len(routed) > 0 && !containsInt64(routed, account.ID)) || !account.IsModelSupported(publicID) {
			continue
		}
		target := publicID
		if !openAIGroupCatalogUsesPassthroughNames(account) {
			if mapped, matched := account.ResolveMappedModel(publicID); matched && strings.TrimSpace(mapped) != "" {
				target = strings.TrimSpace(mapped)
			}
		}
		if descriptorTarget == "" {
			descriptorTarget = target
		}
		if descriptorTarget != target {
			descriptorTarget = publicID
		}
		if live == nil {
			continue
		}
		metadata, _ := account.GetUpstreamModelMetadata(target)
		source := live[account.ID]
		raw := source[publicID]
		if raw == nil {
			raw = source[target]
		}
		if raw != nil {
			var entry upstreamModelCapabilityEntry
			_ = json.Unmarshal(raw, &entry)
			metadata, _ = mergeUpstreamModelMetadata(upstreamMetadataFromCapabilityEntry(target, entry), metadata)
		}
		audio.observe(account, target, metadata.InputModalities)
		metadata.applyImageDeclaration(account, target)
		if account.IsOpenAIApiKey() && !isOfficialOpenAICodexAccount(account) {
			for _, key := range []string{"use_responses_lite", "supports_search_tool", "supports_image_detail_original"} {
				if key == "supports_search_tool" && shouldForwardOpenAIResponsesViaRawChatCompletions(account) {
					continue
				}
				declared := parseRawJSONView(raw).Get(key)
				if declared.Bool() || (!declared.Exists() && string(metadata.CodexToolCapabilities[key]) == "true") {
					continue
				}
				if disabled == nil {
					disabled = make(map[string]json.RawMessage)
				}
				disabled[key] = json.RawMessage("false")
			}
		}
		if metadata.hasCapabilities() {
			candidates = append(candidates, metadata)
		}
	}
	var result codexModelMetadataOverride
	if descriptorTarget == "" {
		descriptorTarget = publicID
	}
	if len(candidates) > 0 {
		result = intersectUpstreamModelMetadata(publicID, candidates)
	}
	// Apply defaults after intersection so unknown accounts never narrow a declaration.
	if live != nil && result.InputModalities == nil && isDeepSeekFlashCodexModel(descriptorTarget) {
		result.InputModalities = []string{"text", "image"}
	}
	result.audioInput = audio.supported && !audio.excluded && !result.inputModalitiesConflict
	result.CodexToolCapabilities = disabled
	return descriptorTarget, result
}

func applyGroupModelDeclarations(fields map[string]json.RawMessage, metadata codexModelMetadataOverride, target string) {
	for key, value := range metadata.CodexToolCapabilities {
		if string(fields[key]) == "true" {
			fields[key] = value
		}
	}
	if metadata.ContextWindow > 0 {
		fields["context_window"], _ = json.Marshal(metadata.ContextWindow)
	}
	if metadata.MaxContextWindow > 0 && (fields["max_context_window"] != nil || metadata.MaxContextWindow != metadata.ContextWindow) {
		fields["max_context_window"], _ = json.Marshal(metadata.MaxContextWindow)
	}
	if metadata.inputModalitiesConflict {
		fields["input_modalities"] = json.RawMessage(`["text"]`)
	}
	if metadata.InputModalities != nil && !metadata.inputModalitiesConflict {
		fields["input_modalities"], _ = json.Marshal(metadata.InputModalities)
	}
	if metadata.Reasoning == nil && metadata.SupportedReasoningLevels == nil && !metadata.reasoningConflict {
		return
	}
	var descriptor configuredCodexModelDescriptor
	explicitNull := string(fields["default_reasoning_level"]) == "null" && metadata.DefaultReasoningLevel == ""
	if !explicitNull && metadata.DefaultReasoningLevel == "" && len(metadata.SupportedReasoningLevels) > 0 {
		descriptor.DefaultReasoningLevel = newConfiguredCodexModelDescriptor(target).DefaultReasoningLevel
	}
	applyUpstreamModelMetadataToCodexDescriptor(&descriptor, metadata)
	if !explicitNull && descriptor.DefaultReasoningLevel == nil {
		delete(fields, "default_reasoning_level")
	}
	if !explicitNull && descriptor.DefaultReasoningLevel != nil {
		fields["default_reasoning_level"], _ = json.Marshal(*descriptor.DefaultReasoningLevel)
	}
	// Preserve vendor descriptions and extensions on every retained effort.
	var existing []json.RawMessage
	_ = json.Unmarshal(fields["supported_reasoning_levels"], &existing)
	levels := make([]json.RawMessage, 0, len(descriptor.SupportedReasoningLevels))
	for _, level := range descriptor.SupportedReasoningLevels {
		var preset json.RawMessage
		for _, item := range existing {
			if parseRawJSONView(item).Get("effort").String() == level.Effort {
				preset = item
				break
			}
		}
		if preset == nil {
			preset, _ = json.Marshal(level)
		}
		levels = append(levels, preset)
	}
	fields["supported_reasoning_levels"], _ = json.Marshal(levels)
}
