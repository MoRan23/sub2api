package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/claude"
	"github.com/Wei-Shaw/sub2api/internal/pkg/codexnative"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/pkg/httpclient"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openaicookies"
	"github.com/Wei-Shaw/sub2api/internal/pkg/xai"
	"golang.org/x/net/http2"
	"golang.org/x/sync/singleflight"
)

// chatgptCodexModelsURL is the ChatGPT Codex models manifest endpoint.
// Package-level variable so tests can point it at a stub server.
var chatgptCodexModelsURL = "https://chatgpt.com/backend-api/codex/models"

const (
	openAIModelsCacheBodyLimit = 1 << 20
	// openAIModelsCacheMaxEntries 上限按「账号数 × 客户端版本数 × 代理形态」
	// 估算：缓存同时覆盖 OAuth 与 API Key 账号，且缓存键含 Authorization 与
	// Version 头，不同客户端版本各自占一条；64 条在大规模部署下会被淘汰导致
	// 额外上游请求。单条清单通常几十 KB，512 条最坏内存占用在几十 MB 量级。
	openAIModelsCacheMaxEntries = 512
	// 三段时效：≤TTL 为新鲜（直接返回缓存，零上游请求）；TTL 到 StaleTTL 之间
	// 乐观返回旧值并后台单飞刷新（携带上游 ETag，304 续期）；超过 StaleTTL 丢弃
	// 缓存同步等待刷新。TTL 取 1 分钟：manifest 变化低频，1 分钟内同账号重复
	// 请求完全吸收；StaleTTL 取 5 分钟，控制旧内容最长可见时间在分钟级。
	openAIModelsCacheTTL              = 60 * time.Second
	openAIModelsCacheStaleTTL         = 5 * time.Minute
	codexModelsManifestRequestTimeout = 15 * time.Second
	codexAutoModelPrefix              = "codex-auto-"
)

// FilterCodexModelIDsForGroup removes dedicated media-generation models,
// wildcard mapping keys, and Codex automatic modes from a client catalog.
// Automatic modes are retained only when the group's enabled model allowlist
// explicitly selects the exact slug; account model mappings describe routing
// and are not feature opt-ins. Wildcard keys such as "foo-*" are routing
// patterns, not concrete Codex models. When the allowlist is enabled the
// catalog is additionally restricted by FilterForListing (wildcard entries
// expand against the catalog).
func FilterCodexModelIDsForGroup(modelIDs []string, group *Group) []string {
	explicitlyEnabled := make(map[string]struct{})
	if group != nil && group.ModelAllowlistEnabled() {
		for _, modelID := range group.ModelAllowlist.Models {
			modelID = strings.TrimSpace(modelID)
			if strings.HasPrefix(modelID, codexAutoModelPrefix) {
				explicitlyEnabled[modelID] = struct{}{}
			}
		}
	}

	filtered := make([]string, 0, len(modelIDs))
	for _, modelID := range modelIDs {
		modelID = strings.TrimSpace(modelID)
		if modelID == "" {
			continue
		}
		if isCodexDedicatedMediaModel(modelID) {
			continue
		}
		if strings.Contains(modelID, "*") {
			continue
		}
		if strings.HasPrefix(modelID, codexAutoModelPrefix) {
			if _, ok := explicitlyEnabled[modelID]; !ok {
				continue
			}
		}
		filtered = append(filtered, modelID)
	}
	if group != nil && group.ModelAllowlistEnabled() {
		filtered = group.ModelAllowlist.FilterForListing(filtered)
	}
	return filtered
}

func isCodexDedicatedMediaModel(modelID string) bool {
	canonical := codexProviderQualifiedModelID(modelID)
	return IsGPTImageGenerationModel(canonical) ||
		isImageGenerationModel(canonical) ||
		xai.IsGrokImagineModel(modelID)
}

func codexProviderQualifiedModelID(modelID string) string {
	modelID = strings.TrimSpace(modelID)
	if slash := strings.LastIndexByte(modelID, '/'); slash >= 0 {
		modelID = strings.TrimSpace(modelID[slash+1:])
	}
	return strings.TrimPrefix(modelID, "models/")
}

// OpenAIModelsResponse carries either an OpenAI model list or a Codex manifest
// together with upstream and client caching metadata.
type OpenAIModelsResponse struct {
	sourceIdentity               string
	catalogAccountID             int64
	sourceContentVersion         string
	Body                         []byte
	ETag                         string
	upstreamETag                 string
	sourceETags                  []string
	sourceScopes                 []codexModelsETagSource
	upstreamSourceBody           []byte
	convertedFromOpenAIModelList bool
	NotModified                  bool
	observedAt                   time.Time
	serviceTierCatalog           *openAIServiceTierCatalog
	catalogDegraded              bool
}

// BuildGroupConfiguredCodexModelsManifest builds a Codex catalog from configured
// public model names, supplemented by defaults for unmapped OpenAI accounts. The
// boolean result distinguishes "no explicit configuration" from a configured
// catalog that becomes empty after group-level filtering.
func (s *OpenAIGatewayService) BuildGroupConfiguredCodexModelsManifest(
	ctx context.Context,
	group *Group,
	ifNoneMatch string,
) (*OpenAIModelsResponse, bool, error) {
	if s == nil || s.accountRepo == nil || group == nil || group.Platform != PlatformOpenAI {
		return nil, false, nil
	}

	visible, catalog, err := s.loadCatalogAccounts(ctx, group.ID)
	if err != nil {
		return nil, false, fmt.Errorf("load group configured Codex models: %w", err)
	}
	configuredModels := openAIConfiguredCodexModelIDsForGroup(visible, group)
	if len(configuredModels) == 0 {
		return nil, false, nil
	}

	body, err := buildCodexModelsManifestForAccounts(
		PlatformOpenAI,
		configuredModels,
		catalog,
		group,
		nil,
		true,
	)
	if err != nil {
		return nil, false, fmt.Errorf("initialize group configured Codex models: %w", err)
	}
	body, _, err = mergeConfiguredCodexModelsManifest(
		body,
		nil,
		group,
		catalog,
		s.channelService.modelListingFilter(ctx, group.ID),
		false,
	)
	if err != nil {
		return nil, false, fmt.Errorf("build group configured Codex models: %w", err)
	}
	manifest := &OpenAIModelsResponse{
		Body: body,
		ETag: codexModelsManifestBodyETag(body),
	}
	if codexModelsManifestETagMatches(ifNoneMatch, manifest.ETag) {
		manifest.Body = nil
		manifest.NotModified = true
	}
	return manifest, true, nil
}

// MergeGroupConfiguredCodexModels adds account model aliases that are visible
// to the authenticated OpenAI group without discarding metadata from upstream
// Codex model entries. A group's custom models list also filters the picker,
// matching the standard /v1/models display policy.
func (s *OpenAIGatewayService) MergeGroupConfiguredCodexModels(
	ctx context.Context,
	group *Group,
	manifest *OpenAIModelsResponse,
	ifNoneMatch string,
) error {
	if s == nil || s.accountRepo == nil || group == nil || manifest == nil || manifest.NotModified {
		return nil
	}
	if group.Platform != PlatformOpenAI || len(manifest.Body) == 0 {
		return nil
	}

	visible, accounts, err := s.loadCatalogAccounts(ctx, group.ID)
	if err != nil {
		return fmt.Errorf("load group configured Codex models: %w", err)
	}
	var configuredModels []string
	if !group.CodexModelsManifestConfig.Enabled {
		configuredModels = openAIConfiguredCodexModelIDsForGroup(visible, group)
	}
	body, changed, err := mergeConfiguredCodexModelsManifest(
		manifest.Body,
		configuredModels,
		group,
		accounts,
		s.channelService.modelListingFilter(ctx, group.ID),
		group.CodexModelsManifestConfig.KeepHiddenAutoModes,
	)
	if err != nil {
		return fmt.Errorf("merge group configured Codex models: %w", err)
	}
	if group.CodexModelsManifestConfig.Enabled && group.ModelAllowlistEnabled() {
		body, err = orderPinnedCodexModelsBySelection(body, group.ModelAllowlist)
		if err != nil {
			return fmt.Errorf("order pinned Codex models: %w", err)
		}
		changed = true
	}
	filtered, retired, err := filterRetiredOpenAIPublicModelsBody(body, accounts, true)
	if err != nil {
		return fmt.Errorf("filter retired Codex models: %w", err)
	}
	body = filtered
	if changed || retired {
		manifest.Body = body
		manifest.ETag = codexModelsManifestBodyETag(body)
	}
	if codexModelsManifestETagMatches(ifNoneMatch, manifest.ETag) {
		manifest.Body = nil
		manifest.NotModified = true
	}
	return nil
}

// loadCodexGroupCatalogAccounts separates picker membership from capability
// intersection. visible accounts are currently schedulable and decide which
// public aliases appear. catalog accounts are persistently enabled group
// members; the availability query ignores transient rate-limit, overload, and
// temporary-unschedulable state so those conditions cannot widen advertised
// capabilities. Persistently disabled accounts are excluded because routing
// cannot select them. If the availability query fails, the catalog falls back
// to the schedulable set so a listing error does not fail the client request.
func loadCodexGroupCatalogAccounts(ctx context.Context, repo AccountRepository, groupID int64) (visible []Account, catalog []Account, err error) {
	if repo == nil {
		return nil, nil, nil
	}
	if groupID == 0 {
		visible, err = repo.ListSchedulable(ctx)
		return visible, visible, err
	}
	visible, err = repo.ListSchedulableByGroupID(ctx, groupID)
	if err != nil {
		return nil, nil, err
	}
	catalog = visible
	groupAccounts, listErr := repo.ListModelAvailabilityCandidates(
		ctx,
		&groupID,
		[]string{
			PlatformAnthropic,
			PlatformOpenAI,
			PlatformGemini,
			PlatformAntigravity,
			PlatformGrok,
			PlatformKimi,
			PlatformZhipu,
			PlatformDeepseek,
			PlatformMiniMax,
			PlatformOllamaCloud,
			// PlatformOpenCodeGo 是方案标注的同类历史漏点：同为转售型平台，
			// 不进目录则 Codex 客户端同样看不到其映射模型，随本行一并补上。
			PlatformOpenCodeGo,
			PlatformCommandCode,
		},
		false,
	)
	if listErr != nil {
		return visible, catalog, nil
	}
	return visible, groupAccounts, nil
}

func openAIConfiguredCodexModelIDs(accounts []Account) []string {
	return collectConfiguredCodexModelIDs(accounts, nil)
}

func collectConfiguredCodexModelIDs(accounts []Account, skip func(*Account) bool) []string {
	seen := make(map[string]struct{})
	models := make([]string, 0)
	for i := range accounts {
		account := &accounts[i]
		if account.Platform != PlatformOpenAI || hasEmptyEngineModelCatalog(account) || (skip != nil && skip(account)) {
			continue
		}
		for modelID := range account.GetModelMapping() {
			modelID = strings.TrimSpace(modelID)
			if modelID == "" || strings.Contains(modelID, "*") {
				continue
			}
			if _, exists := seen[modelID]; exists {
				continue
			}
			seen[modelID] = struct{}{}
			models = append(models, modelID)
		}
	}
	sort.Strings(models)
	return models
}

func openAIConfiguredCodexModelIDsForGroup(accounts []Account, group *Group) []string {
	models := supplementUnmappedOpenAIModels(accounts, openAIConfiguredCodexModelIDs(accounts))
	if group == nil || !group.ModelAllowlistEnabled() {
		return filterRetiredOpenAIModelIDs(accounts, models)
	}

	seen := make(map[string]struct{}, len(models)+len(group.ModelAllowlist.Models))
	for _, modelID := range models {
		seen[modelID] = struct{}{}
	}
	for _, selectedModel := range group.ModelAllowlist.Models {
		selectedModel = strings.TrimSpace(selectedModel)
		if selectedModel == "" || strings.Contains(selectedModel, "*") {
			continue
		}
		for i := range accounts {
			account := &accounts[i]
			if account.Platform != PlatformOpenAI {
				continue
			}
			mappedModel, matched := account.ResolveMappedModel(selectedModel)
			if !matched || strings.TrimSpace(mappedModel) == "" {
				continue
			}
			if _, exists := seen[selectedModel]; !exists {
				seen[selectedModel] = struct{}{}
				models = append(models, selectedModel)
			}
			break
		}
	}
	sort.Strings(models)
	return filterRetiredOpenAIModelIDs(accounts, models)
}

const (
	configuredCodexModelPriority       = 50
	configuredCodexCustomDescription   = "Custom model routed through Sub2API."
	configuredCodexFallbackContext     = 272_000
	configuredCodexDeepSeekV4Context   = 1_000_000
	configuredCodexGrokContext         = 500_000
	configuredCodexGrokBuildContext    = 256_000
	configuredCodexGPT56MaxContext     = 872_000
	configuredCodexToolOutputMaxTokens = 10_000
)

type configuredCodexReasoningLevel struct {
	Effort      string `json:"effort"`
	Description string `json:"description"`
}

type configuredCodexTruncationPolicy struct {
	Mode  string `json:"mode"`
	Limit int64  `json:"limit"`
}

var defaultCodexTruncationPolicy = configuredCodexTruncationPolicy{Mode: "tokens", Limit: configuredCodexToolOutputMaxTokens}
var defaultCodexTruncationJSON, _ = json.Marshal(defaultCodexTruncationPolicy)

type configuredCodexServiceTier struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
}

type configuredCodexModelMessages struct {
	InstructionsTemplate   string          `json:"instructions_template"`
	InstructionsVariables  json.RawMessage `json:"instructions_variables,omitempty"`
	Approvals              any             `json:"approvals"`
	CollaborationModes     any             `json:"collaboration_modes"`
	AutoReview             any             `json:"auto_review"`
	Permissions            any             `json:"permissions"`
	MultiAgent             any             `json:"multi_agent"`
	TokenBudget            any             `json:"token_budget"`
	GuardianV2             any             `json:"guardian_v2"`
	PersistentInstructions any             `json:"persistent_instructions,omitempty"`
	Tools                  any             `json:"tools,omitempty"`
	ConfirmationPolicies   any             `json:"confirmation_policies,omitempty"`
}

// configuredCodexModelDescriptor is the minimum complete ModelInfo contract
// understood by current Codex clients. Several nullable fields are intentionally
// emitted: unlike ordinary OpenAI /v1/models entries, the Codex manifest parser
// requires them to be present.
type configuredCodexModelDescriptor struct {
	officialMetadata                  json.RawMessage
	Slug                              string                          `json:"slug"`
	DisplayName                       string                          `json:"display_name"`
	Description                       string                          `json:"description"`
	DefaultReasoningLevel             *string                         `json:"default_reasoning_level,omitempty"`
	SupportedReasoningLevels          []configuredCodexReasoningLevel `json:"supported_reasoning_levels"`
	MultiAgentReasoningEffort         *string                         `json:"multi_agent_reasoning_effort,omitempty"`
	ShellType                         string                          `json:"shell_type"`
	Visibility                        string                          `json:"visibility"`
	SupportedInAPI                    bool                            `json:"supported_in_api"`
	Priority                          int                             `json:"priority"`
	AdditionalSpeedTiers              []string                        `json:"additional_speed_tiers"`
	ServiceTiers                      []configuredCodexServiceTier    `json:"service_tiers"`
	DefaultServiceTier                any                             `json:"default_service_tier"`
	AvailabilityNUX                   any                             `json:"availability_nux"`
	Upgrade                           any                             `json:"upgrade"`
	BaseInstructions                  string                          `json:"base_instructions"`
	ModelMessages                     configuredCodexModelMessages    `json:"model_messages"`
	IncludeSkillsUsageInstructions    bool                            `json:"include_skills_usage_instructions"`
	IncludePluginUsageInstructions    bool                            `json:"include_plugin_usage_instructions"`
	IncludeAppsUsageInstructions      bool                            `json:"include_apps_usage_instructions"`
	SupportsReasoningSummaryParameter bool                            `json:"supports_reasoning_summary_parameter"`
	SupportsReasoningSummaries        *bool                           `json:"supports_reasoning_summaries,omitempty"`
	DefaultReasoningSummary           string                          `json:"default_reasoning_summary"`
	SupportVerbosity                  bool                            `json:"support_verbosity"`
	DefaultVerbosity                  *string                         `json:"default_verbosity"`
	ApplyPatchToolType                *string                         `json:"apply_patch_tool_type"`
	WebSearchToolType                 string                          `json:"web_search_tool_type"`
	TruncationPolicy                  configuredCodexTruncationPolicy `json:"truncation_policy"`
	SupportsImageDetailOriginal       bool                            `json:"supports_image_detail_original"`
	SupportsParallelToolCalls         bool                            `json:"supports_parallel_tool_calls"`
	ContextWindow                     int64                           `json:"context_window"`
	MaxContextWindow                  int64                           `json:"max_context_window"`
	AutoCompactTokenLimit             any                             `json:"auto_compact_token_limit"`
	CompHash                          any                             `json:"comp_hash"`
	EffectiveContextWindowPercent     int64                           `json:"effective_context_window_percent"`
	ExperimentalSupportedTools        []string                        `json:"experimental_supported_tools"`
	InputModalities                   []string                        `json:"input_modalities"`
	SupportsSearchTool                bool                            `json:"supports_search_tool"`
	UseResponsesLite                  bool                            `json:"use_responses_lite"`
	NodeREPLAutoReviewRequired        bool                            `json:"node_repl_auto_review_required"`
	NodeREPLDisabled                  bool                            `json:"node_repl_disabled"`
	AutoReviewModelOverride           any                             `json:"auto_review_model_override"`
	ModelSpecialty                    any                             `json:"model_specialty"`
	ToolMode                          any                             `json:"tool_mode"`
	MultiAgentVersion                 any                             `json:"multi_agent_version"`
	SupportsReasoningEffortUpdates    *bool                           `json:"supports_reasoning_effort_updates,omitempty"`
	SupportsExperimentalContext       *bool                           `json:"supports_experimental_context,omitempty"`
	RequiresSandboxedReview           *bool                           `json:"requires_sandboxed_review,omitempty"`
	Guardian                          any                             `json:"guardian,omitempty"`
}

