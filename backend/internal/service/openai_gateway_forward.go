package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/httputil"
	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai_compat"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openaivideo"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/tidwall/gjson"
)

func ptrUint64(v uint64) *uint64 { return &v }

// Forward forwards request to OpenAI API
func (s *OpenAIGatewayService) Forward(ctx context.Context, c *gin.Context, account *Account, body []byte) (forwardResult *OpenAIForwardResult, forwardResultErr error) {
	defer func() { freezeOpenAIForwardRequestedReasoningEffort(forwardResult, ctx) }()
	if account.IsCodexEngine() {
		var effortErr error
		ctx, effortErr = s.PrepareOpenAIReasoningEffortContext(ctx, c, body, account)
		if effortErr != nil {
			return nil, writeOpenAIHTTPReasoningContinuationError(c, effortErr)
		}
		endpoint := "/v1/responses"
		if IsOpenAIResponsesCompactPath(c) {
			endpoint += "/compact"
		}
		return s.forwardCodexEngine(ctx, c, account, body, endpoint, "")
	}
	ingress := newOpenAIRequestView(body)
	ingressModel := ingress.Model
	ctx = withOpenAIDaybreakHTTPInboundModel(ctx, c, ingressModel)
	ctx, account, scopeErr := s.prepareOpenAIOAuthRequestScope(ctx, c, account, body)
	if scopeErr != nil {
		return nil, scopeErr
	}
	ctx, effortErr := s.PrepareOpenAIReasoningEffortContext(ctx, c, body, account)
	if effortErr != nil {
		return nil, writeOpenAIHTTPReasoningContinuationError(c, effortErr)
	}
	if account != nil && account.IsOpenAIOAuth() {
		s.captureOpenAIRequestIntegrity(ctx, c, "responses", body)
	}
	resetOpenAIRequestIntegrityAttemptRules(c)
	if account != nil && account.Platform == PlatformOpenAI {
		ctx = s.freezeOpenAIRequestPolicy(ctx, c)
	}
	// The handler may reuse a Gin context across account retries and leave a
	// stale stream=false marker behind.  Refresh it from the immutable ingress
	// body before any OAuth identity fallback or plan resolution runs.
	if c != nil {
		setOpenAIClientRequestedStream(c, ingress.Stream)
	}
	if account != nil && usesOpenAICodexIdentityProtocol(account) {
		capture, captured := OpenAIOAuthIdentityCaptureFromContext(c)
		if !captured {
			// The facade reads prompt_cache_key from the untouched body. Passing it
			// again as callerSeed would misclassify its source and priority.
			fallbackSeed := s.oauthDailyLogicalSessionFallbackSeed(ctx, c, account, body)
			SetOpenAIOAuthIdentityCapture(c, CaptureOpenAIOAuthIdentity(c, body, fallbackSeed))
		} else if capture.Logical.SessionKey == "" {
			FillOpenAIOAuthIdentityCaptureFallback(c, s.oauthDailyLogicalSessionFallbackSeed(ctx, c, account, body))
		}
		if kindErr := s.validateOpenAICodexHTTPMemoryRequestShapeForAccount(ctx, c, account); kindErr != nil {
			setOpsUpstreamError(c, http.StatusBadRequest, kindErr.Error(), "")
			c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{
				"type": "invalid_request_error", "message": kindErr.Error(), "param": "client_metadata",
			}})
			return nil, kindErr
		}
	}
	if openaivideo.File(ctx) != nil {
		return s.forwardOpenAICodexVideoRead(ctx, c, account, body)
	}
	beginUpstreamResponseModelObservation(c)
	c.Set(openAIStreamFailureLogFieldsKey, nil)
	ClearActualOpenAIUpstreamEndpoint(c)
	rawChat := shouldForwardOpenAIResponsesViaRawChatCompletions(account)
	if rawChat {
		SetActualOpenAIUpstreamEndpoint(c, "/v1/chat/completions")
	}
	originalReasoningBody := body
	finalModel := ingressModel
	compactPath := isOpenAIResponsesCompactPath(c)
	explicitNone := strings.EqualFold(ingress.ReasoningEffort, "none") || strings.EqualFold(ingress.ReasoningEffortTop, "none")
	explicitMinimal := strings.EqualFold(ingress.ReasoningEffort, "minimal") || strings.EqualFold(ingress.ReasoningEffortTop, "minimal")
	customResponses := account.IsOpenAIApiKey() && !rawChat && !compactPath &&
		GetOpenAIClientTransport(c) != OpenAIClientTransportWS && !isOfficialOpenAIModelsBaseURL(account.GetOpenAIBaseURL())
	if account.IsOpenAI() {
		finalModel = s.resolveOpenAIResponsesHTTPFinalModel(c, account, ingressModel)
		normalized, err := normalizeGPT63HTTPResponsesRequest(c, body, finalModel, customResponses && (explicitNone || explicitMinimal))
		if err != nil {
			return nil, err
		}
		body = normalized
	}
	filterNone := !customResponses
	if customResponses && explicitNone && !account.IsOpenAIPassthroughEnabled() {
		// A missing effort list can mean provider-managed reasoning. Only
		// the non-reasoning Codex placeholder is safe to drop.
		metadata, _ := account.GetUpstreamModelMetadata(finalModel)
		filterNone = metadata.Reasoning != nil && !*metadata.Reasoning && !stringSliceContains(metadata.SupportedReasoningLevels, "none")
	}
	if filterNone {
		filteredBody, filterErr := filterOpenAIResponsesNoneReasoningEffortForAccount(account, body)
		if filterErr != nil {
			return nil, filterErr
		}
		body = filteredBody
	}
	clearGrokResponsesClientToolMapping(c)
	clearOpenAIResponsesClientToolMapping(c)
	clearOpenAIResponsesNamespaceNames(c)
	rememberOpenAIResponsesClientInstructions(c, body)
	startTime := time.Now()
	// 固定渠道映射后的请求级 canonical body；账号 normalize/strip 不得改写跨 failover hint。
	canonicalImageIntentBody := body

	restrictionResult := s.detectCodexClientRestriction(c, account, body)
	apiKeyID := getAPIKeyIDFromContext(c)
	wsDecision := s.getOpenAIWSProtocolResolver().Resolve(account)
	// 仅允许 WS 入站请求走 WS 上游，避免出现 HTTP -> WS 协议混用。
	wsDecision = resolveOpenAIWSDecisionByClientTransport(wsDecision, GetOpenAIClientTransport(c))
	// 执行作用域必须取自客户端原始身份：后面的账号 namespace 改写与指纹收敛会改掉
	// 请求体里的 client_metadata / prompt_cache_key，用改写后的值取键会让不同会话
	// 落到同一个键，也会与 WS 接入路径按原始报文算出的键对不上。
	// 仅在真正走 WSv2 上游时解析作用域，避免 HTTP 路径反复扫描大请求体。
	var wsExecutionScope string
	if wsDecision.Transport == OpenAIUpstreamTransportResponsesWebsocketV2 {
		wsExecutionScope, _ = resolveOpenAIWSExecutionScope(c, body, apiKeyID)
	}
	logCodexCLIOnlyDetection(ctx, c, account, apiKeyID, restrictionResult, body)
	if restrictionResult.Enabled && !restrictionResult.Matched {
		MarkOpsClientBusinessLimited(c, OpsClientBusinessLimitedReasonLocalPolicyDenied)
		c.JSON(http.StatusForbidden, gin.H{
			"error": gin.H{
				"type":    "forbidden_error",
				"message": CodexClientRestrictionMessage(restrictionResult),
			},
		})
		return nil, errors.New("codex_cli_only restriction: only codex official clients are allowed")
	}

	s.freezeOpenAIHTTPProtocol(c, account, finalModel, body)
	body = s.prepareOpenAIRequestTimezone(ctx, c, account, body, account.IsOpenAIPassthroughEnabled())
	normalizedBody, normalized, err := normalizeOpenAICodexCompactReasoningEffortForAccount(c, account, body)
	if err != nil {
		return nil, err
	}
	if normalized {
		body = normalizedBody
	}
	bodyValidated := isOpenAIRequestBodyJSONValidated(c)
	legacyIngressBody, legacyIngressChanged, legacyIngressErr := normalizeOpenAIResponsesLegacyIngressValidated(s.cfg, body, bodyValidated)
	if legacyIngressErr != nil {
		return nil, legacyIngressErr
	}
	if legacyIngressChanged {
		body = legacyIngressBody
	}
	if account.IsOpenAI() {
		cleaned, _, cleanErr := dropOpenAIPlaceholderTools(body)
		if cleanErr != nil {
			return nil, cleanErr
		}
		body = cleaned
	}
	// 在分流到 passthrough / Codex transform / 原生 ChatCompletions 之前统一修正
	// 显式为 null 的工具 Schema type，否则 upstream 的 400 会被归一成可重试的 502，
	// 同一份坏定义在账号池里反复重放。
	if sanitizedToolBody, toolSchemaSanitized, toolSchemaErr := sanitizeOpenAIResponsesToolSchemasForPlatform(body, account.Platform); toolSchemaErr != nil {
		return nil, toolSchemaErr
	} else if toolSchemaSanitized {
		body = sanitizedToolBody
	}
	if account.IsOpenAIOAuthLike() && openai.GPT63ModelID(finalModel) == "" {
		reasoningBody, reasoningChanged, reasoningErr := normalizeOpenAIResponsesReasoningMode(body, finalModel)
		if reasoningErr != nil {
			return nil, fmt.Errorf("normalize OpenAI Responses reasoning.mode: %w", reasoningErr)
		}
		if reasoningChanged {
			body = reasoningBody
		}
	}
	responsesLite := account.IsOpenAI() && isOpenAIResponsesLiteHeader(c.GetHeader(responsesLiteHeader))
	if responsesLite && account.IsOpenAIApiKey() {
		liteBody, changed, liteErr := normalizeOpenAIResponsesLitePayloadForAccount(body, account)
		if liteErr != nil {
			writeOpenAIResponsesLiteValidationError(c, liteErr)
			return nil, liteErr
		}
		if changed {
			body = liteBody
		}
	}

	passthroughEnabled := account.IsOpenAIPassthroughEnabled()
	var routingModel, upstreamProtocol, webToolModel string
	var deepSeekReplay *deepSeekResponsesReplayState
	if account.Type == AccountTypeAPIKey && (account.Platform == PlatformOpenAI || account.Platform == PlatformDeepseek || account.Platform == PlatformMultimodal) &&
		GetOpenAIClientTransport(c) == OpenAIClientTransportHTTP && !compactPath {
		routingModel = upstreamRoutingModel(account, body, "")
		upstreamProtocol = s.resolveUpstreamProtocolFor(ctx, account, APIProtocolResponses, routingModel)
		webToolModel = resolveMappedUpstreamModel(account, body, "")
		deepSeekModel := webToolModel
		if passthroughEnabled {
			deepSeekModel = strings.TrimSpace(gjson.GetBytes(body, "model").String())
		}
		if deepSeekResponsesHTTPEnabled(c, account, deepSeekModel, upstreamProtocol, compactPath) {
			deepSeekReplay = &deepSeekResponsesReplayState{deliveryOnly: true}
			if account.DeepSeekResponsesHistoryRepairEnabled() {
				identity := resolveDeepSeekResponsesIdentity(c, originalReasoningBody, apiKeyID)
				deepSeekReplay = s.newDeepSeekResponsesReplayState(c, account, deepSeekModel, identity.executionScope, explicitNone)
				deepSeekReplay.identitySource = identity.source
				deepSeekReplay.identityConflicts = identity.conflicts
			}
		}
	}
	if shouldFlattenOpenAIResponsesNamespaces(account, wsDecision.Transport, passthroughEnabled, compactPath) {
		body, err = flattenOpenAIResponsesNamespaces(c, body)
		if err != nil {
			setOpsUpstreamError(c, http.StatusBadRequest, err.Error(), "")
			c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{
				"type": "invalid_request_error", "message": err.Error(), "param": "tools",
			}})
			return nil, err
		}
	}
	if shouldStripOpenAIResponsesInputNamespaces(account, wsDecision.Transport, passthroughEnabled) &&
		bytes.Contains(body, openAIResponsesNamespaceFieldBytes) {
		keepToolCallNamespaces := shouldKeepOpenAIResponsesToolCallNamespaces(
			account, wsDecision.Transport, passthroughEnabled, compactPath, body,
		)
		keepExternalMessageNamespaces := shouldKeepOpenAIResponsesExternalMessageNamespaces(
			account, wsDecision.Transport, passthroughEnabled, compactPath,
		)
		body, err = stripOpenAIResponsesInputNamespacesWithOptions(body, openAIResponsesInputNamespaceStripOptions{
			keepToolCallNamespaces:        keepToolCallNamespaces,
			keepExternalMessageNamespaces: keepExternalMessageNamespaces,
		})
		if err != nil {
			setOpsUpstreamError(c, http.StatusBadRequest, err.Error(), "")
			c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{
				"type": "invalid_request_error", "message": err.Error(), "param": "input",
			}})
			return nil, err
		}
	}

	originalBody := body
	requestView := newOpenAIRequestView(body)
	rememberOpenCodeInboundSessionFromView(c, account, requestView)
	reqModel, reqStream, promptCacheKey := requestView.Model, requestView.Stream, requestView.PromptCacheKey
	if deepSeekReplay != nil {
		deepSeekReplay.codexStream = reqStream && openai.IsCodexOfficialClientByHeaders(c.GetHeader("User-Agent"), c.GetHeader("originator"))
	}
	setOpenAIClientRequestedStream(c, reqStream)
	originalModel := reqModel

	if account.Platform == PlatformGrok {
		return s.forwardGrokResponses(ctx, c, account, body, originalModel, reqStream, startTime)
	}

	if account.IsOpenAIApiKey() {
		apiKeyBodyChanged := false
		if !responsesLite && requestView.HasParallelToolCalls {
			if normalized, changed, normalizeErr := normalizeOpenAIParallelToolCallsWithoutTools(body, responsesLite); normalizeErr != nil {
				return nil, normalizeErr
			} else if changed {
				body = normalized
				originalBody = normalized
				apiKeyBodyChanged = true
			}
		}
		if deepSeekReplay == nil && (compactPath || requestView.StoreIsFalse) {
			if normalized, changed, normalizeErr := normalizeOpenAIAPIKeyStoreFalseReasoningReplay(body, compactPath); normalizeErr != nil {
				return nil, normalizeErr
			} else if changed {
				body = normalized
				originalBody = normalized
				apiKeyBodyChanged = true
			}
		}
		if apiKeyBodyChanged {
			requestView = newOpenAIRequestView(body)
			reqModel, reqStream, promptCacheKey = requestView.Model, requestView.Stream, requestView.PromptCacheKey
			originalModel = reqModel
		}
	}

	// 上游协议统一由 resolveUpstreamProtocol 判定（按模型分流时带上游模型目录）。OpenAI API Key 账号只会落到
	// Responses / Chat Completions，上面的归一化对两条路径都生效。
	if upstreamProtocol == "" {
		routingModel = upstreamRoutingModel(account, body, "")
		webToolModel = resolveMappedUpstreamModel(account, body, "")
		upstreamProtocol = s.resolveUpstreamProtocolFor(ctx, account, APIProtocolResponses, routingModel)
	}
	if account.IsOpenCodeGo() && IsOpenCodeUnsupportedModel(routingModel) {
		return nil, writeOpenCodeUnsupportedModelError(c, false, routingModel)
	}
	if err := validateDeepSeekWebToolProtocol(account, body, webToolModel, APIProtocolResponses, upstreamProtocol); err != nil {
		return nil, writeDeepSeekWebToolError(c, APIProtocolResponses, err)
	}
	switch upstreamProtocol {
	case APIProtocolAnthropic:
		// Responses 客户端 × Anthropic 上游：转成 Anthropic 请求走原生端点。不能落到
		// raw-CC 分支——其 URL 构造会把 anthropic base 当 CC base 用。
		// 账号映射未命中时以去除首尾空白的请求模型兜底，计费名与上游模型名一致。
		return s.forwardResponsesViaNativeAnthropic(ctx, c, account, body, reqModel)
	case APIProtocolChatCompletions:
		return s.forwardResponsesViaRawChatCompletions(ctx, c, account, body, startTime)
	}
	if !compactPath && isDeepSeekWebToolAccount(account, webToolModel) {
		normalized, nativeTools, normalizeErr := normalizeDeepSeekResponsesWebTools(body, webToolModel)
		if normalizeErr != nil {
			return nil, writeDeepSeekWebToolError(c, APIProtocolResponses, normalizeErr)
		}
		adaptedBody, mapping, adaptErr := adaptOpenAIResponsesClientToolsWithNamespaces(normalized, nativeTools && hasOpenAIResponsesNamespaceToolDeclaration(normalized))
		if adaptErr != nil {
			return nil, writeDeepSeekWebToolError(c, APIProtocolResponses, adaptErr)
		}
		body = adaptedBody
		originalBody = adaptedBody
		requestView = newOpenAIRequestView(body)
		setOpenAIResponsesClientToolMapping(c, mapping)
	}
	if deepSeekReplay.repairsHistory() && !passthroughEnabled {
		preparedBody, prepareErr := deepSeekReplay.prepare(ctx, body)
		if prepareErr != nil {
			return nil, fmt.Errorf("prepare DeepSeek Responses history: %w", prepareErr)
		}
		body = preparedBody
		originalBody = preparedBody
		requestView = newOpenAIRequestView(body)
	}
	SetActualOpenAIUpstreamEndpoint(c, openAIResponsesUpstreamEndpoint)
	if deepSeekReplay == nil && account.IsOpenAI() && (account.IsOpenAIApiKey() || account.IsOpenAIOAuthLike()) {
		if shouldNormalizeOpenAIResponsesReasoningContentReplay(account) {
			normalizedReasoningBody, reasoningChanged, reasoningErr := normalizeOpenAIResponsesReasoningContentReplayWithInput(body, requestView.Input)
			if reasoningErr != nil {
				return nil, fmt.Errorf("normalize OpenAI Responses reasoning content replay: %w", reasoningErr)
			}
			if reasoningChanged {
				body = normalizedReasoningBody
				originalBody = normalizedReasoningBody
				requestView = newOpenAIRequestView(normalizedReasoningBody)
				reqModel, reqStream, promptCacheKey = requestView.Model, requestView.Stream, requestView.PromptCacheKey
				originalModel = reqModel
			}
		}
		sanitizedBody, changed, sanitizeErr := sanitizeOpenAIResponsesInputItemIDsWithInput(body, requestView.Input)
		if sanitizeErr != nil {
			return nil, fmt.Errorf("sanitize OpenAI Responses input item IDs: %w", sanitizeErr)
		}
		if changed {
			body = sanitizedBody
			originalBody = sanitizedBody
			requestView = newOpenAIRequestView(sanitizedBody)
			reqModel, reqStream, promptCacheKey = requestView.Model, requestView.Stream, requestView.PromptCacheKey
			originalModel = reqModel
		}
	}

	compatMessagesBridge := isOpenAICompatMessagesBridgePromptCacheKey(requestView.PromptCacheKey) ||
		bytes.Contains(body, []byte(openAICompatClaudeCodeTodoGuardMarker))
	setOpenAICompatMessagesBridgeContext(c, compatMessagesBridge)

	isCodexCLI := openai.IsCodexOfficialClientByHeaders(c.GetHeader("User-Agent"), c.GetHeader("originator")) || (s.cfg != nil && s.cfg.Gateway.ForceCodexCLI)
	codexImageGenerationExplicitToolPolicy := codexImageGenerationExplicitToolPolicyAllow
	if isCodexCLI {
		codexImageGenerationExplicitToolPolicy = account.CodexImageGenerationExplicitToolPolicy()
	}
	if c != nil {
		c.Set("openai_ws_transport_decision", string(wsDecision.Transport))
		c.Set("openai_ws_transport_reason", wsDecision.Reason)
	}
	if wsDecision.Transport == OpenAIUpstreamTransportResponsesWebsocketV2 {
		logOpenAIWSModeDebug(
			"selected account_id=%d account_type=%s transport=%s reason=%s model=%s stream=%v",
			account.ID,
			account.Type,
			normalizeOpenAIWSLogValue(string(wsDecision.Transport)),
			normalizeOpenAIWSLogValue(wsDecision.Reason),
			reqModel,
			reqStream,
		)
	}
	// 当前仅支持 WSv2；WSv1 命中时直接返回错误，避免出现“配置可开但行为不确定”。
	if wsDecision.Transport == OpenAIUpstreamTransportResponsesWebsocket {
		if c != nil {
			MarkOpsClientBusinessLimited(c, OpsClientBusinessLimitedReasonLocalFeatureGate)
			c.JSON(http.StatusBadRequest, gin.H{
				"error": gin.H{
					"type":    "invalid_request_error",
					"message": "OpenAI WSv1 is temporarily unsupported. Please enable responses_websockets_v2.",
				},
			})
		}
		return nil, errors.New("openai ws v1 is temporarily unsupported; use ws v2")
	}
	if passthroughEnabled {
		attemptImageIntentInvalidated := false
		if isCodexCLI && codexImageGenerationExplicitToolPolicy == codexImageGenerationExplicitToolPolicyStrip {
			strippedBody, changed, stripErr := stripOpenAIImageGenerationToolsFromRawPayload(body)
			if stripErr != nil {
				return nil, stripErr
			}
			if changed {
				body = strippedBody
				originalBody = strippedBody
				attemptImageIntentInvalidated = true
				logger.LegacyPrintf("service.openai_gateway", "[OpenAI] Stripped /responses image_generation tool for Codex client by account policy")
			}
		}
		// 透传分支只需要轻量提取字段，避免热路径全量 Unmarshal。
		mappedModel := account.GetMappedModel(reqModel)
		reasoningEffort := EffectiveOpenAIReasoningEffortForBody(ctx, body, mappedModel)
		// 国产模型默认 effort 补充：也要用 mappedModel 判定是否是 passback-required 上游。
		reasoningEffort = ApplyThinkingEnabledFallback(reasoningEffort, body, mappedModel)
		return s.forwardOpenAIPassthrough(
			ctx,
			c,
			account,
			originalBody,
			canonicalImageIntentBody,
			reqModel,
			attemptImageIntentInvalidated,
			reasoningEffort,
			reqStream,
			startTime,
			deepSeekReplay,
		)
	}

	bodyModified := false
	clientPromptCacheKey := promptCacheKey
	var headerPromptCacheKey string
	var reqBody map[string]any
	// Each patched body supersedes the previous one, so this attempt holds only
	// the live output's budget, returned when Forward ends rather than retained
	// across failover attempts until the handler returns.
	releasePatchedBodyMemory := func() {}
	defer func() { releasePatchedBodyMemory() }()
	flushPatches := func() error {
		if !requestView.HasPatches() {
			return nil
		}
		patchCtx, releasePatch := httputil.WithRequestBodyMemoryScope(ctx)
		patchedBody, patchErr := requestView.ApplyPatches(patchCtx)
		if patchErr == nil {
			releasePatchedBodyMemory()
			releasePatchedBodyMemory = releasePatch
			body = patchedBody
			requestView = newOpenAIRequestView(body)
			reqBody = nil
			bodyModified = false
			return nil
		}
		releasePatch()
		if errors.Is(patchErr, httputil.ErrRequestBodyMemoryBudget) {
			return patchErr
		}
		// Raw edits cannot express this patch set. Replay it on the decoded
		// body so the map-based fallback still applies every edit.
		if reqBody == nil {
			decoded, decodeErr := requestView.Decode(c)
			if decodeErr != nil {
				return decodeErr
			}
			reqBody = decoded
		}
		requestView.MovePatchesTo(reqBody)
		return nil
	}
	ensureReqBody := func() (map[string]any, error) {
		if err := flushPatches(); err != nil {
			return nil, err
		}
		if reqBody != nil {
			return reqBody, nil
		}
		decoded, decodeErr := requestView.Decode(c)
		if decodeErr != nil {
			return nil, decodeErr
		}
		reqBody = decoded
		return reqBody, nil
	}
	markPatchSet := func(path string, value any) {
		bodyModified = true
		if requestView.patchesDisabled {
			if reqBody != nil {
				setOpenAIRequestMapPath(reqBody, path, value)
			}
			return
		}
		requestView.MarkPatchSet(path, value)
	}
	markPatchDelete := func(path string) {
		bodyModified = true
		if requestView.patchesDisabled {
			if reqBody != nil {
				deleteOpenAIRequestMapPath(reqBody, path)
			}
			return
		}
		requestView.MarkPatchDelete(path)
	}
	disablePatch := func() {
		requestView.DisablePatches()
	}
	markDecodedModified := func() {
		bodyModified = true
		disablePatch()
	}

	apiKey := getAPIKeyFromContext(c)
	imageGenerationAllowed := GroupAllowsImageGeneration(nil)
	if apiKey != nil {
		imageGenerationAllowed = GroupAllowsImageGeneration(apiKey.Group)
	}
	codexImageGenerationBridgeEnabled := isCodexCLI &&
		!isOpenAIResponsesLiteHeader(c.GetHeader(responsesLiteHeader)) &&
		imageGenerationAllowed &&
		codexImageGenerationExplicitToolPolicy != codexImageGenerationExplicitToolPolicyStrip &&
		s.isCodexImageGenerationBridgeEnabled(ctx, account, apiKey)
	var imageIntent bool
	canonicalImageIntent := resolveOpenAIImageIntentHint(c, reqModel, canonicalImageIntentBody, IsImageGenerationIntent)
	if isCodexCLI && codexImageGenerationExplicitToolPolicy == codexImageGenerationExplicitToolPolicyStrip {
		decoded, decodeErr := ensureReqBody()
		if decodeErr != nil {
			return nil, decodeErr
		}
		if stripOpenAIImageGenerationTools(decoded) {
			markDecodedModified()
			logger.LegacyPrintf("service.openai_gateway", "[OpenAI] Stripped /responses image_generation tool for Codex client by account policy")
		}
		imageIntent = IsImageGenerationIntentMap(openAIResponsesEndpoint, reqModel, decoded)
	} else {
		imageIntent = canonicalImageIntent
	}
	if imageIntent && !imageGenerationAllowed {
		MarkOpsClientBusinessLimited(c, OpsClientBusinessLimitedReasonLocalFeatureGate)
		c.JSON(http.StatusForbidden, gin.H{"error": gin.H{"type": "permission_error", "message": ImageGenerationPermissionMessage()}})
		return nil, errors.New("image generation disabled for group")
	}

	isCompactRequest := compactPath
	requestedModel := reqModel
	billingModel, upstreamModel := resolveOpenAIForwardMappedModels(account, requestedModel, isCompactRequest)
	if isCompactRequest {
		if compactModel := s.resolveOpenAICompactFallbackModel(account, requestedModel); compactModel != "" {
			upstreamModel = compactModel
		}
	}
	cacheableDefault := requestView.InstructionsEmpty && account.UsesOpenAICodexProtocol() &&
		!compatMessagesBridge && !isCompactRequest && usesCacheableCodexDeveloperPrefix(upstreamModel)
	if billingModel != requestedModel {
		logger.LegacyPrintf("service.openai_gateway", "[OpenAI] Model mapping applied: %s -> %s (account: %s, isCodexCLI: %v)", requestedModel, billingModel, account.Name, isCodexCLI)
	}
	reqModel = billingModel
	if upstreamModel != requestedModel {
		markPatchSet("model", upstreamModel)
	}
	if upstreamModel != billingModel {
		if isCompactRequest {
			logger.LegacyPrintf("service.openai_gateway", "[OpenAI] Compact model mapping applied: %s -> %s (account: %s, isCodexCLI: %v)", requestedModel, upstreamModel, account.Name, isCodexCLI)
		} else {
			logger.LegacyPrintf("service.openai_gateway", "[OpenAI] Upstream model resolved: %s -> %s (account: %s, type: %s, isCodexCLI: %v)", billingModel, upstreamModel, account.Name, account.Type, isCodexCLI)
		}
	}
	if !customResponses && requestView.ReasoningEffort == "minimal" {
		markPatchSet("reasoning.effort", "none")
		logger.LegacyPrintf("service.openai_gateway", "[OpenAI] Normalized reasoning.effort: minimal -> none (account: %s)", account.Name)
	}
	if cacheableDefault {
		decoded, decodeErr := ensureReqBody()
		if decodeErr != nil {
			return nil, decodeErr
		}
		if applyCacheableCodexDefault(decoded, upstreamModel) {
			markDecodedModified()
		}
	}
	if requestView.TextFormatType == "json_schema" || requestView.ResponseFormatType == "json_schema" {
		decoded, decodeErr := ensureReqBody()
		if decodeErr != nil {
			return nil, decodeErr
		}
		if normalizeOpenAIResponseFormatSchemas(decoded) {
			markDecodedModified()
			logger.LegacyPrintf("service.openai_gateway", "[OpenAI] Normalized Responses JSON schema compatibility")
		}
	}

	imageIntent = imageIntent || IsImageGenerationIntent(openAIResponsesEndpoint, reqModel, nil) || isOpenAIImageGenerationModel(upstreamModel)
	if imageIntent && !imageGenerationAllowed {
		MarkOpsClientBusinessLimited(c, OpsClientBusinessLimitedReasonLocalFeatureGate)
		c.JSON(http.StatusForbidden, gin.H{"error": gin.H{"type": "permission_error", "message": ImageGenerationPermissionMessage()}})
		return nil, errors.New("image generation disabled for group")
	}

	// /responses/compact 是会话压缩请求：上游不接受 tool_choice（400 unknown_parameter），
	// 注入 image_generation 工具也没有意义，整块豁免。
	if imageGenerationAllowed && !isCompactRequest && (codexImageGenerationBridgeEnabled || isOpenAIImageGenerationModel(requestView.Model) || openAIRequestBodyImageGenerationToolNeedsNormalization(body) || isOpenAIImageGenerationModel(upstreamModel)) {
		decoded, decodeErr := ensureReqBody()
		if decodeErr != nil {
			return nil, decodeErr
		}
		if codexImageGenerationBridgeEnabled && ensureOpenAIResponsesImageGenerationTool(decoded) {
			markDecodedModified()
			logger.LegacyPrintf("service.openai_gateway", "[OpenAI] Injected /responses image_generation tool for Codex client")
		}
		if codexImageGenerationBridgeEnabled && ensureOpenAIResponsesImageGenerationToolChoiceAuto(decoded) {
			markDecodedModified()
			logger.LegacyPrintf("service.openai_gateway", "[OpenAI] Set /responses image_generation tool_choice=auto for Codex client")
		}
		if normalizeOpenAIResponsesImageGenerationTools(decoded) {
			markDecodedModified()
			logger.LegacyPrintf("service.openai_gateway", "[OpenAI] Normalized /responses image_generation tool payload")
		}
		if normalizeOpenAIResponsesImageOnlyModel(decoded) {
			markDecodedModified()
			if model, ok := decoded["model"].(string); ok {
				upstreamModel = strings.TrimSpace(model)
			}
			logger.LegacyPrintf("service.openai_gateway", "[OpenAI] Normalized /responses image-only model request inbound_model=%s image_model=%s upstream_model=%s", requestView.Model, billingModel, upstreamModel)
		}
		if err := validateOpenAIResponsesImageModel(decoded, upstreamModel); err != nil {
			setOpsUpstreamError(c, http.StatusBadRequest, err.Error(), "")
			c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"type": "invalid_request_error", "message": err.Error(), "param": "model"}})
			return nil, err
		}
		if hasOpenAIImageGenerationTool(decoded) {
			imageIntent = true
			logger.LegacyPrintf("service.openai_gateway", "[OpenAI] /responses image_generation request inbound_model=%s mapped_model=%s account_type=%s", requestView.Model, upstreamModel, account.Type)
		}
		if codexImageGenerationBridgeEnabled {
			if !cacheableDefault && usesOpenAICodexIdentityProtocol(account) && applyDefaultCodexInstructions(decoded, upstreamModel) {
				markDecodedModified()
			}
			if applyCodexImageGenerationBridgeInstructions(decoded) {
				markDecodedModified()
				logger.LegacyPrintf("service.openai_gateway", "[OpenAI] Added Codex image_generation bridge instructions")
			}
		}
	} else if imageGenerationAllowed && imageIntent && openAIRequestBodyHasImageGenerationDeclaration(body) {
		// 完整 image_generation tool 只做 raw 计费读取，校验/桥接/旧字段迁移命中时才展开大 input map。
		logger.LegacyPrintf("service.openai_gateway", "[OpenAI] /responses image_generation request inbound_model=%s mapped_model=%s account_type=%s", requestView.Model, upstreamModel, account.Type)
	}

	if isCodexSparkModel(upstreamModel) && openAIRequestBodyMayContainImageInput(body) {
		decoded, decodeErr := ensureReqBody()
		if decodeErr != nil {
			return nil, decodeErr
		}
		if err := validateCodexSparkInput(decoded, upstreamModel); err != nil {
			setOpsUpstreamError(c, http.StatusBadRequest, err.Error(), "")
			c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"type": "invalid_request_error", "message": err.Error(), "param": "input"}})
			return nil, err
		}
	}

	// gpt-5.3-codex-spark also rejects the image_generation tool (HTTP 400,
	// param=tools). Strip it here so both APIKey and OAuth /responses paths are
	// covered regardless of the image-generation feature gate.
	if isCodexSparkModel(upstreamModel) && openAIRequestBodyHasImageGenerationDeclaration(body) {
		decoded, decodeErr := ensureReqBody()
		if decodeErr != nil {
			return nil, decodeErr
		}
		if stripCodexSparkImageGenerationTools(decoded) {
			markDecodedModified()
		}
	}

	if account.UsesOpenAICodexProtocol() {
		decoded, decodeErr := ensureReqBody()
		if decodeErr != nil {
			return nil, decodeErr
		}
		// Responses OAuth 与 Chat 兼容入口保持一致：纯文本 system 可以无损提升后删除，
		// JSON object 模式仍需在 input 中保留 JSON 指令供上游兼容校验。
		omitPromotedSystemMessages := !strings.EqualFold(requestView.TextFormatType, "json_object")
		codexResult := codexTransformResult{}
		if compatMessagesBridge {
			codexResult = applyCodexOAuthTransformWithOptions(decoded, codexOAuthTransformOptions{
				IsCompact:                           isCompactRequest,
				SkipDefaultInstructions:             true,
				PreserveToolCallIDs:                 true,
				OmitPromotedSystemMessagesFromInput: omitPromotedSystemMessages,
				ResponsesLite:                       responsesLite,
			})
			ensureCodexOAuthInstructionsField(decoded)
			markDecodedModified()
		} else {
			codexResult = applyCodexOAuthTransformWithOptions(decoded, codexOAuthTransformOptions{
				IsCompact:                           isCompactRequest,
				SkipDefaultInstructions:             cacheableDefault,
				OmitPromotedSystemMessagesFromInput: omitPromotedSystemMessages,
				ResponsesLite:                       responsesLite,
			})
		}
		if codexResult.Modified {
			markDecodedModified()
		} else if _, hasInputArray := decoded["input"].([]any); hasInputArray && !bodyModified && !canReuseDecodedOpenAICodexBody(body, decoded) {
			// The old transform always encoded input arrays. Retain its duplicate
			// key and invalid Unicode normalization when raw reuse is not equivalent.
			// ensureReqBody has flushed prior patches, so decoded matches body here.
			markDecodedModified()
		}
		// Native Responses captures the original body before transformation.
		// Keep the header fallback separate until the final identity projection.
		if !compatMessagesBridge && account.IsOpenAIOAuth() {
			headerPromptCacheKey = responsesHeaderPromptCacheKey(c, apiKeyID)
		}
		if currentClientPromptCacheKey, ok := decoded["prompt_cache_key"].(string); ok {
			clientPromptCacheKey = currentClientPromptCacheKey
		}
		if codexResult.NormalizedModel != "" {
			upstreamModel = codexResult.NormalizedModel
		}
		if strings.TrimSpace(clientPromptCacheKey) != "" {
			// The body now carries an account-scoped value. Keep the original here
			// so the header builder derives the same namespace exactly once.
			promptCacheKey = clientPromptCacheKey
		} else if currentPromptCacheKey, ok := decoded["prompt_cache_key"].(string); ok && currentPromptCacheKey != "" {
			// Fingerprint convergence may inject a default key when the client did
			// not provide one; preserve that existing fallback.
			promptCacheKey = currentPromptCacheKey
		} else if codexResult.PromptCacheKey != "" {
			promptCacheKey = codexResult.PromptCacheKey
		}
	}

	if !SupportsVerbosity(upstreamModel) && requestView.HasTextVerbosity {
		markPatchDelete("text.verbosity")
	}

	if !isCodexCLI {
		maxOutputTokens := requestView.MaxOutputTokens
		hasEffectiveMaxOutputTokens := maxOutputTokens.Exists() && maxOutputTokens.Type != gjson.Null
		if maxOutputTokens.Exists() {
			switch account.Platform {
			case PlatformOpenAI, PlatformDeepseek, PlatformOllamaCloud, PlatformMultimodal:
				// Preserve Responses-native output limits unless the selected upstream
				// explicitly rejects the field in the bounded HTTP retry loop below.
				// Ollama Cloud over-cap values are clamped after this switch.
			case PlatformAnthropic:
				decoded, decodeErr := ensureReqBody()
				if decodeErr != nil {
					return nil, decodeErr
				}
				delete(decoded, "max_output_tokens")
				if hasEffectiveMaxOutputTokens {
					if _, hasMaxTokens := decoded["max_tokens"]; !hasMaxTokens {
						decoded["max_tokens"] = maxOutputTokens.Value()
					}
				}
				markDecodedModified()
			case PlatformGemini:
				markPatchDelete("max_output_tokens")
			default:
				if !account.UsesOpenAICodexProtocol() {
					markPatchDelete("max_output_tokens")
				}
			}
		}
		// /v1/responses 的规范输出上限字段是 max_output_tokens；部分客户端仍按
		// Chat Completions 习惯发送 max_tokens，兼容 Responses 上游会拒绝该字段（#4417）。
		// 仅对 OpenAI 平台归一化：Anthropic 合法使用 max_tokens，其 max_output_tokens
		// 反向转换已在上方 switch 中处理。
		if account.Platform == PlatformOpenAI {
			if maxTokens := requestView.MaxTokens; maxTokens.Exists() {
				if !hasEffectiveMaxOutputTokens && !isCompactRequest && maxTokens.Type != gjson.Null {
					markPatchSet("max_output_tokens", maxTokens.Value())
				}
				markPatchDelete("max_tokens")
			}
		}
		if requestView.HasMaxCompletionTokens && (account.Type == AccountTypeAPIKey || account.Platform != PlatformOpenAI) {
			markPatchDelete("max_completion_tokens")
		}
		if requestView.HasPromptCacheRetention {
			markPatchDelete("prompt_cache_retention")
		}
		if requestView.HasSafetyIdentifier {
			markPatchDelete("safety_identifier")
		}
		if requestView.HasPromptCacheOptions {
			markPatchDelete("prompt_cache_options")
		}
	}
	// Ollama Cloud（实际 Responses 上游为 ollama.com）输出上限 clamp：对 Codex 与
	// 非 Codex 客户端一律执行（真实 Codex 客户端同样会带超限 max_output_tokens 被
	// ollama.com 以 400 拒绝）。在 `!isCodexCLI` 归一化块之后独立调用：非 Codex 时
	// 位于平台字段归一化之后，不跳过原有平台 switch（patch 按追加顺序应用，set 在
	// 先前的 delete/set 之后生效）；Codex 请求不做归一化，直接按 body 现值判定。
	// 生效值来自 max_tokens（无 max_output_tokens 的非 openai 平台）时，
	// markPatchDelete("max_tokens") 与第 601 行一样按追加顺序在 set 之后应用。
	if clampedCap, ok, sourceField := ollamaCloudResponsesMaxOutputTokensClamp(account, upstreamModel, body); ok {
		markPatchSet("max_output_tokens", clampedCap)
		if sourceField == "max_tokens" {
			markPatchDelete("max_tokens")
		}
	}
	if wsDecision.Transport != OpenAIUpstreamTransportResponsesWebsocketV2 &&
		!account.IsOpenAIApiKey() && requestView.HasPreviousResponseID {
		markPatchDelete("previous_response_id")
	}
	if openAIRequestBodyMayContainEmptyBase64InputImage(body) {
		decoded, decodeErr := ensureReqBody()
		if decodeErr != nil {
			return nil, decodeErr
		}
		if sanitizeEmptyBase64InputImagesInOpenAIRequestBodyMap(decoded) {
			markDecodedModified()
		}
	}

	rawTier := requestView.ServiceTier
	forcedTier := s.resolveOpenAIForcedServiceTier(ctx, account, upstreamModel, rawTier)
	if openAIGuardianPolicyKind(ctx, account) != "" {
		rawTier = ""
		if requestView.ServiceTier != "" {
			markPatchDelete("service_tier")
		}
	} else if forcedTier != "" {
		rawTier = forcedTier
		if requestView.ServiceTier != forcedTier {
			markPatchSet("service_tier", forcedTier)
		}
	}
	if rawTier != "" {
		if normTier := normalizedOpenAIServiceTierValue(rawTier); normTier != "" {
			action, errMsg := s.evaluateOpenAIFastPolicy(ctx, account, upstreamModel, normTier)
			switch action {
			case BetaPolicyActionBlock:
				msg := errMsg
				if msg == "" {
					msg = fmt.Sprintf("openai service_tier=%s is not allowed for model %s", normTier, upstreamModel)
				}
				blocked := &OpenAIFastBlockedError{Message: msg}
				writeOpenAIFastPolicyBlockedResponse(c, blocked)
				return nil, blocked
			case BetaPolicyActionFilter:
				markPatchDelete("service_tier")
			case OpenAIFastPolicyActionForcePriority:
				if rawTier != OpenAIFastTierPriority {
					markPatchSet("service_tier", OpenAIFastTierPriority)
				}
			default:
				if normTier != rawTier {
					markPatchSet("service_tier", normTier)
				}
			}
		}
	} else if s.shouldForceOpenAIFastPriorityForMissingTier(ctx, account, upstreamModel) {
		markPatchSet("service_tier", OpenAIFastTierPriority)
	}

	if usesOpenAICodexIdentityProtocol(account) {
		decoded, decodeErr := ensureReqBody()
		if decodeErr != nil {
			return nil, decodeErr
		}
		if input, ok := decoded["input"].([]any); ok && sanitizeOpenAIResponsesOrphanToolOutputs(
			decoded,
			input,
			strings.TrimSpace(firstNonEmptyString(decoded["previous_response_id"])) != "",
		) {
			markDecodedModified()
		}
	}
	if reqBody != nil || openAIResponsesInputMayNeedTruncation(body) {
		decoded, decodeErr := ensureReqBody()
		if decodeErr != nil {
			return nil, decodeErr
		}
		if truncateOpenAIResponsesInputText(decoded) {
			markDecodedModified()
		}
	}

	if bodyModified {
		if err := flushPatches(); err != nil {
			return nil, err
		}
		if bodyModified {
			decoded, decodeErr := ensureReqBody()
			if decodeErr != nil {
				return nil, decodeErr
			}
			var marshalErr error
			body, marshalErr = marshalOpenAIUpstreamJSON(decoded)
			if marshalErr != nil {
				return nil, fmt.Errorf("serialize request body: %w", marshalErr)
			}
			requestView = newOpenAIRequestView(body)
		}
	}
	if cappedBody, changed, policyErr := enforceOpenAIGPT63PersistentCeilingFromContext(ctx, account, upstreamModel, body); policyErr != nil {
		if IsReasoningEffortPolicyDenied(policyErr) {
			writeOpenAIReasoningEffortPolicyDeniedResponse(c, policyErr)
		}
		return nil, policyErr
	} else if changed {
		body = cappedBody
		requestView = newOpenAIRequestView(body)
		reqBody = nil
	}
	// Run after orphan-output filtering and all request-map rebuilds so a
	// compaction trigger cannot remain ahead of surviving history items.
	if normalizedBody, changed, normalizeErr := normalizeCompactionTriggerInputOrderValidated(body, bodyValidated); normalizeErr != nil {
		return nil, fmt.Errorf("normalize compaction trigger order: %w", normalizeErr)
	} else if changed {
		body = normalizedBody
		requestView = newOpenAIRequestView(body)
		reqBody = nil
	}
	// 剥离本会话或同 API Key 在目标账号上已被上游判定失效的加密项（invalid_encrypted_content lineage），
	// 阻断同一失效密文随客户端历史在每一轮重复触发"被拒→剥离→重试/重连"。
	// 会话键优先沿用客户端原始身份派生的执行作用域（与 WS 接入路径一致），
	// 避免账号 namespace/指纹改写或重试体改写导致键漂移。
	lineageGroupID := getOpenAIGroupIDFromContext(c)
	lineageEntryBody := body
	lineageSessionHash := ""
	resolveLineageSessionHash := func() string {
		if lineageSessionHash != "" {
			return lineageSessionHash
		}
		if wsExecutionScope != "" {
			lineageSessionHash = wsExecutionScope
			return lineageSessionHash
		}
		if scope, _ := resolveOpenAIWSExecutionScope(c, canonicalImageIntentBody, apiKeyID); scope != "" {
			lineageSessionHash = scope
			return lineageSessionHash
		}
		lineageSessionHash = s.GenerateSessionHash(c, canonicalImageIntentBody)
		return lineageSessionHash
	}
	if stateStore := s.getOpenAIWSStateStore(); stateStore != nil && stateStore.HasAnySessionInvalidEncryptedContent() {
		if invalidDigests := s.invalidEncryptedContentDigestsForAccount(lineageGroupID, resolveLineageSessionHash(), apiKeyID, account.ID); len(invalidDigests) > 0 {
			strippedBody, strippedCount := s.stripSessionInvalidEncryptedContentLogged(
				body, invalidDigests, "invalid_encrypted_lineage_strip", account.ID, 0,
			)
			if strippedCount > 0 {
				body = strippedBody
				lineageEntryBody = body
				requestView = newOpenAIRequestView(body)
				reqBody = nil
			}
		}
	}
	imageBillingModel := ""
	imageSizeTier := ""
	imageInputSize := ""
	if imageIntent {
		var imageCfg OpenAIResponsesImageBillingConfig
		var imageCfgErr error
		if reqBody != nil {
			imageCfg, imageCfgErr = resolveOpenAIResponsesImageBillingConfigDetailed(reqBody, billingModel)
		} else {
			imageCfg, imageCfgErr = resolveOpenAIResponsesImageBillingConfigDetailedFromBody(body, billingModel)
		}
		if imageCfgErr != nil {
			setOpsUpstreamError(c, http.StatusBadRequest, imageCfgErr.Error(), "")
			c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"type": "invalid_request_error", "message": imageCfgErr.Error(), "param": "size"}})
			return nil, imageCfgErr
		}
		imageBillingModel = imageCfg.Model
		imageSizeTier = imageCfg.SizeTier
		imageInputSize = imageCfg.InputSize
	}
	// Get access token
	token, _, err := s.GetAccessToken(ctx, account)
	if err != nil {
		return nil, err
	}
	SetOpsUpstreamModel(c, upstreamModel)
	setOpenAIRequestIntegrityExpectedModel(c, upstreamModel)

	// 命中 WS 时仅走 WebSocket Mode；不再自动回退 HTTP。
	if wsDecision.Transport == OpenAIUpstreamTransportResponsesWebsocketV2 {
		// WS 分支需要结构化 payload 与重连恢复，命中后再触发 full-map decode。
		wsReqBody, err := ensureReqBody()
		if err != nil {
			return nil, err
		}
		_, hasPreviousResponseID := wsReqBody["previous_response_id"]
		logOpenAIWSModeDebug(
			"forward_start account_id=%d account_type=%s model=%s stream=%v has_previous_response_id=%v",
			account.ID,
			account.Type,
			upstreamModel,
			reqStream,
			hasPreviousResponseID,
		)
		maxAttempts := openAIWSReconnectRetryLimit + 1
		wsAttempts := 0
		var wsResult *OpenAIForwardResult
		var wsErr error
		wsLastFailureReason := ""
		agentTaskRecoveryTried := false
		wsPrevResponseRecoveryTried := false
		wsInvalidEncryptedTargetedRetried := false
		wsInvalidEncryptedFullRetried := false
		wsLineageAttemptBody := lineageEntryBody
		recoverPrevResponseNotFound := func(attempt int) bool {
			if wsPrevResponseRecoveryTried {
				return false
			}
			previousResponseID := openAIWSPayloadString(wsReqBody, "previous_response_id")
			if previousResponseID == "" {
				logOpenAIWSModeInfo(
					"reconnect_prev_response_recovery_skip account_id=%d attempt=%d reason=missing_previous_response_id previous_response_id_present=false",
					account.ID,
					attempt,
				)
				return false
			}
			if HasFunctionCallOutput(wsReqBody) {
				logOpenAIWSModeInfo(
					"reconnect_prev_response_recovery_skip account_id=%d attempt=%d reason=has_function_call_output previous_response_id_present=true",
					account.ID,
					attempt,
				)
				return false
			}
			delete(wsReqBody, "previous_response_id")
			wsPrevResponseRecoveryTried = true
			logOpenAIWSModeInfo(
				"reconnect_prev_response_recovery account_id=%d attempt=%d action=drop_previous_response_id retry=1 previous_response_id=%s previous_response_id_kind=%s",
				account.ID,
				attempt,
				truncateOpenAIWSLogValue(previousResponseID, openAIWSIDValueMaxLen),
				normalizeOpenAIWSLogValue(ClassifyOpenAIPreviousResponseIDKind(previousResponseID)),
			)
			return true
		}
		recoverInvalidEncryptedContent := func(attempt int, errMessage string) bool {
			// 无论是否继续重试，先把本次被拒的密文摘要记入 lineage；摘要取自本次尝试
			// 实际发送的载荷，避免前一次精准剥离后重复收集旧项。
			invalidDigests, targeted := collectOpenAIEncryptedContentDigestsForErrorRaw(wsLineageAttemptBody, errMessage)
			if len(invalidDigests) > 0 {
				s.markOpenAIWSInvalidEncryptedContentLineageForAccount(lineageGroupID, resolveLineageSessionHash(), apiKeyID, account.ID, invalidDigests, targeted)
			}
			if wsInvalidEncryptedFullRetried {
				return false
			}
			removedReasoningItems := false
			usedTargetedStrip := false
			if targeted && !wsInvalidEncryptedTargetedRetried {
				if digestSet := openAIEncryptedDigestSet(invalidDigests); len(digestSet) > 0 &&
					stripOpenAIInvalidEncryptedContentItems(wsReqBody, digestSet) > 0 {
					removedReasoningItems = true
					usedTargetedStrip = true
				}
			}
			if !removedReasoningItems {
				removedReasoningItems = trimOpenAIEncryptedReasoningItems(wsReqBody)
			}
			if !removedReasoningItems {
				logOpenAIWSModeInfo(
					"reconnect_invalid_encrypted_content_recovery_skip account_id=%d attempt=%d reason=missing_encrypted_reasoning_items",
					account.ID,
					attempt,
				)
				return false
			}
			if usedTargetedStrip {
				wsInvalidEncryptedTargetedRetried = true
				if updatedBody, marshalErr := marshalOpenAIUpstreamJSON(wsReqBody); marshalErr == nil {
					wsLineageAttemptBody = updatedBody
				}
			} else {
				wsInvalidEncryptedFullRetried = true
			}
			previousResponseID := openAIWSPayloadString(wsReqBody, "previous_response_id")
			hasFunctionCallOutput := HasFunctionCallOutput(wsReqBody)
			if previousResponseID != "" && !hasFunctionCallOutput {
				delete(wsReqBody, "previous_response_id")
			}
			logOpenAIWSModeInfo(
				"reconnect_invalid_encrypted_content_recovery account_id=%d attempt=%d action=drop_encrypted_reasoning_items retry=1 targeted=%v previous_response_id_present=%v previous_response_id=%s previous_response_id_kind=%s has_function_call_output=%v dropped_previous_response_id=%v",
				account.ID,
				attempt,
				usedTargetedStrip,
				previousResponseID != "",
				truncateOpenAIWSLogValue(previousResponseID, openAIWSIDValueMaxLen),
				normalizeOpenAIWSLogValue(ClassifyOpenAIPreviousResponseIDKind(previousResponseID)),
				hasFunctionCallOutput,
				previousResponseID != "" && !hasFunctionCallOutput,
			)
			return true
		}
		retryBudget := s.openAIWSRetryTotalBudget()
		retryStartedAt := time.Now()
	wsRetryLoop:
		for attempt := 1; attempt <= maxAttempts; attempt++ {
			wsAttempts = attempt
			wsResult, wsErr = s.forwardOpenAIWSV2(
				ctx,
				c,
				account,
				wsReqBody,
				clientPromptCacheKey,
				wsExecutionScope,
				token,
				wsDecision,
				isCodexCLI,
				reqStream,
				originalModel,
				upstreamModel,
				startTime,
				attempt,
				wsLastFailureReason,
				&agentTaskRecoveryTried,
			)
			if wsErr == nil {
				break
			}
			if c != nil && c.Writer != nil && c.Writer.Written() {
				break
			}
			var taskRecoveredErr *agentIdentityTaskRecoveredError
			if errors.As(wsErr, &taskRecoveredErr) {
				continue
			}

			reason, retryable := classifyOpenAIWSReconnectReason(wsErr)
			if reason != "" {
				wsLastFailureReason = reason
			}
			// previous_response_not_found 说明续链锚点不可用：
			// 对非 function_call_output 场景，允许一次“去掉 previous_response_id 后重放”。
			if reason == "previous_response_not_found" && recoverPrevResponseNotFound(attempt) {
				continue
			}
			if reason == "invalid_encrypted_content" && recoverInvalidEncryptedContent(attempt, wsErr.Error()) {
				continue
			}
			if retryable && attempt < maxAttempts {
				backoff := s.openAIWSRetryBackoff(attempt)
				if retryBudget > 0 && time.Since(retryStartedAt)+backoff > retryBudget {
					s.recordOpenAIWSRetryExhausted()
					logOpenAIWSModeInfo(
						"reconnect_budget_exhausted account_id=%d attempts=%d max_retries=%d reason=%s elapsed_ms=%d budget_ms=%d",
						account.ID,
						attempt,
						openAIWSReconnectRetryLimit,
						normalizeOpenAIWSLogValue(reason),
						time.Since(retryStartedAt).Milliseconds(),
						retryBudget.Milliseconds(),
					)
					break
				}
				s.recordOpenAIWSRetryAttempt(backoff)
				logOpenAIWSModeInfo(
					"reconnect_retry account_id=%d retry=%d max_retries=%d reason=%s backoff_ms=%d",
					account.ID,
					attempt,
					openAIWSReconnectRetryLimit,
					normalizeOpenAIWSLogValue(reason),
					backoff.Milliseconds(),
				)
				if backoff > 0 {
					timer := time.NewTimer(backoff)
					select {
					case <-ctx.Done():
						if !timer.Stop() {
							<-timer.C
						}
						wsErr = wrapOpenAIWSFallback("retry_backoff_canceled", ctx.Err())
						break wsRetryLoop
					case <-timer.C:
					}
				}
				continue
			}
			if retryable {
				s.recordOpenAIWSRetryExhausted()
				logOpenAIWSModeInfo(
					"reconnect_exhausted account_id=%d attempts=%d max_retries=%d reason=%s",
					account.ID,
					attempt,
					openAIWSReconnectRetryLimit,
					normalizeOpenAIWSLogValue(reason),
				)
			} else if reason != "" {
				s.recordOpenAIWSNonRetryableFastFallback()
				logOpenAIWSModeInfo(
					"reconnect_stop account_id=%d attempt=%d reason=%s",
					account.ID,
					attempt,
					normalizeOpenAIWSLogValue(reason),
				)
			}
			break
		}
		if wsErr == nil {
			firstTokenMs := int64(0)
			hasFirstTokenMs := wsResult != nil && wsResult.FirstTokenMs != nil
			if hasFirstTokenMs {
				firstTokenMs = int64(*wsResult.FirstTokenMs)
			}
			requestID := ""
			if wsResult != nil {
				requestID = strings.TrimSpace(wsResult.RequestID)
			}
			logOpenAIWSModeDebug(
				"forward_succeeded account_id=%d request_id=%s stream=%v has_first_token_ms=%v first_token_ms=%d ws_attempts=%d",
				account.ID,
				requestID,
				reqStream,
				hasFirstTokenMs,
				firstTokenMs,
				wsAttempts,
			)
			wsResult.UpstreamModel = upstreamModel
			if wsResult.BillingModel == "" {
				wsResult.BillingModel = billingModel
			}
			if wsResult.ImageCount > 0 {
				wsResult.ImageSize = imageSizeTier
				wsResult.ImageInputSize = imageInputSize
				wsResult.BillingModel = imageBillingModel
			}
			return wsResult, nil
		}
		s.writeOpenAIWSFallbackErrorResponse(c, account, wsErr)
		return nil, wsErr
	}

	reasoningEffort := EffectiveOpenAIReasoningEffortForBody(ctx, body, upstreamModel, billingModel, originalModel)
	// 国产模型默认 effort 补充：此处 reqModel 已被 mapping 重写为 billingModel。
	reasoningEffort = ApplyThinkingEnabledFallback(reasoningEffort, body, reqModel)
	reasoningEffortValue := ""
	if reasoningEffort != nil {
		reasoningEffortValue = *reasoningEffort
	}
	firstOutputTimeout := time.Duration(0)
	if reqStream && account.Platform == PlatformOpenAI {
		firstOutputTimeout = s.openAIFirstOutputTimeout(reasoningEffortValue)
	}

	// An alternate gateway gets exactly one HTTP attempt, including internal retries.
	filteredRetry, filteredEnabled := ctx.Value(requestFilteredKey{}).(bool)
	var filteredHost string
	if filteredEnabled {
		filteredHost = s.OpenAIRequestFilteredHost(account)
	}
	httpInvalidEncryptedTargetedRetried := filteredRetry
	httpInvalidEncryptedFullRetried := filteredRetry
	httpLineageAttemptBody := lineageEntryBody
	accountBoundHistoryRetryTried := filteredRetry
	compactModelFallbackRetried := filteredRetry
	agentTaskRecoveryTried := filteredRetry
	// #8933: the whole request gets at most one extra attempt after an upstream
	// connection reset that happened before any byte reached the client. The
	// retry stays on the same account and is invisible to failover accounting.
	connectionResetRetryUsed := openAIUpstreamResetRetryBudgetForRequest(c)
	rejectedFieldRetryState := openAIResponsesRejectedFieldRetryStateForRequest(c, body)
	for {
		// Build upstream request
		upstreamCtx, releaseUpstreamCtx := detachUpstreamContext(ctx)
		var headerGuard *openAIFirstOutputHeaderGuard
		if firstOutputTimeout > 0 {
			upstreamCtx, headerGuard = newOpenAIFirstOutputHeaderGuard(
				upstreamCtx, releaseUpstreamCtx, startTime.Add(firstOutputTimeout),
			)
		}

		upstreamReq, err := s.buildUpstreamRequestWithOptions(upstreamCtx, c, account, body, token, reqStream, promptCacheKey, isCodexCLI,
			openAIUpstreamRequestBuildOptions{cacheableDefaultHandled: cacheableDefault, headerPromptCacheKey: headerPromptCacheKey})
		if headerGuard == nil {
			releaseUpstreamCtx()
		}
		if err != nil {
			if headerGuard != nil {
				headerGuard.close()
			}
			return nil, err
		}
		// The request builder has completed all Responses/compact identity and
		// account-header writes. Record only this final wire view so observation
		// never captures an intermediate client-derived header set.
		if account.Platform == PlatformOpenAI {
			upstreamReq = ApplyOpenAIRequestPolicy(upstreamReq, s.settingService)
		}
		syncOpenAIResponsesInstructionsEcho(c, openAIUpstreamRequestBodySnapshot(upstreamReq, body))

		// The native API-key path sends body unchanged after per-account
		// normalization. Never replay tools, including implicit image bridges.
		unsafeReplay := filteredRetry && (filteredHost == "" || imageIntent || !OpenAIRequestFilteredReplaySafe(c, body))
		wrongDestination := filteredHost != "" && (upstreamReq.URL.Scheme != "https" ||
			!strings.EqualFold(strings.TrimSuffix(upstreamReq.URL.Hostname(), "."), filteredHost))
		if unsafeReplay || wrongDestination {
			if headerGuard != nil {
				headerGuard.close()
			}
			_ = upstreamReq.Body.Close()
			failure := requestFilteredFailure()
			failure.NextAccountAction = NextAccountStop
			return nil, failure
		}
		if filteredHost != "" {
			upstreamReq = upstreamReq.WithContext(WithHTTPUpstreamRedirectsDisabled(upstreamReq.Context()))
			if filteredRetry {
				// Recovered-error events auto-enrich with client identifiers.
				// Emit only fixed fields through the Ops system log instead.
				logger.WriteSinkEvent("info", requestFilteredAuditComponent, "alternate_attempt", nil)
			}
		}

		// Get proxy URL
		proxyURL := OpenAIOutboundRouteForAccount(c, account).ProxyURL

		// Send request
		upstreamStart := time.Now()
		upstreamReq = markOpenAIGuardianSourceHTTPRequest(upstreamReq, c, account)
		upstreamReq = markCodexTelemetryHTTPRequest(upstreamReq, withCodexTelemetryGatewayContext(c.Request.Context(), c, account, "http"))
		// Snapshot the client-visible byte count before the attempt so the reset
		// retry below can prove this attempt wrote nothing (keepalive comments are
		// excluded, matching the first-output failover accounting).
		attemptOutputSizeBefore := OpenAICompactKeepaliveAdjustedWrittenSize(c)

		sentBody := openAIUpstreamRequestBodySnapshot(upstreamReq, body)
		if usesOpenAIOAuthHTTPOptions(account) && trustedOAuthResponsesRequest(upstreamReq) {
			reasoningEffort = EffectiveOpenAIReasoningEffortForBody(ctx, sentBody, upstreamModel, billingModel, originalModel)
			reasoningEffort = ApplyThinkingEnabledFallback(reasoningEffort, sentBody, reqModel)
			reasoningEffortValue = ""
			if reasoningEffort != nil {
				reasoningEffortValue = *reasoningEffort
			}
		}
		resp, err := s.doOpenAIResponsesHTTP(c, upstreamReq, proxyURL, account, sentBody, nil, rejectedFieldRetryState)
		SetOpsLatencyMs(c, OpsUpstreamLatencyMsKey, time.Since(upstreamStart).Milliseconds())
		// A plugin may report an uncertain physical send at the same instant the
		// response-header deadline fires. Preserve that stronger no-replay signal
		// before the header guard converts the outcome into a failover timeout.
		// Replaying after RequestSent=true could duplicate a completed upstream
		// operation on another account.
		var pluginTransportErr *PluginTransportError
		if err != nil && errors.As(err, &pluginTransportErr) && pluginTransportErr.RequestSent {
			if resp != nil && resp.Body != nil {
				_ = resp.Body.Close()
			}
			if headerGuard != nil {
				headerGuard.close()
			}
			return nil, s.handleOpenAIUpstreamTransportError(ctx, c, account, err, false)
		}
		if headerGuard != nil && headerGuard.stopHeaderWait() {
			if resp != nil && resp.Body != nil {
				_ = resp.Body.Close()
			}
			headerGuard.close()
			return nil, s.newOpenAIFirstOutputTimeoutError(
				ctx, c, account, opsOpenAIOutboundProxyID(c, account), opsOpenAIOutboundProxyName(c, account),
				startTime, originalModel, reasoningEffortValue,
				firstOutputTimeout, "response_headers", nil,
			)
		}
		if err != nil {
			if resp != nil && resp.Body != nil {
				_ = resp.Body.Close()
			}
			if headerGuard != nil {
				headerGuard.close()
			}
			// #8933: a reset/EOF on the established upstream connection failed this
			// request before the first client byte. The same account is still healthy
			// (the shared connection died), so replay once on a fresh connection
			// instead of turning the incident into an account failure / 502.
			if !rejectedFieldRetryState.instructionsRetrySent && !filteredRetry && !connectionResetRetryUsed.Load() && !openAIUpstreamRequestMayHaveReachedUpstreamViaPlugin(err) && openAIUpstreamResetRetryAllowed(
				c, upstreamReq, ctx, attemptOutputSizeBefore, isOpenAIUpstreamConnectionResetError(err),
			) && connectionResetRetryUsed.CompareAndSwap(false, true) {
				logger.LegacyPrintf("service.openai_gateway", "[OpenAI] Retrying once on the same account after upstream connection reset before any client output (account: %s): %v", account.Name, err)
				continue
			}
			// Transport failures can switch accounts without changing account health or cooldowns.
			return nil, s.handleOpenAIUpstreamTransportError(ctx, c, account, err, false)
		}
		if headerGuard != nil {
			resp.Body = &openAIRequestContextReadCloser{ReadCloser: resp.Body, cleanup: headerGuard.close}
		}

		if filteredHost != "" && resp.StatusCode >= 300 && resp.StatusCode < 400 {
			_ = resp.Body.Close()
			if filteredRetry {
				return nil, requestFilteredFailure()
			}
			return nil, &UpstreamFailoverError{StatusCode: http.StatusBadGateway,
				Stage: GatewayFailureStageRequestCompatibility, Scope: GatewayFailureScopeRequest, NextAccountAction: NextAccountStop}
		}

		// Handle error response
		if resp.StatusCode >= 400 {
			if isOpenAICandyTest(ctx) {
				_ = resp.Body.Close()
				return nil, candyTestHTTPError(ctx, resp)
			}
			respBody, readErr := s.readUpstreamErrorBodyWithError(resp)
			_ = resp.Body.Close()
			resp.Body = io.NopCloser(bytes.NewReader(respBody))

			upstreamMsg := strings.TrimSpace(extractUpstreamErrorMessage(respBody))
			upstreamMsg = sanitizeUpstreamErrorMessage(upstreamMsg)
			deepSeekReplay.logMissingReasoning(ctx, resp.StatusCode, upstreamMsg, upstreamReq, body)
			upstreamCode := extractUpstreamErrorCode(respBody)
			if !agentTaskRecoveryTried && s.isAgentIdentityAccount(ctx, account) && isAgentIdentityTaskInvalidHTTPResponse(resp.StatusCode, respBody) {
				agentTaskRecoveryTried = true
				expectedTaskID := account.GetCredential("task_id")
				if err := s.recoverAgentIdentityTask(ctx, account, expectedTaskID); err != nil {
					return nil, fmt.Errorf("agent identity task recovery failed: %w", err)
				}
				continue
			}
			respBody = s.redactAgentIdentitySensitiveBody(ctx, account, respBody)
			resp.Body = io.NopCloser(bytes.NewReader(respBody))
			if filteredHost != "" && resp.StatusCode == http.StatusBadRequest && s.requestFilteredSignal(c, respBody) {
				failure := requestFilteredFailure()
				if readErr != nil || imageIntent || !OpenAIRequestFilteredReplaySafe(c, body) {
					failure.NextAccountAction = NextAccountStop
				}
				logger.WriteSinkEvent("info", requestFilteredAuditComponent, "rejected", nil)
				return nil, failure
			}
			invalidEncryptedContentError := upstreamCode == "invalid_encrypted_content" ||
				(upstreamCode == "thinking_signature_invalid" &&
					strings.Contains(upstreamMsg, "The encrypted content") &&
					strings.Contains(upstreamMsg, "could not be verified") &&
					strings.Contains(upstreamMsg, "could not be decrypted or parsed"))
			if resp.StatusCode == http.StatusBadRequest && invalidEncryptedContentError {
				invalidDigests, targeted := collectOpenAIEncryptedContentDigestsForErrorRaw(httpLineageAttemptBody, upstreamMsg)
				if len(invalidDigests) > 0 {
					s.markOpenAIWSInvalidEncryptedContentLineageForAccount(lineageGroupID, resolveLineageSessionHash(), apiKeyID, account.ID, invalidDigests, targeted)
				}
				if !rejectedFieldRetryState.instructionsRetrySent && !httpInvalidEncryptedFullRetried {
					decoded, decodeErr := ensureReqBody()
					if decodeErr != nil {
						return nil, decodeErr
					}
					removed := false
					usedTargetedStrip := false
					if targeted && !httpInvalidEncryptedTargetedRetried {
						if digestSet := openAIEncryptedDigestSet(invalidDigests); len(digestSet) > 0 &&
							stripOpenAIInvalidEncryptedContentItems(decoded, digestSet) > 0 {
							removed = true
							usedTargetedStrip = true
						}
					}
					if !removed {
						removed = trimOpenAIEncryptedReasoningItems(decoded)
					}
					if removed {
						setOpenAIRequestIntegrityRecovery(c, "invalid_encrypted_content")
						body, err = marshalOpenAIUpstreamJSON(decoded)
						if err != nil {
							return nil, fmt.Errorf("serialize invalid_encrypted_content retry body: %w", err)
						}
						requestView = newOpenAIRequestView(body)
						if usedTargetedStrip {
							httpInvalidEncryptedTargetedRetried = true
							httpLineageAttemptBody = body
						} else {
							httpInvalidEncryptedFullRetried = true
						}
						rejectedFieldRetryState.remember(body)
						logger.LegacyPrintf("service.openai_gateway", "[OpenAI] Retrying non-WSv2 request after invalid_encrypted_content (account: %s, targeted: %v)", account.Name, usedTargetedStrip)
						continue
					}
					logger.LegacyPrintf("service.openai_gateway", "[OpenAI] Skip non-WSv2 invalid_encrypted_content retry because encrypted reasoning items are missing (account: %s)", account.Name)
				}
			}
			if !rejectedFieldRetryState.instructionsRetrySent && !accountBoundHistoryRetryTried && isOpenAIAccountBoundHistoryError(resp.StatusCode, respBody) {
				accountBoundHistoryRetryTried = true
				retryBody, retry, retryErr := buildOpenAISelfContainedRetryBody(body)
				if retryErr != nil {
					return nil, retryErr
				}
				if retry {
					body = retryBody
					requestView = newOpenAIRequestView(body)
					reqBody = nil
					httpLineageAttemptBody = body
					rejectedFieldRetryState.remember(body)
					logger.LegacyPrintf("service.openai_gateway", "[OpenAI] Retrying non-WSv2 request once without account-bound history (account: %s)", account.Name)
					continue
				}
				logger.LegacyPrintf("service.openai_gateway", "[OpenAI] Skip account-bound history retry because the request is not self-contained without it (account: %s)", account.Name)
			}
			if retryBody, reason, changed, retryErr := normalizeOpenAIResponsesRejectedFieldRetryBody(resp.StatusCode, body, respBody); retryErr != nil {
				return nil, fmt.Errorf("normalize rejected Responses field retry body: %w", retryErr)
			} else if changed && !filteredRetry && rejectedFieldRetryState.Allow(retryBody) {
				body = retryBody
				setOpenAIRequestIntegrityRecovery(c, "rejected_field_recovery")
				requestView = newOpenAIRequestView(body)
				reqBody = nil
				logger.LegacyPrintf("service.openai_gateway", "[OpenAI] Retrying non-WSv2 request after %s (account: %s)", reason, account.Name)
				continue
			}
			if retryBody, fallbackModel, retry := s.prepareOpenAICompactFallbackRetry(
				c, account, requestedModel, body, resp.StatusCode, upstreamMsg, respBody, compactModelFallbackRetried,
			); retry {
				s.appendOpenAICompactFallbackRetryOps(c, account, resp, respBody, upstreamMsg, false)
				fromModel := requestView.Model
				body = retryBody
				requestView = newOpenAIRequestView(body)
				reqBody = nil
				upstreamModel = fallbackModel
				compactModelFallbackRetried = true
				SetOpsUpstreamModel(c, fallbackModel)
				logger.LegacyPrintf(
					"service.openai_gateway",
					"[OpenAI] Retrying explicit compact request once with fallback model (account: %s, from: %s, to: %s, upstream_code: %s)",
					account.Name, fromModel, fallbackModel, upstreamCode,
				)
				continue
			}
			if !isClaudeSafeguardForAccount(account, resp.StatusCode, respBody, originalModel, billingModel, upstreamModel) &&
				s.shouldFailoverOpenAIUpstreamResponse(account, resp.StatusCode, upstreamMsg, respBody) {
				upstreamDetail := ""
				if s.cfg != nil && s.cfg.Gateway.LogUpstreamErrorBody {
					maxBytes := s.cfg.Gateway.LogUpstreamErrorBodyMaxBytes
					if maxBytes <= 0 {
						maxBytes = 2048
					}
					upstreamDetail = truncateString(string(respBody), maxBytes)
				}
				appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
					ProxyID:            opsOpenAIOutboundProxyID(c, account),
					ProxyName:          opsOpenAIOutboundProxyName(c, account),
					Platform:           account.Platform,
					AccountID:          account.ID,
					AccountName:        account.Name,
					UpstreamStatusCode: resp.StatusCode,
					UpstreamRequestID:  resp.Header.Get("x-request-id"),
					Kind:               "failover",
					Message:            upstreamMsg,
					Detail:             upstreamDetail,
				})

				shouldDisable := s.handleFailoverSideEffects(ctx, resp, account, respBody, upstreamModel)
				return nil, s.newOpenAIAccountFailoverError(
					account,
					resp.StatusCode,
					resp.Header,
					respBody,
					upstreamMsg,
					shouldDisable,
					!shouldDisable && account.IsPoolMode() && (account.IsPoolModeRetryableStatus(resp.StatusCode) || isOpenAITransientProcessingError(resp.StatusCode, upstreamMsg, respBody)),
				)
			}
			return s.handleErrorResponse(ctx, resp, c, account, body, resolveOpenAIErrorSchedulingModel(billingModel, upstreamModel))
		}
		defer func() { _ = resp.Body.Close() }()

		deepSeekReplay.wrap(ctx, resp)
		streamCtx := withDeepSeekStreamDelivery(ctx, resp, reqStream)
		if mapping, ok := openAIResponsesClientToolMapping(c); ok && isEventStreamResponse(resp.Header) {
			maxLineSize := defaultMaxLineSize
			if s.cfg != nil && s.cfg.Gateway.MaxLineSize > 0 {
				maxLineSize = s.cfg.Gateway.MaxLineSize
			}
			resp.Body = newResponsesClientToolStreamBody(resp.Body, mapping, maxLineSize, s.cfg)
		}

		serviceTier := extractOpenAIServiceTierFromBody(openAIUpstreamRequestBodySnapshot(upstreamReq, body))
		// 上游接受后只保留计费需要的标量，避免响应处理期间继续保活完整 input/tools map。
		reqBody = nil

		// Handle normal response
		var partialErr error
		var disconnected bool
		var usage *OpenAIUsage
		var firstTokenMs *int
		responseID := ""
		imageCount := 0
		searchCount := 0
		var imageOutputSizes []string
		beginCodexTelemetryHTTPParsing(resp)
		if reqStream {
			streamResult, err := s.handleStreamingResponseWithReasoning(streamCtx, resp, c, account, startTime, originalModel, upstreamModel, reasoningEffortValue)
			completeCodexTelemetryHTTPStream(resp, err, streamResult != nil && streamResult.clientDisconnected)
			if isOpenAIEmptyTurn(err) && streamResult != nil && openAIUsageHasTokens(streamResult.usage) {
				partialErr = err
			}
			if err != nil && partialErr == nil {
				if isAttributionExecution(ctx) && streamResult != nil {
					return attributionPartialForwardResult(originalModel, upstreamModel, streamResult.usage, resp.Header), err
				}
				// #8933: the upstream stream was reset after the connection was
				// established but before any byte reached the client. Replay once on
				// the same account; the reset is a transport incident, not an account
				// failure, so no failover/health bookkeeping is involved.
				var resetFailoverErr *UpstreamFailoverError
				if !rejectedFieldRetryState.instructionsRetrySent && !filteredRetry && !connectionResetRetryUsed.Load() && errors.As(err, &resetFailoverErr) && openAIUpstreamResetRetryAllowed(
					c, upstreamReq, ctx, attemptOutputSizeBefore, resetFailoverErr.ConnectionResetBeforeOutput,
				) && connectionResetRetryUsed.CompareAndSwap(false, true) {
					if resp.Body != nil {
						_ = resp.Body.Close()
					}
					logger.LegacyPrintf("service.openai_gateway", "[OpenAI] Retrying once on the same account after upstream stream connection reset before any client output (account: %s): %v", account.Name, err)
					continue
				}
				if signal, ok := asOpenAICompactFallbackSignal(err); ok {
					if retryBody, fallbackModel, retry := s.prepareOpenAICompactFallbackRetry(
						c, account, requestedModel, body, http.StatusBadRequest, signal.message, signal.payload, compactModelFallbackRetried,
					); retry {
						s.appendOpenAICompactFallbackRetryOps(c, account, resp, signal.payload, signal.message, false)
						body = retryBody
						requestView = newOpenAIRequestView(body)
						upstreamModel = fallbackModel
						compactModelFallbackRetried = true
						SetOpsUpstreamModel(c, fallbackModel)
						continue
					}
					if resp.Body != nil {
						_ = resp.Body.Close()
					}
					compactResp, compactBody := openAICompactFallbackErrorResponse(resp, signal)
					if s.shouldFailoverOpenAIUpstreamResponse(account, compactResp.StatusCode, signal.message, compactBody) {
						appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
							ProxyID:            opsOpenAIOutboundProxyID(c, account),
							ProxyName:          opsOpenAIOutboundProxyName(c, account),
							Platform:           account.Platform,
							AccountID:          account.ID,
							AccountName:        account.Name,
							UpstreamStatusCode: compactResp.StatusCode,
							UpstreamRequestID:  compactResp.Header.Get("x-request-id"),
							Kind:               "failover",
							Message:            signal.message,
						})
						shouldDisable := s.handleFailoverSideEffects(ctx, compactResp, account, compactBody, upstreamModel)
						return nil, s.newOpenAIAccountFailoverError(
							account, compactResp.StatusCode, compactResp.Header, compactBody, signal.message, shouldDisable,
							!shouldDisable && account.IsPoolMode() && (account.IsPoolModeRetryableStatus(compactResp.StatusCode) || isOpenAITransientProcessingError(compactResp.StatusCode, signal.message, compactBody)),
						)
					}
					return s.handleErrorResponse(ctx, compactResp, c, account, body, resolveOpenAIErrorSchedulingModel(billingModel, upstreamModel))
				}
				return nil, err
			}
			usage = streamResult.usage
			disconnected = streamResult.clientDisconnected
			firstTokenMs = streamResult.firstTokenMs
			responseID = strings.TrimSpace(streamResult.responseID)
			imageCount = streamResult.imageCount
			imageOutputSizes = streamResult.imageOutputSizes
			searchCount = streamResult.searchCount
		} else {
			nonStreamResult, err := s.handleNonStreamingResponse(ctx, resp, c, account, originalModel, upstreamModel)
			completeCodexTelemetryHTTPResponse(resp, err)
			if err != nil {
				if signal, ok := asOpenAICompactFallbackSignal(err); ok {
					if retryBody, fallbackModel, retry := s.prepareOpenAICompactFallbackRetry(
						c, account, requestedModel, body, http.StatusBadRequest, signal.message, signal.payload, compactModelFallbackRetried,
					); retry {
						s.appendOpenAICompactFallbackRetryOps(c, account, resp, signal.payload, signal.message, false)
						body = retryBody
						requestView = newOpenAIRequestView(body)
						upstreamModel = fallbackModel
						compactModelFallbackRetried = true
						SetOpsUpstreamModel(c, fallbackModel)
						continue
					}
				}
				return nil, err
			}
			usage = nonStreamResult.usage
			responseID = strings.TrimSpace(nonStreamResult.responseID)
			imageCount = nonStreamResult.imageCount
			imageOutputSizes = nonStreamResult.imageOutputSizes
			searchCount = nonStreamResult.searchCount
		}
		if partialErr == nil {
			s.bindHTTPResponseAccount(ctx, c, account, responseID)
		}

		// Extract and save Codex usage snapshot from response headers (for OAuth accounts).
		// 排除 spark 影子:其 codex_* 仅由 QueryUsage(/wham/usage bengalfox)更新(外审第7轮 P1)。
		if account.UsesOpenAICodexProtocol() && !account.IsShadow() {
			if snapshot := ParseCodexRateLimitHeaders(resp.Header); snapshot != nil {
				s.updateCodexUsageSnapshot(ctx, account.ID, snapshot)
			}
		} else if !isOpenAICandyTest(ctx) && account.IsShadow() && account.ParentAccountID != nil {
			notifyOpenAIAutoReset(*account.ParentAccountID)
		}

		if usage == nil {
			usage = &OpenAIUsage{}
		}

		forwardResult := &OpenAIForwardResult{
			PartialResponse:               partialErr != nil,
			ClientDisconnect:              disconnected,
			RequestID:                     resp.Header.Get("x-request-id"),
			UpstreamHeaders:               resp.Header,
			ResponseID:                    responseID,
			Usage:                         *usage,
			Model:                         originalModel,
			BillingModel:                  billingModel,
			UpstreamModel:                 upstreamModel,
			UpstreamResponseModel:         observedUpstreamResponseModel(c),
			UpstreamResponseModelConflict: observedUpstreamResponseModelConflict(c),
			UpstreamResponseServiceTier:   observedUpstreamResponseServiceTier(c),
			ServiceTier:                   resolvedOpenAIUpstreamServiceTier(c, serviceTier),
			ReasoningEffort:               reasoningEffort,
			Stream:                        reqStream,
			OpenAIWSMode:                  false,
			Duration:                      time.Since(startTime),
			FirstTokenMs:                  firstTokenMs,
		}
		if imageCount > 0 {
			forwardResult.ImageCount = imageCount
			forwardResult.ImageSize = imageSizeTier
			forwardResult.ImageInputSize = imageInputSize
			forwardResult.ImageOutputSizes = imageOutputSizes
			forwardResult.BillingModel = imageBillingModel
		}
		// Grok-native web_search / x_search / tool_search tool invocations (per-1k pricing).
		// Token cost still applies separately when usage is present; search is additive only
		// when search_price_per_1k is configured (nil price → $0 from CalculateSearchCost).
		if searchCount > 0 && account != nil && account.IsGrok() {
			forwardResult.SearchCount = searchCount
		}
		stampOpenAIResponsesUpstreamEndpoint(c, forwardResult)
		return forwardResult, partialErr
	}
}

