package service

import (
	"bytes"
	"encoding/json"
	"net/url"
	"slices"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/tidwall/gjson"
)

var codexToolCapabilityFields = []string{
	"service_tiers",
	"supports_image_detail_original",
	"supports_search_tool", "web_search_provider", "apply_patch_tool_type", "comp_hash", "tool_mode", "use_responses_lite",
	"multi_agent_reasoning_effort", "multi_agent_version", "multi_agent_tools_in_code_mode",
}

func applyCodexToolCapabilities(dst, src map[string]json.RawMessage, overwrite bool) bool {
	changed := false
	for _, field := range codexToolCapabilityFields {
		value := bytes.TrimSpace(src[field])
		if len(value) == 0 {
			continue
		}
		if field == "service_tiers" && bytes.Equal(value, []byte("null")) {
			value = []byte("[]")
		}
		// These Codex fields are nullable booleans or strings, never arbitrary objects.
		if !bytes.Equal(value, []byte("null")) {
			switch field {
			case "service_tiers":
				var tiers []configuredCodexServiceTier
				if json.Unmarshal(value, &tiers) != nil {
					continue
				}
			case "supports_search_tool", "supports_image_detail_original", "use_responses_lite", "multi_agent_tools_in_code_mode":
				if !bytes.Equal(value, []byte("true")) && !bytes.Equal(value, []byte("false")) {
					continue
				}
			default:
				var text string
				if json.Unmarshal(value, &text) != nil {
					continue
				}
			}
		}
		current, exists := dst[field]
		if (exists && !overwrite) || bytes.Equal(current, value) {
			continue
		}
		dst[field] = append(json.RawMessage(nil), value...)
		changed = true
	}
	return changed
}

func accountCodexToolCapabilities(account *Account, modelID string) map[string]json.RawMessage {
	capabilities := make(map[string]json.RawMessage)
	if account == nil {
		return capabilities
	}
	if metadata, ok := account.GetUpstreamModelMetadata(modelID); ok {
		applyCodexToolCapabilities(capabilities, metadata.CodexToolCapabilities, true)
	}
	if account.IsOpenAI() && shouldForwardOpenAIResponsesViaRawChatCompletions(account) {
		// This bridge implements client-side tool discovery, even without a native manifest.
		applyCodexToolCapabilities(capabilities, map[string]json.RawMessage{"supports_search_tool": json.RawMessage("true")}, false)
	}
	// The bundled official GPT-6 catalog verifies these values. API-key routes
	// use standard Responses, not the ChatGPT-only Responses Lite wire.
	baseURL := strings.TrimSpace(account.GetCredential("base_url"))
	if baseURL == "" {
		baseURL = account.GetOpenAIBaseURL()
	}
	parsed, err := url.Parse(baseURL)
	official := err == nil && (strings.EqualFold(parsed.Hostname(), "api.openai.com") ||
		(account.IsOpenAIOAuth() && strings.EqualFold(parsed.Hostname(), "chatgpt.com")))
	if account.IsOpenAI() && isOpenAIGPT6Model(modelID) && official {
		defaults := map[string]json.RawMessage{
			"supports_search_tool":  json.RawMessage("true"),
			"apply_patch_tool_type": json.RawMessage(`"freeform"`),
			"comp_hash":             json.RawMessage(`"3000"`),
			"tool_mode":             json.RawMessage("null"),
			"use_responses_lite":    json.RawMessage("false"),
		}
		if account.IsOpenAIOAuth() {
			defaults["tool_mode"] = json.RawMessage(`"code_mode_only"`)
			defaults["use_responses_lite"] = json.RawMessage("true")
		}
		applyCodexToolCapabilities(capabilities, defaults, false)
	}
	if account.IsOpenAIApiKey() {
		if !official && capabilities["supports_image_detail_original"] == nil && bundledCodexModelDefault(modelID) != nil {
			capabilities["supports_image_detail_original"] = json.RawMessage("false")
		}
		target := modelID
		if isOpenAIGPT6Model(target) {
			target = normalizeKnownOpenAICodexModel(target)
		}
		_, disabled := apiKeyCodexModelsWithoutResponsesLite[target]
		if disabled {
			capabilities["use_responses_lite"] = json.RawMessage("false")
		}
	}
	// API Astra publicly supports Ultrafast. OAuth must advertise it in its
	// account manifest; a subscription label alone does not grant the capability.
	if account.IsOpenAIApiKey() && isOfficialOpenAIModelsBaseURL(baseURL) && isOpenAIGPT6AstraModel(modelID) {
		tiers := configuredCodexServiceTiersForModel(modelID)
		tiers = append(tiers, configuredCodexServiceTier{ID: OpenAIFastTierUltrafast, Name: "Ultrafast", Description: "Lowest latency; 6x Standard token pricing."})
		encoded, err := json.Marshal(tiers)
		if err != nil {
			panic(err)
		}
		applyCodexToolCapabilities(capabilities, map[string]json.RawMessage{"service_tiers": encoded}, false)
	}
	return capabilities
}