type codexModelMetadataOverride struct {
	UpstreamModelMetadata
	audioInput              bool
	reasoningConflict       bool
	inputModalitiesConflict bool
}

func (d *configuredCodexModelDescriptor) applyDeepSeekProfile() {
	patchType := "freeform"
	d.ApplyPatchToolType = &patchType
	d.ToolMode = "code_mode_only"
	d.SupportsSearchTool = false
	d.WebSearchToolType = "text_and_image"
	d.BaseInstructions = deepSeekCodexInstructions
	d.ModelMessages.InstructionsTemplate = deepSeekCodexInstructions
}

func newConfiguredCodexModelDescriptor(modelID string) configuredCodexModelDescriptor {
	modelID = strings.TrimSpace(modelID)
	noReasoningLevel := "none"
	descriptor := configuredCodexModelDescriptor{
		Slug:                  modelID,
		DisplayName:           modelID,
		Description:           configuredCodexCustomDescription,
		DefaultReasoningLevel: &noReasoningLevel,
		SupportedReasoningLevels: []configuredCodexReasoningLevel{
			{Effort: "none", Description: configuredCodexReasoningLevelDescription("none")},
		},
		ShellType:                         "unified_exec",
		Visibility:                        "list",
		SupportedInAPI:                    true,
		Priority:                          configuredCodexModelPriority,
		AdditionalSpeedTiers:              []string{},
		ServiceTiers:                      []configuredCodexServiceTier{},
		ModelMessages:                     configuredCodexModelMessages{InstructionsTemplate: codexInstructionsTemplateForModel(modelID)},
		SupportsReasoningSummaryParameter: true,
		DefaultReasoningSummary:           "auto",
		WebSearchToolType:                 "text",
		TruncationPolicy:                  defaultCodexTruncationPolicy,
		ContextWindow:                     configuredCodexFallbackContext,
		MaxContextWindow:                  configuredCodexFallbackContext,
		EffectiveContextWindowPercent:     95,
		ExperimentalSupportedTools:        []string{},
		InputModalities:                   []string{"text"},
	}

	if usesDeepSeekCodexProfile(modelID) {
		descriptor.applyDeepSeekProfile()
	}
	if isDeepSeekFlashCodexModel(modelID) {
		descriptor.InputModalities = []string{"text", "image"}
	}

	// K3.1 Pro requires thinking; the generic "none" default is rejected upstream.
	// Source: https://www.kimi.com/code/docs/kimi-code/models.html
	if isKimiK31Model(modelID) {
		defaultReasoningLevel := "high"
		descriptor.DefaultReasoningLevel = &defaultReasoningLevel
		descriptor.SupportedReasoningLevels = []configuredCodexReasoningLevel{
			{Effort: "low", Description: configuredCodexReasoningLevelDescription("low")},
			{Effort: "high", Description: configuredCodexReasoningLevelDescription("high")},
			{Effort: "max", Description: configuredCodexReasoningLevelDescription("max")},
		}
	}

	if isDeepSeekCodexModel(modelID) {
		defaultReasoningLevel := deepSeekDefaultReasoningEffort
		descriptor.DisplayName = deepSeekCodexDisplayName(modelID)
		descriptor.Description = "DeepSeek coding and reasoning model routed through Sub2API."
		descriptor.DefaultReasoningLevel = &defaultReasoningLevel
		descriptor.SupportedReasoningLevels = []configuredCodexReasoningLevel{
			{Effort: "low", Description: "Fast responses with lighter reasoning"},
			{Effort: "high", Description: "Greater reasoning depth for coding and agent tasks"},
			{Effort: "max", Description: "Maximum reasoning depth for complex tasks"},
		}
		descriptor.SupportsParallelToolCalls = true
		descriptor.ContextWindow = configuredCodexDeepSeekV4Context
		descriptor.MaxContextWindow = configuredCodexDeepSeekV4Context
	}

	if isGrokCodexModel(modelID) {
		descriptor.DisplayName = grokCodexDisplayName(modelID)
		descriptor.Description = "Grok coding and reasoning model routed through Sub2API."
		descriptor.SupportsParallelToolCalls = true
		descriptor.ContextWindow = grokCodexContextWindow(modelID)
		descriptor.MaxContextWindow = descriptor.ContextWindow
		if grokCodexSupportsReasoningEffort(modelID) {
			defaultReasoningLevel := "high"
			descriptor.DefaultReasoningLevel = &defaultReasoningLevel
			descriptor.SupportedReasoningLevels = configuredCodexGrokReasoningLevels(modelID)
		}
	}

	if isClaudeCodexModel(modelID) {
		if claude.PreservesThinkingSignatures(modelID) {
			descriptor.ContextWindow = 1_000_000
			descriptor.MaxContextWindow = 1_000_000
		}
		descriptor.DisplayName = claudeCodexDisplayName(modelID)
		descriptor.Description = "Claude coding and reasoning model routed through Sub2API."
		descriptor.SupportsParallelToolCalls = true
		if levels := configuredCodexClaudeReasoningLevels(modelID); len(levels) > 0 {
			defaultReasoningLevel := claudeCodexDefaultReasoningLevel(levels)
			if claude.IsSonnet55(modelID) || claude.IsFable52(modelID) || claude.IsMythos52(modelID) {
				defaultReasoningLevel = "high"
			}
			descriptor.DefaultReasoningLevel = &defaultReasoningLevel
			descriptor.SupportedReasoningLevels = levels
		}
	}

	if isOpenAICodexGPTModel(modelID) {
		descriptor.DisplayName = openaiCodexDisplayName(modelID)
		descriptor.Description = "OpenAI GPT coding model routed through Sub2API."
		descriptor.SupportsParallelToolCalls = true
		descriptor.ServiceTiers = configuredCodexServiceTiersForModel(modelID)
		if isOpenAICodexReasoningGPTModel(modelID) {
			defaultReasoningLevel := "medium"
			if getNormalizedCodexModel(modelID) == "gpt-5.6-sol" || openai.IsGPT61SolModelSpelling(modelID) || openai.IsGPT61TerraModelSpelling(modelID) {
				defaultReasoningLevel = "low"
			}
			descriptor.DefaultReasoningLevel = &defaultReasoningLevel
			descriptor.SupportedReasoningLevels = configuredCodexGPTReasoningLevels(modelID)
			descriptor.DefaultReasoningSummary = "none"
			if isOpenAIGPT56Model(modelID) || isOpenAIGPT6Model(modelID) {
				descriptor.MaxContextWindow = configuredCodexGPT56MaxContext
			}
			if isOpenAIGPT6AstraModel(modelID) {
				// Codex resolves the Ultra workflow to this effort before inference.
				// openai/codex a9896da3: codex-rs/models-manager/models.json.
				multiAgentEffort := "xhigh"
				descriptor.MultiAgentReasoningEffort = &multiAgentEffort
				descriptor.MultiAgentVersion = "v2"
			}
		}
		if SupportsVerbosity(modelID) {
			defaultVerbosity := "low"
			descriptor.SupportVerbosity = true
			descriptor.DefaultVerbosity = &defaultVerbosity
		}
	}

	applyBundledCodexModelDefaults(&descriptor, modelID)
	if openai.IsGPT61SolModelSpelling(modelID) {
		// Keep extra official fields without overriding account capability and
		// visibility safeguards already applied by the bundled catalog.
		descriptor.officialMetadata = openai.CodexGPT61SolMetadata
		// Keep the October 12, 2026 Codex/Work 500k default even though the
		// bundled official snapshot remains 272k. Explicit upstream metadata wins.
		descriptor.ContextWindow = 500_000
		// GPT-6.3 Astra, GPT-6.2 Sol/Astra, and GPT-6.1 Terra now occupy slots 1..4.
		descriptor.Priority = 5
	}
	if openai.GPT63ModelID(modelID) != "" || openai.GPT62ModelID(modelID) != "" {
		// The full user catalog takes the raw descriptor before reaching synthesis.
		// Retain extensions here without undoing the synthetic route safeguards.
		descriptor.officialMetadata = bundledCodexModelDefault(modelID)
	}
	return descriptor
}

func configuredCodexServiceTiersForModel(modelID string) []configuredCodexServiceTier {
	if raw := bundledCodexModelDefault(modelID); raw != nil {
		var model struct {
			ServiceTiers []configuredCodexServiceTier `json:"service_tiers"`
		}
		if json.Unmarshal(raw, &model) == nil {
			return model.ServiceTiers
		}
	}
	tiers := make([]configuredCodexServiceTier, 0, 2)
	if configuredCodexSupportsPriorityServiceTier(modelID) {
		tiers = append(tiers, configuredCodexServiceTier{
			ID:          OpenAIFastTierPriority,
			Name:        "Fast",
			Description: "Priority processing for lower latency.",
		})
	}
	if configuredCodexSupportsUltrafastServiceTier(modelID) {
		tiers = append(tiers, configuredCodexServiceTier{
			ID:          OpenAIFastTierUltrafast,
			Name:        "Ultrafast",
			Description: "Ultra-low latency processing.",
		})
	}
	return tiers
}

func configuredCodexSupportsPriorityServiceTier(modelID string) bool {
	normalized := canonicalizeOpenAIModelAliasSpelling(modelID)
	for _, family := range []string{"gpt-5.4", "gpt-5.5", "gpt-5.6"} {
		if normalized == family || strings.HasPrefix(normalized, family+"-") {
			return true
		}
	}
	// GPT-6 models advertise Fast via service_tier=priority in public model metadata.
	return isOpenAIGPT6Model(modelID)
}

func configuredCodexSupportsUltrafastServiceTier(modelID string) bool {
	var model struct {
		ServiceTiers []configuredCodexServiceTier `json:"service_tiers"`
	}
	if raw := bundledCodexModelDefault(modelID); raw == nil || json.Unmarshal(raw, &model) != nil {
		return false
	}
	for _, tier := range model.ServiceTiers {
		if tier.ID == OpenAIFastTierUltrafast {
			return true
		}
	}
	return false
}

func configuredCodexGrokReasoningLevels(modelID string) []configuredCodexReasoningLevel {
	levels := []configuredCodexReasoningLevel{
		{Effort: "low", Description: "Fast responses with lighter reasoning"},
		{Effort: "medium", Description: "Balanced reasoning for most coding tasks"},
		{Effort: "high", Description: "Greater reasoning depth for coding and agent tasks"},
	}
	if GrokSupportsXHighReasoningEffort(modelID) {
		levels = append(levels, configuredCodexReasoningLevel{
			Effort:      "xhigh",
			Description: "Extra-high reasoning depth for difficult tasks",
		})
	}
	return levels
}

func configuredCodexClaudeReasoningLevels(modelID string) []configuredCodexReasoningLevel {
	descriptions := map[string]string{
		"low":    "Fast responses with lighter reasoning",
		"medium": "Balanced reasoning for most coding tasks",
		"high":   "Greater reasoning depth for coding and agent tasks",
		"xhigh":  "Extra-high reasoning depth for difficult tasks",
		"max":    "Maximum reasoning depth for complex tasks",
	}
	levels := claude.EffortLevelsForModel(modelID)
	out := make([]configuredCodexReasoningLevel, 0, len(levels))
	for _, effort := range levels {
		out = append(out, configuredCodexReasoningLevel{
			Effort:      effort,
			Description: descriptions[effort],
		})
	}
	return out
}

func claudeCodexDefaultReasoningLevel(levels []configuredCodexReasoningLevel) string {
	for _, preferred := range []string{"medium", "high", "low"} {
		for _, level := range levels {
			if level.Effort == preferred {
				return preferred
			}
		}
	}
	if len(levels) == 0 {
		return ""
	}
	return levels[0].Effort
}

func configuredCodexGPTReasoningLevels(modelID string) []configuredCodexReasoningLevel {
	levels := []configuredCodexReasoningLevel{
		{Effort: "low", Description: "Fast responses with lighter reasoning"},
		{Effort: "medium", Description: "Balanced reasoning for most coding tasks"},
		{Effort: "high", Description: "Greater reasoning depth for coding and agent tasks"},
		{Effort: "xhigh", Description: "Extra-high reasoning depth for difficult tasks"},
	}
	normalized := getNormalizedCodexModel(modelID)
	if isOpenAIGPT56Model(modelID) || isOpenAIGPT6Model(modelID) {
		levels = append(levels, configuredCodexReasoningLevel{
			Effort:      "max",
			Description: "Maximum reasoning depth for complex tasks",
		})
	}
	if isOpenAIGPT6AstraModel(modelID) || openai.IsGPT61SolModelSpelling(modelID) || openai.IsGPT61TerraModelSpelling(modelID) || normalized == "gpt-6-sol" || normalized == "gpt-5.6-sol" || normalized == "gpt-5.6-terra" {
		levels = append(levels, configuredCodexReasoningLevel{
			Effort:      "ultra",
			Description: "Maximum reasoning with automatic task delegation",
		})
	}
	return levels
}

// codexGPTIdentityPatterns match the GPT self-identification that the bundled
// Codex prompts open with:
//   - "You are Codex, a coding agent based on GPT-5." / "…an agent based on GPT-6." / "You are Codex, based on GPT-5."
//   - "You are GPT-5.1 running in the Codex CLI, …"
var codexGPTIdentityPatterns = []struct {
	re   *regexp.Regexp
	repl string
}{
	{regexp.MustCompile(`,?\s*based on GPT-\d+(?:\.\d+)?(?:-[A-Za-z0-9]+)*`), ""},
	{regexp.MustCompile(`\bYou are GPT-\d+(?:\.\d+)?(?:-[A-Za-z0-9]+)*`), "You are Codex"},
}

// codexInstructionsTemplateForModel returns the Codex base prompt advertised for
// modelID in the models manifest.
//
// DeepSeek shares the administrator's Cyber prompt verbatim. OpenAI GPT models
// keep the bundled prompt. Other families (Gemini, Claude, Grok, gpt-oss, aliases)
// get the same prompt without the GPT self-identification: the claim is false
// for those models, and Google's Antigravity backend answers requests whose
// system prompt is the Codex prompt carrying a "GPT-5" identity with
// 429 RESOURCE_EXHAUSTED — which also puts the account into rate-limit
// cooldown. Codex sends this template as `instructions` for the selected model.
func codexInstructionsTemplateForModel(modelID string) string {
	if usesDeepSeekCodexProfile(modelID) {
		return deepSeekCodexInstructions
	}
	base := openai.CodexBaseInstructionsForModel(modelID)
	if codexModelKeepsGPTIdentity(modelID) {
		return base
	}
	for _, p := range codexGPTIdentityPatterns {
		base = p.re.ReplaceAllString(base, p.repl)
	}
	return base
}