// setOpenAIOAuthIdentityCaptureCallerSeed fills the deferred compatibility
// fallback without parsing the transformed body a second time. Explicit
// identity captured from the original ingress body always keeps priority.
func setOpenAIOAuthIdentityCaptureCallerSeed(c *gin.Context, callerSeed string) {
	FillOpenAIOAuthIdentityCaptureFallback(c, callerSeed)
}

// openAIUpstreamRequestBodySnapshot returns the finalized semantic body without
// consuming req.Body. Observations and billing read the JSON before transport
// encoding, including after identity and policy projection. Returned bytes are
// borrowed and immutable; body rewrites must allocate their own result.
func openAIUpstreamRequestBodySnapshot(req *http.Request, fallback []byte) []byte {
	body, err := readOpenAIUpstreamRequestBodySnapshot(req)
	if err != nil {
		return fallback
	}
	return body
}

// readOpenAIUpstreamRequestBodySnapshot preserves read errors for observers
// that must distinguish an unavailable snapshot from a valid empty body.
// Returned bytes have the same borrowed, immutable ownership as the wrapper.
func readOpenAIUpstreamRequestBodySnapshot(req *http.Request) ([]byte, error) {
	if req == nil || req.GetBody == nil {
		return nil, errors.New("upstream request body snapshot unavailable")
	}
	reader, err := req.GetBody()
	if err != nil {
		return nil, err
	}
	defer func() { _ = reader.Close() }()
	switch snapshot := reader.(type) {
	case *openAIRequestBodySnapshotReader:
		return snapshot.snapshot, nil
	case *codexCompressedRequestBody:
		return snapshot.semanticSnapshot, nil
	}
	return io.ReadAll(reader)
}