// codexModelRoutingAccountIDs 返回分组显式为该公开别名声明的账号集合。
//
// 返回非空表示运营者已经用 model_routing 指明“这个别名由这些账号服务”，此时别名的
// 归属不再是需要推断的未知量：能力声明只看这些账号，且不再因为它们映射到不同上游而
// 判定为冲突。返回空表示没有相关规则，保持原有的全量推断与失败即关闭行为。
func codexModelRoutingAccountIDs(group *Group, modelID string) []int64 {
	if group == nil {
		return nil
	}
	return group.GetRoutingAccountIDs(strings.TrimSpace(modelID))
}

func codexAccountServesPlatformModel(account *Account, platform, modelID string) bool {
	return account.Platform == platform ||
		(account.Platform == PlatformAntigravity && mixedListingAccountAllowed(platform, account) &&
			mixedListingModelAllowed(platform, modelID))
}

func groupCodexModelMetadata(
	platform string,
	modelID string,
	accounts []Account,
	group *Group,
	compositeRoutes []CompositeModelRoute,
	compositeRoutesAvailable bool,
) (codexModelMetadataOverride, bool) {
	modelID = strings.TrimSpace(modelID)
	if modelID == "" {
		return codexModelMetadataOverride{}, false
	}
	// 显式路由规则本身与平台无关，先取出来供后续两处判定共用。
	routedAccountIDs := codexModelRoutingAccountIDs(group, modelID)
	routed := len(routedAccountIDs) > 0
	upstreamModel := modelID
	if platform == PlatformComposite {
		var resolved bool
		platform, upstreamModel, resolved = resolveCodexCompositeModelTarget(
			modelID,
			accounts,
			compositeRoutes,
			compositeRoutesAvailable,
		)
		if !resolved {
			if !routed && codexExplicitModelTargetsConflict(accounts, modelID) {
				return codexModelMetadataOverride{
					reasoningConflict:       true,
					inputModalitiesConflict: true,
				}, true
			}
			return codexModelMetadataOverride{}, false
		}
	}
	if !isConcreteRequestPlatform(platform) {
		return codexModelMetadataOverride{}, false
	}

	explicitClaims := false
	if upstreamModel == modelID {
		for i := range accounts {
			account := &accounts[i]
			if routed && !containsInt64(routedAccountIDs, account.ID) {
				continue
			}
			if codexAccountServesPlatformModel(account, platform, modelID) && codexExplicitModelMappingClaims(*account, modelID) {
				explicitClaims = true
				break
			}
		}
	}
	// 别名已被显式路由声明时，"多个账号映射到不同上游"是故障转移的正常写法，不是歧义，
	// 因此不再失败即关闭；能力回落到与单账号无快照时相同的按名推导。
	explicitTargetsConflict := explicitClaims && !routed &&
		codexExplicitModelTargetsConflictForPlatform(accounts, platform, modelID)
	publicAlias := upstreamModel != modelID
	candidates := make([]UpstreamModelMetadata, 0)
	var audio codexAudioDeclarations
	for i := range accounts {
		account := &accounts[i]
		if !codexAccountServesPlatformModel(account, platform, modelID) {
			continue
		}
		if routed && !containsInt64(routedAccountIDs, account.ID) {
			continue
		}
		var lookupModel string
		if explicitClaims {
			if !codexExplicitModelMappingClaims(*account, modelID) {
				continue
			}
			lookupModel = account.GetMappedModel(modelID)
		} else {
			if !account.IsModelSupported(upstreamModel) {
				continue
			}
			lookupModel = account.GetMappedModel(upstreamModel)
		}
		if strings.TrimSpace(lookupModel) != modelID {
			publicAlias = true
		}
		metadata, _ := account.GetUpstreamModelMetadata(lookupModel)
		audio.observe(account, lookupModel, metadata.InputModalities)
		metadata.applyImageDeclaration(account, lookupModel)
		metadata.CodexToolCapabilities = accountCodexToolCapabilities(account, lookupModel)
		candidates = append(candidates, metadata)
	}
	if len(candidates) == 0 {
		return codexModelMetadataOverride{}, false
	}
	metadata := intersectUpstreamModelMetadata(modelID, candidates)
	if explicitTargetsConflict {
		// Ambiguous aliases cannot inherit a guessed capability. A declaration
		// on one of their routes is still useful when other routes are silent.
		if metadata.Reasoning == nil && metadata.SupportedReasoningLevels == nil {
			metadata.reasoningConflict = true
		}
		if metadata.InputModalities == nil {
			metadata.inputModalitiesConflict = true
		}
	}
	if publicAlias {
		metadata.DisplayName = modelID
		metadata.Description = configuredCodexCustomDescription
	}
	metadata.audioInput = audio.supported && !audio.excluded && !metadata.inputModalitiesConflict
	return metadata, true
}