// codexModelKeepsGPTIdentity reports whether modelID is an OpenAI GPT model
// whose Codex prompt may claim a GPT identity. gpt-oss models are open-weight
// and typically served by non-OpenAI providers, so they do not.
func codexModelKeepsGPTIdentity(modelID string) bool {
	return isOpenAICodexGPTModel(modelID) &&
		!strings.HasPrefix(canonicalizeOpenAIModelAliasSpelling(modelID), "gpt-oss")
}

func isOpenAICodexGPTModel(modelID string) bool {
	normalized := canonicalizeOpenAIModelAliasSpelling(modelID)
	if normalized == "" || strings.HasPrefix(normalized, "gpt-image") {
		return false
	}
	return strings.HasPrefix(normalized, "gpt-")
}

func isOpenAICodexReasoningGPTModel(modelID string) bool {
	normalized := canonicalizeOpenAIModelAliasSpelling(modelID)
	return isOpenAIGPT6Model(normalized) || strings.HasPrefix(normalized, "gpt-5")
}

func isOpenAICodexImageInputModel(modelID string) bool {
	normalized := canonicalizeOpenAIModelAliasSpelling(modelID)
	return isOpenAIGPT6Model(normalized) ||
		strings.HasPrefix(normalized, "gpt-5") ||
		strings.HasPrefix(normalized, "gpt-4o") ||
		strings.HasPrefix(normalized, "gpt-4.1") ||
		strings.HasPrefix(normalized, "gpt-4.5") ||
		strings.HasPrefix(normalized, "gpt-4-turbo") ||
		strings.HasPrefix(normalized, "gpt-4-vision")
}

func isOfficialOpenAICodexCatalogModel(modelID string) bool {
	normalized := strings.ToLower(codexProviderQualifiedModelID(modelID))
	if normalized == "" || isCodexDedicatedMediaModel(normalized) {
		return false
	}
	if strings.HasPrefix(normalized, "codex-") {
		return true
	}
	if strings.HasPrefix(normalized, "o1") || strings.HasPrefix(normalized, "o3") || strings.HasPrefix(normalized, "o4") {
		return true
	}
	if !strings.HasPrefix(normalized, "gpt-") {
		return false
	}
	for _, incompatibleFamily := range []string{"audio", "realtime", "transcribe", "tts"} {
		if strings.Contains(normalized, incompatibleFamily) {
			return false
		}
	}
	return true
}

func openaiCodexDisplayName(modelID string) string {
	normalized := canonicalizeOpenAIModelAliasSpelling(modelID)
	if normalized == "" {
		return modelID
	}
	for _, model := range openai.DefaultModels {
		if strings.EqualFold(model.ID, normalized) && strings.TrimSpace(model.DisplayName) != "" {
			return model.DisplayName
		}
	}
	return modelID
}

func deepSeekCodexDisplayName(modelID string) string {
	switch strings.ToLower(strings.TrimSpace(modelID)) {
	case "deepseek-v4-pro", "deepseek-4-pro":
		return "DeepSeek V4 Pro"
	case "deepseek-v4-flash", "deepseek-4-flash":
		return "DeepSeek V4 Flash"
	default:
		return modelID
	}
}

// deepSeekDefaultReasoningEffort is the default level of DeepSeek's
// low/high/max reasoning scale.
const deepSeekDefaultReasoningEffort = "high"

func isDeepSeekCodexModel(modelID string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(modelID)), "deepseek-")
}

var deepSeekFlashCodexModelPattern = regexp.MustCompile(`(?i)^deepseek-(?:v?[0-9]+(?:\.[0-9]+)*-)?flash(?:$|[-:])`)

func isDeepSeekFlashCodexModel(modelID string) bool {
	return deepSeekFlashCodexModelPattern.MatchString(codexProviderQualifiedModelID(modelID))
}

func isGrokCodexModel(modelID string) bool {
	return xai.IsGrokModelID(modelID)
}

func grokCodexSupportsReasoningEffort(modelID string) bool {
	if grokSupportsReasoningEffort(modelID) {
		return true
	}
	canonical := xai.ResolveGrokTextResponsesModelID(modelID)
	if canonical == "" || strings.EqualFold(canonical, modelID) {
		return false
	}
	return grokSupportsReasoningEffort(canonical)
}

func grokCodexDisplayName(modelID string) string {
	normalized := strings.ToLower(xai.StripGrokProviderPrefix(strings.TrimSpace(modelID)))
	if normalized == "" {
		return modelID
	}
	if name := grokDefaultDisplayName(normalized); name != "" {
		return name
	}
	canonical := strings.ToLower(xai.ResolveGrokTextResponsesModelID(normalized))
	if canonical != "" && canonical != normalized {
		if name := grokDefaultDisplayName(canonical); name != "" {
			return name
		}
	}
	return modelID
}

func grokDefaultDisplayName(modelID string) string {
	for _, model := range xai.DefaultModels() {
		if model.ID == modelID {
			return strings.TrimSpace(model.DisplayName)
		}
	}
	return ""
}

func grokCodexContextWindow(modelID string) int64 {
	normalized := strings.ToLower(xai.StripGrokProviderPrefix(strings.TrimSpace(modelID)))
	if strings.HasPrefix(normalized, "grok-build") {
		return configuredCodexGrokBuildContext
	}
	return configuredCodexGrokContext
}

func isClaudeCodexModel(modelID string) bool {
	platform, detected := DetectModelPlatform(modelID)
	return detected && platform == PlatformAnthropic
}

func claudeCodexDisplayName(modelID string) string {
	normalized := strings.ToLower(codexProviderQualifiedModelID(modelID))
	normalized = strings.TrimPrefix(normalized, "anthropic.")
	if normalized == "" {
		return modelID
	}
	for _, model := range claude.DefaultModels {
		if strings.EqualFold(model.ID, normalized) && strings.TrimSpace(model.DisplayName) != "" {
			return model.DisplayName
		}
	}
	if canonical, ok := claude.ModelIDOverrides[normalized]; ok {
		for _, model := range claude.DefaultModels {
			if model.ID == canonical && strings.TrimSpace(model.DisplayName) != "" {
				return model.DisplayName
			}
		}
	}
	return modelID
}

// BuildCodexModelsManifest builds a standalone Codex model catalog for models
// routed through a custom provider. The response is also suitable for saving
// as model_catalog_json in clients that do not refresh custom-provider catalogs.
func BuildCodexModelsManifest(modelIDs []string) ([]byte, error) {
	return buildCodexModelsManifest(modelIDs, nil, nil, nil, nil, false)
}

// BuildCodexModelsManifestForGroup derives input capabilities from the
// concrete Responses route and group accounts behind a group. Unknown or mixed
// capabilities fail closed to the text-only descriptor used by the standalone
// builder. Caller-supplied model IDs still decide which slugs appear; advertised
// capabilities intersect all active group members that map the alias, including
// accounts that are not currently schedulable.
func (s *GatewayService) BuildCodexModelsManifestForGroup(
	ctx context.Context,
	group *Group,
	platformOverride string,
	modelIDs []string,
) ([]byte, error) {
	if s == nil || s.accountRepo == nil || group == nil {
		return BuildCodexModelsManifest(modelIDs)
	}
	effectivePlatform := strings.TrimSpace(platformOverride)
	if effectivePlatform == "" {
		effectivePlatform = group.Platform
	}
	if effectivePlatform != PlatformComposite && !isConcreteRequestPlatform(effectivePlatform) {
		return BuildCodexModelsManifest(modelIDs)
	}

	_, catalog, err := s.loadCatalogAccounts(ctx, group.ID)
	if err != nil {
		return BuildCodexModelsManifest(modelIDs)
	}
	var compositeRoutes []CompositeModelRoute
	compositeRoutesAvailable := true
	if effectivePlatform == PlatformComposite && s.compositeResolver != nil && s.compositeResolver.repo != nil {
		compositeRoutes, err = s.compositeResolver.repo.ListByGroup(ctx, group.ID, false)
		if err != nil {
			compositeRoutesAvailable = false
		}
	}
	return buildCodexModelsManifestForAccounts(
		effectivePlatform,
		modelIDs,
		catalog,
		group,
		compositeRoutes,
		compositeRoutesAvailable,
	)
}

func buildCodexModelsManifestForAccounts(
	effectivePlatform string,
	modelIDs []string,
	accounts []Account,
	group *Group,
	compositeRoutes []CompositeModelRoute,
	compositeRoutesAvailable bool,
) ([]byte, error) {
	if effectivePlatform == PlatformOpenAI {
		modelIDs = filterRetiredOpenAIModelIDs(accounts, modelIDs)
	} else if effectivePlatform == PlatformComposite {
		filtered := make([]string, 0, len(modelIDs))
		for _, modelID := range modelIDs {
			platform, target, resolved := resolveCodexCompositeModelTarget(modelID, accounts, compositeRoutes, compositeRoutesAvailable)
			if resolved && platform == PlatformOpenAI && openAIModelRetiredForAccounts(accounts, target) {
				continue
			}
			filtered = append(filtered, modelID)
		}
		modelIDs = filtered
	}
	imageInputModels := make(map[string]bool, len(modelIDs))
	searchToolModels := make(map[string]bool, len(modelIDs))
	metadataModels := codexCatalogMetadataModels(
		effectivePlatform,
		modelIDs,
		accounts,
		compositeRoutes,
		compositeRoutesAvailable,
	)
	modelMetadata := make(map[string]codexModelMetadataOverride, len(modelIDs))
	for _, modelID := range modelIDs {
		modelID = strings.TrimSpace(modelID)
		if groupCodexModelSupportsImageInput(
			effectivePlatform,
			modelID,
			accounts,
			compositeRoutes,
			compositeRoutesAvailable,
		) {
			imageInputModels[modelID] = true
		}
		if groupCodexModelSupportsSearchTool(
			effectivePlatform,
			modelID,
			accounts,
			compositeRoutes,
			compositeRoutesAvailable,
		) {
			searchToolModels[modelID] = true
		}
		if metadata, ok := groupCodexModelMetadata(
			effectivePlatform,
			modelID,
			accounts,
			group,
			compositeRoutes,
			compositeRoutesAvailable,
		); ok {
			modelMetadata[modelID] = metadata
		}
	}
	for modelID, target := range metadataModels {
		if group == nil || !group.DeepSeekCyberCatalogOverride || target != deepSeekFlashCyberCatalogModel {
			continue
		}
		platform := effectivePlatform
		lookupModel := modelID
		if platform == PlatformComposite {
			platform, lookupModel, _ = resolveCodexCompositeModelTarget(modelID, accounts, compositeRoutes, compositeRoutesAvailable)
		}
		routed := codexModelRoutingAccountIDs(group, modelID)
		var publicMetadata []UpstreamModelMetadata
		for i := range accounts {
			account := &accounts[i]
			if !codexAccountServesPlatformModel(account, platform, modelID) || !account.IsModelSupported(lookupModel) || (len(routed) > 0 && !containsInt64(routed, account.ID)) {
				continue
			}
			if metadata, ok := account.GetUpstreamModelMetadata(modelID); ok {
				publicMetadata = append(publicMetadata, metadata)
			}
		}
		if len(publicMetadata) > 0 {
			delete(metadataModels, modelID)
			modelMetadata[modelID] = intersectUpstreamModelMetadata(modelID, publicMetadata)
			imageInputModels[modelID] = stringSliceContains(modelMetadata[modelID].InputModalities, "image")
			continue
		}
		if lookupOfficialCodexCatalogModel(bundledOfficialCodexDescriptors, modelID) != nil {
			delete(metadataModels, modelID)
			delete(modelMetadata, modelID)
		}
	}
	return buildCodexModelsManifest(modelIDs, imageInputModels, searchToolModels, metadataModels, modelMetadata, group != nil && group.DeepSeekCyberCatalogOverride)
}

func buildCodexModelsManifest(
	modelIDs []string,
	imageInputModels map[string]bool,
	searchToolModels map[string]bool,
	metadataModels map[string]string,
	modelMetadata map[string]codexModelMetadataOverride,
	deepSeekCyberOverride bool,
) ([]byte, error) {
	seen := make(map[string]struct{}, len(modelIDs))
	models := make([]json.RawMessage, 0, len(modelIDs))
	for _, modelID := range modelIDs {
		modelID = strings.TrimSpace(modelID)
		if modelID == "" {
			continue
		}
		if _, exists := seen[modelID]; exists {
			continue
		}
		metadataModelID := strings.TrimSpace(metadataModels[modelID])
		if metadataModelID == "" {
			metadataModelID = modelID
		}
		if isCodexDedicatedMediaModel(modelID) || isCodexDedicatedMediaModel(metadataModelID) || modelMetadata[modelID].nonChat() {
			continue
		}
		seen[modelID] = struct{}{}
		if deepSeekCyberOverride && (modelID == deepSeekFlashCyberCatalogModel || metadataModelID == deepSeekFlashCyberCatalogModel) {
			encoded, err := projectDeepSeekFlashCyberDescriptor(modelID)
			if err != nil {
				return nil, err
			}
			models = append(models, encoded)
			continue
		}
		descriptor := newConfiguredCodexModelDescriptor(metadataModelID)
		descriptor.Slug = modelID
		descriptor.SupportsSearchTool = searchToolModels[modelID] && !usesDeepSeekCodexProfile(metadataModelID)
		if metadata, ok := modelMetadata[modelID]; ok {
			applyUpstreamModelMetadataToCodexDescriptor(&descriptor, metadata)
		}
		if imageInputModels[modelID] {
			// Apply the capability-derived modality after upstream metadata so
			// a stale official Astra snapshot cannot downgrade the catalog.
			descriptor.InputModalities = []string{"text", "image"}
		}
		descriptor.InputModalities = codexAudioInputModalities(descriptor.InputModalities, modelMetadata[modelID].audioInput)
		if metadataModelID != modelID {
			descriptor.DisplayName = modelID
			descriptor.Description = configuredCodexCustomDescription
			if usesDeepSeekCodexProfile(modelID) {
				descriptor.applyDeepSeekProfile()
			}
		}
		encoded, err := json.Marshal(descriptor)
		if err != nil {
			return nil, err
		}
		if capabilities := modelMetadata[modelID].CodexToolCapabilities; len(capabilities) > 0 {
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(encoded, &fields); err != nil {
				return nil, err
			}
			applyCodexToolCapabilities(fields, capabilities, true)
			if usesDeepSeekCodexProfile(modelID) || usesDeepSeekCodexProfile(metadataModelID) {
				if _, err := applyDeepSeekCodexProfile(fields); err != nil {
					return nil, err
				}
			}
			encoded, err = json.Marshal(fields)
			if err != nil {
				return nil, err
			}
		}
		models = append(models, encoded)
	}
	return json.Marshal(struct {
		Models []json.RawMessage `json:"models"`
	}{Models: models})
}

func codexAudioInputModalities(modalities []string, supported bool) []string {
	if !supported {
		return slices.DeleteFunc(modalities, func(modality string) bool { return modality == "audio" })
	}
	if !slices.Contains(modalities, "audio") {
		return append(modalities, "audio")
	}
	return modalities
}

func codexCatalogMetadataModels(
	platform string,
	modelIDs []string,
	accounts []Account,
	compositeRoutes []CompositeModelRoute,
	compositeRoutesAvailable bool,
) map[string]string {
	metadataModels := make(map[string]string, len(modelIDs))
	for _, modelID := range modelIDs {
		modelID = strings.TrimSpace(modelID)
		if modelID == "" {
			continue
		}
		metadataModelID := resolveCodexCatalogMetadataModel(
			platform,
			modelID,
			accounts,
			compositeRoutes,
			compositeRoutesAvailable,
		)
		if metadataModelID != "" && metadataModelID != modelID {
			metadataModels[modelID] = metadataModelID
		}
	}
	return metadataModels
}