type openAIUpstreamRequestBuildOptions struct {
	headerPromptCacheKey         string
	deferOAuthIdentityProjection bool
	disableResponsesLite         bool
	cacheableDefaultHandled      bool
}

func shouldForwardOpenAIResponsesViaRawChatCompletions(account *Account) bool {
	if account.IsCodexEngine() {
		return false
	}
	if account == nil || account.Type != AccountTypeAPIKey {
		return false
	}
	if account.routesByModel() {
		// Model protocol_rules are the authority. Probe Extra must not collapse
		// Grok/GPT/Muse into Chat Completions.
		return false
	}
	if account.RoutesProtocolByInbound() {
		// 按入站协议分流的供应商（国产厂商等）：显式协议配置优先于异步探针
		// Extra；adaptive 仅在供应商有原生 Responses 端点时直转，否则回退
		// Chat Completions（如 GLM）。
		switch account.GetAPIProtocol() {
		case APIProtocolChatCompletions:
			return true
		case APIProtocolAdaptive:
			return !account.SupportsNativeCNResponses()
		default:
			return false
		}
	}
	if account.IsOllamaCloud() {
		// Ollama Cloud 无 protocol_rules：显式 CC 锁 CC，adaptive / responses
		// 走平台原生 Responses 端点（探针 Extra 不得把协议决策带偏）。
		switch account.GetAPIProtocol() {
		case APIProtocolChatCompletions:
			return true
		case APIProtocolAdaptive, APIProtocolResponses:
			return !account.SupportsNativeCNResponses()
		default:
			return false
		}
	}
	return !openai_compat.ShouldUseResponsesAPI(account.Extra)
}