func (m *UpstreamModelMetadata) applyImageDeclaration(account *Account, modelID string) {
	if !accountDeclaresImageInputModel(account, modelID) || slices.Contains(m.InputModalities, "image") {
		return
	}
	if len(m.InputModalities) == 0 {
		m.InputModalities = []string{"text", "image"}
		return
	}
	m.InputModalities = append(slices.Clone(m.InputModalities), "image")
}

type codexAudioDeclarations struct {
	supported          bool
	excluded           bool
	lastTarget         string
	officialAudioModel bool
}

func (audio *codexAudioDeclarations) observe(account *Account, modelID string, modalities []string) {
	if audio.excluded {
		return
	}
	if modalities == nil && account.IsOpenAI() {
		// Most pools map every account to the same target. Only Sol and Astra
		// have implicit audio capabilities, so resolve the family once per target.
		if audio.lastTarget != modelID {
			audio.lastTarget = modelID
			audio.officialAudioModel = openai.GPT62ModelID(modelID) == "gpt-6.2-sol" || openai.GPT63ModelID(modelID) == "gpt-6.3-astra"
		}
		if !audio.officialAudioModel || !isOfficialOpenAICodexAccount(account) {
			return
		}
	}
	if accountCodexModelSupportsAudioInput(account, modelID, modalities) {
		audio.supported = true
		return
	}
	audio.excluded = true
}

func accountCodexModelSupportsAudioInput(account *Account, modelID string, modalities []string) bool {
	if account == nil || !account.IsOpenAI() {
		return false
	}
	protocol := resolveUpstreamProtocol(account, APIProtocolResponses, modelID, nil)
	if protocol != APIProtocolResponses && protocol != APIProtocolChatCompletions {
		return false
	}
	if modalities != nil {
		return stringSliceContains(modalities, "audio")
	}
	// Bundled Codex subscription manifests declare audio for GPT-6.2 Sol
	// (subscription-only) and GPT-6.3 Astra. Official OpenAI Responses API also
	// supports native audio input for GPT-6.3 Astra.
	if openai.GPT63ModelID(modelID) == "gpt-6.3-astra" {
		if protocol != APIProtocolResponses {
			return false
		}
		if account.IsOpenAIOAuthLike() {
			return true
		}
		baseURL := strings.TrimSpace(account.GetCredential("base_url"))
		if baseURL == "" {
			baseURL = account.GetOpenAIBaseURL()
		}
		return account.IsOpenAIApiKey() && isOfficialOpenAIModelsBaseURL(baseURL)
	}
	return account.IsOpenAIOAuthLike() && openai.GPT62ModelID(modelID) == "gpt-6.2-sol"
}