func resolveCodexCatalogMetadataModel(
	platform string,
	modelID string,
	accounts []Account,
	compositeRoutes []CompositeModelRoute,
	compositeRoutesAvailable bool,
) string {
	modelID = strings.TrimSpace(modelID)
	if modelID == "" {
		return ""
	}
	if platform == PlatformComposite {
		if !compositeRoutesAvailable {
			return modelID
		}
		if route, matched := matchCompositeRoute(compositeRoutes, modelID, CompositeRouteEndpointResponses); matched {
			if upstreamModel := strings.TrimSpace(route.UpstreamModel); upstreamModel != "" {
				return upstreamModel
			}
			return modelID
		}
		if codexCompositeRouteMatchesModel(compositeRoutes, modelID) {
			return modelID
		}

		claimedPlatforms := make(map[string]struct{})
		for _, account := range accounts {
			accountPlatform := strings.TrimSpace(account.Platform)
			if !isConcreteRequestPlatform(accountPlatform) || !codexExplicitModelMappingClaims(account, modelID) {
				continue
			}
			claimedPlatforms[accountPlatform] = struct{}{}
		}
		if len(claimedPlatforms) > 1 {
			return modelID
		}
		for accountPlatform := range claimedPlatforms {
			return uniqueCodexMappedModel(accounts, accountPlatform, modelID)
		}

		detectedPlatform, detected := DetectModelPlatform(modelID)
		if !detected {
			return modelID
		}
		platform = detectedPlatform
	}
	return uniqueCodexMappedModel(accounts, platform, modelID)
}

func uniqueCodexMappedModel(accounts []Account, platform string, modelID string) string {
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
	if len(targets) != 1 {
		return modelID
	}
	for target := range targets {
		return target
	}
	return modelID
}

func groupCodexModelSupportsImageInput(
	platform string,
	modelID string,
	accounts []Account,
	compositeRoutes []CompositeModelRoute,
	compositeRoutesAvailable bool,
) bool {
	modelID = strings.TrimSpace(modelID)
	if modelID == "" {
		return false
	}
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
			return false
		}
	}
	switch platform {
	case PlatformOpenAI, PlatformGrok, PlatformDeepseek, PlatformMiniMax, PlatformOpenCodeGo, PlatformCommandCode, PlatformOllamaCloud,
		PlatformAnthropic:
	default:
		return false
	}

	candidates := 0
	for i := range accounts {
		account := &accounts[i]
		if account.Platform != platform || !account.IsModelSupported(upstreamModel) {
			continue
		}
		candidates++
		if !accountCodexModelSupportsImageInput(account, account.GetMappedModel(upstreamModel)) {
			return false
		}
	}
	return candidates > 0
}

// groupCodexModelSupportsSearchTool advertises client-side tool discovery only
// when every account that may serve the model uses the gateway's Responses to
// Chat Completions bridge. Native Responses routes must declare the capability
// in their upstream Codex manifest instead of having it inferred here.
func groupCodexModelSupportsSearchTool(
	platform string,
	modelID string,
	accounts []Account,
	compositeRoutes []CompositeModelRoute,
	compositeRoutesAvailable bool,
) bool {
	modelID = strings.TrimSpace(modelID)
	if modelID == "" {
		return false
	}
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
			return false
		}
	}
	if platform != PlatformOpenAI {
		return false
	}

	candidates := 0
	for i := range accounts {
		account := &accounts[i]
		if account.Platform != platform || !account.IsModelSupported(upstreamModel) {
			continue
		}
		candidates++
		if !shouldForwardOpenAIResponsesViaRawChatCompletions(account) {
			return false
		}
	}
	return candidates > 0
}

func resolveCodexCompositeModelTarget(
	modelID string,
	accounts []Account,
	routes []CompositeModelRoute,
	routesAvailable bool,
) (string, string, bool) {
	if !routesAvailable {
		return "", "", false
	}
	if route, matched := matchCompositeRoute(routes, modelID, CompositeRouteEndpointResponses); matched {
		upstreamModel := strings.TrimSpace(route.UpstreamModel)
		if upstreamModel == "" {
			upstreamModel = modelID
		}
		return route.TargetPlatform, upstreamModel, true
	}
	if codexCompositeRouteMatchesModel(routes, modelID) {
		return "", "", false
	}

	claimedPlatforms := make(map[string]struct{})
	for _, account := range accounts {
		platform := strings.TrimSpace(account.Platform)
		if !isConcreteRequestPlatform(platform) || !codexExplicitModelMappingClaims(account, modelID) {
			continue
		}
		claimedPlatforms[platform] = struct{}{}
	}
	if len(claimedPlatforms) > 1 {
		return "", "", false
	}
	for platform := range claimedPlatforms {
		return platform, modelID, true
	}

	platform, detected := DetectModelPlatform(modelID)
	if !detected {
		return "", "", false
	}
	return platform, modelID, true
}

func codexCompositeRouteMatchesModel(routes []CompositeModelRoute, modelID string) bool {
	for _, route := range routes {
		publicModel := strings.TrimSpace(route.PublicModel)
		if publicModel == "" {
			continue
		}
		switch normalizeCompositeRouteMatchType(route.MatchType) {
		case CompositeRouteMatchPrefix:
			if strings.HasPrefix(modelID, publicModel) {
				return true
			}
		default:
			if modelID == publicModel {
				return true
			}
		}
	}
	return false
}

func codexExplicitModelMappingClaims(account Account, modelID string) bool {
	if account.Credentials == nil || strings.TrimSpace(modelID) == "" {
		return false
	}
	mapped := strings.TrimSpace(account.GetModelMapping()[modelID])
	return mapped != ""
}

// ImageInputModelsExtraKey is an optional account extra key, set through the
// admin account API, that lists upstream model IDs accepting image input.
// It covers models that neither the upstream model list nor models.dev
// describes, such as multimodal models served by vLLM or SGLang. Declared
// models advertise image input ahead of synced metadata and name fallbacks.
const ImageInputModelsExtraKey = "image_input_models"

// accountDeclaresImageInputModel reports whether the account lists
// upstreamModel under ImageInputModelsExtraKey, ignoring case.
func accountDeclaresImageInputModel(account *Account, upstreamModel string) bool {
	model := strings.TrimSpace(upstreamModel)
	if account == nil || account.Extra == nil || model == "" {
		return false
	}
	declared, _ := account.Extra[ImageInputModelsExtraKey].([]any)
	for _, value := range declared {
		if name, ok := value.(string); ok && strings.EqualFold(strings.TrimSpace(name), model) {
			return true
		}
	}
	return false
}

// isClaudeCodexImageInputFallbackModel reports whether a mapped upstream model
// name is an actual Claude model, rather than merely being routed through a
// provider-qualified Anthropic-compatible endpoint. Account declarations and
// synced metadata are checked before this fallback.
func isClaudeCodexImageInputFallbackModel(modelID string) bool {
	normalized := strings.ToLower(strings.TrimSpace(modelID))
	for {
		previous := normalized
		for _, prefix := range []string{"models/", "anthropic/", "claude/", "anthropic."} {
			if strings.HasPrefix(normalized, prefix) {
				normalized = normalized[len(prefix):]
				break
			}
		}
		for _, prefix := range bedrockCrossRegionPrefixes {
			if strings.HasPrefix(normalized, prefix) {
				normalized = normalized[len(prefix):]
				break
			}
		}
		if normalized == previous {
			break
		}
	}
	return strings.HasPrefix(normalized, "claude-")
}

// The MiniMax Codex catalog declares text and image input. Infer this only
// for documented models on the actual official route. Relays can declare
// their own capabilities through metadata or image_input_models.
// https://platform.minimax.io/docs/m-plan/codex
func officialMiniMaxCodexImageInput(account *Account, upstreamModel string) bool {
	if account.Type != AccountTypeAPIKey || (account.Platform != PlatformMiniMax && account.Platform != PlatformOpenAI) {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(upstreamModel)) {
	case "minimax-m3", "minimax-m3.1-flash", "minimax-m4", "minimax-m4-highspeed":
	default:
		return false
	}
	baseURL := account.GetOpenAIBaseURL()
	if account.IsMiniMax() && account.IsAdaptiveAPIProtocol() {
		baseURL = account.GetCNProtocolBaseURL(APIProtocolResponses)
	}
	parsed, err := url.Parse(baseURL)
	if err != nil || parsed.Scheme != "https" || parsed.User != nil {
		return false
	}
	switch strings.ToLower(parsed.Hostname()) {
	case "api.minimaxi.com", "api.minimax.cn", "api.minimax.io", "api-us.minimax.io":
		return true
	}
	return false
}

func accountCodexModelSupportsImageInput(account *Account, upstreamModel string) bool {
	if account == nil {
		return false
	}
	switch account.Platform {
	case PlatformOpenAI, PlatformDeepseek, PlatformMiniMax, PlatformOpenCodeGo, PlatformCommandCode, PlatformOllamaCloud:
		if accountDeclaresImageInputModel(account, upstreamModel) {
			return true
		}
		metadata, _ := account.GetUpstreamModelMetadata(upstreamModel)
		if modalities := normalizeCodexInputModalities(metadata.InputModalities); len(modalities) > 0 {
			// Official GPT-6 Astra metadata briefly shipped with a stale
			// text-only modality list. Keep explicit provider metadata
			// authoritative for compatible hosts, but repair that stale
			// official snapshot at the capability boundary.
			if isOpenAIGPT6AstraModel(upstreamModel) && isOfficialOpenAICodexAccount(account) {
				return true
			}
			return stringSliceContains(modalities, "image")
		}
		if officialMiniMaxCodexImageInput(account, upstreamModel) {
			return true
		}
		if isDeepSeekFlashCodexModel(upstreamModel) {
			return metadata.InputModalities == nil
		}
		if account.Platform != PlatformOpenAI || !isOpenAICodexImageInputModel(upstreamModel) {
			return false
		}
		if account.IsOpenAIOAuth() {
			return true
		}
		if !account.IsOpenAIApiKey() {
			return false
		}
		// Compatible model lists often omit modalities. Preserve the known GPT
		// fallback unless a synced snapshot above explicitly narrows it.
		return true
	case PlatformGrok:
		if !isOfficialGrokCodexBaseURL(account.GetGrokBaseURL()) {
			return false
		}
		canonical := xai.ResolveGrokTextResponsesModelID(upstreamModel)
		return isGrokCodexImageInputModel(canonical)
	case PlatformAnthropic:
		// Anthropic platform accounts serve Claude models and, through
		// Anthropic-compatible hosts, third-party models. Explicit account
		// declarations and synced upstream metadata stay authoritative; the
		// model name is only a fallback, because Claude 3 and later accept
		// image input while a non-Claude name must keep the text-only default.
		if accountDeclaresImageInputModel(account, upstreamModel) {
			return true
		}
		if metadata, ok := account.GetUpstreamModelMetadata(upstreamModel); ok {
			if modalities := normalizeCodexInputModalities(metadata.InputModalities); len(modalities) > 0 {
				return stringSliceContains(modalities, "image")
			}
		}
		return isClaudeCodexImageInputFallbackModel(upstreamModel)
	default:
		return false
	}
}

func isOfficialOpenAICodexAccount(account *Account) bool {
	if account == nil || account.Platform != PlatformOpenAI {
		return false
	}
	if account.IsOpenAIOAuth() {
		return true
	}
	if catalogURL := openAIAPIKeyCustomModelCatalogURL(account); catalogURL != "" && !strings.HasPrefix(catalogURL, "/") {
		return isOfficialOpenAIModelsBaseURL(catalogURL)
	}
	return account.IsOpenAIApiKey() && isOfficialOpenAIModelsBaseURL(account.GetOpenAIBaseURL())
}

func isGrokCodexImageInputModel(model string) bool {
	switch strings.ToLower(strings.TrimSpace(model)) {
	case "grok-4.3",
		"grok-4.5",
		"grok-4.6",
		"grok-4.7",
		"grok-build-0.1",
		"grok-4.20-0309-reasoning",
		"grok-4.20-0309-non-reasoning",
		"grok-4.20-multi-agent-0309":
		return true
	default:
		return false
	}
}

func isOfficialGrokCodexBaseURL(raw string) bool {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.Host == "" {
		return false
	}
	return xai.IsOfficialBaseURLHost(strings.TrimSuffix(parsed.Hostname(), "."))
}

// BuildDeepSeekCodexModelsManifest preserves the historical entry point for
// callers that still use the provider-specific function name.
func BuildDeepSeekCodexModelsManifest(modelIDs []string) ([]byte, error) {
	return BuildCodexModelsManifest(modelIDs)
}

// mergeConfiguredCodexModelsManifest applies the group's membership policy and
// lists every retained model in the picker. keepHiddenAutoModes also retains
// automatic modes (codex-auto-*) hidden by the source; other automatic modes
// still require explicit selection.
func mergeConfiguredCodexModelsManifest(
	body []byte,
	configuredModels []string,
	group *Group,
	accounts []Account,
	channelFilter ChannelModelFilter,
	keepHiddenAutoModes bool,
) ([]byte, bool, error) {
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(body, &envelope); err != nil {
		return nil, false, err
	}
	var upstreamModels []json.RawMessage
	if err := json.Unmarshal(envelope["models"], &upstreamModels); err != nil {
		return nil, false, err
	}

	selectedModels := group.ModelAllowlist.Models
	filterBySelection := group.ModelAllowlistEnabled()
	selected := make(map[string]struct{}, len(selectedModels))
	for _, modelID := range selectedModels {
		modelID = strings.TrimSpace(modelID)
		if modelID != "" {
			selected[modelID] = struct{}{}
		}
	}
	// 白名单条目匹配统一走 GroupModelAllowlist.Allows（通配条目按前缀展开）。
	allowlist := GroupModelAllowlist{Enabled: filterBySelection, Models: selectedModels}
	allowed := func(id string) bool {
		return (!filterBySelection || allowlist.Allows(id)) && (channelFilter == nil || channelFilter(id))
	}
	seen := make(map[string]struct{}, len(upstreamModels)+len(configuredModels))
	merged := make([]json.RawMessage, 0, len(upstreamModels)+len(configuredModels))
	changed := false
	for _, rawModel := range upstreamModels {
		var descriptor struct {
			Slug string `json:"slug"`
		}
		if err := json.Unmarshal(rawModel, &descriptor); err != nil || strings.TrimSpace(descriptor.Slug) == "" {
			if filterBySelection || channelFilter != nil {
				changed = true
				continue
			}
			merged = append(merged, rawModel)
			continue
		}
		descriptor.Slug = strings.TrimSpace(descriptor.Slug)
		if isCodexDedicatedMediaModel(descriptor.Slug) {
			changed = true
			continue
		}
		if !allowed(descriptor.Slug) {
			changed = true
			continue
		}
		if strings.HasPrefix(descriptor.Slug, codexAutoModelPrefix) {
			_, explicitlyEnabled := selected[descriptor.Slug]
			explicitlyEnabled = filterBySelection && explicitlyEnabled
			if !explicitlyEnabled && (!keepHiddenAutoModes || !codexModelHidden(rawModel)) {
				changed = true
				continue
			}
		}
		visibleModel, modelChanged, err := listedCodexModel(rawModel, descriptor.Slug)
		if err != nil {
			return nil, false, err
		}
		changed = changed || modelChanged
		seen[descriptor.Slug] = struct{}{}
		merged = append(merged, visibleModel)
	}

	for _, modelID := range configuredModels {
		if isCodexDedicatedMediaModel(modelID) {
			continue
		}
		if !allowed(modelID) {
			continue
		}
		if strings.HasPrefix(modelID, codexAutoModelPrefix) {
			if _, explicitlyEnabled := selected[modelID]; !filterBySelection || !explicitlyEnabled {
				continue
			}
		}
		if _, exists := seen[modelID]; exists {
			continue
		}
		descriptor := newConfiguredCodexModelDescriptor(modelID)
		if !usesDeepSeekCodexProfile(modelID) && usesDeepSeekCodexProfile(openAIGroupCatalogMetadataTarget(group, accounts, modelID)) {
			descriptor.applyDeepSeekProfile()
		}
		rawModel, err := json.Marshal(descriptor)
		if err != nil {
			return nil, false, err
		}
		merged = append(merged, rawModel)
		seen[modelID] = struct{}{}
		changed = true
	}
	if !changed {
		return body, false, nil
	}

	rawModels, err := json.Marshal(merged)
	if err != nil {
		return nil, false, err
	}
	envelope["models"] = rawModels
	mergedBody, err := json.Marshal(envelope)
	if err != nil {
		return nil, false, err
	}
	return mergedBody, true, nil
}