func (s *OpenAIGatewayService) buildUpstreamRequest(ctx context.Context, c *gin.Context, account *Account, body []byte, token string, isStream bool, promptCacheKey string, isCodexCLI bool) (*http.Request, error) {
	return s.buildUpstreamRequestWithOptions(
		ctx, c, account, body, token, isStream, promptCacheKey, isCodexCLI,
		openAIUpstreamRequestBuildOptions{},
	)
}

func (s *OpenAIGatewayService) buildUpstreamRequestWithOptions(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	body []byte,
	token string,
	isStream bool,
	promptCacheKey string,
	isCodexCLI bool,
	options openAIUpstreamRequestBuildOptions,
) (*http.Request, error) {
	clearFingerprintObservationOutboundIdentity(c)
	// The handler's request body parser is not the authoritative stream signal:
	// compatibility transforms can remove or relocate `stream` before this
	// builder runs.  `isStream` is the routing decision already made by the
	// ingress handler, so refresh the request-local marker from it immediately
	// before OAuth identity materialization.  This keeps daily affinity enabled
	// for metadata-free Responses streams even when the body no longer exposes
	// the original flag.
	setOpenAIClientRequestedStream(c, isStream)
	// Determine target URL based on account type
	var targetURL string
	switch account.Type {
	case AccountTypeOAuth:
		// OAuth accounts use ChatGPT internal API
		targetURL = chatgptCodexURL
	case AccountTypeSetupToken:
		if account.IsOpenAIOAuthLike() {
			targetURL = chatgptCodexURL
		} else {
			targetURL = openaiPlatformAPIURL
		}
	case AccountTypeAPIKey:
		// API Key accounts use Platform API or custom base URL
		baseURL := account.GetOpenAIBaseURL()
		if account.UsesNativeCNResponses() && account.IsAdaptiveAPIProtocol() {
			baseURL = account.GetCNProtocolBaseURL(APIProtocolResponses)
		}
		if baseURL == "" {
			if account.IsMultiProtocolAPIKey() {
				// 多协议网关缺 base 时必须显式失败：回落官方域名会把第三方 key
				// 明文发到 api.openai.com。
				return nil, fmt.Errorf("account %d has no openai responses base url", account.ID)
			}
			targetURL = openaiPlatformAPIURL
		} else {
			validatedURL, err := s.validateUpstreamBaseURL(baseURL)
			if err != nil {
				return nil, err
			}
			targetURL = buildOpenAIResponsesURLForPlatform(account.Platform, validatedURL)
		}
	default:
		targetURL = openaiPlatformAPIURL
	}
	targetURL = appendOpenAIResponsesRequestPathSuffix(targetURL, openAIResponsesRequestPathSuffix(c))

	// Native CN Responses endpoints are stateless. DeepSeek's HTTP replay
	// adapter additionally preserves conversation.id as its local history identity.
	preserveDeepSeekHTTPHistory := deepSeekResponsesHTTPEnabled(c, account, gjson.GetBytes(body, "model").String(), APIProtocolResponses, isOpenAIResponsesCompactPath(c))
	body, err := normalizeDeepSeekResponsesRequestBodyWithHistory(account, body, preserveDeepSeekHTTPHistory)
	if err != nil {
		var statelessErr *openAIResponsesStatelessFieldError
		if errors.As(err, &statelessErr) {
			respondOpenAIStatelessFieldError(c, statelessErr)
		}
		return nil, err
	}

	// Ollama Cloud 请求期定价预检：未定价模型在构造上游请求（即任何上游 I/O）之前
	// 显式 400，且 400 已由 helper 写出。非 UpstreamFailoverError ⇒ 不换号、不写账号处置。
	if err := s.enforceOllamaCloudRequestPricingPreflight(ctx, c, account, body); err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, "POST", targetURL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req = req.WithContext(WithHTTPUpstreamProfile(req.Context(), HTTPUpstreamProfileOpenAI))
	identityPlan := OpenAIOAuthIdentityPlan{}
	identityPlanned := false
	compatMessagesBridge := false

	// Build authentication for this request. Agent Identity signs a fresh
	// assertion here; OAuth/PAT/API-key keep their existing Bearer behavior.
	authHeaders, err := s.buildOpenAIAuthenticationHeaders(ctx, account, token)
	if err != nil {
		return nil, fmt.Errorf("build openai authentication headers: %w", err)
	}
	for key, values := range authHeaders {
		for _, value := range values {
			req.Header.Add(key, value)
		}
	}

	// Set headers specific to OAuth accounts (ChatGPT internal API)
	if account.UsesOpenAICodexProtocol() {
		// Required: set Host for ChatGPT API (must use req.Host, not Header.Set)
		req.Host = "chatgpt.com"
		if err := resolveAndSetOpenAIChatGPTAccountHeaders(ctx, s.accountRepo, req.Header, account); err != nil {
			return nil, fmt.Errorf("resolve chatgpt account headers: %w", err)
		}
	}

	// Whitelist passthrough headers
	for key, values := range c.Request.Header {
		lowerKey := strings.ToLower(key)
		if openaiAllowedHeaders[lowerKey] {
			for _, v := range values {
				req.Header.Add(key, v)
			}
		}
	}
	if usesOpenAICodexIdentityProtocol(account) {
		capture, captured := OpenAIOAuthIdentityCaptureFromContext(c)
		if !captured {
			capture = CaptureOpenAIOAuthIdentity(c, body, promptCacheKey)
			SetOpenAIOAuthIdentityCapture(c, capture)
		}
		osSelection, osSelected, osErr := s.resolveOpenAIOAuthOSSelection(ctx, c, account, capture)
		if osErr != nil {
			return nil, osErr
		}
		if osSelected {
			ctx = context.WithValue(ctx, openAIOAuthOSSelectionContextKey{}, osSelection)
		}
		identityModeEnabled := s.openAIOutboundSessionIdentityModeEnabledForAccount(ctx, c, account)
		// OAuth stream=false requests use one durable account root and a fresh
		// context-free child thread per request. Resolve the root before the
		// ordinary logical-session mapper so this path cannot accidentally reuse
		// a caller's thread or window state.
		clientSyncRequest := !openAIClientRequestedStream(c, body, isStream)
		var syncIdentity OpenAICodexTurnIdentity
		var syncRequest bool
		var syncErr error
		if clientSyncRequest {
			if existing, ok := OpenAIOAuthIdentityPlanFromContext(c); ok && existing.Synchronous && existing.TurnIdentity.Relation == OpenAICodexTurnRelationDescendant && account.IsOpenAIOAuth() && (!osSelected || (existing.OSOwnerID == osSelection.OwnerID && existing.OSFamily == osSelection.Profile.OSFamily)) {
				syncIdentity, syncRequest = existing.TurnIdentity, true
			} else {
				syncIdentity, syncRequest, syncErr = s.resolveOAuthSynchronousTurnIdentity(ctx, account, false, originalOpenAISyncSession(c, body)+"\x00"+originalOpenAISyncThread(c, body))
			}
		}
		if syncErr != nil {
			return nil, syncErr
		}
		if syncRequest {
			identityModeEnabled = false
			if osSelected && osSelection.DailyEnabled {
				setOpenAIDailyRootObservation(c, OpenAIDailyRootObservation{Enabled: true, Kind: "sync", OSFamily: osSelection.Profile.OSFamily, BusinessDate: osSelection.DailyBusinessDate, SlotIndex: -1, SessionID: syncIdentity.SessionID})
			} else if !osSelected && account.IsOpenAIOAuth() && s.oauthDailySessionRepo != nil && s.oauthDailySessionRotationEnabled(ctx) {
				setOpenAIDailyRootObservation(c, OpenAIDailyRootObservation{Enabled: true, Kind: "sync", BusinessDate: OAuthDailyBusinessDate(time.Now().UTC()), SlotIndex: -1, SessionID: syncIdentity.SessionID})
			}
		}
		projectionMode := OpenAIOAuthIdentityProjectionRegular
		if isOpenAIResponsesCompactPath(c) {
			projectionMode = OpenAIOAuthIdentityProjectionCompact
		}
		planOptions := OpenAIOAuthIdentityPlanOptions{
			TurnIdentityEnabled: identityModeEnabled,
			ProjectionMode:      projectionMode,
			InstallationPolicy:  OpenAIOAuthInstallationAccountPin,
		}
		plan, planErr := s.GetOrResolveOpenAIOAuthOutboundIdentity(ctx, c, account, capture, planOptions, nil)
		if planErr != nil {
			return nil, fmt.Errorf("resolve openai OAuth identity plan: %w", planErr)
		}
		identityPlan = plan
		identityPlanned = true
		if syncRequest {
			identityPlan.Synchronous = true
			identityPlan.TurnIdentityRequested = true
			identityPlan.TurnIdentityEnabled = true
			identityPlan.TurnIdentity = syncIdentity
			identityPlan.WireProfile.SessionID = syncIdentity.SessionID
			identityPlan.WireProfile.ThreadID = syncIdentity.ThreadID
			identityPlan.WireProfile.TurnLineage.ParentThreadID = syncIdentity.ParentThreadID
			identityPlan.WireProfile.TurnLineage.ForkedFromThreadID = syncIdentity.ForkedFromThreadID
			if existing, ok := OpenAIOAuthIdentityPlanFromContext(c); ok && existing.TurnIdentity.ThreadID == syncIdentity.ThreadID && existing.Window.ContextWindowID != "" {
				identityPlan.Window = existing.Window
			} else {
				contextWindow, windowErr := uuid.NewV7()
				if windowErr != nil {
					return nil, windowErr
				}
				identityPlan.Window = OpenAICodexWindowSnapshot{ThreadID: syncIdentity.ThreadID, Number: 0, ContextWindowID: contextWindow.String(), FirstContextWindowID: contextWindow.String()}
			}
			identityPlan.WireProfile.WindowID = identityPlan.Window.WindowID()
			identityPlan.WireProfile.WindowNumber = ptrUint64(identityPlan.Window.Number)
			identityPlan.WireProfile.ContextWindowID = identityPlan.Window.ContextWindowID
			identityPlan.WindowMappingKey = "oauth-sync:" + syncIdentity.ThreadID
			identityPlan.PromptCacheKey, planErr = s.resolveOpenAICodexPromptCacheKeyPlan(identityPlan)
			if planErr != nil {
				return nil, fmt.Errorf("resolve synchronous OpenAI prompt cache key: %w", planErr)
			}
		}
		if options.headerPromptCacheKey != "" && capture.PromptCacheKey.Applicable {
			switch capture.PromptCacheKey.Kind {
			case OpenAICodexPromptCacheKeyMissing:
				scoped := identityPlan
				scoped.Capture.PromptCacheKey.Value = generateSessionUUID(options.headerPromptCacheKey + ":" + account.GetChatGPTAccountID())
				identityPlan.PromptCacheKey, planErr = s.resolveOpenAICodexPromptCacheOverride(scoped, OpenAICodexPromptCacheKeyPlan{
					Action: OpenAICodexPromptCacheKeySet, Kind: OpenAICodexPromptCacheKeyOverride, Enabled: true,
				})
				if planErr != nil {
					return nil, planErr
				}
			case OpenAICodexPromptCacheKeyInvalid:
				identityPlan.PromptCacheKey.Action = OpenAICodexPromptCacheKeyOmit
			}
		}
		compatMessagesBridge = isOpenAICompatMessagesBridgeContext(c) || isOpenAICompatMessagesBridgeBody(body)
		// 清除客户端透传的 session 头，后续用隔离后的值重新设置，防止跨用户会话碰撞。
		clientConversationID := strings.TrimSpace(req.Header.Get("conversation_id"))
		req.Header.Del("conversation_id")
		req.Header.Del("session_id")

		if compatMessagesBridge {
			req.Header.Del("OpenAI-Beta")
			req.Header.Del("originator")
		} else {
			if account.UsesOpenAICodexProtocol() {
				stripOpenAILegacyResponsesBeta(req.Header)
			}
			req.Header.Set("originator", resolveOpenAIUpstreamOriginator(c, isCodexCLI))
		}
		// The legacy compact branch is overridden by prompt_cache_key when both
		// signals are present. Resolve the final logical seed once so UUIDv7 mode
		// does not create an unused second mapping in the identity store.
		compactSession := ""
		if isOpenAIResponsesCompactPath(c) {
			req.Header.Set("accept", "application/json")
			if req.Header.Get("version") == "" {
				req.Header.Set("version", CodexCanonicalClientVersion())
			}
			if !identityModeEnabled {
				compactSession = resolveOpenAICompactSessionID(c)
			}
		} else {
			req.Header.Set("accept", "text/event-stream")
		}
		if !plan.TurnIdentityEnabled && !identityModeEnabled {
			apiKeyID := getAPIKeyIDFromContext(c)
			if isOpenAIResponsesCompactPath(c) {
				// Preserve the historical compact header write even when the
				// resolved seed is empty (Header.Get remains empty either way).
				req.Header.Set("session_id", isolateOpenAISessionID(apiKeyID, compactSession))
			}
			if promptCacheKey != "" {
				isolated := isolateOpenAISessionID(apiKeyID, promptCacheKey)
				req.Header.Set("session_id", isolated)
				if !compatMessagesBridge || clientConversationID != "" {
					req.Header.Set("conversation_id", isolated)
				}
			}
		}
	} else if isOpenAIResponsesCompactPath(c) {
		// compact 上游是 unary JSON 协议：API-key 账号也显式声明 Accept，
		// 避免 OpenAI 兼容网关按 SSE 返回（#3777 期望行为 4）。
		req.Header.Set("accept", "application/json")
	}

	// Non-Codex API-key accounts retain the legacy account-level User-Agent
	// behavior; OpenAI API-key accounts now use the shared identity plan.
	if !usesOpenAICodexIdentityProtocol(account) {
		customUA, err := s.codexIdentityOverrideUA(ctx, account)
		if err != nil {
			return nil, fmt.Errorf("resolve OpenAI account User-Agent: %w", err)
		}
		if customUA != "" {
			req.Header.Set("user-agent", customUA)
		}
	}

	// 若开启 ForceCodexCLI，则强制将上游 User-Agent 伪装为规范 Codex 身份。
	// 用于网关未透传/改写 User-Agent 时，仍能命中 Codex 侧识别逻辑。
	if s.cfg != nil && s.cfg.Gateway.ForceCodexCLI {
		if usesOpenAICodexIdentityProtocol(account) {
			if identityPlanned {
				req.Header.Set("user-agent", identityPlan.ClientIdentity.UserAgent)
				req.Header.Set("originator", identityPlan.ClientIdentity.Originator)
				req.Header.Set("version", identityPlan.ClientIdentity.Version)
			}
		} else {
			req.Header.Set("user-agent", resolveCodexClientIdentityPlan(CodexClientIdentityNormalize, "").UserAgent)
		}
	}

	// Ensure required headers exist
	if req.Header.Get("content-type") == "" {
		req.Header.Set("content-type", "application/json")
	}

	// 官方 OpenCode / Command Code 上游收敛为规范客户端 UA：客户端透传的编程库
	// UA 会命中其前置 Cloudflare bot 拦截（CF 1010/403），并被计入账号 403 strike。
	applyOpenCodeUpstreamUserAgent(account, targetURL, req.Header)

	if strings.HasSuffix(req.URL.Path, "/responses") {
		applyOpenAICodexResponseExclusionDefaults(req.Header, account)
	}
	// 账号级请求头覆写（仅 openai api_key 账号启用时生效；OAuth 路径 no-op）
	account.ApplyHeaderOverrides(req.Context(), req.Header)
	applyOpenCodeSessionHeader(c, account, targetURL, req.Header, body, openCodeSessionHintBody(promptCacheKey))
	// x-codex-beta-features：按真实 Codex 的会话级行为补注（在账号级覆写之后，
	// 保证不被覆盖丢失）。
	applyOpenAICodexBetaFeatures(c, account, req.Header)
	setOpenAICodexRoutingHintFromBody(req.Header, account, body)
	logOpenAIRoutingDiagnosticsFromBody(ctx, account, "http", req.Header, body, "not_applicable")
	if usesOpenAICodexIdentityProtocol(account) && !options.deferOAuthIdentityProjection {
		if !identityPlanned {
			return nil, errors.New("final openai OAuth identity plan is missing")
		}
		fields := gjson.GetManyBytes(body, "model", "service_tier")
		requestKind, kindErr := openAICodexHTTPWireRequestKind(c, identityPlan, body)
		if kindErr != nil {
			return nil, kindErr
		}
		finalBody, finalizeErr := s.FinalizeOpenAIOAuthResponsesRequest(c, account, req, body, OpenAIOAuthResponsesFinalizeOptions{
			Plan:                    identityPlan,
			FinalModel:              fields[0].String(),
			FinalServiceTier:        fields[1].String(),
			DisableResponsesLite:    options.disableResponsesLite,
			CacheableDefaultHandled: options.cacheableDefaultHandled,
			RequestKind:             string(requestKind),
			Transport:               "http",
		})
		if finalizeErr != nil {
			return nil, fmt.Errorf("finalize openai OAuth Responses request: %w", finalizeErr)
		}
		body = finalBody
	} else if !usesOpenAICodexIdentityProtocol(account) {
		logOpenAIRoutingDiagnosticsFromBody(ctx, account, "http", req.Header, body, "not_applicable")
	}

	if account.Platform == PlatformOpenAI {
		req = ApplyOpenAIRequestPolicy(req, s.settingService)
	}
	CaptureFinalOpenAIReasoningEffort(ctx, body)
	return req, nil
}