func codexExplicitModelTargetsConflict(accounts []Account, modelID string) bool {
	targets := make(map[string]struct{})
	for i := range accounts {
		account := &accounts[i]
		mappedModel, matched := account.ResolveMappedModel(modelID)
		mappedModel = strings.TrimSpace(mappedModel)
		if !matched || mappedModel == "" {
			continue
		}
		targets[strings.TrimSpace(account.Platform)+"\x00"+mappedModel] = struct{}{}
	}
	return len(targets) > 1
}

func codexExplicitModelTargetsConflictForPlatform(accounts []Account, platform, modelID string) bool {
	targets := make(map[string]struct{})
	for i := range accounts {
		account := &accounts[i]
		if !codexAccountServesPlatformModel(account, platform, modelID) {
			continue
		}
		mappedModel, matched := account.ResolveMappedModel(modelID)
		mappedModel = strings.TrimSpace(mappedModel)
		if !matched || mappedModel == "" {
			continue
		}
		targets[mappedModel] = struct{}{}
	}
	return len(targets) > 1
}

func intersectUpstreamModelMetadata(modelID string, candidates []UpstreamModelMetadata) codexModelMetadataOverride {
	result := codexModelMetadataOverride{UpstreamModelMetadata: UpstreamModelMetadata{ID: strings.TrimSpace(modelID)}}
	result.CodexToolCapabilities = make(map[string]json.RawMessage)
	for _, field := range codexToolCapabilityFields {
		if field == "service_tiers" {
			// Tiers are objects, not scalars: intersect them by tier id so a
			// mixed group keeps the tiers every account declares instead of
			// discarding the whole list when one account lacks ultrafast.
			if tiers, declared := intersectCodexServiceTiers(candidates); declared {
				result.CodexToolCapabilities[field] = tiers
			}
			continue
		}
		value := bytes.TrimSpace(candidates[0].CodexToolCapabilities[field])
		shared := len(value) > 0
		declared := shared
		for _, candidate := range candidates[1:] {
			declared = declared || len(candidate.CodexToolCapabilities[field]) > 0
			if !bytes.Equal(value, bytes.TrimSpace(candidate.CodexToolCapabilities[field])) {
				shared = false
			}
		}
		if shared {
			result.CodexToolCapabilities[field] = value
		} else if declared {
			fallback := json.RawMessage("null")
			switch field {
			case "supports_search_tool", "supports_image_detail_original", "use_responses_lite":
				fallback = json.RawMessage("false")
			}
			result.CodexToolCapabilities[field] = fallback
		}
	}
	for _, candidate := range candidates {
		if result.DisplayName == "" && strings.TrimSpace(candidate.DisplayName) != "" {
			result.DisplayName = strings.TrimSpace(candidate.DisplayName)
		}
		if result.Description == "" && strings.TrimSpace(candidate.Description) != "" {
			result.Description = strings.TrimSpace(candidate.Description)
		}
	}

	var defaultConflict bool
	for _, candidate := range candidates {
		if candidate.nonChat() || result.Type == "" {
			result.Type = candidate.Type
		}
		if candidate.Reasoning != nil {
			if result.Reasoning != nil && *result.Reasoning != *candidate.Reasoning {
				result.reasoningConflict = true
			}
			result.Reasoning = candidate.Reasoning
		}
		if levels := normalizeReasoningLevels(candidate.SupportedReasoningLevels); levels != nil {
			if result.SupportedReasoningLevels != nil {
				levels = intersectOrderedStrings(result.SupportedReasoningLevels, levels)
			}
			result.SupportedReasoningLevels = levels
		}
		if preset := normalizeReasoningLevel(candidate.DefaultReasoningLevel); preset != "" {
			if result.DefaultReasoningLevel != "" && result.DefaultReasoningLevel != preset {
				defaultConflict = true
			}
			result.DefaultReasoningLevel = preset
		}
		if modalities := normalizeCodexInputModalities(candidate.InputModalities); modalities != nil {
			if result.InputModalities != nil {
				modalities = intersectOrderedStrings(result.InputModalities, modalities)
			}
			result.InputModalities = modalities
		}
		if window := candidate.ContextWindow; window > 0 && (result.ContextWindow == 0 || window < result.ContextWindow) {
			result.ContextWindow = window
		}
		ceiling := candidate.MaxContextWindow
		if ceiling <= 0 {
			ceiling = candidate.ContextWindow
		}
		if ceiling > 0 && (result.MaxContextWindow == 0 || ceiling < result.MaxContextWindow) {
			result.MaxContextWindow = ceiling
		}
	}
	if defaultConflict || !stringSliceContains(result.SupportedReasoningLevels, result.DefaultReasoningLevel) {
		result.DefaultReasoningLevel = ""
	}
	result.inputModalitiesConflict = result.InputModalities != nil && len(result.InputModalities) == 0
	return result
}