// codexModelHidden reports whether a manifest entry is hidden from the picker.
func codexModelHidden(rawModel json.RawMessage) bool {
	var descriptor struct {
		Visibility string `json:"visibility"`
	}
	if err := json.Unmarshal(rawModel, &descriptor); err != nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(descriptor.Visibility), "hide")
}

func completeCodexTruncationPolicy(fields map[string]json.RawMessage) (bool, error) {
	return mergeMissingCodexModelFields(fields, map[string]json.RawMessage{"truncation_policy": defaultCodexTruncationJSON})
}

func listedCodexModel(rawModel json.RawMessage, modelID string) (json.RawMessage, bool, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(rawModel, &fields); err != nil {
		return nil, false, err
	}
	changed, err := completeCodexTruncationPolicy(fields)
	if err != nil {
		return nil, false, err
	}
	if usesDeepSeekCodexProfile(modelID) {
		updated, err := applyDeepSeekCodexProfile(fields)
		if err != nil {
			return nil, false, err
		}
		changed = changed || updated
	}
	if !changed && string(fields["visibility"]) == `"list"` {
		return rawModel, false, nil
	}
	fields["visibility"] = json.RawMessage(`"list"`)
	updated, err := json.Marshal(fields)
	if err != nil {
		return nil, false, err
	}
	return updated, true, nil
}

type codexModelsManifestUpstreamError struct {
	err               error
	retryable         bool
	statusCode        int
	headers           http.Header
	body              []byte
	credentialAccount *Account
}

func (e *codexModelsManifestUpstreamError) Error() string { return e.err.Error() }

func (e *codexModelsManifestUpstreamError) Unwrap() error { return e.err }

// IsRetryableCodexModelsManifestError reports whether another selected account
// may succeed without changing the request. API key upstream 404/405 responses
// mean that the selected account does not expose a model-discovery endpoint, so
// another account may still serve the manifest. Other upstream 4xx responses,
// except 429 and ChatGPT-backend 401, are intentionally not retried. A manifest
// 401 from the ChatGPT Codex backend reflects the selected OAuth account's
// upstream token rather than the client request (the client's own API key was
// already validated locally). Custom API key upstreams keep the no-failover 401
// behavior because their /models auth semantics are not authoritative for the
// account.
func IsRetryableCodexModelsManifestError(err error) bool {
	var upstreamErr *codexModelsManifestUpstreamError
	return errors.As(err, &upstreamErr) && upstreamErr.retryable
}

func isRetryableCodexModelsManifestStatus(statusCode int, useAPIKeyUpstream bool) bool {
	return (useAPIKeyUpstream &&
		(statusCode == http.StatusNotFound || statusCode == http.StatusMethodNotAllowed)) ||
		(statusCode == http.StatusUnauthorized && !useAPIKeyUpstream) ||
		statusCode == http.StatusTooManyRequests ||
		(statusCode >= http.StatusInternalServerError && statusCode < 600)
}

func isRetryableCodexModelsManifestTransportError(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, net.ErrClosed) {
		return true
	}

	var opErr *net.OpError
	if errors.As(err, &opErr) {
		return true
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return true
	}
	var goAwayErr http2.GoAwayError
	if errors.As(err, &goAwayErr) {
		return true
	}
	var streamErr http2.StreamError
	if errors.As(err, &streamErr) {
		return true
	}
	var connectionErr http2.ConnectionError
	if errors.As(err, &connectionErr) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}

	// net/http uses unexported HTTP/2 error types, so typed matching is not
	// possible for errors produced by the standard library transport.
	message := strings.ToLower(err.Error())
	if strings.Contains(message, "http2:") &&
		(strings.Contains(message, "goaway") ||
			strings.Contains(message, "refused_stream") ||
			strings.Contains(message, "frame too large")) {
		return true
	}
	if strings.Contains(message, "stream error: stream id ") {
		return true
	}
	for _, code := range []http2.ErrCode{
		http2.ErrCodeNo,
		http2.ErrCodeProtocol,
		http2.ErrCodeInternal,
		http2.ErrCodeFlowControl,
		http2.ErrCodeSettingsTimeout,
		http2.ErrCodeStreamClosed,
		http2.ErrCodeFrameSize,
		http2.ErrCodeRefusedStream,
		http2.ErrCodeCancel,
		http2.ErrCodeCompression,
		http2.ErrCodeConnect,
		http2.ErrCodeEnhanceYourCalm,
		http2.ErrCodeInadequateSecurity,
		http2.ErrCodeHTTP11Required,
	} {
		if strings.Contains(message, "connection error: "+strings.ToLower(code.String())) {
			return true
		}
	}
	return false
}

type openAIModelsRequest struct {
	url                 string
	headers             http.Header
	requestPolicy       *openai.RequestPolicy
	nativeScope         *codexnative.Scope
	proxyURL            string
	accountID           int64
	credentialAccountID int64
	credentialAccount   *Account
	accountConcurrency  int
	useAPIKeyUpstream   bool
	// Cached bodies have already been converted to their requested format.
	standardModelsList bool
	auxiliary          bool
	// Capability consumers share the same source cache, returning its immutable
	// index instead of cloning the potentially large manifest body.
	capabilityOnly         bool
	serviceTierSnapshotKey *openAIServiceTierSnapshotKey
	// Directory-wide source failover has one budget, including detached refreshes.
	refreshDeadline time.Time
	forceRefresh    bool
}

type openAIModelsCacheSource struct {
	accountID           int64
	credentialAccountID int64
	useAPIKeyUpstream   bool
	standardModelsList  bool
	clientVersion       string
}

type openAIModelsCacheEntry struct {
	manifest   *OpenAIModelsResponse
	order      uint64
	expiresAt  time.Time
	staleUntil time.Time
	source     openAIModelsCacheSource
}

type openAIModelsCacheState uint8

const (
	openAIModelsCacheMiss openAIModelsCacheState = iota
	openAIModelsCacheFresh
	openAIModelsCacheStale
)

type openAIModelsCache struct {
	mu                sync.Mutex
	entries           map[string]openAIModelsCacheEntry
	nextOrder         uint64
	refresh           singleflight.Group
	apiKeyRefreshGate chan struct{}
	// Real responses need distinct ordering even on clocks whose resolution is
	// coarser than two back-to-back catalog fetches. Cache reads reuse their
	// original observation and never advance this clock.
	lastObservedAt        time.Time
	serviceTierSnapshots  map[openAIServiceTierSnapshotKey]openAIServiceTierSnapshot
	serviceTierWarmActive int
}

func (c *openAIModelsCache) nextObservationTime(now time.Time) time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !now.After(c.lastObservedAt) {
		now = c.lastObservedAt.Add(time.Nanosecond)
	}
	c.lastObservedAt = now
	return now
}

func (c *openAIModelsCache) get(key string, now time.Time) (*OpenAIModelsResponse, openAIModelsCacheState) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[key]
	if !ok {
		return nil, openAIModelsCacheMiss
	}
	if !now.Before(entry.staleUntil) {
		delete(c.entries, key)
		return nil, openAIModelsCacheMiss
	}
	if now.Before(entry.expiresAt) {
		return entry.manifest, openAIModelsCacheFresh
	}
	return entry.manifest, openAIModelsCacheStale
}

func (c *openAIModelsCache) set(key string, manifest *OpenAIModelsResponse, now time.Time, requests ...openAIModelsRequest) {
	if manifest == nil || len(manifest.Body) > openAIModelsCacheBodyLimit {
		return
	}
	remainingBodyBudget := openAIModelsCacheBodyLimit - len(manifest.Body)
	if len(manifest.upstreamSourceBody) > remainingBodyBudget {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = make(map[string]openAIModelsCacheEntry)
	}
	if _, exists := c.entries[key]; !exists && len(c.entries) >= openAIModelsCacheMaxEntries {
		oldestKey := ""
		var oldestOrder uint64
		for candidateKey, entry := range c.entries {
			if !now.Before(entry.staleUntil) {
				delete(c.entries, candidateKey)
				continue
			}
			if oldestKey == "" || entry.order < oldestOrder {
				oldestKey = candidateKey
				oldestOrder = entry.order
			}
		}
		if len(c.entries) >= openAIModelsCacheMaxEntries && oldestKey != "" {
			delete(c.entries, oldestKey)
		}
	}
	c.nextOrder++
	source := c.entries[key].source
	if len(requests) > 0 {
		request := requests[0]
		source = openAIModelsCacheSource{
			accountID:           request.accountID,
			credentialAccountID: request.credentialAccountID,
			useAPIKeyUpstream:   request.useAPIKeyUpstream,
			standardModelsList:  request.standardModelsList,
			clientVersion:       request.headers.Get("Version"),
		}
	}
	c.entries[key] = openAIModelsCacheEntry{
		manifest:   manifest,
		order:      c.nextOrder,
		expiresAt:  now.Add(openAIModelsCacheTTL),
		staleUntil: now.Add(openAIModelsCacheStaleTTL),
		source:     source,
	}
}

func (c *openAIModelsCache) apiKeyRefreshSlots() chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.apiKeyRefreshGate == nil {
		c.apiKeyRefreshGate = make(chan struct{}, 4)
	}
	return c.apiKeyRefreshGate
}

func (c *openAIModelsCache) expireAPIKeyCodexSources(accountID int64, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for key, entry := range c.entries {
		if !entry.source.useAPIKeyUpstream || entry.source.standardModelsList {
			continue
		}
		if entry.source.accountID != accountID && entry.source.credentialAccountID != accountID {
			continue
		}
		entry.expiresAt = now
		c.entries[key] = entry
	}
}

type forceOpenAIModelsRefreshContextKey struct{}

// RefreshAPIKeyCodexModelsSource refreshes the actual Codex resource after an
// administrator sync. Plain /models responses cannot seed its versioned cache.
func (s *OpenAIGatewayService) RefreshAPIKeyCodexModelsSource(ctx context.Context, account *Account) error {
	if account == nil || account.ID <= 0 || !account.IsOpenAIApiKey() {
		return nil
	}
	s.openAIModelsCache.expireAPIKeyCodexSources(account.ID, time.Now())
	s.catalogStore().Invalidate()
	ctx = context.WithValue(ctx, forceOpenAIModelsRefreshContextKey{}, true)
	ctx = context.WithValue(ctx, catalogSourceReadOnlyContextKey{}, true)
	_, err := s.fetchCodexModelsManifest(ctx, account, openAICodexProbeVersion, "", true)
	if err != nil {
		return err
	}
	s.catalogStore().Invalidate()
	return nil
}

// FetchCodexModelsManifest fetches the live Codex models manifest from either
// the ChatGPT backend for OAuth accounts or a custom upstream for API key accounts.
//
// After validating the stable top-level envelope, OAuth response bodies are
// passed through verbatim. Custom API key manifests receive only the narrowly
// scoped compatibility adjustments required by custom-provider Codex clients.
func (s *OpenAIGatewayService) FetchCodexModelsManifest(ctx context.Context, account *Account, clientVersion, ifNoneMatch string) (*OpenAIModelsResponse, error) {
	return s.fetchCodexModelsManifest(ctx, account, clientVersion, ifNoneMatch, false)
}

// Auxiliary capability discovery shares the catalog cache without interpreting
// a discovery failure as an inference failure or changing account health.
func (s *OpenAIGatewayService) fetchCodexModelsManifest(ctx context.Context, account *Account, clientVersion, ifNoneMatch string, auxiliary bool) (*OpenAIModelsResponse, error) {
	return s.fetchCodexModelsManifestForPurpose(ctx, account, clientVersion, ifNoneMatch, auxiliary, false)
}