func (s *OpenAIGatewayService) validateOpenAICodexHTTPMemoryRequestShapeForAccount(
	ctx context.Context,
	c *gin.Context,
	account *Account,
) error {
	if !s.openAIOutboundSessionIdentityModeEnabledForAccount(ctx, c, account) {
		return nil
	}
	return validateOpenAICodexHTTPMemoryRequestShape(c)
}

func validateOpenAICodexHTTPMemoryRequestShape(c *gin.Context) error {
	capture, captured := OpenAIOAuthIdentityCaptureFromContext(c)
	if !captured || capture.WireProfile.RequestKind != CodexWireRequestMemory {
		return nil
	}
	forced := CodexWireRequestKind("")
	if isOpenAIResponsesCompactPath(c) || isOpenAINativeCompactionV2(c) {
		forced = CodexWireRequestCompaction
	}
	_, err := resolveOpenAICodexWireRequestKind(CodexWireRequestMemory, CodexWireRequestTurn, forced)
	return err
}

func openAICodexHTTPWireRequestKind(c *gin.Context, plan OpenAIOAuthIdentityPlan, bodies ...[]byte) (CodexWireRequestKind, error) {
	captured := CodexWireRequestKind("")
	if plan.TurnIdentityRequested &&
		(isBareOpenAICodexResponsesPath(c) || isOpenAIResponsesCompactPath(c)) &&
		plan.WireProfile.RequestKind == CodexWireRequestMemory {
		captured = CodexWireRequestMemory
	}
	if plan.TurnIdentityRequested && isBareOpenAICodexResponsesPath(c) &&
		!isOpenAINativeCompactionV2(c) && plan.ProjectionMode != OpenAIOAuthIdentityProjectionCompact &&
		openAICodexHTTPLocalResponsesShape(bodies) {
		if _, local := plan.WireProfile.localResponsesCompactionCandidate(); local {
			captured = CodexWireRequestCompaction
		}
	}
	forced := CodexWireRequestKind("")
	if plan.ProjectionMode == OpenAIOAuthIdentityProjectionCompact ||
		isOpenAIResponsesCompactPath(c) || isOpenAINativeCompactionV2(c) {
		forced = CodexWireRequestCompaction
	} else if !isBareOpenAICodexResponsesPath(c) {
		// Messages/Chat compatibility bridges and synthetic callers have their
		// own explicit request kind. Never promote compatibility metadata from
		// those routes into a memory request.
		forced = CodexWireRequestTurn
	}
	return resolveOpenAICodexWireRequestKind(captured, CodexWireRequestTurn, forced)
}