// intersectCodexServiceTiers keeps the service tiers every candidate declares.
//
// The Codex model catalog advertises a tier only when all accounts that can
// serve the model support it. Service tiers are objects ({id,name,description}),
// so comparing the whole JSON array would drop a shared tier such as "priority"
// in a mixed group where only some accounts also declare "ultrafast". Identical
// lists keep their raw bytes; otherwise tiers are matched by id, preserving the
// first candidate's order and object. An account without a parseable list
// declares no tiers, which keeps the "only tiers every account supports"
// contract.
func intersectCodexServiceTiers(candidates []UpstreamModelMetadata) (json.RawMessage, bool) {
	if len(candidates) == 0 {
		return nil, false
	}
	rawLists := make([][]byte, len(candidates))
	declared := false
	for i, candidate := range candidates {
		rawLists[i] = bytes.TrimSpace(candidate.CodexToolCapabilities["service_tiers"])
		if len(rawLists[i]) > 0 {
			declared = true
		}
	}
	if !declared {
		return nil, false
	}
	identical := true
	for _, value := range rawLists[1:] {
		if !bytes.Equal(rawLists[0], value) {
			identical = false
			break
		}
	}
	if identical {
		return append(json.RawMessage(nil), rawLists[0]...), true
	}

	tierIDs := make([]map[string]struct{}, len(candidates))
	parsedLists := make([][]json.RawMessage, len(candidates))
	for i, value := range rawLists {
		if len(value) == 0 || bytes.Equal(value, []byte("null")) {
			continue
		}
		parsed := gjson.ParseBytes(value)
		if !parsed.IsArray() {
			return json.RawMessage("[]"), true
		}
		tiers := parsed.Array()
		parsedLists[i] = make([]json.RawMessage, 0, len(tiers))
		tierIDs[i] = make(map[string]struct{}, len(tiers))
		for _, tier := range tiers {
			id := strings.TrimSpace(tier.Get("id").String())
			if id == "" {
				// A tier without an id cannot be matched across accounts.
				continue
			}
			parsedLists[i] = append(parsedLists[i], json.RawMessage(tier.Raw))
			tierIDs[i][id] = struct{}{}
		}
	}

	shared := make([]json.RawMessage, 0, len(parsedLists[0]))
	seen := make(map[string]struct{}, len(parsedLists[0]))
	for _, tier := range parsedLists[0] {
		id := strings.TrimSpace(gjson.GetBytes(tier, "id").String())
		if _, duplicate := seen[id]; duplicate {
			continue
		}
		everyoneDeclares := true
		for _, ids := range tierIDs[1:] {
			if _, ok := ids[id]; !ok {
				everyoneDeclares = false
				break
			}
		}
		if !everyoneDeclares {
			continue
		}
		seen[id] = struct{}{}
		shared = append(shared, tier)
	}
	if len(shared) == 0 {
		return json.RawMessage("[]"), true
	}
	encoded, err := json.Marshal(shared)
	if err != nil {
		return json.RawMessage("[]"), true
	}
	return encoded, true
}