func (s *OpenAIGatewayService) fetchCodexModelsManifestForPurpose(ctx context.Context, account *Account, clientVersion, ifNoneMatch string, auxiliary, capabilityOnly bool) (*OpenAIModelsResponse, error) {
	if account == nil {
		return nil, infraerrors.New(http.StatusInternalServerError, "OPENAI_CODEX_MODELS_ACCOUNT_REQUIRED", "account is required")
	}
	proxyURL, err := ResolveAccountProxyURL(ctx, nil, account)
	if err != nil {
		return nil, err
	}
	ctx = FreezeOpenAIRequestPolicy(ctx, s.settingService)
	credAccount, err := resolveCredentialAccount(ctx, s.accountRepo, account)
	if err != nil {
		return nil, openAIModelsCredentialError(err)
	}
	if RequiresOpenAIOAuthOSAuthorization(credAccount) {
		// Direct catalog discovery and the account test picker must freeze the
		// same credential identity before computing their shared cache key.
		credAccount, err = ResolveOpenAIOAuthCredentialAccount(ctx, s.accountRepo, credAccount, credAccount.OpenAIOAuthCredentialOS)
		if err != nil {
			return nil, openAIModelsCredentialError(err)
		}
	}

	clientVersion = strings.TrimSpace(clientVersion)

	requestEndpoint := chatgptCodexModelsURL
	authToken := ""
	useAPIKeyUpstream := false
	var clientIdentity CodexClientIdentityPlan
	switch {
	case credAccount.IsOpenAIOAuth(), isOpenAICandyTest(ctx) && credAccount.IsOpenAIOAuthLike():
		authToken, _, err = s.GetAccessToken(openAIModelsTokenContext(ctx, auxiliary), credAccount)
		if err != nil {
			return nil, openAIModelsCredentialError(err)
		}
		if authToken == "" && !credAccount.IsOpenAIAgentIdentity() {
			return nil, infraerrors.New(http.StatusBadGateway, "OPENAI_CODEX_MODELS_TOKEN_MISSING", "account has no Codex backend access token")
		}
	case credAccount.IsOpenAIApiKey():
		authToken = strings.TrimSpace(credAccount.GetOpenAIApiKey())
		if authToken == "" {
			return nil, infraerrors.New(http.StatusBadGateway, "OPENAI_CODEX_MODELS_API_KEY_MISSING", "account has no API key for the Codex models upstream")
		}
		catalogURL, validateErr := openAIAPIKeyModelCatalogURL(credAccount, credAccount.GetOpenAIBaseURL(), s.validateUpstreamBaseURL)
		if validateErr != nil {
			return nil, infraerrors.Newf(http.StatusBadGateway, "OPENAI_CODEX_MODELS_API_KEY_UPSTREAM_INVALID", "invalid Codex models upstream URL: %v", validateErr)
		}
		requestEndpoint = catalogURL
		useAPIKeyUpstream = true
	default:
		return nil, infraerrors.Newf(http.StatusBadGateway, "OPENAI_CODEX_MODELS_ACCOUNT_TYPE_UNSUPPORTED", "account type %q cannot fetch the Codex models manifest", credAccount.Type)
	}
	if useAPIKeyUpstream {
		if clientVersion == "" {
			clientVersion = openAICodexProbeVersion
		}
	} else {
		profilePlan, planErr := s.ResolveOpenAIOAuthProfileIdentityPlan(
			ctx, nil, credAccount, OpenAIOAuthInstallationPreserve,
		)
		if planErr != nil {
			return nil, infraerrors.Newf(
				http.StatusBadGateway,
				"OPENAI_CODEX_MODELS_IDENTITY_FAILED",
				"resolve Codex models client identity: %v",
				planErr,
			)
		}
		clientIdentity = profilePlan.ClientIdentity
		clientVersion = clientIdentity.Version
	}

	requestURL, err := buildCodexModelsManifestURL(requestEndpoint, false, clientVersion)
	if err != nil {
		if useAPIKeyUpstream {
			return nil, infraerrors.Newf(http.StatusBadGateway, "OPENAI_CODEX_MODELS_API_KEY_UPSTREAM_INVALID", "invalid Codex models upstream base URL: %v", err)
		}
		return nil, infraerrors.Newf(http.StatusInternalServerError, "OPENAI_CODEX_MODELS_REQUEST_FAILED", "parse codex models request URL: %v", err)
	}

	headers := make(http.Header)
	if useAPIKeyUpstream {
		headers.Set("Authorization", "Bearer "+authToken)
		// 清单按请求头分桶缓存并跨用户共享：不携带用户身份。
		credAccount.ApplyHeaderOverrides(withoutHeaderOverrideRequestScope(ctx), headers)
	} else {
		authHeaders, authErr := s.buildOpenAIAuthenticationHeaders(ctx, credAccount, authToken)
		if authErr != nil {
			return nil, infraerrors.Newf(http.StatusBadGateway, "OPENAI_CODEX_MODELS_AUTH_FAILED", "build Codex models authentication: %v", authErr)
		}
		for key, values := range authHeaders {
			for _, value := range values {
				headers.Add(key, value)
			}
		}
		setOpenAIChatGPTAccountHeaders(headers, credAccount)
	}
	headers.Set("Accept", "application/json")
	if useAPIKeyUpstream {
		identity := resolveCodexClientIdentityPlan(CodexClientIdentitySafePair, credAccount.GetOpenAIUserAgent())
		headers.Set("Originator", identity.Originator)
		headers.Set("Version", clientVersion)
		headers.Set("User-Agent", identity.UserAgent)
	} else {
		headers.Set("Originator", clientIdentity.Originator)
		headers.Set("Version", clientIdentity.Version)
		headers.Set("User-Agent", clientIdentity.UserAgent)
	}

	policy, _ := openai.RequestPolicyFromContext(ctx)
	request := openAIModelsRequest{
		url:                 requestURL.String(),
		headers:             headers,
		requestPolicy:       &policy,
		proxyURL:            proxyURL,
		accountID:           account.ID,
		credentialAccountID: credAccount.ID,
		credentialAccount:   credAccount,
		accountConcurrency:  account.Concurrency,
		useAPIKeyUpstream:   useAPIKeyUpstream,
		auxiliary:           auxiliary,
		capabilityOnly:      capabilityOnly,
		refreshDeadline:     officialCatalogRefreshDeadline(ctx),
	}
	request.forceRefresh, _ = ctx.Value(forceOpenAIModelsRefreshContextKey{}).(bool)
	if key, ok := openAIServiceTierSnapshotIdentity(account, credAccount.OpenAIOAuthCredentialOS); ok {
		request.serviceTierSnapshotKey = &key
	}
	if capabilityOnly || request.forceRefresh {
		if deadline, ok := ctx.Deadline(); ok && (request.refreshDeadline.IsZero() || deadline.Before(request.refreshDeadline)) {
			request.refreshDeadline = deadline
		}
	}
	if !useAPIKeyUpstream {
		scope, _ := codexnative.ScopeFromContext(WithOpenAINativeHTTPScope(ctx, credAccount, ""))
		scope.Purpose = "models"
		request.nativeScope = &scope
	}
	if useAPIKeyUpstream {
		return s.fetchCachedOpenAIModels(ctx, request, s.fetchCodexModelsManifestUpstreamForRequest(request), ifNoneMatch)
	}
	// OAuth 账号同样经过账号级缓存；闭包保留 agent identity 任务恢复逻辑，
	// 错误时仍交给 handleCodexModelsManifestAccountAuthError 处理账号状态。
	oauthFetch := func(fetchCtx context.Context, ifNoneMatch string) (*OpenAIModelsResponse, error) {
		manifest, fetchErr := s.fetchCodexModelsManifestUpstream(fetchCtx, request, ifNoneMatch)
		if auxiliary || isOpenAICandyTest(fetchCtx) {
			return manifest, fetchErr
		}
		if !credAccount.IsOpenAIAgentIdentity() || !isAgentIdentityTaskInvalidCodexModelsError(fetchErr) {
			s.handleCodexModelsManifestAccountAuthError(fetchCtx, account, credAccount, fetchErr)
			return manifest, fetchErr
		}
		expectedTaskID := strings.TrimSpace(credAccount.GetCredential("task_id"))
		if recoverErr := s.recoverAgentIdentityTask(fetchCtx, credAccount, expectedTaskID); recoverErr != nil {
			return nil, infraerrors.Newf(http.StatusBadGateway, "OPENAI_CODEX_MODELS_AUTH_FAILED", "agent identity task recovery failed: %v", recoverErr)
		}
		authHeaders, authErr := s.buildOpenAIAuthenticationHeaders(fetchCtx, credAccount, "")
		if authErr != nil {
			return nil, infraerrors.Newf(http.StatusBadGateway, "OPENAI_CODEX_MODELS_AUTH_FAILED", "build Codex models authentication after task recovery: %v", authErr)
		}
		request.headers.Del("Authorization")
		request.headers.Del("ChatGPT-Account-ID")
		for key, values := range authHeaders {
			for _, value := range values {
				request.headers.Add(key, value)
			}
		}
		setOpenAIChatGPTAccountHeaders(request.headers, credAccount)
		return s.fetchCodexModelsManifestUpstream(fetchCtx, request, ifNoneMatch)
	}
	return s.fetchCachedOpenAIModels(ctx, request, oauthFetch, ifNoneMatch)
}

func isAgentIdentityTaskInvalidCodexModelsError(err error) bool {
	var upstreamErr *codexModelsManifestUpstreamError
	return errors.As(err, &upstreamErr) &&
		isAgentIdentityTaskInvalidHTTPResponse(upstreamErr.statusCode, upstreamErr.body)
}

// handleCodexModelsManifestAccountAuthError feeds manifest 401s from the
// ChatGPT Codex backend into the shared upstream-error state machinery
// (token cache invalidation, temp-unschedulable cooldown, or permanent
// disable for token_revoked/token_invalidated). Without this, an account
// whose OAuth token was revoked upstream stays active and schedulable and
// keeps being selected for every subsequent /models request (#4544).
//
// Scope is deliberately limited to plain OAuth accounts: the manifest
// endpoint authenticates with the same token as /responses forwarding, so a
// 401 is authoritative for the account. Agent Identity accounts are excluded
// because their 401s can be task-scoped and have a dedicated recovery flow,
// and API key manifests come from custom upstreams whose /models auth may
// diverge from their chat endpoints.
func (s *OpenAIGatewayService) handleCodexModelsManifestAccountAuthError(ctx context.Context, account, credAccount *Account, err error) {
	if s == nil || account == nil || err == nil || isOpenAICandyTest(ctx) {
		return
	}
	if credAccount == nil || !credAccount.IsOpenAIOAuth() || credAccount.IsOpenAIAgentIdentity() {
		return
	}
	var upstreamErr *codexModelsManifestUpstreamError
	if !errors.As(err, &upstreamErr) || upstreamErr.statusCode != http.StatusUnauthorized {
		return
	}
	if upstreamErr.credentialAccount != nil {
		credAccount = upstreamErr.credentialAccount
	}
	headers := upstreamErr.headers
	if headers == nil {
		headers = http.Header{}
	}
	if credAccount.OpenAIOAuthCredentialOS != "" {
		account = credAccount
	}
	s.handleOpenAIAccountUpstreamError(ctx, account, upstreamErr.statusCode, headers, upstreamErr.body)
}

func openAIModelsCredentialError(err error) error {
	if errors.Is(err, ErrOpenAIOAuthOSUnauthorized) || errors.Is(err, ErrOpenAIOAuthOSAuthorizationChanged) {
		return infraerrors.New(http.StatusServiceUnavailable, "OPENAI_OS_AUTHORIZATION_UNAVAILABLE", "OpenAI OAuth account authorization is unavailable")
	}
	return infraerrors.New(http.StatusBadGateway, "OPENAI_CODEX_MODELS_CREDENTIALS_FAILED", "OpenAI model discovery credentials are unavailable")
}

func (s *OpenAIGatewayService) fetchCachedOpenAIModels(ctx context.Context, request openAIModelsRequest, fetch func(ctx context.Context, ifNoneMatch string) (*OpenAIModelsResponse, error), ifNoneMatch string) (*OpenAIModelsResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if isOpenAICandyTest(ctx) {
		// A test picker explicitly asks for the live catalog. Preserve its deadline
		// and diagnostic purpose rather than entering the detached shared refresh.
		response, err := fetch(ctx, "")
		if err == nil && response != nil && response.NotModified {
			return nil, invalidOpenAIModelsList(fmt.Errorf("upstream returned 304 without a diagnostic catalog"))
		}
		return response, err
	}
	respond := func(manifest *OpenAIModelsResponse) *OpenAIModelsResponse {
		if readOnly, _ := ctx.Value(catalogSourceReadOnlyContextKey{}).(bool); readOnly && !request.capabilityOnly && manifest != nil {
			if codexModelsManifestETagMatches(ifNoneMatch, manifest.ETag) {
				view := *manifest
				view.Body = nil
				view.NotModified = true
				return &view
			}
			view := *manifest
			return &view
		}
		return openAIModelsResponseForRequest(manifest, ifNoneMatch, request.capabilityOnly)
	}
	cacheKey := buildOpenAIModelsCacheKey(request)
	manifest, state := s.openAIModelsCache.get(cacheKey, time.Now())
	if state != openAIModelsCacheMiss {
		s.openAIModelsCache.rememberServiceTierSnapshot(request, cacheKey, time.Now())
	}
	if state == openAIModelsCacheFresh && !request.forceRefresh {
		return respond(manifest), nil
	}
	resultCh := s.refreshCachedOpenAIModels(cacheKey, request, fetch)
	if state == openAIModelsCacheStale && !request.forceRefresh {
		return respond(manifest), nil
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case result := <-resultCh:
		if result.Err != nil {
			return nil, result.Err
		}
		manifest, ok := result.Val.(*OpenAIModelsResponse)
		if !ok || manifest == nil {
			return nil, infraerrors.New(http.StatusInternalServerError, "OPENAI_CODEX_MODELS_REQUEST_FAILED", "invalid shared Codex models manifest result")
		}
		s.openAIModelsCache.rememberServiceTierSnapshot(request, cacheKey, time.Now())
		return respond(manifest), nil
	}
}