func openAICodexHTTPLocalResponsesShape(bodies [][]byte) bool {
	if len(bodies) != 1 || len(bodies[0]) == 0 || !gjson.ValidBytes(bodies[0]) {
		return false
	}
	if HasCompactionTriggerInInput(bodies[0]) {
		return false
	}
	stream := gjson.GetBytes(bodies[0], "stream")
	if !stream.Exists() || stream.Type != gjson.True {
		return false
	}
	generate := gjson.GetBytes(bodies[0], "generate")
	return !generate.Exists() || generate.Type != gjson.False
}

func isBareOpenAICodexResponsesPath(c *gin.Context) bool {
	if c == nil || c.Request == nil || c.Request.URL == nil {
		return false
	}
	switch strings.TrimRight(strings.TrimSpace(c.Request.URL.Path), "/") {
	case "/v1/responses", "/openai/v1/responses", "/responses", "/backend-api/codex/responses":
		return true
	default:
		return false
	}
}

// codexIdentityOverrideUA 返回账号级显式配置的出站 User-Agent，供强制统一身份时作为覆写来源。
// ForceCodexCLI 语义是「强制使用 Codex CLI 身份」，等价于使用网关规范身份，故返回空串；
// 该优先级与历史行为一致（ForceCodexCLI 在账号自定义 UA 之后生效）。
func (s *OpenAIGatewayService) codexIdentityOverrideUA(ctx context.Context, account *Account) (string, error) {
	if s != nil && s.cfg != nil && s.cfg.Gateway.ForceCodexCLI {
		return "", nil
	}
	return resolveOpenAIAccountUserAgent(ctx, s.accountRepo, account)
}

// Header-only clients can have sticky scheduling without an upstream cache
// identity. Only use explicit session headers, never a content or request ID.
func responsesHeaderPromptCacheKey(c *gin.Context, apiKeyID int64) string {
	if apiKeyID <= 0 || GetOpenAIClientTransport(c) != OpenAIClientTransportHTTP || c.Request == nil || c.Request.URL == nil ||
		!strings.HasSuffix(strings.TrimRight(c.Request.URL.Path, "/"), "/responses") {
		return ""
	}
	session := sanitizeSessionID(explicitOpenAIHeaderSessionID(c))
	if session == "" {
		return ""
	}
	return generateSessionUUID(fmt.Sprintf("sub2api:responses-cache:v1:%d:%s", apiKeyID, session))
}