func applyUpstreamModelMetadataToCodexDescriptor(
	descriptor *configuredCodexModelDescriptor,
	metadata codexModelMetadataOverride,
) {
	if descriptor == nil {
		return
	}
	if strings.TrimSpace(metadata.DisplayName) != "" {
		descriptor.DisplayName = strings.TrimSpace(metadata.DisplayName)
	}
	if strings.TrimSpace(metadata.Description) != "" {
		descriptor.Description = strings.TrimSpace(metadata.Description)
	}
	switch {
	case metadata.reasoningConflict:
		descriptor.DefaultReasoningLevel = nil
		descriptor.SupportedReasoningLevels = []configuredCodexReasoningLevel{}
	case metadata.Reasoning != nil && !*metadata.Reasoning:
		none := "none"
		descriptor.DefaultReasoningLevel = &none
		descriptor.SupportedReasoningLevels = []configuredCodexReasoningLevel{{
			Effort:      "none",
			Description: configuredCodexReasoningLevelDescription("none"),
		}}
	case metadata.Reasoning != nil || metadata.SupportedReasoningLevels != nil:
		levels := normalizeReasoningLevels(metadata.SupportedReasoningLevels)
		defaultLevel := normalizeReasoningLevel(metadata.DefaultReasoningLevel)
		if defaultLevel == "" && descriptor.DefaultReasoningLevel != nil && *descriptor.DefaultReasoningLevel != "none" {
			defaultLevel = *descriptor.DefaultReasoningLevel
		}
		descriptor.DefaultReasoningLevel = nil
		if stringSliceContains(levels, defaultLevel) {
			descriptor.DefaultReasoningLevel = &defaultLevel
		}
		descriptor.SupportedReasoningLevels = make([]configuredCodexReasoningLevel, 0, len(levels))
		for _, level := range levels {
			descriptor.SupportedReasoningLevels = append(descriptor.SupportedReasoningLevels, configuredCodexReasoningLevel{
				Effort:      level,
				Description: configuredCodexReasoningLevelDescription(level),
			})
		}
	}
	if metadata.inputModalitiesConflict || (metadata.InputModalities != nil && len(metadata.InputModalities) == 0) {
		descriptor.InputModalities = []string{"text"}
	} else if modalities := normalizeCodexInputModalities(metadata.InputModalities); len(modalities) > 0 {
		descriptor.InputModalities = modalities
	}
	if metadata.ContextWindow > 0 {
		descriptor.ContextWindow = metadata.ContextWindow
		descriptor.MaxContextWindow = metadata.ContextWindow
	}
	if metadata.MaxContextWindow > 0 {
		descriptor.MaxContextWindow = metadata.MaxContextWindow
		descriptor.ContextWindow = min(descriptor.ContextWindow, metadata.MaxContextWindow)
	}
}

func configuredCodexReasoningLevelDescription(level string) string {
	switch level {
	case "none":
		return "Use the model's default behavior without configurable reasoning"
	case "minimal":
		return "Minimal reasoning for the fastest responses"
	case "low":
		return "Fast responses with lighter reasoning"
	case "medium":
		return "Balanced reasoning for most coding tasks"
	case "high":
		return "Greater reasoning depth for coding and agent tasks"
	case "xhigh":
		return "Extra-high reasoning depth for difficult tasks"
	case "max":
		return "Maximum reasoning depth for complex tasks"
	case "ultra":
		return "Maximum reasoning with automatic task delegation"
	case "persistent":
		return "Keep working on long-running tasks"
	default:
		return "Reasoning effort supported by the upstream model"
	}
}

func intersectOrderedStrings(left, right []string) []string {
	rightSet := make(map[string]struct{}, len(right))
	for _, value := range right {
		rightSet[value] = struct{}{}
	}
	intersection := make([]string, 0, len(left))
	for _, value := range left {
		if _, ok := rightSet[value]; ok {
			intersection = append(intersection, value)
		}
	}
	return intersection
}

func stringSliceContains(values []string, target string) bool {
	if target == "" {
		return false
	}
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}