func (s *OpenAIGatewayService) refreshCachedOpenAIModels(cacheKey string, request openAIModelsRequest, fetch func(ctx context.Context, ifNoneMatch string) (*OpenAIModelsResponse, error)) <-chan singleflight.Result {
	return s.openAIModelsCache.refresh.DoChan(cacheKey, func() (any, error) {
		cached, state := s.openAIModelsCache.get(cacheKey, time.Now())
		// 调用方读缓存之后、进入 singleflight 之前，上一轮刷新可能已写入新鲜结果：直接复用，不重复请求上游。
		if state == openAIModelsCacheFresh && !request.forceRefresh {
			return cached, nil
		}
		deadline := time.Now().Add(codexModelsManifestRequestTimeout)
		if !request.refreshDeadline.IsZero() && request.refreshDeadline.Before(deadline) {
			deadline = request.refreshDeadline
		}
		ctx, cancel := context.WithDeadline(context.Background(), deadline)
		defer cancel()
		if request.useAPIKeyUpstream {
			slots := s.openAIModelsCache.apiKeyRefreshSlots()
			select {
			case slots <- struct{}{}:
				defer func() { <-slots }()
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		ifNoneMatch := ""
		if cached != nil {
			ifNoneMatch = cached.upstreamETag
		}
		manifest, err := fetch(ctx, ifNoneMatch)
		if err != nil {
			return nil, err
		}
		if manifest.NotModified && cached != nil {
			cached = cloneOpenAIModelsResponse(cached)
			cached.catalogDegraded = cached.catalogDegraded || manifest.catalogDegraded
			cached.observedAt = manifest.observedAt
			if cached.observedAt.IsZero() {
				cached.observedAt = s.openAIModelsCache.nextObservationTime(time.Now())
			}
			s.openAIModelsCache.set(cacheKey, cached, time.Now(), request)
			s.openAIModelsCache.rememberServiceTierSnapshot(request, cacheKey, time.Now())
			return cached, nil
		}
		if !manifest.NotModified {
			manifest.sourceScopes = []codexModelsETagSource{{ETag: manifest.upstreamETag, Identity: codexModelsETagSourceIdentity(request.credentialAccount)}}
			manifest.sourceIdentity = cacheKey
			manifest.sourceContentVersion = codexModelsManifestBodyETag(manifest.upstreamSourceBody)
			s.openAIModelsCache.set(cacheKey, manifest, time.Now(), request)
			s.openAIModelsCache.rememberServiceTierSnapshot(request, cacheKey, time.Now())
		}
		return manifest, nil
	})
}

func (s *OpenAIGatewayService) fetchCodexModelsManifestUpstreamForRequest(request openAIModelsRequest) func(ctx context.Context, ifNoneMatch string) (*OpenAIModelsResponse, error) {
	return func(ctx context.Context, ifNoneMatch string) (*OpenAIModelsResponse, error) {
		return s.fetchCodexModelsManifestUpstream(ctx, request, ifNoneMatch)
	}
}

func (s *OpenAIGatewayService) fetchOpenAIModelsUpstream(ctx context.Context, request openAIModelsRequest, ifNoneMatch string) (*OpenAIModelsResponse, error) {
	if RequiresOpenAIOAuthOSAuthorization(request.credentialAccount) {
		// Shared cache refreshes run after the original request. Revalidate its
		// frozen slot and generation instead of selecting today's default slot.
		credential, authErr := ReloadOpenAIOAuthCredentialAccount(ctx, s.accountRepo, request.credentialAccount)
		if authErr != nil {
			return nil, openAIModelsCredentialError(authErr)
		}
		request.credentialAccount = credential
		ctx = ContextWithOpenAIRequestOS(ctx, OpenAIRequestOS{Family: credential.OpenAIOAuthCredentialOS, Source: "frozen_authorization", Captured: true})
		token, _, authErr := s.GetAccessToken(openAIModelsTokenContext(ctx, request.auxiliary), credential)
		if authErr != nil {
			return nil, openAIModelsCredentialError(authErr)
		}
		request.headers = request.headers.Clone()
		request.headers.Set("Authorization", "Bearer "+token)
		setOpenAIChatGPTAccountHeaders(request.headers, credential)
	}
	if request.requestPolicy != nil {
		ctx = openai.WithRequestPolicy(ctx, *request.requestPolicy)
	}
	ctx = FreezeOpenAIRequestPolicy(ctx, s.settingService)
	reqCtx, cancel := context.WithTimeout(ctx, codexModelsManifestRequestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, request.url, nil)
	if err != nil {
		return nil, infraerrors.Newf(http.StatusInternalServerError, "OPENAI_CODEX_MODELS_REQUEST_FAILED", "create codex models request: %v", err)
	}
	req.Header = request.headers.Clone()
	if ifNoneMatch = strings.TrimSpace(ifNoneMatch); ifNoneMatch != "" {
		req.Header.Set("If-None-Match", ifNoneMatch)
	}
	if request.credentialAccount == nil || request.credentialAccount.IsOpenAI() {
		req = ApplyOpenAIRequestPolicy(req, s.settingService)
	}

	var resp *http.Response
	if request.useAPIKeyUpstream {
		req = req.WithContext(openaicookies.WithoutScope(codexnative.WithoutScope(req.Context())))
		if s.httpUpstream == nil {
			return nil, infraerrors.New(http.StatusInternalServerError, "OPENAI_CODEX_MODELS_UPSTREAM_NOT_CONFIGURED", "Codex models upstream HTTP client is not configured")
		}
		req = req.WithContext(WithHTTPUpstreamProfile(req.Context(), HTTPUpstreamProfileOpenAI))
		resp, err = s.httpUpstream.Do(req, request.proxyURL, request.accountID, request.accountConcurrency)
	} else {
		handled := false
		if s.pluginManager != nil {
			resp, handled, err = s.pluginManager.RoundTripOpenAIOAuth(reqCtx, req, request.proxyURL, request.credentialAccount)
		}
		if !handled {
			if request.nativeScope != nil {
				req = req.WithContext(codexnative.WithScope(req.Context(), *request.nativeScope))
				req = req.WithContext(withOpenAIHTTPCookieAccountScope(req.Context(), request.credentialAccount))
			} else {
				req = withOpenAINativeHTTPRequestScope(req, request.credentialAccount, s.accountRepo, "models")
			}
			client, clientErr := httpclient.GetClient(httpclient.Options{
				OpenAINative:          true,
				ProxyURL:              request.proxyURL,
				Timeout:               codexModelsManifestRequestTimeout,
				ResponseHeaderTimeout: 10 * time.Second,
			})
			if clientErr != nil {
				return nil, infraerrors.Newf(http.StatusInternalServerError, "OPENAI_CODEX_MODELS_PROXY_INVALID", "invalid proxy configuration: %v", clientErr)
			}
			client = openai.HTTPClientWithCodexResidencyRedirectGuard(client)
			if isOpenAICandyTest(req.Context()) {
				diagnosticClient := *client
				diagnosticClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
				client = &diagnosticClient
			}
			resp, err = client.Do(req)
		}
	}
	if err != nil {
		return nil, &codexModelsManifestUpstreamError{
			err:       infraerrors.Newf(http.StatusBadGateway, "OPENAI_CODEX_MODELS_UPSTREAM_FAILED", "codex models manifest request failed: %v", err),
			retryable: isRetryableCodexModelsManifestTransportError(err),
		}
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusNotModified {
		return &OpenAIModelsResponse{ETag: resp.Header.Get("ETag"), NotModified: true,
			catalogDegraded: strings.EqualFold(strings.TrimSpace(resp.Header.Get("X-Codex-Catalog-Degraded")), "true")}, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		body = s.redactAgentIdentitySensitiveBody(reqCtx, request.credentialAccount, body)
		message := strings.TrimSpace(string(body))
		if message == "" {
			message = resp.Status
		}
		return nil, &codexModelsManifestUpstreamError{
			err:               infraerrors.Newf(http.StatusBadGateway, "OPENAI_CODEX_MODELS_UPSTREAM_FAILED", "codex models manifest upstream error %d: %s", resp.StatusCode, message),
			credentialAccount: request.credentialAccount,
			statusCode:        resp.StatusCode,
			headers:           resp.Header.Clone(),
			body:              body,
			retryable:         isRetryableCodexModelsManifestStatus(resp.StatusCode, request.useAPIKeyUpstream),
		}
	}

	bodyLimit := resolveModelsListReadLimit(s.cfg)
	body, err := io.ReadAll(io.LimitReader(resp.Body, bodyLimit+1))
	if err != nil {
		return nil, &codexModelsManifestUpstreamError{
			err:       infraerrors.Newf(http.StatusBadGateway, "OPENAI_CODEX_MODELS_UPSTREAM_FAILED", "read codex models manifest response: %v", err),
			retryable: isRetryableCodexModelsManifestTransportError(err),
		}
	}
	if int64(len(body)) > bodyLimit {
		return nil, &codexModelsManifestUpstreamError{
			err:       infraerrors.Newf(http.StatusBadGateway, "OPENAI_CODEX_MODELS_UPSTREAM_FAILED", "codex models manifest response exceeds %d bytes", bodyLimit),
			retryable: true,
		}
	}
	etag := resp.Header.Get("ETag")
	return &OpenAIModelsResponse{Body: body, ETag: etag, upstreamETag: etag,
		catalogDegraded: strings.EqualFold(strings.TrimSpace(resp.Header.Get("X-Codex-Catalog-Degraded")), "true")}, nil
}

func (s *OpenAIGatewayService) fetchCodexModelsManifestUpstream(ctx context.Context, request openAIModelsRequest, ifNoneMatch string) (*OpenAIModelsResponse, error) {
	response, err := s.fetchOpenAIModelsUpstream(ctx, request, ifNoneMatch)
	if err != nil {
		return response, err
	}
	if response.NotModified {
		response.observedAt = s.openAIModelsCache.nextObservationTime(time.Now())
		if !request.useAPIKeyUpstream && !isOpenAICandyTest(ctx) {
			namespace := openAICodexModelCapabilitiesNamespace(request.credentialAccount)
			s.codexModelCapabilities.refreshNamespace(namespace, response.observedAt)
		} else if request.useAPIKeyUpstream && !isOpenAICandyTest(ctx) && IsOpenAIDaybreakAccount(request.credentialAccount) {
			s.codexModelCapabilities.refreshNamespace(openAIDaybreakCapabilitiesNamespace(request.credentialAccount), response.observedAt)
		}
		return response, nil
	}
	body := response.Body

	upstreamBody := body
	convertedFromOpenAIModelList := false
	if request.useAPIKeyUpstream {
		convertedBody := convertOpenAIModelListToCodexManifestForAccount(body, request.credentialAccount)
		convertedFromOpenAIModelList = !bytes.Equal(convertedBody, body)
		body = convertedBody
	}
	if err := validateCodexModelsManifestEnvelope(body); err != nil {
		return nil, &codexModelsManifestUpstreamError{
			err: infraerrors.Newf(
				http.StatusBadGateway,
				"OPENAI_CODEX_MODELS_UPSTREAM_INVALID_MANIFEST",
				"codex models manifest upstream returned an invalid envelope: %v",
				err,
			),
			retryable: true,
		}
	}
	if request.useAPIKeyUpstream {
		body, err = completeAPIKeyCodexModelsManifestMetadata(
			body,
			false,
			request.credentialAccount,
		)
		if err != nil {
			return nil, &codexModelsManifestUpstreamError{
				err: infraerrors.Newf(
					http.StatusBadGateway,
					"OPENAI_CODEX_MODELS_UPSTREAM_INVALID_MANIFEST",
					"codex models manifest upstream metadata could not be completed: %v",
					err,
				),
				retryable: true,
			}
		}
		body, err = adjustAPIKeyCodexModelsManifest(body, request.credentialAccount)
		if err != nil {
			return nil, &codexModelsManifestUpstreamError{
				err: infraerrors.Newf(
					http.StatusBadGateway,
					"OPENAI_CODEX_MODELS_UPSTREAM_INVALID_MANIFEST",
					"codex models manifest upstream could not be adjusted: %v",
					err,
				),
				retryable: true,
			}
		}
	}
	observedAt := s.openAIModelsCache.nextObservationTime(time.Now())
	if !request.useAPIKeyUpstream && !isOpenAICandyTest(ctx) {
		namespace := openAICodexModelCapabilitiesNamespace(request.credentialAccount)
		s.codexModelCapabilities.observeManifest(namespace, body, observedAt)
	}
	if request.useAPIKeyUpstream && !isOpenAICandyTest(ctx) {
		s.observeOpenAIDaybreakAPIKeyCatalog(request.credentialAccount, upstreamBody, observedAt)
	}
	etag := response.upstreamETag
	manifest := &OpenAIModelsResponse{
		Body:                         body,
		ETag:                         etag,
		upstreamETag:                 etag,
		upstreamSourceBody:           append([]byte(nil), upstreamBody...),
		convertedFromOpenAIModelList: convertedFromOpenAIModelList,
		observedAt:                   observedAt,
		serviceTierCatalog:           parseOpenAIServiceTierCatalog(upstreamBody),
		catalogDegraded:              response.catalogDegraded,
	}
	if request.useAPIKeyUpstream && !bytes.Equal(body, upstreamBody) {
		manifest.ETag = codexModelsManifestBodyETag(body)
	}
	return manifest, nil
}

// codexModelsManifestBodyETag returns a weak ETag for a gateway-built catalog.
// The tag only needs semantic equivalence, and a weak tag survives reverse
// proxies that compress responses: they rewrite strong tags to weak ones, which
// would otherwise stop matching the value echoed in x-models-etag.
func codexModelsManifestBodyETag(body []byte) string {
	sum := sha256.Sum256(body)
	return fmt.Sprintf(`W/"%x"`, sum)
}

// CodexModelsManifestETag returns the ETag for a generated client catalog. It
// is based on the final JSON body after local filtering.
func CodexModelsManifestETag(body []byte) string {
	return codexModelsManifestBodyETag(body)
}

var apiKeyCodexModelsWithoutResponsesLite = map[string]struct{}{
	"gpt-6.3-astra": {},
	"gpt-6.2-sol":   {},
	"gpt-6.2-astra": {},
	"gpt-6.1-terra": {},
	"gpt-6.1-sol":   {},
	"gpt-6-astra":   {},
	"gpt-6-sol":     {},
	"gpt-6-luna":    {},
	"gpt-5.6-sol":   {},
	"gpt-5.6-terra": {},
	"gpt-5.6-luna":  {},
}

// adjustAPIKeyCodexModelsManifest prevents Codex from selecting Responses
// Lite for custom API key providers. Those clients do not install web.run in
// Lite mode, so the affected model manifests must advertise the full Responses
// path. Return the original body when no targeted true value is present.
func adjustAPIKeyCodexModelsManifest(body []byte, account *Account) ([]byte, error) {
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(body, &envelope); err != nil {
		return nil, fmt.Errorf("decode JSON object: %w", err)
	}
	var models []json.RawMessage
	if err := json.Unmarshal(envelope["models"], &models); err != nil {
		return nil, fmt.Errorf("decode top-level models array: %w", err)
	}

	changed := false
	for i, rawModel := range models {
		var model map[string]json.RawMessage
		if err := json.Unmarshal(rawModel, &model); err != nil || model == nil {
			continue
		}
		var slug string
		if err := json.Unmarshal(model["slug"], &slug); err != nil {
			continue
		}
		target := slug
		if account != nil {
			target = account.GetMappedModel(slug)
		}
		if isOpenAIGPT6Model(target) {
			target = normalizeKnownOpenAICodexModel(target)
		}
		if _, targeted := apiKeyCodexModelsWithoutResponsesLite[target]; !targeted {
			continue
		}
		var useResponsesLite bool
		if err := json.Unmarshal(model["use_responses_lite"], &useResponsesLite); err != nil || !useResponsesLite {
			continue
		}
		model["use_responses_lite"] = json.RawMessage("false")
		adjusted, err := json.Marshal(model)
		if err != nil {
			return nil, fmt.Errorf("encode model %q: %w", slug, err)
		}
		models[i] = adjusted
		changed = true
	}
	if !changed {
		return body, nil
	}

	adjustedModels, err := json.Marshal(models)
	if err != nil {
		return nil, fmt.Errorf("encode top-level models array: %w", err)
	}
	envelope["models"] = adjustedModels
	adjusted, err := json.Marshal(envelope)
	if err != nil {
		return nil, fmt.Errorf("encode JSON object: %w", err)
	}
	return adjusted, nil
}

// convertOpenAIModelListToCodexManifest rewrites a standard OpenAI
// GET /v1/models response ({"object":"list","data":[{"id":...},...]}) into the
// same complete Codex manifest used by locally generated custom-provider
// catalogs. Bodies that already carry a top-level models field, are not the
// standard list shape, or yield no usable model IDs are returned unchanged so
// envelope validation reports the original payload.
func convertOpenAIModelListToCodexManifest(body []byte) []byte {
	return convertOpenAIModelListToCodexManifestForAccount(body, nil)
}

func convertOpenAIModelListToCodexManifestForAccount(body []byte, account *Account) []byte {
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(body, &envelope); err != nil || envelope == nil {
		return body
	}
	if _, ok := envelope["models"]; ok {
		return body
	}
	data, ok := envelope["data"]
	if !ok {
		return body
	}
	var entries []json.RawMessage
	if err := json.Unmarshal(data, &entries); err != nil {
		return body
	}
	if entries != nil && len(entries) == 0 {
		// A valid empty upstream catalog revokes all capabilities. Preserve that
		// fact instead of treating data:[] as an invalid Codex envelope.
		return []byte(`{"models":[]}`)
	}
	modelIDs := make([]string, 0, len(entries))
	modelMetadata := make(map[string]codexModelMetadataOverride, len(entries))
	metadataModels := make(map[string]string, len(entries))
	for _, raw := range entries {
		var entry upstreamModelCapabilityEntry
		_ = json.Unmarshal(raw, &entry)
		id := strings.TrimSpace(entry.ID)
		if id == "" {
			continue
		}
		modelIDs = append(modelIDs, id)
		capabilityModel := id
		if account != nil {
			capabilityModel = account.GetMappedModel(id)
		}
		metadataModels[id] = capabilityModel
		capabilities := accountCodexToolCapabilities(account, capabilityModel)
		var fields map[string]json.RawMessage
		if json.Unmarshal(raw, &fields) == nil {
			applyCodexToolCapabilities(capabilities, fields, true)
		}
		metadata := upstreamMetadataFromCapabilityEntry(id, entry)
		if saved, ok := account.GetUpstreamModelMetadata(capabilityModel); ok {
			metadata, _ = mergeUpstreamModelMetadata(metadata, saved)
		}
		metadata.CodexToolCapabilities = capabilities
		modelMetadata[id] = codexModelMetadataOverride{
			UpstreamModelMetadata: metadata,
			audioInput:            accountCodexModelSupportsAudioInput(account, capabilityModel, metadata.InputModalities),
		}
	}
	if len(modelIDs) == 0 {
		return body
	}
	imageInputModels := make(map[string]bool, len(modelIDs))
	for _, modelID := range modelIDs {
		target := metadataModels[modelID]
		if accountDeclaresImageInputModel(account, target) ||
			(modelMetadata[modelID].InputModalities == nil && accountCodexModelSupportsImageInput(account, target)) {
			imageInputModels[modelID] = true
		}
	}
	searchToolModels := make(map[string]bool, len(modelIDs))
	if shouldForwardOpenAIResponsesViaRawChatCompletions(account) {
		for _, modelID := range modelIDs {
			searchToolModels[modelID] = true
		}
	}
	converted, err := buildCodexModelsManifest(modelIDs, imageInputModels, searchToolModels, metadataModels, modelMetadata, false)
	if err != nil {
		return body
	}
	return converted
}

// completeAPIKeyCodexModelsManifestMetadata fills fields omitted by standard
// OpenAI-compatible /models endpoints. Existing provider metadata always wins;
// only absent or null values are synthesized.
// CompleteAPIKeyCodexModelsManifestForClient fills the complete ModelInfo
// contract immediately before a group-specific API key manifest is returned.
// The shared upstream cache remains independent from local group policy.
func (s *OpenAIGatewayService) CompleteAPIKeyCodexModelsManifestForClient(manifest *OpenAIModelsResponse, account *Account) error {
	if manifest == nil || account == nil || !account.IsOpenAIApiKey() || manifest.NotModified || len(manifest.Body) == 0 {
		return nil
	}
	body := manifest.Body
	if len(manifest.upstreamSourceBody) > 0 {
		body = append([]byte(nil), manifest.upstreamSourceBody...)
		if manifest.convertedFromOpenAIModelList {
			body = convertOpenAIModelListToCodexManifestForAccount(body, account)
		}
	}
	var err error
	body, err = applySyncedAPIKeyCodexModelMetadata(body, account, manifest.convertedFromOpenAIModelList)
	if err != nil {
		return err
	}
	body, err = completeAPIKeyCodexModelsManifestMetadata(
		body,
		true,
		account,
	)
	if err != nil {
		return err
	}
	body, err = adjustAPIKeyCodexModelsManifest(body, account)
	if err != nil {
		return err
	}
	manifest.Body = body
	manifest.ETag = codexModelsManifestBodyETag(manifest.Body)
	return nil
}

func applySyncedAPIKeyCodexModelMetadata(body []byte, account *Account, convertedFromList bool) ([]byte, error) {
	// The standard list converter already resolved live declarations before
	// snapshot defaults. A second projection would undo those declarations.
	if convertedFromList {
		return body, nil
	}
	envelope, models, err := modelCatalogEntries(body, "models")
	if err != nil {
		return nil, err
	}
	changed := false
	visible := models[:0]
	for _, raw := range models {
		var entry upstreamModelCapabilityEntry
		_ = json.Unmarshal(raw, &entry)
		slug := strings.TrimSpace(entry.Slug)
		if slug == "" {
			visible = append(visible, raw)
			continue
		}
		target := account.GetMappedModel(slug)
		metadata := upstreamMetadataFromCapabilityEntry(target, entry)
		saved, found := account.GetUpstreamModelMetadata(target)
		if found {
			metadata, _ = mergeUpstreamModelMetadata(metadata, saved)
		}
		if metadata.nonChat() {
			changed = true
			continue
		}
		metadata.applyImageDeclaration(account, target)
		if !found && !metadata.hasCapabilities() {
			visible = append(visible, raw)
			continue
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(raw, &fields); err != nil {
			return nil, err
		}
		if target == slug {
			for field, value := range map[string]string{"display_name": metadata.DisplayName, "description": metadata.Description} {
				if value != "" && (fields[field] == nil || string(fields[field]) == "null") {
					fields[field], _ = json.Marshal(value)
				}
			}
		}
		// Native descriptors can include richer level descriptions or nullable
		// fields. Preserve them, normalizing only the client-facing capabilities.
		if metadata.MaxContextWindow == 0 && metadata.ContextWindow > 0 && entry.ContextWindow == 0 {
			fields["max_context_window"], _ = json.Marshal(metadata.ContextWindow)
		}
		originalDefault := fields["default_reasoning_level"]
		applyGroupModelDeclarations(fields, codexModelMetadataOverride{UpstreamModelMetadata: metadata}, target)
		if string(originalDefault) == "null" {
			fields["default_reasoning_level"] = originalDefault
		}
		applyCodexToolCapabilities(fields, saved.CodexToolCapabilities, false)
		encoded, err := json.Marshal(fields)
		if err != nil {
			return nil, fmt.Errorf("encode model %q with synced metadata: %w", slug, err)
		}
		visible = append(visible, encoded)
		changed = true
	}
	if !changed {
		return body, nil
	}
	envelope["models"], err = json.Marshal(visible)
	if err != nil {
		return nil, err
	}
	return json.Marshal(envelope)
}

func completeAPIKeyCodexModelsManifestMetadata(body []byte, completeAll bool, account *Account) ([]byte, error) {
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(body, &envelope); err != nil {
		return nil, fmt.Errorf("decode JSON object: %w", err)
	}
	var models []json.RawMessage
	if err := json.Unmarshal(envelope["models"], &models); err != nil {
		return nil, fmt.Errorf("decode top-level models array: %w", err)
	}

	officialOpenAI := isOfficialOpenAICodexAccount(account)
	changed := false
	if officialOpenAI {
		filtered := make([]json.RawMessage, 0, len(models))
		for _, rawModel := range models {
			var model struct {
				Slug string `json:"slug"`
			}
			if err := json.Unmarshal(rawModel, &model); err != nil || strings.TrimSpace(model.Slug) == "" {
				filtered = append(filtered, rawModel)
				continue
			}
			if !isOfficialOpenAICodexCatalogModel(model.Slug) {
				changed = true
				continue
			}
			filtered = append(filtered, rawModel)
		}
		models = filtered
	}
	for i, rawModel := range models {
		var model map[string]json.RawMessage
		if err := json.Unmarshal(rawModel, &model); err != nil || model == nil {
			continue
		}
		var slug string
		if err := json.Unmarshal(model["slug"], &slug); err != nil {
			continue
		}
		slug = strings.TrimSpace(slug)
		if slug == "" {
			continue
		}

		capabilityModel := slug
		if account != nil {
			capabilityModel = account.GetMappedModel(slug)
		}
		deepSeek := usesDeepSeekCodexProfile(slug) || usesDeepSeekCodexProfile(capabilityModel)
		completeDescriptor := completeAll || deepSeek
		forceOfficialImage := officialOpenAI && isOpenAICodexImageInputModel(slug)
		if !completeDescriptor && !forceOfficialImage {
			continue
		}
		descriptor := newConfiguredCodexModelDescriptor(slug)
		// 别名按实际目标补齐模板，避免将 GPT-5.5 的默认提示词发给 Astra。
		astra := openai.GPT63ModelID(capabilityModel) != ""
		if capabilityModel != slug && (astra || openai.GPT63ModelID(slug) != "") {
			descriptor.ModelMessages.InstructionsTemplate = codexInstructionsTemplateForModel(capabilityModel)
		}
		// A subscription descriptor alone cannot establish audio support for an API key.
		descriptor.InputModalities = codexAudioInputModalities(descriptor.InputModalities, false)
		descriptor.SupportsSearchTool = shouldForwardOpenAIResponsesViaRawChatCompletions(account)
		// A larger explicit upstream context must not acquire a smaller maximum
		// just because the bundled fallback changed. Preserve an explicit maximum.
		if value, exists := model["max_context_window"]; !exists || bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
			var upstreamContext int64
			if json.Unmarshal(model["context_window"], &upstreamContext) == nil && upstreamContext > descriptor.MaxContextWindow {
				descriptor.MaxContextWindow = upstreamContext
			}
		}
		if capabilityModel != slug && isDeepSeekFlashCodexModel(slug) {
			descriptor.InputModalities = []string{"text"}
		}
		if accountCodexModelSupportsImageInput(account, capabilityModel) {
			descriptor.InputModalities = []string{"text", "image"}
		}
		if forceOfficialImage {
			descriptor.InputModalities = []string{"text", "image"}
			descriptor.SupportsImageDetailOriginal = true
		}
		defaultBody, err := json.Marshal(descriptor)
		if err != nil {
			return nil, fmt.Errorf("encode default model %q: %w", slug, err)
		}
		var defaults map[string]json.RawMessage
		if err := json.Unmarshal(defaultBody, &defaults); err != nil {
			return nil, fmt.Errorf("decode default model %q: %w", slug, err)
		}

		var declaredModalities []string
		_ = json.Unmarshal(model["input_modalities"], &declaredModalities)
		declaredModalities = normalizeCodexInputModalities(declaredModalities)

		capabilities := accountCodexToolCapabilities(account, capabilityModel)
		modelChanged := applyCodexToolCapabilities(model, capabilities, false)
		if completeDescriptor {
			if _, declared := model["supported_reasoning_levels"]; declared {
				delete(defaults, "default_reasoning_level")
			}
			if astra {
				if err := clearLegacyAstraTemplate(model); err != nil {
					return nil, fmt.Errorf("更新 %q 的旧版提示词失败: %w", slug, err)
				}
			}
			merged, err := mergeMissingCodexModelFields(model, defaults)
			if err != nil {
				return nil, fmt.Errorf("complete model %q: %w", slug, err)
			}
			modelChanged = merged || modelChanged
		}
		if deepSeek {
			updated, err := applyDeepSeekCodexProfile(model)
			if err != nil {
				return nil, fmt.Errorf("apply DeepSeek profile for %q: %w", slug, err)
			}
			modelChanged = modelChanged || updated
		}
		if forceOfficialImage {
			audioModalities := declaredModalities
			if len(audioModalities) == 0 && account != nil {
				if synced, ok := account.GetUpstreamModelMetadata(capabilityModel); ok {
					audioModalities = synced.InputModalities
				}
			}
			officialModalities := codexAudioInputModalities(
				[]string{"text", "image"},
				account != nil && accountCodexModelSupportsAudioInput(account, capabilityModel, audioModalities),
			)
			modalities, err := json.Marshal(officialModalities)
			if err != nil {
				return nil, fmt.Errorf("encode input modalities for model %q: %w", slug, err)
			}
			if !bytes.Equal(bytes.TrimSpace(model["input_modalities"]), modalities) {
				model["input_modalities"] = modalities
				modelChanged = true
			}
			imageDetailOriginal := json.RawMessage("true")
			if !bytes.Equal(bytes.TrimSpace(model["supports_image_detail_original"]), imageDetailOriginal) {
				model["supports_image_detail_original"] = imageDetailOriginal
				modelChanged = true
			}
		}
		if account != nil {
			var modalities []string
			if json.Unmarshal(model["input_modalities"], &modalities) == nil && slices.Contains(modalities, "audio") &&
				!accountCodexModelSupportsAudioInput(account, capabilityModel, modalities) {
				model["input_modalities"], err = json.Marshal(codexAudioInputModalities(modalities, false))
				if err != nil {
					return nil, fmt.Errorf("encode input modalities for model %q: %w", slug, err)
				}
				modelChanged = true
			}
		}
		if !modelChanged {
			continue
		}
		encoded, err := json.Marshal(model)
		if err != nil {
			return nil, fmt.Errorf("encode completed model %q: %w", slug, err)
		}
		models[i] = encoded
		changed = true
	}
	if !changed {
		return body, nil
	}

	encodedModels, err := json.Marshal(models)
	if err != nil {
		return nil, fmt.Errorf("encode top-level models array: %w", err)
	}
	envelope["models"] = encodedModels
	completed, err := json.Marshal(envelope)
	if err != nil {
		return nil, fmt.Errorf("encode JSON object: %w", err)
	}
	return completed, nil
}

// 只移除空模板或与旧默认值完全一致的模板，交给清单补全逻辑填入官方内容。
func clearLegacyAstraTemplate(model map[string]json.RawMessage) error {
	var messages map[string]json.RawMessage
	if json.Unmarshal(model["model_messages"], &messages) != nil || messages == nil {
		return nil
	}
	var template string
	if json.Unmarshal(messages["instructions_template"], &template) != nil {
		return nil
	}
	if template != "" && template != openai.CodexBaseInstructionsForModel("gpt-5.5") {
		return nil
	}
	delete(messages, "instructions_template")
	encoded, err := json.Marshal(messages)
	if err != nil {
		return err
	}
	model["model_messages"] = encoded
	return nil
}

func mergeMissingCodexModelFields(current, defaults map[string]json.RawMessage) (bool, error) {
	changed := false
	for key, defaultValue := range defaults {
		currentValue, exists := current[key]
		if exists && stringSliceContains(codexToolCapabilityFields, key) {
			continue
		}
		if !exists || (bytes.Equal(bytes.TrimSpace(currentValue), []byte("null")) &&
			!bytes.Equal(bytes.TrimSpace(defaultValue), []byte("null"))) {
			current[key] = defaultValue
			changed = true
			continue
		}

		var currentObject map[string]json.RawMessage
		var defaultObject map[string]json.RawMessage
		if err := json.Unmarshal(currentValue, &currentObject); err != nil || currentObject == nil {
			continue
		}
		if err := json.Unmarshal(defaultValue, &defaultObject); err != nil || defaultObject == nil {
			continue
		}
		nestedChanged, err := mergeMissingCodexModelFields(currentObject, defaultObject)
		if err != nil {
			return false, err
		}
		if !nestedChanged {
			continue
		}
		mergedValue, err := json.Marshal(currentObject)
		if err != nil {
			return false, fmt.Errorf("encode field %q: %w", key, err)
		}
		current[key] = mergedValue
		changed = true
	}
	return changed, nil
}

func validateCodexModelsManifestEnvelope(body []byte) error {
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(body, &envelope); err != nil {
		return fmt.Errorf("decode JSON object: %w", err)
	}
	if envelope == nil {
		return errors.New("expected a JSON object")
	}
	models, ok := envelope["models"]
	if !ok {
		return errors.New("missing top-level models array")
	}
	models = bytes.TrimSpace(models)
	if len(models) == 0 || models[0] != '[' {
		return errors.New("top-level models field is not an array")
	}
	return nil
}

func buildOpenAIModelsCacheKey(request openAIModelsRequest) string {
	hasher := sha256.New()
	_, _ = fmt.Fprintf(hasher, "%d\n%d\n%t\n%s\n%s\n", request.accountID, request.credentialAccountID, request.standardModelsList, request.proxyURL, request.url)
	if account := request.credentialAccount; account != nil {
		_, _ = fmt.Fprintf(hasher, "credential_os=%s\nauthorization_generation=%s\n", account.OpenAIOAuthCredentialOS, account.OpenAIOAuthAuthorizationGeneration)
	}
	if request.requestPolicy != nil {
		_, _ = fmt.Fprintf(hasher, "residency_us=%t\n", request.requestPolicy.CodexResidencyUS)
	}
	headerNames := make([]string, 0, len(request.headers))
	for name := range request.headers {
		headerNames = append(headerNames, name)
	}
	sort.Strings(headerNames)
	for _, name := range headerNames {
		_, _ = fmt.Fprintf(hasher, "%s\n", strings.ToLower(name))
		for _, value := range request.headers[name] {
			_, _ = fmt.Fprintf(hasher, "%s\n", value)
		}
	}
	return fmt.Sprintf("%x", hasher.Sum(nil))
}

func cloneOpenAIModelsResponse(manifest *OpenAIModelsResponse) *OpenAIModelsResponse {
	if manifest == nil {
		return nil
	}
	cloned := *manifest
	if manifest.Body != nil {
		cloned.Body = append([]byte(nil), manifest.Body...)
	}
	if manifest.upstreamSourceBody != nil {
		cloned.upstreamSourceBody = append([]byte(nil), manifest.upstreamSourceBody...)
	}
	if manifest.sourceScopes != nil {
		cloned.sourceScopes = append([]codexModelsETagSource(nil), manifest.sourceScopes...)
	}
	if manifest.sourceETags != nil {
		cloned.sourceETags = append([]string(nil), manifest.sourceETags...)
	}
	return &cloned
}

func openAIModelsResponseForClient(manifest *OpenAIModelsResponse, ifNoneMatch string) *OpenAIModelsResponse {
	if manifest == nil {
		return nil
	}
	if codexModelsManifestETagMatches(ifNoneMatch, manifest.ETag) {
		view := *manifest
		view.Body = nil
		view.NotModified = true
		return &view
	}
	return cloneOpenAIModelsResponse(manifest)
}

func codexModelsManifestETagMatches(ifNoneMatch, etag string) bool {
	etag = strings.TrimSpace(etag)
	if etag == "" {
		return false
	}
	normalize := func(value string) string {
		value = strings.TrimSpace(value)
		if len(value) >= 2 && strings.EqualFold(value[:2], "W/") {
			value = strings.TrimSpace(value[2:])
		}
		return value
	}
	want := normalize(etag)
	for _, candidate := range strings.Split(ifNoneMatch, ",") {
		candidate = strings.TrimSpace(candidate)
		if candidate == "*" || normalize(candidate) == want {
			return true
		}
	}
	return false
}

// CodexModelsManifestETagMatches applies If-None-Match semantics to a Codex
// catalog ETag, including weak and comma-separated validators.
func CodexModelsManifestETagMatches(ifNoneMatch, etag string) bool {
	return codexModelsManifestETagMatches(ifNoneMatch, etag)
}

func isOfficialOpenAIModelsBaseURL(raw string) bool {
	if raw == "https://api.openai.com" || raw == "https://api.openai.com/v1" {
		return true
	}
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return false
	}
	hostname := strings.TrimSuffix(parsed.Hostname(), ".")
	return strings.EqualFold(hostname, "api.openai.com")
}

func buildCodexModelsManifestURL(endpoint string, appendModelsPath bool, clientVersion string) (*url.URL, error) {
	requestURL, err := url.Parse(endpoint)
	if err != nil {
		return nil, err
	}
	if requestURL.Fragment != "" {
		return nil, fmt.Errorf("URL fragments are not supported")
	}

	query := requestURL.Query()
	requestURL.RawQuery = ""
	requestURL.ForceQuery = false
	if appendModelsPath {
		requestURL, err = url.Parse(buildOpenAIModelsURL(requestURL.String()))
		if err != nil {
			return nil, err
		}
	}
	query.Set("client_version", clientVersion)
	requestURL.RawQuery = query.Encode()
	return requestURL, nil
}

// MarshalJSON keeps fields added by the official client, including nested tool
// instructions, while the generated descriptor still controls routing metadata.
func (d configuredCodexModelDescriptor) MarshalJSON() ([]byte, error) {
	// Older Codex clients require this field even when model_messages is present.
	if d.BaseInstructions == "" {
		d.BaseInstructions = d.ModelMessages.InstructionsTemplate
	}
	type descriptor configuredCodexModelDescriptor
	encoded, err := json.Marshal(descriptor(d))
	if err != nil || len(d.officialMetadata) == 0 {
		return encoded, err
	}
	var fields, official map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &fields); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(d.officialMetadata, &official); err != nil {
		return nil, err
	}
	for key, value := range official {
		if key == "default_reasoning_level" && d.DefaultReasoningLevel == nil {
			continue
		}
		if _, exists := fields[key]; !exists {
			fields[key] = value
		}
	}
	var messages, officialMessages map[string]json.RawMessage
	if err := json.Unmarshal(fields["model_messages"], &messages); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(official["model_messages"], &officialMessages); err != nil {
		return nil, err
	}
	for key, value := range officialMessages {
		if _, exists := messages[key]; !exists {
			messages[key] = value
		}
	}
	fields["model_messages"], err = json.Marshal(messages)
	if err != nil {
		return nil, err
	}
	return json.Marshal(fields)
}
