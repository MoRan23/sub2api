package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	coderws "github.com/coder/websocket"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

type openAIWSRejectedFieldRetryError struct {
	body   []byte
	reason string
}

func (e *openAIWSRejectedFieldRetryError) Error() string {
	if e == nil || strings.TrimSpace(e.reason) == "" {
		return "retry websocket turn after rejected field normalization"
	}
	return "retry websocket turn after rejected field normalization: " + e.reason
}

func openAIWSRejectedFieldRetryHTTPStatus(message []byte) int {
	for _, value := range gjson.GetManyBytes(message, "status", "status_code", "error.status", "error.status_code") {
		status := int(value.Int())
		if status >= 100 && status <= 599 {
			return status
		}
	}
	return openAIWSErrorHTTPStatus(message)
}

func (s *OpenAIGatewayService) openAIWSIngressInterTurnIdleTimeout() time.Duration {
	if s == nil || s.cfg == nil || s.cfg.Gateway.OpenAIWS.IngressInterTurnIdleTimeoutSeconds <= 0 {
		return 0
	}
	return time.Duration(s.cfg.Gateway.OpenAIWS.IngressInterTurnIdleTimeoutSeconds) * time.Second
}

// newOpenAIWSDownstreamWriteContext binds writes directly to the client
// lifecycle while excluding the separate ingress-lease cancellation signal.
// This lets a lease-loss path finish its current client write before
// ReadOpenAIWSClientMessage sends the retryable close frame.
func newOpenAIWSDownstreamWriteContext(controlCtx context.Context, hooks *OpenAIWSIngressHooks, timeout time.Duration) (context.Context, context.CancelFunc) {
	writeParent := controlCtx
	if hooks != nil && hooks.ClientLifecycleContext != nil {
		writeParent = hooks.ClientLifecycleContext
	}
	if writeParent == nil {
		writeParent = context.Background()
	}
	return context.WithTimeout(writeParent, timeout)
}

func (s *OpenAIGatewayService) ProxyResponsesWebSocketFromClient(
	ctx context.Context,
	c *gin.Context,
	clientConn *coderws.Conn,
	account *Account,
	token string,
	firstClientMessage []byte,
	hooks *OpenAIWSIngressHooks,
) (returnErr error) {
	if s == nil {
		return errors.New("service is nil")
	}
	if c == nil {
		return errors.New("gin context is nil")
	}
	if clientConn == nil {
		return errors.New("client websocket is nil")
	}
	if account == nil {
		return errors.New("account is nil")
	}
	var validationErr error
	hooks, validationErr = validateOpenAIWSInitialPayload(firstClientMessage, hooks)
	if validationErr != nil {
		return validationErr
	}
	bodyObservation := openAIWSBodyObservation(c)
	if bodyObservation == nil {
		bodyObservation = StartOpenAIWSBodyObservation(c, len(firstClientMessage))
		defer bodyObservation.Close()
	} else {
		bodyObservation.EnsureCurrent(int64(len(firstClientMessage)))
	}
	defer func() { finishOpenAIWSObservedTurn(bodyObservation, returnErr) }()
	if account.IsCodexEngine() {
		// Engine exposes HTTP/SSE, not a public Responses WebSocket endpoint.
		// Keep its raw forwarding, durable metering and cancellation contract for
		// each client WS turn instead of applying the generic OAuth/API-key relay.
		return s.proxyCodexEngineWebSocket(ctx, c, clientConn, account, firstClientMessage, hooks)
	}
	firstAcceptedAt := time.Now()
	ctx = s.freezeOpenAIRequestPolicy(ctx, c)
	SetOpenAIClientTransport(c, OpenAIClientTransportWS)
	if err := validateOpenAIWSBearerToken(account, token); err != nil {
		return err
	}
	// A handler may retry the same client connection on a different selected
	// account. Keep the immutable pre-selection capture, but never reuse the
	// previous account's generated plan.
	ClearOpenAIOAuthIdentityPlan(c)
	setOpenAIClientRequestedStream(c, true)
	// Direct callers do not pass through the handler's pre-selection capture.
	// Give each accepted client connection a stable, non-shared fallback seed;
	// explicit Codex session/thread signals still win inside Capture.
	ctx = captureOpenAIRequestOSContext(ctx, c, firstClientMessage)
	if _, captured := OpenAIOAuthIdentityCaptureFromContext(c); !captured {
		SetOpenAIOAuthIdentityCapture(c, CaptureOpenAIOAuthIdentity(c, firstClientMessage, "openai_ws_connection:"+uuid.NewString()))
	}
	if RequiresOpenAIOAuthOSAuthorization(account) {
		var err error
		ctx, account, err = s.prepareOpenAIOAuthRequestScope(ctx, c, account, firstClientMessage)
		if err != nil {
			return err
		}
	}

	// 预取一次 OpenAI Fast Policy settings，绑定到 ctx，让该 WS session
	// 内所有帧的 evaluateOpenAIFastPolicy 调用复用同一份快照，避免每帧
	// 进入 DB / settingRepo。Trade-off 见 withOpenAIFastPolicyContext 注释。
	if s.settingService != nil {
		if settings, err := s.settingService.GetOpenAIFastPolicySettings(ctx); err == nil && settings != nil {
			ctx = withOpenAIFastPolicyContext(ctx, settings)
		}
	}

	// The handler normally owns this registration across retry attempts. Direct
	// callers still get the same session-scoped preemption behavior here.
	if preemptCtx, cleanupPreempt, armed := s.BeginOpenAIWSIngressSessionPreemptionWithClient(ctx, c, account, firstClientMessage, clientConn); armed {
		ctx = preemptCtx
		defer cleanupPreempt()
		defer func() {
			if isOpenAIWSSessionPreempted(ctx) {
				returnErr = errOpenAIWSSessionPreempted
			}
		}()
	}

	wsDecision := s.getOpenAIWSProtocolResolver().Resolve(account)
	forceHTTPBridge := account.Platform == PlatformGrok ||
		(s.pluginManager != nil && s.pluginManager.ShouldRouteOpenAIOAuth(account))
	modeRouterV2Enabled := s != nil && s.cfg != nil && s.cfg.Gateway.OpenAIWS.ModeRouterV2Enabled
	ingressMode := OpenAIWSIngressModeCtxPool
	if modeRouterV2Enabled && !forceHTTPBridge {
		ingressMode = account.ResolveOpenAIResponsesWebSocketV2Mode(s.cfg.Gateway.OpenAIWS.IngressModeDefault)
		if ingressMode == OpenAIWSIngressModeOff {
			return NewOpenAIWSClientCloseError(
				coderws.StatusPolicyViolation,
				"websocket mode is disabled for this account",
				nil,
			)
		}
		switch ingressMode {
		case OpenAIWSIngressModePassthrough:
			if wsDecision.Transport != OpenAIUpstreamTransportResponsesWebsocketV2 {
				return fmt.Errorf("websocket ingress requires ws_v2 transport, got=%s", wsDecision.Transport)
			}
			if s.shouldBridgeOpenAIWSPassthroughFirstMessage(account, firstClientMessage) {
				forceHTTPBridge = true
				break
			}
			// 首轮准入由握手路径完成；后续 response.create 会在写入上游前
			// 依次回调 BeforeRequest 和 BeforeTurn，并在终止或失败时回调
			// AfterTurn，从而覆盖 turn 级利润复核、定价冻结和并发槽位释放。
			return s.proxyResponsesWebSocketV2Passthrough(
				ctx,
				c,
				clientConn,
				account,
				token,
				firstClientMessage,
				hooks,
				wsDecision,
			)
		case OpenAIWSIngressModeHTTPBridge:
			forceHTTPBridge = true
		case OpenAIWSIngressModeCtxPool, OpenAIWSIngressModeShared, OpenAIWSIngressModeDedicated:
			// continue
		default:
			return NewOpenAIWSClientCloseError(
				coderws.StatusPolicyViolation,
				"websocket mode only supports ctx_pool/passthrough/http_bridge",
				nil,
			)
		}
	}
	if !forceHTTPBridge && wsDecision.Transport != OpenAIUpstreamTransportResponsesWebsocketV2 {
		return fmt.Errorf("websocket ingress requires ws_v2 transport, got=%s", wsDecision.Transport)
	}
	dedicatedMode := modeRouterV2Enabled && ingressMode == OpenAIWSIngressModeDedicated

	wsURL := ""
	wsHost := "-"
	wsPath := "-"
	if forceHTTPBridge {
		wsHost = "xai-http-bridge"
		wsPath = "/v1/responses"
	} else {
		var err error
		wsURL, err = s.buildOpenAIResponsesWSURL(account)
		if err != nil {
			return fmt.Errorf("build ws url: %w", err)
		}
		if parsedURL, parseErr := url.Parse(wsURL); parseErr == nil && parsedURL != nil {
			wsHost = normalizeOpenAIWSLogValue(parsedURL.Host)
			wsPath = normalizeOpenAIWSLogValue(parsedURL.Path)
		}
	}
	debugEnabled := isOpenAIWSModeDebugEnabled()
	isCodexCLI := openai.IsCodexOfficialClientByHeaders(c.GetHeader("User-Agent"), c.GetHeader("originator")) || (s.cfg != nil && s.cfg.Gateway.ForceCodexCLI)

	type openAIWSClientPayload struct {
		payloadRaw               []byte
		accountIdentitySourceRaw []byte
		accountFailoverSourceRaw []byte
		rawForHash               []byte
		promptCacheKey           string
		previousResponseID       string
		originalModel            string
		imageBillingModel        string
		imageSizeTier            string
		imageInputSize           string
		payloadBytes             int
		requestedReasoningEffort *string
		timezoneState            *RequestTimezoneState
		serviceTierPolicy        *FingerprintServiceTierPolicy
	}
	ingressSessionOriginalModel := ""
	activeTurnMetadata := ""
	activeWindowID := ""
	if c != nil {
		activeTurnMetadata = strings.TrimSpace(c.GetHeader(openAIWSTurnMetadataHeader))
		activeWindowID = strings.TrimSpace(c.GetHeader("x-codex-window-id"))
	}

	applyPayloadMutation := func(current []byte, path string, value any) ([]byte, error) {
		next, err := sjson.SetBytes(current, path, value)
		if err == nil {
			return next, nil
		}

		// 仅在确实需要修改 payload 且 sjson 失败时，退回 map 路径确保兼容性。
		payload := make(map[string]any)
		if unmarshalErr := decodeOpenAIJSONUseNumber(current, &payload); unmarshalErr != nil {
			return nil, err
		}
		switch path {
		case "type", "model":
			payload[path] = value
		case "client_metadata." + openAIWSTurnMetadataHeader:
			setOpenAIWSTurnMetadata(payload, fmt.Sprintf("%v", value))
		case "client_metadata.x-codex-window-id":
			setOpenAIWSWindowIDMetadata(payload, fmt.Sprintf("%v", value))
		default:
			return nil, err
		}
		rebuilt, marshalErr := json.Marshal(payload)
		if marshalErr != nil {
			return nil, marshalErr
		}
		return rebuilt, nil
	}

	useHTTPBridge := false
	parseClientPayload := func(turn int, raw []byte) (openAIWSClientPayload, error) {
		acceptedAt := time.Now()
		if turn == 1 {
			acceptedAt = firstAcceptedAt
		}
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) == 0 {
			return openAIWSClientPayload{}, NewOpenAIWSClientCloseError(coderws.StatusPolicyViolation, "empty websocket request payload", nil)
		}
		if turn > 1 {
			if err := validateOpenAIWSClientPayload(trimmed, hooks); err != nil {
				return openAIWSClientPayload{}, err
			}
		}

		values := gjson.GetManyBytes(trimmed, "type", "model", "prompt_cache_key", "previous_response_id")
		eventType := strings.TrimSpace(values[0].String())
		normalized := trimmed
		switch eventType {
		case "":
			eventType = "response.create"
			next, setErr := applyPayloadMutation(normalized, "type", eventType)
			if setErr != nil {
				return openAIWSClientPayload{}, NewOpenAIWSClientCloseError(coderws.StatusPolicyViolation, "invalid websocket request payload", setErr)
			}
			normalized = next
		case "response.create":
		case "response.append":
			return openAIWSClientPayload{}, NewOpenAIWSClientCloseError(
				coderws.StatusPolicyViolation,
				"response.append is not supported in ws v2; use response.create with previous_response_id",
				nil,
			)
		default:
			return openAIWSClientPayload{}, NewOpenAIWSClientCloseError(
				coderws.StatusPolicyViolation,
				fmt.Sprintf("unsupported websocket request type: %s", eventType),
				nil,
			)
		}
		if account.IsOpenAIOAuth() {
			s.beginOpenAIWSRequestIntegrityTurn(ctx, c, trimmed, turn > 1)
			if turn == 1 {
				// Account failover preserves the client's baseline, not the prior
				// account's model decision or content recovery annotations.
				resetOpenAIRequestIntegrityAttemptRules(c)
			}
		}
		normalized, timezoneState := s.prepareOpenAIWSFrameTimezone(ctx, c, account, normalized, account.IsOpenAIPassthroughEnabled(), turn == 1, acceptedAt)
		ctx = openAIWSContextForTimezoneState(ctx, c, timezoneState)
		// A replacement attempt reruns admission and effort/model policies. Keep
		// their original inputs so non-idempotent mappings are applied only once.
		accountFailoverSourceRaw := append([]byte(nil), normalized...)
		if strings.TrimSpace(values[1].String()) == "" && ingressSessionOriginalModel != "" {
			normalized, _ = applyPayloadMutation(normalized, "model", ingressSessionOriginalModel)
		}
		effortCtx, effortBody, policyErr := s.prepareOpenAIWSEffort(ctx, c, normalized, account, hooks)
		if policyErr != nil {
			return openAIWSClientPayload{}, NewOpenAIWSClientCloseError(coderws.StatusPolicyViolation, policyErr.Error(), policyErr)
		}
		ctx, normalized = effortCtx, effortBody
		requestedReasoningEffort := RequestedReasoningEffortFromContext(ctx)
		responsesLite := isOpenAIResponsesLiteWebSocketPayload(normalized)
		if compatibilityBody, compatibilityChanged, compatibilityErr := normalizeOpenAIResponsesWebSocketCompatibilityBodyWithConfig(s.cfg, normalized, account, responsesLite); compatibilityErr != nil {
			return openAIWSClientPayload{}, NewOpenAIWSClientCloseError(coderws.StatusPolicyViolation, "invalid websocket request payload", compatibilityErr)
		} else if compatibilityChanged {
			normalized = compatibilityBody
		}

		originalModel := strings.TrimSpace(values[1].String())
		modelMissing := originalModel == ""
		if originalModel == "" {
			// 入站 WS 长会话里，部分客户端只在第一轮 response.create 上声明
			// model，后续 turn 复用同一 session-level model。为避免因省略
			// model 直接断开用户连接，这里回落到上一轮已通过校验的客户端模型，
			// 并在下方写回上游 payload，保证账号模型映射/fast policy/图片权限
			// 仍按同一模型执行。
			originalModel = ingressSessionOriginalModel
			if originalModel == "" {
				return openAIWSClientPayload{}, NewOpenAIWSClientCloseError(
					coderws.StatusPolicyViolation,
					"model is required in response.create payload",
					nil,
				)
			}
		}
		promptCacheKey := strings.TrimSpace(values[2].String())
		previousResponseID := strings.TrimSpace(values[3].String())
		previousResponseIDKind := ClassifyOpenAIPreviousResponseIDKind(previousResponseID)
		if previousResponseID != "" && previousResponseIDKind == OpenAIPreviousResponseIDKindMessageID {
			return openAIWSClientPayload{}, NewOpenAIWSClientCloseError(
				coderws.StatusPolicyViolation,
				"previous_response_id must be a response.id (resp_*), not a message id",
				nil,
			)
		}
		frameTurnMetadata := strings.TrimSpace(gjson.GetBytes(normalized, "client_metadata."+openAIWSTurnMetadataHeader).String())
		frameWindowID := strings.TrimSpace(gjson.GetBytes(normalized, "client_metadata.x-codex-window-id").String())
		if frameTurnMetadata != "" {
			activeTurnMetadata = frameTurnMetadata
			if w := strings.TrimSpace(gjson.Get(frameTurnMetadata, "window_id").String()); w != "" {
				activeWindowID = w
			}
		} else if frameWindowID != "" {
			activeWindowID = frameWindowID
			if activeTurnMetadata != "" && strings.TrimSpace(gjson.Get(activeTurnMetadata, "window_id").String()) != frameWindowID {
				activeTurnMetadata = ""
			}
		} else if turn == 1 && activeTurnMetadata != "" {
			next, setErr := applyPayloadMutation(normalized, "client_metadata."+openAIWSTurnMetadataHeader, activeTurnMetadata)
			if setErr != nil {
				return openAIWSClientPayload{}, NewOpenAIWSClientCloseError(coderws.StatusPolicyViolation, "invalid websocket request payload", setErr)
			}
			normalized = next
		} else if activeWindowID != "" {
			next, setErr := applyPayloadMutation(normalized, "client_metadata.x-codex-window-id", activeWindowID)
			if setErr != nil {
				return openAIWSClientPayload{}, NewOpenAIWSClientCloseError(coderws.StatusPolicyViolation, "invalid websocket request payload", setErr)
			}
			normalized = next
		}
		var accountIdentitySourceRaw []byte
		if turn > 1 && useHTTPBridge {
			accountIdentitySourceRaw = append([]byte(nil), normalized...)
		}
		if responsesLite && account.IsOpenAIApiKey() {
			litePayload, _, liteErr := normalizeOpenAIResponsesLitePayloadForAccount(normalized, account)
			if liteErr != nil {
				return openAIWSClientPayload{}, NewOpenAIWSClientCloseError(
					coderws.StatusPolicyViolation,
					liteErr.Error(),
					liteErr,
				)
			}
			normalized = litePayload
		}
		// OAuth-like payloads stay in their pre-Lite shape until the shared
		// finalizer resolves the mapped model's authoritative manifest capability.
		apiKey := getAPIKeyFromContext(c)
		imageGenerationAllowed := GroupAllowsImageGeneration(apiKeyGroup(apiKey))
		codexImageGenerationExplicitToolPolicy := codexImageGenerationExplicitToolPolicyAllow
		if isCodexCLI {
			codexImageGenerationExplicitToolPolicy = account.CodexImageGenerationExplicitToolPolicy()
		}
		codexBridgeEnabled := isCodexCLI &&
			!isOpenAIResponsesLiteWebSocketPayload(normalized) &&
			imageGenerationAllowed &&
			codexImageGenerationExplicitToolPolicy != codexImageGenerationExplicitToolPolicyStrip &&
			s.isCodexImageGenerationBridgeEnabled(ctx, account, apiKey)
		if codexBridgeEnabled {
			payloadMap := make(map[string]any)
			if err := decodeOpenAIJSONUseNumber(normalized, &payloadMap); err != nil {
				return openAIWSClientPayload{}, NewOpenAIWSClientCloseError(coderws.StatusPolicyViolation, "invalid websocket request payload", err)
			}
			bridgeModified := false
			if ensureOpenAIResponsesImageGenerationTool(payloadMap) {
				bridgeModified = true
				logOpenAIWSModeInfo("ingress_ws_codex_image_tool_injected account_id=%d", account.ID)
			}
			if ensureOpenAIResponsesImageGenerationToolChoiceAuto(payloadMap) {
				bridgeModified = true
				logOpenAIWSModeInfo("ingress_ws_codex_image_tool_choice_auto account_id=%d", account.ID)
			}
			if normalizeOpenAIResponsesImageGenerationTools(payloadMap) {
				bridgeModified = true
			}
			if bridgeModified {
				rebuilt, marshalErr := json.Marshal(payloadMap)
				if marshalErr != nil {
					return openAIWSClientPayload{}, NewOpenAIWSClientCloseError(coderws.StatusPolicyViolation, "invalid websocket request payload", marshalErr)
				}
				normalized = rebuilt
			}
		}
		requestModel := originalModel
		if hooks != nil && hooks.MapRequestModel != nil {
			mappedModel, mapErr := hooks.MapRequestModel(turn, originalModel)
			if mapErr != nil {
				return openAIWSClientPayload{}, mapErr
			}
			if mappedModel = strings.TrimSpace(mappedModel); mappedModel != "" {
				requestModel = mappedModel
			}
		}
		upstreamModel := normalizeOpenAIModelForUpstream(account, account.GetMappedModel(requestModel))
		setOpenAIRequestIntegrityExpectedModel(c, upstreamModel)
		if resolved := ResolveRequestedReasoningEffort(trimmed, originalModel, upstreamModel); resolved != nil {
			requestedReasoningEffort = resolved
		}
		if modelMissing || upstreamModel != originalModel {
			next, setErr := applyPayloadMutation(normalized, "model", upstreamModel)
			if setErr != nil {
				return openAIWSClientPayload{}, NewOpenAIWSClientCloseError(coderws.StatusPolicyViolation, "invalid websocket request payload", setErr)
			}
			normalized = next
		}
		if next, policyErr := enforceOpenAIWSGPT63PersistentCeiling(normalized, upstreamModel, hooks, currentOpenAIEffortState(effortCtx)); policyErr != nil {
			return openAIWSClientPayload{}, NewOpenAIWSClientCloseError(coderws.StatusPolicyViolation, policyErr.Error(), policyErr)
		} else {
			normalized = next
		}
		SetOpsUpstreamModel(c, upstreamModel)
		if codexBridgeEnabled {
			// The selected upstream model owns the default template. Delay only
			// instructions until mapping; tool declaration and policy order is unchanged.
			var payloadMap map[string]any
			if err := decodeOpenAIJSONUseNumber(normalized, &payloadMap); err != nil {
				return openAIWSClientPayload{}, NewOpenAIWSClientCloseError(coderws.StatusPolicyViolation, "invalid websocket request payload", err)
			}
			instructionsChanged := applyDefaultCodexInstructions(payloadMap, upstreamModel)
			if applyCodexImageGenerationBridgeInstructions(payloadMap) {
				instructionsChanged = true
				logOpenAIWSModeInfo("ingress_ws_codex_image_bridge_instructions_added account_id=%d", account.ID)
			}
			if instructionsChanged {
				rebuilt, marshalErr := marshalOpenAIUpstreamJSON(payloadMap)
				if marshalErr != nil {
					return openAIWSClientPayload{}, NewOpenAIWSClientCloseError(coderws.StatusPolicyViolation, "invalid websocket request payload", marshalErr)
				}
				normalized = rebuilt
			}
		}
		if isCodexCLI && codexImageGenerationExplicitToolPolicy == codexImageGenerationExplicitToolPolicyStrip {
			if stripped, changed, stripErr := stripOpenAIImageGenerationToolsFromRawPayload(normalized); stripErr != nil {
				return openAIWSClientPayload{}, NewOpenAIWSClientCloseError(coderws.StatusPolicyViolation, "invalid websocket request payload", stripErr)
			} else if changed {
				normalized = stripped
				logOpenAIWSModeInfo("ingress_ws_codex_image_tool_stripped_by_policy account_id=%d", account.ID)
			}
		}
		if stripped, changed, stripErr := stripCodexSparkImageGenerationToolFromRawPayload(normalized, upstreamModel); stripErr != nil {
			return openAIWSClientPayload{}, NewOpenAIWSClientCloseError(coderws.StatusPolicyViolation, "invalid websocket request payload", stripErr)
		} else if changed {
			normalized = stripped
			logOpenAIWSModeInfo("ingress_ws_codex_spark_image_tool_stripped account_id=%d", account.ID)
		}
		// normalized 由 parseClientPayload 中已通过 gjson.ValidBytes 校验的字节派生，
		// 后续改写只走 sjson 或 decode→json.Marshal，合法性保持，因此跳过重复校验。
		imageIntent := IsImageGenerationIntentForPlatformValidated(openAIResponsesEndpoint, originalModel, normalized, account.Platform)
		if imageIntent && !imageGenerationAllowed {
			return openAIWSClientPayload{}, NewOpenAIWSClientCloseError(coderws.StatusPolicyViolation, ImageGenerationPermissionMessage(), nil)
		}
		imageBillingModel := ""
		imageSizeTier := ""
		imageInputSize := ""
		if imageIntent {
			var imageCfgErr error
			imageCfg, imageCfgErr := resolveOpenAIResponsesImageBillingConfigDetailedFromBody(normalized, originalModel)
			if imageCfgErr != nil {
				return openAIWSClientPayload{}, NewOpenAIWSClientCloseError(coderws.StatusPolicyViolation, imageCfgErr.Error(), imageCfgErr)
			}
			imageBillingModel = imageCfg.Model
			imageSizeTier = imageCfg.SizeTier
			imageInputSize = imageCfg.InputSize
		}

		// Apply OpenAI Fast Policy on the response.create frame using the same
		// evaluator/normalize/scope rules as the HTTP entrypoints. This is the
		// single integration point for all WS ingress turns (first + follow-up
		// frames flow through here).
		//
		// Model fallback: first turn still requires model at the handler layer；
		// follow-up response.create frames may omit it and then reuse
		// ingressSessionOriginalModel. We always write a concrete upstream model
		// before evaluating policy, so whitelist / filter behavior remains stable.
		policyCtx := withOpenAIServiceTierPolicyFrameContext(ctx)
		policyApplied, blocked, policyErr := s.applyOpenAIFastPolicyToWSResponseCreate(policyCtx, account, upstreamModel, normalized)
		if policyErr != nil {
			return openAIWSClientPayload{}, NewOpenAIWSClientCloseError(coderws.StatusPolicyViolation, "invalid websocket request payload", policyErr)
		}
		if blocked != nil {
			MarkOpsClientBusinessLimited(c, OpsClientBusinessLimitedReasonLocalPolicyDenied)
			// Send a Realtime-style error event to the client first, then
			// signal the handler to close the connection with PolicyViolation.
			// We intentionally do NOT forward this frame upstream.
			//
			// coder/websocket@v1.8.14 Conn.Write is synchronous and flushes
			// the underlying bufio writer before returning (write.go:42 →
			// 307-311), and the subsequent close handshake re-acquires the
			// same writeFrameMu, so the error event is guaranteed to reach
			// the kernel send buffer before any close frame is queued.
			eventBytes := buildOpenAIFastPolicyBlockedWSEvent(blocked)
			if eventBytes != nil {
				writeCtx, cancel := newOpenAIWSDownstreamWriteContext(ctx, hooks, s.openAIWSWriteTimeout())
				_ = clientConn.Write(writeCtx, coderws.MessageText, eventBytes)
				cancel()
			}
			return openAIWSClientPayload{}, NewOpenAIWSClientCloseError(
				coderws.StatusPolicyViolation,
				blocked.Message,
				blocked,
			)
		}
		normalized = policyApplied
		ingressSessionOriginalModel = originalModel

		return openAIWSClientPayload{
			payloadRaw:               normalized,
			accountIdentitySourceRaw: accountIdentitySourceRaw,
			accountFailoverSourceRaw: accountFailoverSourceRaw,
			rawForHash:               trimmed,
			promptCacheKey:           promptCacheKey,
			previousResponseID:       previousResponseID,
			originalModel:            originalModel,
			imageBillingModel:        imageBillingModel,
			imageSizeTier:            imageSizeTier,
			imageInputSize:           imageInputSize,
			payloadBytes:             len(normalized),
			requestedReasoningEffort: requestedReasoningEffort,
			timezoneState:            timezoneState,
			serviceTierPolicy:        snapshotOpenAIServiceTierPolicy(policyCtx, account),
		}, nil
	}

	var nativeControl *openAIWSNativeControl
	writeClientMessage := func(message []byte) error {
		writeCtx, cancel := newOpenAIWSDownstreamWriteContext(ctx, hooks, s.openAIWSWriteTimeout())
		defer cancel()
		message, _ = stripOpenAISafetyReviewDetailsForClient(message)
		message = rewriteCodexResponseMetadataModelsETagForClient(c, account, message)
		return clientConn.Write(writeCtx, coderws.MessageText, message)
	}

	var readClientMessage func() ([]byte, error)

	firstPayload, err := parseClientPayload(1, firstClientMessage)
	if err != nil {
		return err
	}

	useHTTPBridge = forceHTTPBridge || s.shouldBridgeOpenAIWSHTTP(account, firstPayload.payloadBytes, firstPayload.previousResponseID)
	turnState := strings.TrimSpace(c.GetHeader(openAIWSTurnStateHeader))
	stateStore := s.getOpenAIWSStateStore()
	groupID := getOpenAIGroupIDFromContext(c)
	bindResponseLineage := func(responseID, connID string) {
		if responseID == "" || stateStore == nil {
			return
		}
		ttl := s.openAIWSResponseStickyTTL()
		if connID != "" {
			stateStore.BindResponseConn(responseID, connID, ttl)
		}
		_ = s.RecordOpenAIResponseEffort(ctx, c, nil, responseID, account)
		logOpenAIWSBindResponseAccountWarn(groupID, account.ID, responseID, stateStore.BindResponseAccount(ctx, groupID, responseID, account.ID, ttl))
	}
	apiKeyID := getAPIKeyIDFromContext(c)
	storeDisabledConnMode := s.openAIWSStoreDisabledConnMode()
	sessionHash := ""
	preferredConnID := ""
	storeDisabled := false
	refreshIngressRouteState := func(payload openAIWSClientPayload) {
		if account.UsesOpenAICodexProtocol() {
			sessionHash = s.GenerateSessionHashForOpenAIOAuthIdentity(c, payload.rawForHash, "")
		} else {
			sessionHash = s.GenerateSessionHash(c, payload.rawForHash)
		}
		// 会话级状态按执行作用域隔离：codex 多智能体共用 session-id，只有线程标识能把
		// 父线程与子智能体区分开；没有声明身份时沿用原会话哈希。账号粘性仍由 handler 决定。
		if scope, _ := resolveOpenAIWSExecutionScope(c, payload.rawForHash, apiKeyID); scope != "" {
			sessionHash = scope
		}
		preferredConnID = ""
		storeDisabled = s.isOpenAIWSStoreDisabledInRequestRaw(payload.payloadRaw, account)
		if useHTTPBridge {
			// Sticky account affinity may be shared, but an HTTP bridge must not
			// inherit another connection's native WS turn state or socket binding.
			return
		}
		if turnState == "" && stateStore != nil && sessionHash != "" {
			if savedTurnState, ok := stateStore.GetSessionTurnState(groupID, sessionHash); ok {
				turnState = savedTurnState
			}
		}

		if stateStore != nil && payload.previousResponseID != "" {
			if connID, ok := stateStore.GetResponseConn(payload.previousResponseID); ok {
				preferredConnID = connID
			}
		}

		if stateStore != nil && storeDisabled && payload.previousResponseID == "" && sessionHash != "" {
			if connID, ok := stateStore.GetSessionConn(groupID, sessionHash); ok {
				preferredConnID = connID
			}
		}
	}
	refreshIngressRouteState(firstPayload)
	// One reader owns the downstream socket across both transports. Control
	// frames must remain readable while an HTTP bridge request is in flight.
	nativeControl = getOpenAIWSNativeControl(c, ctx, clientConn, s.openAIWSIngressInterTurnIdleTimeout(), s.openAIWSWriteTimeout(), writeClientMessage)
	writeClientMessage = func(message []byte) error {
		err := nativeControl.write(message)
		if err == nil {
			nativeControl.start()
		}
		return err
	}
	readClientMessage = func() ([]byte, error) { return nativeControl.next(ctx) }
	defer func() { nativeControl.finishAttempt(returnErr) }()

	if useHTTPBridge {
		firstPayload.payloadRaw, firstPayload.timezoneState = s.prepareOpenAIHTTPBridgeProtocol(c, account, firstPayload.payloadRaw, firstPayload.rawForHash)
		firstPayload.payloadBytes = len(firstPayload.payloadRaw)
		var bridgeIdentityPlan *OpenAIOAuthIdentityPlan
		bridgeConnectionCapture, captured := OpenAIOAuthIdentityCaptureFromContext(c)
		if !captured {
			bridgeConnectionCapture = CaptureOpenAIOAuthIdentity(c, firstPayload.payloadRaw, "")
			SetOpenAIOAuthIdentityCapture(c, bridgeConnectionCapture)
		}
		bridgeLogicalIdentity := bridgeConnectionCapture.Logical
		bridgeCaptureState := OpenAIOAuthIdentityPlan{
			Capture:     cloneOpenAIOAuthIdentityCapture(bridgeConnectionCapture),
			RequestTurn: bridgeConnectionCapture.RequestTurn,
			WireProfile: cloneCodexWireProfile(bridgeConnectionCapture.WireProfile),
		}
		installationPolicy := OpenAIOAuthInstallationPreserve
		projectionMode := OpenAIOAuthIdentityProjectionRegular
		if account.UsesOpenAICodexProtocol() {
			installationPolicy = openAIWSHTTPBridgeInstallationPolicy(account)
			if account.IsOpenAIPassthroughEnabled() {
				projectionMode = OpenAIOAuthIdentityProjectionPassthrough
			}
			plan, planErr := s.GetOrResolveOpenAIOAuthOutboundIdentity(ctx, c, account, bridgeConnectionCapture, OpenAIOAuthIdentityPlanOptions{
				TurnIdentityEnabled: s.openAIOutboundSessionIdentityModeEnabledForAccount(ctx, c, account),
				ProjectionMode:      projectionMode,
				InstallationPolicy:  installationPolicy,
			}, nil)
			if planErr != nil {
				return fmt.Errorf("resolve websocket http bridge identity plan: %w", planErr)
			}
			bridgeIdentityPlan = &plan
		}
		bridgeThreshold, bridgeThresholdSource := s.openAIWSHTTPBridgeThreshold(account)
		logOpenAIWSModeInfo(
			"ingress_ws_http_bridge_start account_id=%d account_type=%s payload_bytes=%d threshold_bytes=%d threshold_source=%s has_session_hash=%v store_disabled=%v",
			account.ID,
			account.Type,
			firstPayload.payloadBytes,
			bridgeThreshold,
			bridgeThresholdSource,
			sessionHash != "",
			storeDisabled,
		)
		currentBridgePayload := firstPayload
		// Keep the first turn as the stable conversation seed. The mapped model
		// is resolved again for each turn below so an in-connection model switch
		// cannot reuse another model's upstream cache identity.
		grokCacheSeedPayload := firstPayload.payloadRaw
		// The seed is fixed for this socket. Keep only the last model's digest;
		// never retain a second copy of the first frame or share it across sockets.
		var cachedSeedModel, cachedSeedIdentity string
		history := openAIWSLegacyBridgeHistory{budget: &ResponsesWSBridgeHistory{}}
		if hooks != nil && hooks.BridgeHistory != nil {
			history.budget = hooks.BridgeHistory
		}
		defer history.close()
		historyLost := false
		lastBridgeWindowID := ""
		var bridgeReplayInput []json.RawMessage
		bridgeReplayInputExists := false
		bridgeLastResponseID := ""
		var bridgeAccountFailoverInput []json.RawMessage
		bridgeAccountFailoverInputExists := false
		bridgeTimezoneReplay := newOpenAIWSTimezoneReplayLedger()
		resetBridgeHistory := func() {
			historyLost = false
			bridgeReplayInput, bridgeAccountFailoverInput = nil, nil
			bridgeReplayInputExists, bridgeAccountFailoverInputExists = false, false
			bridgeTimezoneReplay.Trim()
			bridgeLastResponseID = ""
			history.resize(0)
		}
		for turn := 1; ; turn++ {
			if turn > 1 {
				currentBridgePayload.payloadRaw, currentBridgePayload.timezoneState = s.prepareOpenAIHTTPBridgeProtocol(c, account, currentBridgePayload.payloadRaw, currentBridgePayload.rawForHash)
				currentBridgePayload.payloadBytes = len(currentBridgePayload.payloadRaw)
			}
			bridgeFrameCapture := cloneOpenAIOAuthIdentityCapture(bridgeCaptureState.Capture)
			if turn > 1 {
				previous := &bridgeCaptureState
				if bridgeIdentityPlan != nil && bridgeIdentityPlan.DailyRoot.Enabled {
					previous = bridgeIdentityPlan
				}
				bridgeFrameCapture = captureOpenAIWSFrameIdentity(currentBridgePayload.rawForHash, previous)
				// API-key HTTP builds read the turn capture from Gin instead of a pinned OAuth plan.
				if account.IsOpenAIApiKey() {
					SetOpenAIOAuthIdentityCapture(c, bridgeFrameCapture)
				}
				// Advance only the account-independent frame state. A materialized
				// owner plan is kept separately and never crosses a failover error.
				bridgeCaptureState = OpenAIOAuthIdentityPlan{
					Capture:     cloneOpenAIOAuthIdentityCapture(bridgeFrameCapture),
					RequestTurn: bridgeFrameCapture.RequestTurn,
					WireProfile: cloneCodexWireProfile(bridgeFrameCapture.WireProfile),
				}
			}
			if turn > 1 && bridgeIdentityPlan != nil && bridgeIdentityPlan.TurnIdentityRequested {
				plan, planErr := s.GetOrResolveOpenAIOAuthOutboundIdentity(ctx, c, account, bridgeFrameCapture, OpenAIOAuthIdentityPlanOptions{
					TurnIdentityEnabled: bridgeIdentityPlan.TurnIdentityRequested,
					ProjectionMode:      projectionMode,
					InstallationPolicy:  installationPolicy,
				}, bridgeIdentityPlan)
				if planErr != nil {
					return fmt.Errorf("resolve websocket http bridge turn identity: %w", planErr)
				}
				explicitLogicalChange := bridgeFrameCapture.Logical.Explicit && strings.TrimSpace(bridgeFrameCapture.Logical.SessionKey) != "" &&
					!openAICodexLogicalTurnIdentityEqual(bridgeFrameCapture.Logical, bridgeLogicalIdentity)
				if explicitLogicalChange && !plan.TurnIdentityEnabled {
					return NewOpenAIWSClientCloseError(coderws.StatusPolicyViolation, "unable to resolve websocket http bridge session identity", nil)
				}
				if bridgeIdentityPlan.DailyRoot.Enabled && plan.TurnIdentity.ThreadID != bridgeIdentityPlan.TurnIdentity.ThreadID {
					resetBridgeHistory()
					lastBridgeWindowID, turnState = "", ""
				}
				bridgeLogicalIdentity = bridgeFrameCapture.Logical
				bridgeIdentityPlan = &plan
			}
			if turn > 1 && hooks != nil && hooks.BeforeRequest != nil {
				if err := hooks.BeforeRequest(turn, currentBridgePayload.rawForHash, currentBridgePayload.originalModel); err != nil {
					return err
				}
			}
			if hooks != nil && hooks.BeforeTurn != nil {
				if err := hooks.BeforeTurn(turn); err != nil {
					return err
				}
			}
			if c != nil && c.Request != nil {
				if turnState == "" {
					c.Request.Header.Del(openAIWSTurnStateHeader)
				} else {
					c.Request.Header.Set(openAIWSTurnStateHeader, turnState)
				}
			}
			if c != nil && sessionHash != "" {
				c.Set(openAIWSIngressSessionHashContextKey, sessionHash)
			}
			boundaryPayload, contextWindowBoundary, boundaryErr := normalizeOpenAIWSContextWindowBoundary(
				currentBridgePayload.payloadRaw,
				lastBridgeWindowID,
			)
			if boundaryErr != nil {
				return fmt.Errorf("normalize Codex websocket http bridge context-window boundary: %w", boundaryErr)
			}
			if contextWindowBoundary.Changed {
				if contextWindowBoundary.PreviousResponseIDRemoved {
					responsesLite := isOpenAIResponsesLiteWebSocketPayload(boundaryPayload)
					if compatBody, compatChanged, compatErr := normalizeOpenAIResponsesWebSocketCompatibilityBodyWithConfig(s.cfg, boundaryPayload, account, responsesLite); compatErr != nil {
						return NewOpenAIWSClientCloseError(coderws.StatusPolicyViolation, "invalid websocket request payload", compatErr)
					} else if compatChanged {
						boundaryPayload = compatBody
					}
				}
				currentBridgePayload.payloadRaw = boundaryPayload
				currentBridgePayload.payloadBytes = len(boundaryPayload)
				currentBridgePayload.previousResponseID = ""
				resetBridgeHistory()
				logOpenAIWSModeInfo(
					"ingress_ws_http_bridge_context_window_changed account_id=%d turn=%d action=reset_bridge_replay_state previous_window_id=%s current_window_id=%s previous_response_id_removed=%v",
					account.ID,
					turn,
					truncateOpenAIWSLogValue(lastBridgeWindowID, openAIWSIDValueMaxLen),
					truncateOpenAIWSLogValue(contextWindowBoundary.WindowID, openAIWSIDValueMaxLen),
					contextWindowBoundary.PreviousResponseIDRemoved,
				)
			}
			toolOutputCoverage := AnalyzeToolCallOutputContextCoverageBytes(currentBridgePayload.payloadRaw)
			needsBridgeReplay := currentBridgePayload.previousResponseID != "" ||
				(toolOutputCoverage.HasFunctionCallOutput && !toolOutputCoverage.ContextCoversAllCallIDs)
			if needsBridgeReplay && historyLost {
				return NewResponsesWSBridgeHistoryCloseError()
			}
			if !needsBridgeReplay {
				bridgeReplayInput, bridgeAccountFailoverInput = nil, nil
				bridgeReplayInputExists, bridgeAccountFailoverInputExists = false, false
				bridgeTimezoneReplay.Trim()
				history.resize(0)
			}
			bridgeCurrentItems, bridgeCurrentItemsExist, extractErr := bridgeTimezoneReplay.Record(
				currentBridgePayload.payloadRaw, currentBridgePayload.timezoneState)
			if extractErr != nil {
				return fmt.Errorf("build websocket http bridge replay input: %w", extractErr)
			}
			// 剥离本会话或同 API Key 在目标账号上已知失效的加密项，阻断同一失效密文随历史反复触发上游拒绝。
			// 历史序列须同步剥离，否则与已剥离的当前 input 项错位，prefix 复用失配。
			if invalidDigests := s.invalidEncryptedContentDigestsForAccount(groupID, sessionHash, apiKeyID, account.ID); len(invalidDigests) > 0 {
				strippedPayload, strippedCount := s.stripSessionInvalidEncryptedContentLogged(
					currentBridgePayload.payloadRaw, invalidDigests, "ingress_ws_http_bridge_invalid_encrypted_lineage_strip", account.ID, turn,
				)
				if strippedCount > 0 {
					setOpenAIRequestIntegrityRecovery(c, "invalid_encrypted_content")
					currentBridgePayload.payloadRaw = strippedPayload
					currentBridgePayload.payloadBytes = len(strippedPayload)
					bridgeCurrentItems, _ = stripOpenAIInvalidEncryptedContentFromReplayItems(bridgeCurrentItems, invalidDigests)
				}
				if bridgeReplayInputExists {
					bridgeReplayInput, _ = stripOpenAIInvalidEncryptedContentFromReplayItems(bridgeReplayInput, invalidDigests)
				}
				if bridgeAccountFailoverInputExists {
					bridgeAccountFailoverInput, _ = stripOpenAIInvalidEncryptedContentFromReplayItems(bridgeAccountFailoverInput, invalidDigests)
				}
			}
			bridgePayloadRaw := currentBridgePayload.payloadRaw
			bridgePayloadBytes := currentBridgePayload.payloadBytes
			// HTTP cannot resolve an opaque parent unless this connection holds its
			// replay chain, the platform handles continuations natively on HTTP bridge,
			// or turn 1 sticky-routed to the API-key account bound to that response ID.
			if parent := currentBridgePayload.previousResponseID; parent != "" {
				resolvedInConnection := parent == bridgeLastResponseID && bridgeReplayInputExists && len(bridgeReplayInput) > 0
				resolvedBoundAPIKey := turn == 1 &&
					account != nil &&
					account.IsOpenAIApiKey() &&
					!s.isOpenAIWSStoreDisabledInRequestRaw(currentBridgePayload.payloadRaw, account) &&
					stateStore != nil &&
					func() bool {
						boundAccountID, getErr := stateStore.GetResponseAccount(ctx, groupID, parent)
						return getErr == nil && boundAccountID == account.ID
					}()
				if !resolvedInConnection && !resolvedBoundAPIKey && (account == nil || account.Platform != PlatformGrok) {
					return NewOpenAIWSClientCloseError(
						coderws.StatusPolicyViolation,
						"previous_response_id cannot be resolved on this connection; resend full input without previous_response_id",
						nil,
					)
				}
			}
			var turnReplayInput, turnAccountFailoverInput []json.RawMessage
			var turnReplayInputExists, turnAccountFailoverInputExists bool
			cacheTurn := ResponsesWSBridgeReplayInputFits(currentBridgePayload.payloadRaw, ResponsesWSBridgeHistoryLimit)
			if !cacheTurn {
				history.budget.LogLimit(openAIWSLegacyBridgeHistoryPath, "connection")
			}
			if cacheTurn {
				cacheTurn = history.reserve(ResponsesWSBridgeReplayItemsBytes(bridgeCurrentItems))
				if cacheTurn {
					items := bridgeTimezoneReplay.CloneRetainedItems(bridgeCurrentItems)
					turnReplayInput, turnReplayInputExists = buildOpenAIWSReplayInputSequenceFromItems(
						bridgeReplayInput, bridgeReplayInputExists, items, bridgeCurrentItemsExist, needsBridgeReplay,
					)
					turnAccountFailoverInput, turnAccountFailoverInputExists = buildOpenAIWSReplayInputSequenceFromItems(
						bridgeAccountFailoverInput, bridgeAccountFailoverInputExists, items, bridgeCurrentItemsExist, needsBridgeReplay,
					)
					cacheTurn = history.resize(ResponsesWSBridgeReplayUnionBytes(turnReplayInput, turnAccountFailoverInput))
				}
			}
			if !cacheTurn {
				if needsBridgeReplay {
					return NewResponsesWSBridgeHistoryCloseError()
				}
				turnReplayInput, turnReplayInputExists = nil, false
				history.resize(0)
				// Keep standalone failover input only for this turn, outside retained history.
				turnAccountFailoverInput, turnAccountFailoverInputExists = bridgeCurrentItems, bridgeCurrentItemsExist
			}
			if needsBridgeReplay && turnReplayInputExists {
				projectedInput, replayState, projected := bridgeTimezoneReplay.ProjectReplay(
					currentBridgePayload.payloadRaw, turnReplayInput, openAIWSTimezoneTarget(currentBridgePayload.timezoneState), currentBridgePayload.timezoneState)
				if !projected {
					return errors.New("project websocket http bridge replay timezone")
				}
				updatedPayload, setInputErr := setOpenAIWSPayloadInputSequence(
					currentBridgePayload.payloadRaw,
					projectedInput,
					true,
				)
				if setInputErr != nil {
					return fmt.Errorf("set websocket http bridge replay input: %w", setInputErr)
				}
				bridgePayloadRaw = updatedPayload
				bridgePayloadBytes = len(updatedPayload)
				SetRequestTimezoneState(c, replayState)
				setOpenAIRequestIntegrityRecovery(c, "history_replay")
				logOpenAIWSModeInfo(
					"ingress_ws_http_bridge_replay_input account_id=%d turn=%d input_items=%d previous_response_id_present=%v has_tool_output=%v",
					account.ID,
					turn,
					len(turnReplayInput),
					currentBridgePayload.previousResponseID != "",
					openAIWSRawPayloadHasToolCallOutput(currentBridgePayload.payloadRaw),
				)
			}
			grokCacheIdentity := ""
			if account.Platform == PlatformGrok {
				model := resolveGrokWSUpstreamModel(account, currentBridgePayload.payloadRaw, currentBridgePayload.originalModel)
				if model != cachedSeedModel {
					cachedSeedIdentity, err = resolveGrokWSCacheIdentity(c, account, grokCacheSeedPayload, currentBridgePayload.payloadRaw, currentBridgePayload.originalModel)
					if err != nil {
						return fmt.Errorf("resolve Grok websocket cache identity: %w", err)
					}
					cachedSeedModel = model
				}
				grokCacheIdentity = cachedSeedIdentity
			}
			bridgeTurnCtx := nativeControl.beginBridge(withOpenAIServiceTierPolicySnapshot(ctx, account, currentBridgePayload.serviceTierPolicy))
			collector := &openAIWSToolCallReplayCollector{
				all:      openAIWSReplayOutput{reserve: history.reserve},
				reserve:  history.reserve,
				disabled: !cacheTurn,
			}
			result, bridgeErr := s.proxyOpenAIWSHTTPBridgeTurn(
				bridgeTurnCtx,
				c,
				account,
				token,
				bridgePayloadRaw,
				bridgePayloadBytes,
				currentBridgePayload.originalModel,
				currentBridgePayload.imageBillingModel,
				currentBridgePayload.imageSizeTier,
				currentBridgePayload.imageInputSize,
				grokCacheIdentity,
				turn,
				collector,
				writeClientMessage,
				bridgeIdentityPlan,
			)
			nativeControl.terminal()
			nativeControl.detach()
			if bridgeErr != nil && isOpenAIWSSessionPreempted(ctx) {
				return errOpenAIWSSessionPreempted
			}
			cyberRejected := GetOpsCyberPolicy(c) != nil
			if result != nil {
				// The HTTP payload can contain a policy rewrite or replayed configuration from an earlier turn.
				result.RequestedReasoningEffort = currentBridgePayload.requestedReasoningEffort
			}
			if hooks != nil && hooks.AfterTurn != nil {
				hooks.AfterTurn(turn, result, bridgeErr)
			}
			finishOpenAIWSObservedTurn(bodyObservation, bridgeErr)
			if cyberRejected {
				closeOpenAIWSCyberPolicyClient(clientConn)
				return nil
			}
			if bridgeErr != nil {
				if isOpenAIWSClientDisconnectError(bridgeErr) {
					return nil
				}
				var failoverErr *UpstreamFailoverError
				if turn > 1 && errors.As(bridgeErr, &failoverErr) && failoverErr != nil {
					_, retryTimezoneState, projected := bridgeTimezoneReplay.ProjectReplay(
						currentBridgePayload.payloadRaw, turnAccountFailoverInput, openAIWSTimezoneTarget(currentBridgePayload.timezoneState), currentBridgePayload.timezoneState)
					if !projected {
						return fmt.Errorf("project websocket current-turn failover timezone: %w", bridgeErr)
					}
					retryPayload, retrySafe, retryPayloadErr := buildOpenAIWSCurrentTurnRetryPayload(
						currentBridgePayload.accountIdentitySourceRaw,
						turnAccountFailoverInput,
						turnAccountFailoverInputExists,
						currentBridgePayload.originalModel,
					)
					if retryPayloadErr != nil {
						return fmt.Errorf("build websocket current-turn failover payload: %w", retryPayloadErr)
					}
					if !retrySafe {
						retryPayload = nil
					}
					return withOpenAIWSCurrentTurnRetryTimezoneState(
						newOpenAIWSCurrentTurnFailoverError(bridgeErr, retryPayload, bridgeFrameCapture),
						retryTimezoneState,
					)
				}
				return bridgeErr
			}
			if result == nil {
				return errors.New("websocket http bridge turn result is nil")
			}
			historyLost = !cacheTurn || collector.overflow
			if !historyLost {
				bridgeTimezoneReplay.Commit(turnReplayInput)
				bridgeTimezoneReplay.Commit(turnAccountFailoverInput)
				// turnReplayInput/turnAccountFailoverInput 可能共享同一头数组（转移自
				// bridgeCurrentItems），保存历史必须经 combine 新建头，禁止就地 append。
				bridgeReplayInput, bridgeAccountFailoverInput = openAIWSBridgeNextHistory(
					account.Platform, turnReplayInput, turnAccountFailoverInput, result,
				)
				bridgeReplayInputExists = turnReplayInputExists || result.wsReplayInputExists
				bridgeAccountFailoverInputExists = turnAccountFailoverInputExists || len(result.wsAccountFailoverReplayInput) > 0
				historyLost = !history.resize(ResponsesWSBridgeReplayUnionBytes(bridgeReplayInput, bridgeAccountFailoverInput))
			}
			if historyLost {
				bridgeReplayInput, bridgeAccountFailoverInput = nil, nil
				bridgeReplayInputExists, bridgeAccountFailoverInputExists = false, false
				history.resize(0)
			}
			bridgeTimezoneReplay.Trim(bridgeReplayInput, bridgeAccountFailoverInput)
			// Expanded projections are attempt-local; retain only the bounded neutral history.
			SetRequestTimezoneState(c, currentBridgePayload.timezoneState)
			history.budget.LogSize(openAIWSLegacyBridgeHistoryPath)
			turnState = s.applyOpenAIWSHTTPBridgeDeliveredTurnState(c, account, turnState, result, bridgeIdentityPlan)
			if contextWindowBoundary.WindowID != "" {
				lastBridgeWindowID = contextWindowBoundary.WindowID
			}
			responseID := strings.TrimSpace(result.RequestID)
			bridgeLastResponseID = ""
			if result.UpstreamTerminalEvent == "response.completed" || result.UpstreamTerminalEvent == "response.done" {
				bridgeLastResponseID = responseID
			}
			bindResponseLineage(responseID, "")
			nextClientMessage, readErr := readClientMessage()
			if readErr != nil {
				if isOpenAIWSSessionPreempted(ctx) {
					return errOpenAIWSSessionPreempted
				}
				if isOpenAIWSClientDisconnectError(readErr) {
					closeStatus, closeReason := summarizeOpenAIWSReadCloseError(readErr)
					logOpenAIWSModeInfo(
						"ingress_ws_http_bridge_client_closed account_id=%d close_status=%s close_reason=%s",
						account.ID,
						closeStatus,
						truncateOpenAIWSLogValue(closeReason, openAIWSHeaderValueMaxLen),
					)
					return nil
				}
				return fmt.Errorf("read client websocket request: %w", readErr)
			}
			nextPayload, parseErr := parseClientPayload(turn+1, nextClientMessage)
			if parseErr != nil {
				return parseErr
			}
			currentBridgePayload = nextPayload
		}
	}
	firstRoutingFields := gjson.GetManyBytes(firstPayload.payloadRaw, "model", "service_tier")
	wsHeaders, wsSessionResolution, buildHdrErr := s.buildOpenAIWSHeadersWithBody(
		ctx,
		c,
		account,
		token,
		wsDecision,
		isCodexCLI,
		turnState,
		strings.TrimSpace(c.GetHeader(openAIWSTurnMetadataHeader)),
		firstPayload.promptCacheKey,
		firstPayload.payloadRaw,
		true,
		firstRoutingFields[0].String(),
		firstRoutingFields[1].String(),
	)
	if buildHdrErr != nil {
		return fmt.Errorf("build ws headers: %w", buildHdrErr)
	}
	// Keep the identity snapshot for the currently leased upstream socket.
	// Turns without a logical key inherit it; an explicit key change releases
	// the lease and resolves a new pair before the next frame is sent.
	pinnedIdentityModeEnabled := wsSessionResolution.OutboundIdentityModeEnabled
	pinnedLogicalIdentity := wsSessionResolution.OutboundLogicalIdentity
	pinnedIdentity := wsSessionResolution.OutboundIdentity
	pinnedIdentityEnabled := wsSessionResolution.OutboundIdentityEnabled
	pinnedIdentityDigest := wsSessionResolution.OutboundIdentityDigest
	pinnedIdentityPlan := wsSessionResolution.OutboundIdentityPlan
	pinnedSocketDigest := pinnedIdentityPlan.SocketDigest
	identityChangedForNextTurn := false
	if account.UsesOpenAICodexProtocol() {
		mergedPayload, mergeErr := s.projectOpenAIOAuthWSFrame(c, account, pinnedIdentityPlan, firstPayload.payloadRaw)
		if mergeErr != nil {
			return NewOpenAIWSClientCloseError(coderws.StatusPolicyViolation, "unable to project websocket turn identity", mergeErr)
		}
		firstPayload.payloadRaw = mergedPayload
		firstPayload.payloadBytes = len(mergedPayload)
	}
	baseAcquireReq := openAIWSAcquireRequest{
		Account:           account,
		WSURL:             wsURL,
		Headers:           wsHeaders,
		ReportedHeaders:   wsSessionResolution.ReportedHeaders,
		HandshakeObserver: freezeFingerprintObservationWSHandshake(c, account),
		ConnectObserver:   s.prepareCodexTelemetryConnect(ctx, account, wsHeaders, wsURL, strings.TrimSpace(gjson.GetBytes(firstPayload.payloadRaw, "model").String())),
		IdentityDigest:    pinnedSocketDigest,
		Routing:           s.prepareOpenAIGuardianRouting(c, account, pinnedIdentityPlan, wsURL, OpenAIOutboundRouteForAccount(c, account).ProxyURL, wsHeaders, firstPayload.payloadRaw),
		HeadersFactory:    s.openAIWSHeadersFactory(ctx, account),
		ProxyURL:          OpenAIOutboundRouteForAccount(c, account).ProxyURL,
		ForceNewConn:      false,
	}
	pool := s.getOpenAIWSConnPool()
	if pool == nil {
		return errors.New("openai ws conn pool is nil")
	}

	logOpenAIWSModeInfo(
		"ingress_ws_protocol_confirm account_id=%d account_type=%s transport=%s ws_host=%s ws_path=%s ws_mode=%s store_disabled=%v has_session_hash=%v has_previous_response_id=%v",
		account.ID,
		account.Type,
		normalizeOpenAIWSLogValue(string(wsDecision.Transport)),
		wsHost,
		wsPath,
		normalizeOpenAIWSLogValue(ingressMode),
		storeDisabled,
		sessionHash != "",
		firstPayload.previousResponseID != "",
	)

	if debugEnabled {
		logOpenAIWSModeDebug(
			"ingress_ws_start account_id=%d account_type=%s transport=%s ws_host=%s preferred_conn_id=%s has_session_hash=%v has_previous_response_id=%v store_disabled=%v",
			account.ID,
			account.Type,
			normalizeOpenAIWSLogValue(string(wsDecision.Transport)),
			wsHost,
			truncateOpenAIWSLogValue(preferredConnID, openAIWSIDValueMaxLen),
			sessionHash != "",
			firstPayload.previousResponseID != "",
			storeDisabled,
		)
	}
	if firstPayload.previousResponseID != "" {
		firstPreviousResponseIDKind := ClassifyOpenAIPreviousResponseIDKind(firstPayload.previousResponseID)
		logOpenAIWSModeInfo(
			"ingress_ws_continuation_probe account_id=%d turn=%d previous_response_id=%s previous_response_id_kind=%s preferred_conn_id=%s session_hash=%s header_session_id=%s header_conversation_id=%s has_turn_state=%v turn_state_len=%d has_prompt_cache_key=%v store_disabled=%v",
			account.ID,
			1,
			truncateOpenAIWSLogValue(firstPayload.previousResponseID, openAIWSIDValueMaxLen),
			normalizeOpenAIWSLogValue(firstPreviousResponseIDKind),
			truncateOpenAIWSLogValue(preferredConnID, openAIWSIDValueMaxLen),
			truncateOpenAIWSLogValue(sessionHash, 12),
			openAIWSSessionHeaderValueForLog(baseAcquireReq.Headers, pinnedIdentityDigest),
			openAIWSOutboundIdentityHeaderValueForLog(baseAcquireReq.Headers, "conversation_id", pinnedIdentityDigest),
			turnState != "",
			len(turnState),
			firstPayload.promptCacheKey != "",
			storeDisabled,
		)
	}

	acquireTimeout := s.openAIWSAcquireTimeout()
	if acquireTimeout <= 0 {
		acquireTimeout = 30 * time.Second
	}

	agentTaskRecoveryTried := false
	var acquireTurnLease func(int, string, bool, bool) (*openAIWSConnLease, error)
	acquireTurnLease = func(turn int, preferred string, forcePreferredConn bool, forceNewConn bool) (*openAIWSConnLease, error) {
		req := cloneOpenAIWSAcquireRequest(baseAcquireReq)
		req.PreferredConnID = strings.TrimSpace(preferred)
		req.ForcePreferredConn = forcePreferredConn
		// dedicated 模式下每次获取均新建连接，避免跨会话复用残留上下文；
		// 上游读写失败后的重试同样新建，避免再拿到同批陈旧的空闲连接。
		req.ForceNewConn = dedicatedMode || forceNewConn
		acquireCtx, acquireCancel := context.WithTimeout(ctx, acquireTimeout)
		lease, acquireErr := pool.Acquire(acquireCtx, req)
		acquireCancel()
		observeOpenAIWSDialDiagnostics(c, account, acquireErr)
		var dialErr *openAIWSDialError
		if acquireErr != nil && s.isAgentIdentityAccount(ctx, account) && errors.As(acquireErr, &dialErr) && isAgentIdentityTaskInvalidWSDialError(dialErr) && !agentTaskRecoveryTried {
			agentTaskRecoveryTried = true
			if recoveryErr := s.recoverAgentIdentityTask(ctx, account, account.GetCredential("task_id")); recoveryErr != nil {
				return nil, fmt.Errorf("agent identity task recovery failed: %w", recoveryErr)
			}
			return acquireTurnLease(turn, preferred, forcePreferredConn, forceNewConn)
		}
		if acquireErr != nil {
			if isOpenAIWSSessionPreempted(ctx) {
				return nil, errOpenAIWSSessionPreempted
			}
			canonicalModel := canonicalOpenAIAccountSchedulingModel(account, ingressSessionOriginalModel)
			s.handleOpenAIWSDialTransientFailure(ctx, account, canonicalModel, acquireErr)
			dialStatus, dialClass, dialCloseStatus, dialCloseReason, dialRespServer, dialRespVia, dialRespCFRay, dialRespReqID := summarizeOpenAIWSDialError(acquireErr)
			logOpenAIWSModeInfo(
				"ingress_ws_upstream_acquire_fail account_id=%d turn=%d reason=%s dial_status=%d dial_class=%s dial_close_status=%s dial_close_reason=%s dial_resp_server=%s dial_resp_via=%s dial_resp_cf_ray=%s dial_resp_x_request_id=%s cause=%s preferred_conn_id=%s force_preferred_conn=%v ws_host=%s ws_path=%s proxy_enabled=%v",
				account.ID,
				turn,
				normalizeOpenAIWSLogValue(classifyOpenAIWSAcquireError(acquireErr)),
				dialStatus,
				dialClass,
				dialCloseStatus,
				truncateOpenAIWSLogValue(dialCloseReason, openAIWSHeaderValueMaxLen),
				dialRespServer,
				dialRespVia,
				dialRespCFRay,
				dialRespReqID,
				truncateOpenAIWSLogValue(acquireErr.Error(), openAIWSLogValueMaxLen),
				truncateOpenAIWSLogValue(preferred, openAIWSIDValueMaxLen),
				forcePreferredConn,
				wsHost,
				wsPath,
				account.ProxyID != nil && account.Proxy != nil,
			)
			var dialErr *openAIWSDialError
			if errors.As(acquireErr, &dialErr) && dialErr != nil && dialErr.StatusCode == http.StatusTooManyRequests {
				s.persistOpenAIWSRateLimitSignal(ctx, account, dialErr.ResponseHeaders, nil, "rate_limit_exceeded", "rate_limit_error", strings.TrimSpace(acquireErr.Error()), canonicalModel)
				return nil, s.newOpenAIWSRateLimitFailoverError(account, dialErr.ResponseHeaders, nil, acquireErr.Error())
			}
			if errors.Is(acquireErr, errOpenAIWSPreferredConnUnavailable) {
				return nil, NewOpenAIWSClientCloseError(
					coderws.StatusPolicyViolation,
					"upstream continuation connection is unavailable; please restart the conversation",
					acquireErr,
				)
			}
			if errors.Is(acquireErr, context.DeadlineExceeded) || errors.Is(acquireErr, errOpenAIWSConnQueueFull) {
				return nil, NewOpenAIWSClientCloseError(
					coderws.StatusTryAgainLater,
					"upstream websocket is busy, please retry later",
					acquireErr,
				)
			}
			return nil, acquireErr
		}
		connID := strings.TrimSpace(lease.ConnID())
		// Header construction is intentionally observed only after Acquire has
		// completed successfully. This excludes pool reuse, failed dials, and
		// background prewarm while still capturing a logical-key replacement
		// that required a fresh compatible upstream socket.
		s.recordFingerprintObservationAfterOpenAIWSHandshake(c, account, lease, lease.FingerprintObservationHeaders())
		logOpenAIWSModeInfo(
			"ingress_ws_upstream_connected account_id=%d turn=%d conn_id=%s conn_reused=%v conn_idle_ms=%d conn_age_ms=%d upstream_pings=%d conn_pick_ms=%d queue_wait_ms=%d preferred_conn_id=%s",
			account.ID,
			turn,
			truncateOpenAIWSLogValue(connID, openAIWSIDValueMaxLen),
			lease.Reused(),
			lease.IdleBefore().Milliseconds(),
			lease.AgeBefore().Milliseconds(),
			lease.UpstreamPingCount(),
			lease.ConnPickDuration().Milliseconds(),
			lease.QueueWaitDuration().Milliseconds(),
			truncateOpenAIWSLogValue(preferred, openAIWSIDValueMaxLen),
		)
		return lease, nil
	}

	var rejectedFieldRetryState *openAIResponsesRejectedFieldRetryState
	var telemetry *codexTelemetryWSTurn
	var lineageBound bool
	defer func() { telemetry.finish(false) }()
	sendAndRelay := func(turn int, lease *openAIWSConnLease, payload []byte, payloadBytes int, originalModel string, imageBillingModel string, imageSizeTier string, imageInputSize string, requestedReasoningEffort *string, serviceTierPolicy *FingerprintServiceTierPolicy, allowPrevResponseRecovery bool) (*OpenAIForwardResult, error) {
		telemetry = nil
		lineageBound = false
		responseModelObserver := &upstreamResponseModelObserver{}
		if lease == nil {
			return nil, errors.New("upstream websocket lease is nil")
		}
		turnReadCtx := nativeControl.begin(ctx, lease)
		defer nativeControl.detach()
		turnStart := time.Now()
		compactionDelivery := openAICodexWSCompactionDeliveryForPlan(account, pinnedIdentityPlan)
		turnStateIdentityDigest := OpenAICodexTurnStateIdentityDigest(pinnedIdentityPlan)
		handshakeHeadersForTurn := lease.HandshakeHeaders()
		if !lease.HandshakeTurnStateCompatible(turnStateIdentityDigest) {
			handshakeHeadersForTurn.Del(openAIWSTurnStateHeader)
		}
		wroteDownstream := false
		turnStateCommitted := false
		commitTurnState := func() {
			if turnStateCommitted {
				return
			}
			handshakeTurnState := strings.TrimSpace(handshakeHeadersForTurn.Get(openAIWSTurnStateHeader))
			commitIdentityDigest := OpenAICodexTurnStateIdentityDigest(pinnedIdentityPlan)
			if handshakeTurnState != "" && !lease.CommitHandshakeTurnStateIdentity(commitIdentityDigest) {
				handshakeTurnState = ""
			}
			turnState = handshakeTurnState
			updatedHeaders := cloneHeader(baseAcquireReq.Headers)
			if updatedHeaders == nil {
				updatedHeaders = make(http.Header)
			}
			relayOpenAICodexTurnStateHeader(updatedHeaders, handshakeHeadersForTurn)
			baseAcquireReq.Headers = updatedHeaders
			if stateStore != nil && sessionHash != "" {
				if handshakeTurnState == "" {
					stateStore.DeleteSessionTurnState(groupID, sessionHash)
				} else {
					stateStore.BindSessionTurnState(groupID, sessionHash, handshakeTurnState, s.openAIWSSessionStickyTTL())
				}
			}
			if handshakeTurnState != "" {
				s.noteOpenAICodexTurnStateProvenanceForPlan(c, account, handshakeTurnState, pinnedIdentityPlan)
			}
			turnStateCommitted = true
		}
		if account.UsesOpenAICodexProtocol() {
			// Retries, replay repair, and continuation recovery may mutate the
			// request after its initial projection. Re-run the complete pure
			// projector (including the provenance guard) with the same frozen plan
			// at the final physical-send boundary.
			projected, projectErr := s.projectOpenAIOAuthWSFrame(c, account, pinnedIdentityPlan, payload)
			if projectErr != nil {
				return nil, wrapOpenAIWSIngressTurnError("write_upstream_metadata", projectErr, false)
			}
			payload = projected
			stamped, stampErr := stampOpenAICodexWSStreamRequestStart(payload, time.Now())
			if stampErr != nil {
				return nil, wrapOpenAIWSIngressTurnError("write_upstream_metadata", stampErr, false)
			}
			payload = stamped
			payloadBytes = len(stamped)
		} else if account.IsOpenAIApiKey() {
			updated, defaultErr := applyDefaultCodexInstructionsWSBody(payload)
			if defaultErr != nil {
				return nil, wrapOpenAIWSIngressTurnError("write_upstream_instructions", defaultErr, false)
			}
			payload = updated
			payloadBytes = len(updated)
		}
		// Keep the source-guarded payload for a permitted protocol repair retry.
		guardedRetryPayload := append([]byte(nil), payload...)
		var daybreakDecision string
		var daybreakErr error
		daybreakContext := withOpenAIDaybreakInboundModel(ctx, originalModel)
		payload, daybreakDecision, daybreakErr = s.applyOpenAIDaybreakForPlanWithContext(daybreakContext, c, account, pinnedIdentityPlan, payload)
		if daybreakErr != nil {
			return nil, wrapOpenAIWSIngressTurnError("write_upstream_daybreak", daybreakErr, false)
		}
		invalidEncryptedTracker := &openAIWSInvalidEncryptedTurnTracker{
			svc:         s,
			groupID:     groupID,
			sessionHash: sessionHash,
			apiKeyID:    apiKeyID,
			accountID:   account.ID,
			turn:        turn,
			logKey:      "ingress_ws_invalid_encrypted_lineage_mark",
			payload:     payload,
		}
		defer invalidEncryptedTracker.flush()
		upstreamPayload := payload
		if account.UsesOpenAICodexProtocol() {
			// 与 HTTP 路径 applyCodexOAuthTransform 对齐：codex 后端只收列表形式的 input，
			// 字符串会被以 "Input must be a list" 拒绝。只改发往原生上游 WS 的副本，
			// 会话内保存的客户端载荷（跨轮前缀比对、http_bridge 路径）保持原样。
			listPayload, converted, inputErr := normalizeOpenAIWSCodexStringInput(payload)
			if inputErr != nil {
				return nil, wrapOpenAIWSIngressTurnError("normalize_input", inputErr, false)
			}
			if converted {
				upstreamPayload = listPayload
			}
		}
		payloadBytes = len(upstreamPayload)
		CaptureFinalOpenAIReasoningEffort(ctx, upstreamPayload)
		responseEvidence := beginOpenAIResponseEvidence(c, gjson.GetBytes(payload, "model").String())
		observeOpenAIResponseEvidenceHeaders(responseEvidence, lease.ClaimResponseEvidenceHeaders(), "connection")
		timezoneState, _ := RequestTimezoneStateFromContext(c)
		recordFrameObservation := s.freezeFingerprintObservationWSFrameWithTierPolicy(c, account, timezoneState, upstreamPayload, lease.FingerprintObservationHeaders(), openAIWSObservationFramePlan(account, &pinnedIdentityPlan), serviceTierPolicy, daybreakDecision)
		recordOpenAICodexGuardianSourceThread(pinnedIdentityPlan, nil, payload)
		telemetry = s.beginCodexTelemetryWS(withCodexTelemetryGatewayContext(ctx, c, account, fmt.Sprintf("ws:%d", turn), &pinnedIdentityPlan), account, lease.FingerprintObservationHeaders(), baseAcquireReq.Headers, upstreamPayload)
		telemetryWriteStarted := time.Now()
		telemetryWriteErr := lease.WriteJSONWithContextTimeout(turnReadCtx, json.RawMessage(upstreamPayload), s.openAIWSWriteTimeout())
		telemetry.sent(telemetryWriteStarted, time.Now(), telemetryWriteErr)
		if err := telemetryWriteErr; err != nil {
			telemetry.writeFailed()
			return nil, wrapOpenAIWSIngressTurnError(
				"write_upstream",
				fmt.Errorf("write upstream websocket request: %w", err),
				false,
			)
		}
		recordFrameObservation()
		if debugEnabled {
			logOpenAIWSModeDebug(
				"ingress_ws_turn_request_sent account_id=%d turn=%d conn_id=%s payload_bytes=%d",
				account.ID,
				turn,
				truncateOpenAIWSLogValue(lease.ConnID(), openAIWSIDValueMaxLen),
				payloadBytes,
			)
		}

		responseID := ""
		usage := OpenAIUsage{}
		imageCounter := newOpenAIImageOutputCounter()
		var firstTokenMs *int
		reqStream := openAIWSPayloadBoolFromRaw(payload, "stream", true)
		turnPreviousResponseID := openAIWSPayloadStringFromRaw(payload, "previous_response_id")
		turnPreviousResponseIDKind := ClassifyOpenAIPreviousResponseIDKind(turnPreviousResponseID)
		turnPromptCacheKey := openAIWSPayloadStringFromRaw(payload, "prompt_cache_key")
		turnStoreDisabled := s.isOpenAIWSStoreDisabledInRequestRaw(payload, account)
		eventCount := 0
		tokenEventCount := 0
		terminalEventCount := 0
		replayCollector := &openAIWSToolCallReplayCollector{}
		firstEventType := ""
		lastEventType := ""
		needModelReplace := false
		clientDisconnected := false
		var terminalResult *OpenAIForwardResult
		mappedModel := ""
		var mappedModelBytes []byte
		if originalModel != "" {
			mappedModel = strings.TrimSpace(gjson.GetBytes(payload, "model").String())
			if mappedModel == "" {
				mappedModel = normalizeOpenAIModelForUpstream(account, account.GetMappedModel(originalModel))
			}
			needModelReplace = mappedModel != "" && mappedModel != originalModel
			if needModelReplace {
				mappedModelBytes = []byte(mappedModel)
			}
		}
		for {
			telemetryReadStarted := time.Now()
			upstreamMessage, readErr := lease.ReadMessageWithContextTimeout(turnReadCtx, s.openAIWSReadTimeout())
			telemetry.observeRead(upstreamMessage, "", telemetryReadStarted, time.Now(), readErr)
			if readErr != nil {
				nativeControl.retireLease(lease)
				if terminalResult != nil {
					return terminalResult, nil
				}
				return nil, wrapOpenAIWSIngressTurnError(
					"read_upstream",
					fmt.Errorf("read upstream websocket event: %w", readErr),
					wroteDownstream,
				)
			}
			if normalized, changed := normalizeCompletedImageGenerationStatus(upstreamMessage); changed {
				upstreamMessage = normalized
			}

			eventType, eventResponseID, _ := parseOpenAIWSEventEnvelope(upstreamMessage)
			if eventType == "response.interrupt.accepted" || eventType == "response.interrupt.failed" {
				nativeControl.observeAck(upstreamMessage)
				if !clientDisconnected {
					if err := writeClientMessage(upstreamMessage); err != nil {
						clientDisconnected = true
						nativeControl.readerStopped(err)
					}
				}
				if terminalResult != nil && nativeControl.finishReady() {
					return terminalResult, nil
				}
				continue
			}
			if terminalResult != nil {
				// Only the interrupt handshake remains. Never settle or mutate the
				// completed response twice while waiting for a late acknowledgement.
				continue
			}
			if eventResponseID != "" {
				nativeControl.observeCreated(eventResponseID)
			}
			observeOpenAIResponseEvidenceEvent(responseEvidence, upstreamMessage)
			responseModelObserver.ObserveOpenAI(upstreamMessage, eventType)
			if responseID == "" && eventResponseID != "" {
				responseID = eventResponseID
			}
			if eventType != "" {
				eventCount++
				if firstEventType == "" {
					firstEventType = eventType
				}
				lastEventType = eventType
			}
			if openAIWSMessageShouldParseUsage(eventType, upstreamMessage) {
				parseOpenAIWSResponseUsageFromCompletedEvent(upstreamMessage, &usage)
			}
			cyberRejected := (eventType == "error" || eventType == "response.failed") &&
				markOpenAICyberPolicyEvent(c, upstreamMessage, http.StatusOK, &usage)
			if !cyberRejected && (eventType == "error" || eventType == "response.failed" || eventType == "response.incomplete" || IsOpenAIRefusalStreamEvent(eventType, upstreamMessage)) {
				MarkOpenAIUpstreamSafetyEvent(c, http.StatusOK, upstreamMessage, "")
			}
			cyberMessageDelivered := false
			if cyberRejected {
				// Retire this connection even when the rejection is a well-formed terminal.
				// The original error is delivered below before ending the client session.
				if eventType == "error" {
					if err := writeClientMessage(upstreamMessage); err == nil {
						wroteDownstream = true
						markOpenAIWSClientVisibleFailure(c, eventType, upstreamMessage)
					} else {
						clientDisconnected = true
					}
					cyberMessageDelivered = true
					terminal := drainOpenAIWSCyberPolicyTurn(responseID, func(timeout time.Duration) ([]byte, error) {
						return lease.ReadMessageWithContextTimeout(ctx, timeout)
					}, func(message []byte) {
						parseOpenAIWSResponseUsageFromCompletedEvent(message, &usage)
						kind, id, _ := parseOpenAIWSEventEnvelope(message)
						responseModelObserver.ObserveOpenAI(message, kind)
						if responseID == "" {
							responseID = id
						}
						if !isOpenAIWSTerminalEvent(kind) {
							imageCounter.AddSSEData(message)
						}
					})
					if terminal != nil {
						upstreamMessage = terminal
						eventType, _, _ = parseOpenAIWSEventEnvelope(terminal)
						cyberMessageDelivered = false
					}
				}
				nativeControl.retireLease(lease)
				refreshOpenAIWSCyberPolicyUsage(c, usage)
			}
			terminateOnRelayedError := false
			if eventType == "error" && !cyberRejected {
				s.handleOpenAIWSErrorEventTransientFailure(ctx, account, mappedModel, lease.HandshakeHeaders(), upstreamMessage)
				errCodeRaw, errTypeRaw, errMsgRaw := parseOpenAIWSErrorEventFields(upstreamMessage)
				statusCode := openAIWSRejectedFieldRetryHTTPStatus(upstreamMessage)
				if !wroteDownstream && statusCode == http.StatusBadRequest && rejectedFieldRetryState != nil {
					retryBody, retryReason, changed, retryErr := normalizeOpenAIResponsesRejectedFieldRetryBody(
						statusCode,
						guardedRetryPayload,
						upstreamMessage,
					)
					if retryErr != nil {
						return nil, fmt.Errorf("normalize websocket rejected field retry: %w", retryErr)
					}
					if changed && rejectedFieldRetryState.Allow(retryBody) {
						logOpenAIWSModeInfo(
							"ingress_ws_rejected_field_retry account_id=%d turn=%d conn_id=%s reason=%s",
							account.ID,
							turn,
							truncateOpenAIWSLogValue(lease.ConnID(), openAIWSIDValueMaxLen),
							truncateOpenAIWSLogValue(retryReason, openAIWSLogValueMaxLen),
						)
						return nil, &openAIWSRejectedFieldRetryError{
							body:   append([]byte(nil), retryBody...),
							reason: retryReason,
						}
					}
				}
				s.persistOpenAIWSRateLimitSignal(ctx, account, lease.HandshakeHeaders(), upstreamMessage, errCodeRaw, errTypeRaw, errMsgRaw, mappedModel)
				fallbackReason, _ := classifyOpenAIWSErrorEventFromRaw(errCodeRaw, errTypeRaw, errMsgRaw)
				if fallbackReason == openAIWSFallbackReasonInvalidEncryptedContent {
					invalidEncryptedTracker.record(errMsgRaw)
				}
				errCode, errType, errMessage := summarizeOpenAIWSErrorEventFieldsFromRaw(errCodeRaw, errTypeRaw, errMsgRaw)
				recoverablePrevNotFound := fallbackReason == openAIWSIngressStagePreviousResponseNotFound &&
					allowPrevResponseRecovery &&
					turnPreviousResponseID != "" &&
					!wroteDownstream
				if recoverablePrevNotFound {
					// 可恢复场景使用非 error 关键字日志，避免被 LegacyPrintf 误判为 ERROR 级别。
					logOpenAIWSModeInfo(
						"ingress_ws_prev_response_recoverable account_id=%d turn=%d conn_id=%s idx=%d reason=%s code=%s type=%s message=%s previous_response_id=%s previous_response_id_kind=%s response_id=%s store_disabled=%v has_prompt_cache_key=%v",
						account.ID,
						turn,
						truncateOpenAIWSLogValue(lease.ConnID(), openAIWSIDValueMaxLen),
						eventCount,
						truncateOpenAIWSLogValue(fallbackReason, openAIWSLogValueMaxLen),
						errCode,
						errType,
						errMessage,
						truncateOpenAIWSLogValue(turnPreviousResponseID, openAIWSIDValueMaxLen),
						normalizeOpenAIWSLogValue(turnPreviousResponseIDKind),
						truncateOpenAIWSLogValue(responseID, openAIWSIDValueMaxLen),
						turnStoreDisabled,
						turnPromptCacheKey != "",
					)
				} else {
					logOpenAIWSModeInfo(
						"ingress_ws_error_event account_id=%d turn=%d conn_id=%s idx=%d fallback_reason=%s err_code=%s err_type=%s err_message=%s previous_response_id=%s previous_response_id_kind=%s response_id=%s store_disabled=%v has_prompt_cache_key=%v",
						account.ID,
						turn,
						truncateOpenAIWSLogValue(lease.ConnID(), openAIWSIDValueMaxLen),
						eventCount,
						truncateOpenAIWSLogValue(fallbackReason, openAIWSLogValueMaxLen),
						errCode,
						errType,
						errMessage,
						truncateOpenAIWSLogValue(turnPreviousResponseID, openAIWSIDValueMaxLen),
						normalizeOpenAIWSLogValue(turnPreviousResponseIDKind),
						truncateOpenAIWSLogValue(responseID, openAIWSIDValueMaxLen),
						turnStoreDisabled,
						turnPromptCacheKey != "",
					)
				}
				// previous_response_not_found 在 ingress 模式支持单次恢复重试：
				// 不把该 error 直接下发客户端，而是由上层去掉 previous_response_id 后重放当前 turn。
				if recoverablePrevNotFound {
					nativeControl.retireLease(lease)
					errMsg := strings.TrimSpace(errMsgRaw)
					if errMsg == "" {
						errMsg = "previous response not found"
					}
					return nil, wrapOpenAIWSIngressTurnError(
						openAIWSIngressStagePreviousResponseNotFound,
						errors.New(errMsg),
						false,
					)
				}
				if !wroteDownstream && isOpenAIWSRateLimitError(errCodeRaw, errTypeRaw, errMsgRaw) {
					nativeControl.retireLease(lease)
					return nil, s.newOpenAIWSSemanticRateLimitFailoverError(account, lease.HandshakeHeaders(), upstreamMessage, errMsgRaw)
				}
				// Upstreams often return a bare previous_response_not_found error event
				// and keep the socket open without a subsequent response.failed. End the
				// turn right after relaying the error so slots release and the client can
				// immediately retry with full input on the same socket.
				if fallbackReason == openAIWSIngressStagePreviousResponseNotFound {
					terminateOnRelayedError = true
				}
			} else if eventType == "response.failed" && !invalidEncryptedTracker.markedTargeted {
				failedCode, failedType, failedMsg := parseOpenAIWSResponseFailedErrorFields(upstreamMessage)
				if reason, _ := classifyOpenAIWSErrorEventFromRaw(failedCode, failedType, failedMsg); reason == openAIWSFallbackReasonInvalidEncryptedContent {
					invalidEncryptedTracker.record(failedMsg)
				}
			}
			isTokenEvent := isOpenAIWSTokenEvent(eventType)
			if isTokenEvent {
				tokenEventCount++
			}
			isTerminalEvent := isOpenAIWSTerminalEvent(eventType) || cyberRejected
			if isTerminalEvent {
				// The client may close immediately after receiving this frame. Its
				// reader must already know this response reached a real terminal.
				nativeControl.receivedTerminal()
				terminalEventCount++
			}
			if firstTokenMs == nil && isTokenEvent {
				ms := int(time.Since(turnStart).Milliseconds())
				firstTokenMs = &ms
			}
			imageCounter.AddSSEData(upstreamMessage)

			if !clientDisconnected && !cyberMessageDelivered {
				if needModelReplace && len(mappedModelBytes) > 0 && openAIWSEventMayContainModel(eventType) && bytes.Contains(upstreamMessage, mappedModelBytes) {
					upstreamMessage = replaceOpenAIWSMessageModel(upstreamMessage, mappedModel, originalModel)
				}
				if openAIWSEventMayContainToolCalls(eventType) && openAIWSMessageLikelyContainsToolCalls(upstreamMessage) {
					if corrected, changed := s.toolCorrector.CorrectToolCallsInSSEBytes(upstreamMessage); changed {
						upstreamMessage = corrected
					}
				}
				replayCollector.AddEvent(eventType, upstreamMessage)
				// 客户端写出副本改写容量降载码：Codex 对 error/response.failed 中的
				// server_is_overloaded / slow_down 判致命并终止会话，改写后走客户端
				// 内置退避重试。HTTP/SSE（openai_gateway_response_handling.go）与
				// http_bridge（openai_ws_http_bridge.go）两条路径早已这么做，
				// ctx_pool 的 ingress 直写路径是唯一漏掉的一条 —— 同一个上游降载
				// 事件在这里会让会话就地终止，切到 http_bridge 却能正常退避重试。
				//
				// 必须写进独立变量而不是原地改 upstreamMessage：下面的
				// markOpenAIWSClientVisibleFailure 与 handleOpenAIWSTerminalTransientFailure
				// 仍要按未改写的原始 payload 判定账号状态，这正是
				// sanitizeOpenAICapacityShedErrorCodeForClient 注释里写明的前提。
				clientMessage := upstreamMessage
				if eventType == "error" || eventType == "response.failed" {
					if rewritten, changed := sanitizeOpenAICapacityShedErrorCodeForClient(clientMessage); changed {
						clientMessage = rewritten
					}
					if stripped, ok := stripOpenAISafetyReviewDetailsForClient(clientMessage); ok {
						clientMessage = stripped
					}
				}
				// A new socket can continue immediately after this frame, before
				// AfterTurn finishes. Only publish successful upstream responses here.
				if (eventType == "response.completed" || eventType == "response.done") && !cyberRejected && !nativeControl.mustRetire() {
					bindResponseLineage(responseID, lease.ConnID())
					lineageBound = true
				}
				if err := writeClientMessage(clientMessage); err != nil {
					telemetry.markDelivery(false)
					if isOpenAIWSClientDisconnectError(err) || cyberRejected {
						clientDisconnected = true
						closeStatus, closeReason := summarizeOpenAIWSReadCloseError(err)
						logOpenAIWSModeInfo(
							"ingress_ws_client_disconnected_drain account_id=%d turn=%d conn_id=%s close_status=%s close_reason=%s",
							account.ID,
							turn,
							truncateOpenAIWSLogValue(lease.ConnID(), openAIWSIDValueMaxLen),
							closeStatus,
							truncateOpenAIWSLogValue(closeReason, openAIWSHeaderValueMaxLen),
						)
					} else {
						return nil, wrapOpenAIWSIngressTurnError(
							"write_client",
							fmt.Errorf("write client websocket event: %w", err),
							wroteDownstream,
						)
					}
				} else {
					wroteDownstream = true
					if isTerminalEvent {
						telemetry.markDelivery(true)
					}
					observeOpenAICodexWSCompactionDelivery(compactionDelivery, upstreamMessage)
					if isTerminalEvent && s.commitOpenAICodexWSCompactionAfterDelivery(
						ctx,
						c,
						account,
						&pinnedIdentityPlan,
						compactionDelivery,
						extractOpenAICodexTurnState(handshakeHeadersForTurn),
					) {
						pinnedIdentity = pinnedIdentityPlan.TurnIdentity
						pinnedIdentityEnabled = pinnedIdentityPlan.TurnIdentityEnabled
					}
					commitTurnState()
					markOpenAIWSClientVisibleFailure(c, eventType, upstreamMessage)
				}
			}
			if isTerminalEvent || terminateOnRelayedError {
				terminalEvent := "error"
				if isTerminalEvent {
					terminalEvent = s.handleOpenAIWSTerminalTransientFailure(ctx, account, mappedModel, lease.HandshakeHeaders(), upstreamMessage)
				}
				if cyberRejected {
					terminalEvent = "response.failed"
				}
				// 客户端已断连时，上游连接的 session 状态不可信，标记 broken 避免回池复用。
				if clientDisconnected {
					nativeControl.retireLease(lease)
				}
				firstTokenMsValue := -1
				if firstTokenMs != nil {
					firstTokenMsValue = *firstTokenMs
				}
				if debugEnabled {
					logOpenAIWSModeDebug(
						"ingress_ws_turn_completed account_id=%d turn=%d conn_id=%s response_id=%s duration_ms=%d events=%d token_events=%d terminal_events=%d first_event=%s last_event=%s first_token_ms=%d client_disconnected=%v",
						account.ID,
						turn,
						truncateOpenAIWSLogValue(lease.ConnID(), openAIWSIDValueMaxLen),
						truncateOpenAIWSLogValue(responseID, openAIWSIDValueMaxLen),
						time.Since(turnStart).Milliseconds(),
						eventCount,
						tokenEventCount,
						terminalEventCount,
						truncateOpenAIWSLogValue(firstEventType, openAIWSLogValueMaxLen),
						truncateOpenAIWSLogValue(lastEventType, openAIWSLogValueMaxLen),
						firstTokenMsValue,
						clientDisconnected,
					)
				}
				imageCount := imageCounter.Count()
				result := &OpenAIForwardResult{
					RequestID:                     responseID,
					Usage:                         usage,
					Model:                         originalModel,
					UpstreamModel:                 mappedModel,
					UpstreamResponseModel:         responseModelObserver.Model(),
					UpstreamResponseModelConflict: responseModelObserver.Conflict(),
					UpstreamResponseServiceTier:   responseModelObserver.ServiceTier(),
					ServiceTier:                   resolvedOpenAIUpstreamServiceTierFromObserver(responseModelObserver, extractOpenAIServiceTierFromBody(payload)),
					ReasoningEffort:               ApplyThinkingEnabledFallback(effectiveOpenAIEffortForBody(ctx, payload, mappedModel, originalModel), payload, mappedModel),
					RequestedReasoningEffort:      requestedReasoningEffort,
					Stream:                        reqStream,
					OpenAIWSMode:                  true,
					UpstreamTerminalEvent:         terminalEvent,
					ResponseHeaders:               lease.HandshakeHeaders(),
					Duration:                      time.Since(turnStart),
					FirstTokenMs:                  firstTokenMs,
				}
				if isTerminalEvent {
					replayInput := replayCollector.Items()
					if account.IsOpenAIOAuthLike() && lease.initializedWithoutWebSearch() {
						// Keep complete output while search activation can require a new socket.
						replayInput = replayCollector.AllItems()
					}
					result.wsReplayOutputsComplete = len(replayCollector.AllItems()) == len(replayInput)
					if len(replayInput) > 0 {
						result.wsReplayInput = replayInput
						result.wsReplayInputExists = true
					}
				}
				if (eventType == "response.completed" || eventType == "response.done") && !clientDisconnected {
					output := gjson.GetBytes(upstreamMessage, "response.output")
					if output.IsArray() {
						result.wsAccountFailoverReplayComplete = true
						for _, item := range output.Array() {
							result.wsAccountFailoverReplayInput = append(result.wsAccountFailoverReplayInput, json.RawMessage(item.Raw))
						}
					}
				}
				if imageCount > 0 {
					result.ImageCount = imageCount
					result.ImageSize = imageSizeTier
					result.ImageInputSize = imageInputSize
					result.ImageOutputSizes = imageCounter.Sizes()
					result.BillingModel = imageBillingModel
				}
				telemetry.finish(false)
				terminalResult = result
				if nativeControl.terminal() {
					return result, nil
				}
			}
		}
	}

	currentPayload := firstPayload.payloadRaw
	// Admission hooks must see client model candidates before upstream mapping.
	currentClientPayload := firstPayload.rawForHash
	currentAccountIdentitySource := firstPayload.accountFailoverSourceRaw
	currentFrameCapture, _ := OpenAIOAuthIdentityCaptureFromContext(c)
	currentOriginalModel := firstPayload.originalModel
	currentImageBillingModel := firstPayload.imageBillingModel
	currentImageSizeTier := firstPayload.imageSizeTier
	currentImageInputSize := firstPayload.imageInputSize
	currentPayloadBytes := firstPayload.payloadBytes
	var comparableCache openAIWSComparableCache
	setCurrentPayload := func(payload []byte) {
		currentPayload = payload
		currentPayloadBytes = len(payload)
		comparableCache.invalidate()
	}
	currentRequestedReasoningEffort := firstPayload.requestedReasoningEffort
	currentServiceTierPolicy := firstPayload.serviceTierPolicy
	isStrictAffinityTurn := func(payload []byte) bool {
		if !storeDisabled {
			return false
		}
		return strings.TrimSpace(openAIWSPayloadStringFromRaw(payload, "previous_response_id")) != ""
	}
	var sessionLease *openAIWSConnLease
	sessionConnID := ""
	pinnedSessionConnID := ""
	unpinSessionConn := func(connID string) {
		connID = strings.TrimSpace(connID)
		if connID == "" || pinnedSessionConnID != connID {
			return
		}
		pool.UnpinConn(account.ID, connID)
		pinnedSessionConnID = ""
	}
	pinSessionConn := func(connID string) {
		if !storeDisabled {
			return
		}
		connID = strings.TrimSpace(connID)
		if connID == "" || pinnedSessionConnID == connID {
			return
		}
		if pinnedSessionConnID != "" {
			pool.UnpinConn(account.ID, pinnedSessionConnID)
			pinnedSessionConnID = ""
		}
		if pool.PinConn(account.ID, connID) {
			pinnedSessionConnID = connID
		}
	}
	// lastTurnClean 标记最后一轮 sendAndRelay 是否正常完成（收到终端事件且客户端未断连）。
	// 所有异常路径（读写错误、error 事件、客户端断连）已在各自分支或上层（L3403）中 MarkBroken，
	// 因此 releaseSessionLease 中只需在非正常结束时 MarkBroken。
	lastTurnClean := false
	releaseSessionLease := func() {
		nativeControl.detach()
		if sessionLease == nil {
			return
		}
		if !lastTurnClean || nativeControl.mustRetire() {
			sessionLease.MarkBroken()
		}
		unpinSessionConn(sessionConnID)
		sessionLease.Release()
		if debugEnabled {
			logOpenAIWSModeDebug(
				"ingress_ws_upstream_released account_id=%d conn_id=%s",
				account.ID,
				truncateOpenAIWSLogValue(sessionConnID, openAIWSIDValueMaxLen),
			)
		}
	}
	defer releaseSessionLease()

	turn := 1
	var accountFailoverReplay openAIWSAccountFailoverReplay
	accountFailoverPreparedTurn := 0
	// Includes later-turn handshake failures as well as semantic rate limits.
	// No later turn may escape as a bare failover and cause first-frame replay.
	defer func() {
		var failover *UpstreamFailoverError
		if turn <= 1 || !errors.As(returnErr, &failover) {
			return
		}
		if _, wrapped := OpenAIWSCurrentTurnRetryPayload(returnErr); wrapped {
			return
		}
		if accountFailoverPreparedTurn != turn {
			returnErr = newOpenAIWSCurrentTurnFailoverError(returnErr, nil, currentFrameCapture)
			return
		}
		returnErr = accountFailoverReplay.Failover(returnErr, currentFrameCapture)
	}()
	rejectedFieldRetryState = newOpenAIResponsesRejectedFieldRetryState(currentPayload)
	turnRetry := 0
	turnPrevRecoveryTried := false
	lastTurnFinishedAt := time.Time{}
	lastTurnResponseID := ""
	lastTurnWindowID := ""
	lastTurnPayload := []byte(nil)
	var lastTurnStrictState *openAIWSIngressPreviousTurnStrictState
	lastTurnReplayInput := []json.RawMessage(nil)
	lastTurnReplayInputExists := false
	lastTurnReplayInputComplete := false
	currentTurnReplayInput := []json.RawMessage(nil)
	currentTurnReplayInputExists := false
	timezoneReplay := newOpenAIWSTimezoneReplayLedger()
	resetTurnHistory := func() {
		timezoneReplay.Trim()
		lastTurnResponseID = ""
		lastTurnPayload = nil
		lastTurnStrictState = nil
		lastTurnReplayInput = nil
		lastTurnReplayInputExists = false
		lastTurnReplayInputComplete = false
	}
	setProjectedReplayInput := func(payload []byte, items []json.RawMessage, exists bool) ([]byte, error) {
		if !exists {
			return payload, nil
		}
		state, _ := RequestTimezoneStateFromContext(c)
		projected, replayState, ok := timezoneReplay.ProjectReplay(payload, items, openAIWSTimezoneTarget(state), state)
		if !ok {
			return nil, errors.New("project websocket replay timezone")
		}
		updated, err := setOpenAIWSPayloadInputSequence(payload, projected, true)
		if err == nil {
			SetRequestTimezoneState(c, replayState)
		}
		return updated, err
	}
	skipBeforeTurn := false
	hasCurrentOrReplayFunctionCallOutput := func(payload []byte) bool {
		if openAIWSRawPayloadHasToolCallOutput(payload) {
			return true
		}
		return currentTurnReplayInputExists && openAIWSRawItemsHasFunctionCallOutput(currentTurnReplayInput)
	}
	resetSessionLease := func(markBroken bool) {
		nativeControl.detach()
		if sessionLease == nil {
			return
		}
		if markBroken {
			sessionLease.MarkBroken()
		}
		releaseSessionLease()
		sessionLease = nil
		sessionConnID = ""
		preferredConnID = ""
	}
	recoverIngressPrevResponseNotFound := func(relayErr error, turn int, connID string, replayInputComplete bool) bool {
		if !isOpenAIWSIngressPreviousResponseNotFound(relayErr) {
			return false
		}
		if turnPrevRecoveryTried || !s.openAIWSIngressPreviousResponseRecoveryEnabled() || !replayInputComplete {
			return false
		}
		// 携带 function_call_output 的请求不能丢弃 previous_response_id：
		// 上游 API 需要 response chain 来匹配 tool_result 与之前的 tool_use，
		// 丢弃后会导致 "No tool call found for function call output" 400 错误。
		if hasCurrentOrReplayFunctionCallOutput(currentPayload) {
			return false
		}
		if isStrictAffinityTurn(currentPayload) {
			// Layer 2：严格亲和链路命中 previous_response_not_found 时，降级为“去掉 previous_response_id 后重放一次”。
			// 该错误说明续链锚点已失效，继续 strict fail-close 只会直接中断本轮请求。
			logOpenAIWSModeInfo(
				"ingress_ws_prev_response_recovery_layer2 account_id=%d turn=%d conn_id=%s store_disabled_conn_mode=%s action=drop_previous_response_id_retry",
				account.ID,
				turn,
				truncateOpenAIWSLogValue(connID, openAIWSIDValueMaxLen),
				normalizeOpenAIWSLogValue(storeDisabledConnMode),
			)
		}
		turnPrevRecoveryTried = true
		updatedPayload, removed, dropErr := dropPreviousResponseIDFromRawPayload(currentPayload)
		if dropErr != nil || !removed {
			reason := "not_removed"
			if dropErr != nil {
				reason = "drop_error"
			}
			logOpenAIWSModeInfo(
				"ingress_ws_prev_response_recovery_skip account_id=%d turn=%d conn_id=%s reason=%s",
				account.ID,
				turn,
				truncateOpenAIWSLogValue(connID, openAIWSIDValueMaxLen),
				normalizeOpenAIWSLogValue(reason),
			)
			return false
		}
		updatedWithInput, setInputErr := setProjectedReplayInput(
			updatedPayload,
			currentTurnReplayInput,
			currentTurnReplayInputExists,
		)
		if setInputErr != nil {
			logOpenAIWSModeInfo(
				"ingress_ws_prev_response_recovery_skip account_id=%d turn=%d conn_id=%s reason=set_full_input_error cause=%s",
				account.ID,
				turn,
				truncateOpenAIWSLogValue(connID, openAIWSIDValueMaxLen),
				truncateOpenAIWSLogValue(setInputErr.Error(), openAIWSLogValueMaxLen),
			)
			return false
		}
		logOpenAIWSModeInfo(
			"ingress_ws_prev_response_recovery account_id=%d turn=%d conn_id=%s action=drop_previous_response_id retry=1",
			account.ID,
			turn,
			truncateOpenAIWSLogValue(connID, openAIWSIDValueMaxLen),
		)
		setCurrentPayload(updatedWithInput)
		setOpenAIRequestIntegrityRecovery(c, "previous_response_not_found")
		resetSessionLease(true)
		skipBeforeTurn = true
		return true
	}
	retryIngressTurn := func(relayErr error, turn int, connID string) bool {
		if !isOpenAIWSIngressTurnRetryable(relayErr) || turnRetry >= 1 {
			return false
		}
		if isStrictAffinityTurn(currentPayload) {
			logOpenAIWSModeInfo(
				"ingress_ws_turn_retry_skip account_id=%d turn=%d conn_id=%s reason=strict_affinity",
				account.ID,
				turn,
				truncateOpenAIWSLogValue(connID, openAIWSIDValueMaxLen),
			)
			return false
		}
		turnRetry++
		logOpenAIWSModeInfo(
			"ingress_ws_turn_retry account_id=%d turn=%d retry=%d reason=%s conn_id=%s",
			account.ID,
			turn,
			turnRetry,
			truncateOpenAIWSLogValue(openAIWSIngressTurnRetryReason(relayErr), openAIWSLogValueMaxLen),
			truncateOpenAIWSLogValue(connID, openAIWSIDValueMaxLen),
		)
		resetSessionLease(true)
		skipBeforeTurn = true
		return true
	}
	for {
		if turn > 1 && !skipBeforeTurn && hooks != nil && hooks.BeforeRequest != nil {
			if err := hooks.BeforeRequest(turn, currentClientPayload, currentOriginalModel); err != nil {
				return err
			}
		}
		if !skipBeforeTurn && hooks != nil && hooks.BeforeTurn != nil {
			if err := hooks.BeforeTurn(turn); err != nil {
				return err
			}
		}
		skipBeforeTurn = false
		boundaryPayload, contextWindowBoundary, boundaryErr := normalizeOpenAIWSContextWindowBoundary(
			currentPayload,
			lastTurnWindowID,
		)
		if boundaryErr != nil {
			return fmt.Errorf("normalize Codex websocket context-window boundary: %w", boundaryErr)
		}
		if contextWindowBoundary.Changed {
			if contextWindowBoundary.PreviousResponseIDRemoved {
				responsesLite := isOpenAIResponsesLiteWebSocketPayload(boundaryPayload)
				if compatBody, compatChanged, compatErr := normalizeOpenAIResponsesWebSocketCompatibilityBodyWithConfig(s.cfg, boundaryPayload, account, responsesLite); compatErr != nil {
					return NewOpenAIWSClientCloseError(coderws.StatusPolicyViolation, "invalid websocket request payload", compatErr)
				} else if compatChanged {
					boundaryPayload = compatBody
				}
			}
			setCurrentPayload(boundaryPayload)
			resetTurnHistory()
			logOpenAIWSModeInfo(
				"ingress_ws_context_window_changed account_id=%d turn=%d conn_id=%s action=break_previous_response_chain previous_window_id=%s current_window_id=%s previous_response_id_removed=%v",
				account.ID,
				turn,
				truncateOpenAIWSLogValue(sessionConnID, openAIWSIDValueMaxLen),
				truncateOpenAIWSLogValue(lastTurnWindowID, openAIWSIDValueMaxLen),
				truncateOpenAIWSLogValue(contextWindowBoundary.WindowID, openAIWSIDValueMaxLen),
				contextWindowBoundary.PreviousResponseIDRemoved,
			)
		}
		currentTimezoneState, _ := RequestTimezoneStateFromContext(c)
		neutralItems, neutralItemsExist, replayInputErr := timezoneReplay.Record(currentPayload, currentTimezoneState)
		// 剥离本会话或同 API Key 在目标账号上已知失效的加密项，阻断同一失效密文随历史反复触发上游拒绝。
		// 历史序列须同步剥离，否则与已剥离的当前 input 项错位，prefix 复用失配。
		invalidDigests := s.invalidEncryptedContentDigestsForAccount(groupID, sessionHash, apiKeyID, account.ID)
		if len(invalidDigests) > 0 {
			strippedPayload, strippedCount := s.stripSessionInvalidEncryptedContentLogged(
				currentPayload, invalidDigests, "ingress_ws_invalid_encrypted_lineage_strip", account.ID, turn,
			)
			if strippedCount > 0 {
				setOpenAIRequestIntegrityRecovery(c, "invalid_encrypted_content")
				setCurrentPayload(strippedPayload)
				neutralItems, _ = stripOpenAIInvalidEncryptedContentFromReplayItems(neutralItems, invalidDigests)
			}
			if lastTurnReplayInputExists {
				lastTurnReplayInput, _ = stripOpenAIInvalidEncryptedContentFromReplayItems(lastTurnReplayInput, invalidDigests)
			}
		}
		currentPreviousResponseID := openAIWSPayloadStringFromRaw(currentPayload, "previous_response_id")
		expectedPrev := strings.TrimSpace(lastTurnResponseID)
		toolSignals := ToolContinuationSignals{
			HasFunctionCallOutput: openAIWSRawPayloadHasToolCallOutput(currentPayload),
		}
		if toolSignals.HasFunctionCallOutput {
			var currentReqBody map[string]any
			if err := decodeOpenAIJSONUseNumber(currentPayload, &currentReqBody); err == nil {
				toolSignals = AnalyzeToolContinuationSignals(currentReqBody)
			}
		}
		hasFunctionCallOutput := toolSignals.HasFunctionCallOutput
		// store=false + function_call_output 场景必须有续链锚点。
		// 若客户端未传 previous_response_id，优先回填上一轮响应 ID，避免上游报 call_id 无法关联。
		if shouldInferIngressFunctionCallOutputPreviousResponseID(
			storeDisabled,
			turn,
			toolSignals,
			currentPreviousResponseID,
			expectedPrev,
		) {
			updatedPayload, setPrevErr := setPreviousResponseIDToRawPayload(currentPayload, expectedPrev)
			if setPrevErr != nil {
				logOpenAIWSModeInfo(
					"ingress_ws_function_call_output_prev_infer_skip account_id=%d turn=%d conn_id=%s reason=set_previous_response_id_error cause=%s expected_previous_response_id=%s",
					account.ID,
					turn,
					truncateOpenAIWSLogValue(sessionConnID, openAIWSIDValueMaxLen),
					truncateOpenAIWSLogValue(setPrevErr.Error(), openAIWSLogValueMaxLen),
					truncateOpenAIWSLogValue(expectedPrev, openAIWSIDValueMaxLen),
				)
			} else {
				setCurrentPayload(updatedPayload)
				currentPreviousResponseID = expectedPrev
				logOpenAIWSModeInfo(
					"ingress_ws_function_call_output_prev_infer account_id=%d turn=%d conn_id=%s action=set_previous_response_id previous_response_id=%s",
					account.ID,
					turn,
					truncateOpenAIWSLogValue(sessionConnID, openAIWSIDValueMaxLen),
					truncateOpenAIWSLogValue(expectedPrev, openAIWSIDValueMaxLen),
				)
			}
		}
		if accountFailoverPreparedTurn != turn {
			accountFailoverReplay.Prepare(currentAccountIdentitySource, currentOriginalModel, currentPreviousResponseID,
				currentTimezoneState, invalidDigests)
			accountFailoverPreparedTurn = turn
		}
		var nextReplayInput []json.RawMessage
		var nextReplayInputExists bool
		if replayInputErr == nil {
			nextReplayInput, nextReplayInputExists = buildOpenAIWSReplayInputSequenceFromItems(
				lastTurnReplayInput, lastTurnReplayInputExists, neutralItems, neutralItemsExist, currentPreviousResponseID != "")
		}
		currentTurnReplayInputComplete := replayInputErr == nil && (currentPreviousResponseID == "" ||
			(lastTurnReplayInputComplete && currentPreviousResponseID == lastTurnResponseID))
		if replayInputErr != nil {
			logOpenAIWSModeInfo(
				"ingress_ws_replay_input_skip account_id=%d turn=%d conn_id=%s reason=build_error cause=%s",
				account.ID,
				turn,
				truncateOpenAIWSLogValue(sessionConnID, openAIWSIDValueMaxLen),
				truncateOpenAIWSLogValue(replayInputErr.Error(), openAIWSLogValueMaxLen),
			)
			currentTurnReplayInput = nil
			currentTurnReplayInputExists = false
		} else {
			currentTurnReplayInput = nextReplayInput
			currentTurnReplayInputExists = nextReplayInputExists
		}
		replayHasFunctionCallOutput := currentTurnReplayInputExists &&
			openAIWSRawItemsHasFunctionCallOutput(currentTurnReplayInput)
		hasFunctionCallOutput = hasFunctionCallOutput || replayHasFunctionCallOutput
		if storeDisabled && turn > 1 && currentPreviousResponseID != "" {
			shouldKeepPreviousResponseID := false
			strictReason := ""
			var strictErr error
			if lastTurnStrictState != nil {
				shouldKeepPreviousResponseID, strictReason, strictErr = shouldKeepIngressPreviousResponseIDWithStrictState(
					lastTurnStrictState,
					currentPayload,
					lastTurnResponseID,
					hasFunctionCallOutput,
					&comparableCache,
				)
			} else {
				shouldKeepPreviousResponseID, strictReason, strictErr = shouldKeepIngressPreviousResponseID(
					lastTurnPayload,
					currentPayload,
					lastTurnResponseID,
					hasFunctionCallOutput,
				)
			}
			if strictErr != nil {
				logOpenAIWSModeInfo(
					"ingress_ws_prev_response_strict_eval account_id=%d turn=%d conn_id=%s action=keep_previous_response_id reason=%s cause=%s previous_response_id=%s expected_previous_response_id=%s has_function_call_output=%v",
					account.ID,
					turn,
					truncateOpenAIWSLogValue(sessionConnID, openAIWSIDValueMaxLen),
					normalizeOpenAIWSLogValue(strictReason),
					truncateOpenAIWSLogValue(strictErr.Error(), openAIWSLogValueMaxLen),
					truncateOpenAIWSLogValue(currentPreviousResponseID, openAIWSIDValueMaxLen),
					truncateOpenAIWSLogValue(expectedPrev, openAIWSIDValueMaxLen),
					hasFunctionCallOutput,
				)
			} else if !shouldKeepPreviousResponseID && !lastTurnReplayInputComplete {
				logOpenAIWSModeInfo(
					"ingress_ws_prev_response_strict_eval account_id=%d turn=%d conn_id=%s action=keep_previous_response_id reason=%s drop_reason=incomplete_replay_history previous_response_id=%s expected_previous_response_id=%s has_function_call_output=%v",
					account.ID,
					turn,
					truncateOpenAIWSLogValue(sessionConnID, openAIWSIDValueMaxLen),
					normalizeOpenAIWSLogValue(strictReason),
					truncateOpenAIWSLogValue(currentPreviousResponseID, openAIWSIDValueMaxLen),
					truncateOpenAIWSLogValue(expectedPrev, openAIWSIDValueMaxLen),
					hasFunctionCallOutput,
				)
			} else if !shouldKeepPreviousResponseID {
				updatedPayload, removed, dropErr := dropPreviousResponseIDFromRawPayload(currentPayload)
				if dropErr != nil || !removed {
					dropReason := "not_removed"
					if dropErr != nil {
						dropReason = "drop_error"
					}
					logOpenAIWSModeInfo(
						"ingress_ws_prev_response_strict_eval account_id=%d turn=%d conn_id=%s action=keep_previous_response_id reason=%s drop_reason=%s previous_response_id=%s expected_previous_response_id=%s has_function_call_output=%v",
						account.ID,
						turn,
						truncateOpenAIWSLogValue(sessionConnID, openAIWSIDValueMaxLen),
						normalizeOpenAIWSLogValue(strictReason),
						normalizeOpenAIWSLogValue(dropReason),
						truncateOpenAIWSLogValue(currentPreviousResponseID, openAIWSIDValueMaxLen),
						truncateOpenAIWSLogValue(expectedPrev, openAIWSIDValueMaxLen),
						hasFunctionCallOutput,
					)
				} else {
					updatedWithInput, setInputErr := setProjectedReplayInput(
						updatedPayload,
						currentTurnReplayInput,
						currentTurnReplayInputExists,
					)
					if setInputErr != nil {
						logOpenAIWSModeInfo(
							"ingress_ws_prev_response_strict_eval account_id=%d turn=%d conn_id=%s action=keep_previous_response_id reason=%s drop_reason=set_full_input_error previous_response_id=%s expected_previous_response_id=%s cause=%s has_function_call_output=%v",
							account.ID,
							turn,
							truncateOpenAIWSLogValue(sessionConnID, openAIWSIDValueMaxLen),
							normalizeOpenAIWSLogValue(strictReason),
							truncateOpenAIWSLogValue(currentPreviousResponseID, openAIWSIDValueMaxLen),
							truncateOpenAIWSLogValue(expectedPrev, openAIWSIDValueMaxLen),
							truncateOpenAIWSLogValue(setInputErr.Error(), openAIWSLogValueMaxLen),
							hasFunctionCallOutput,
						)
					} else {
						setCurrentPayload(updatedWithInput)
						setOpenAIRequestIntegrityRecovery(c, "history_replay")
						logOpenAIWSModeInfo(
							"ingress_ws_prev_response_strict_eval account_id=%d turn=%d conn_id=%s action=drop_previous_response_id_full_create reason=%s previous_response_id=%s expected_previous_response_id=%s has_function_call_output=%v",
							account.ID,
							turn,
							truncateOpenAIWSLogValue(sessionConnID, openAIWSIDValueMaxLen),
							normalizeOpenAIWSLogValue(strictReason),
							truncateOpenAIWSLogValue(currentPreviousResponseID, openAIWSIDValueMaxLen),
							truncateOpenAIWSLogValue(expectedPrev, openAIWSIDValueMaxLen),
							hasFunctionCallOutput,
						)
						currentPreviousResponseID = ""
					}
				}
			}
		}
		forcePreferredConn := isStrictAffinityTurn(currentPayload) && !identityChangedForNextTurn
		if sessionLease == nil {
			acquiredLease, acquireErr := acquireTurnLease(turn, preferredConnID, forcePreferredConn, turnRetry > 0)
			if acquireErr != nil {
				return fmt.Errorf("acquire upstream websocket: %w", acquireErr)
			}
			sessionLease = acquiredLease
			sessionConnID = strings.TrimSpace(sessionLease.ConnID())
			identityChangedForNextTurn = false
			if storeDisabled {
				pinSessionConn(sessionConnID)
			} else {
				unpinSessionConn(sessionConnID)
			}
		}
		if account.IsOpenAIOAuthLike() && sessionLease.initializedWithoutWebSearch() && openAIWSWebSearchDeclared(currentPayload) {
			fullPayload, safe, err := buildOpenAIWSCurrentTurnRetryPayload(currentPayload, currentTurnReplayInput, currentTurnReplayInputExists, "")
			if err != nil {
				return fmt.Errorf("rebuild websocket input for web search activation: %w", err)
			}
			if !safe || !currentTurnReplayInputComplete {
				return NewOpenAIWSClientCloseError(coderws.StatusPolicyViolation, "web search activation requires complete input history; please reconnect with full input", nil)
			}
			// Replay items are kept timezone-neutral. Re-project their original
			// paths for this attempt, just like previous-response recovery.
			fullPayload, err = setProjectedReplayInput(fullPayload, currentTurnReplayInput, currentTurnReplayInputExists)
			if err != nil {
				return fmt.Errorf("project websocket input for web search activation: %w", err)
			}
			logOpenAIWSModeInfo("ingress_ws_web_search_activation account_id=%d turn=%d action=reconnect", account.ID, turn)
			resetSessionLease(true)
			acquiredLease, acquireErr := acquireTurnLease(turn, "", false, true)
			if acquireErr != nil {
				return fmt.Errorf("acquire upstream websocket for web search activation: %w", acquireErr)
			}
			sessionLease = acquiredLease
			sessionConnID = strings.TrimSpace(sessionLease.ConnID())
			pinSessionConn(sessionConnID)
			setCurrentPayload(fullPayload)
			setOpenAIRequestIntegrityRecovery(c, "history_replay")
			currentPreviousResponseID = ""
			forcePreferredConn = false
		}
		shouldPreflightPing := turn > 1 && sessionLease != nil && sessionLease.SupportsIdlePingWithoutReader() && turnRetry == 0
		if shouldPreflightPing && openAIWSIngressPreflightPingIdle > 0 && !lastTurnFinishedAt.IsZero() {
			if time.Since(lastTurnFinishedAt) < openAIWSIngressPreflightPingIdle {
				shouldPreflightPing = false
			}
		}
		if shouldPreflightPing {
			if pingErr := sessionLease.PingWithTimeout(openAIWSProbePingTO); pingErr != nil {
				logOpenAIWSModeInfo(
					"ingress_ws_upstream_preflight_ping_fail account_id=%d turn=%d conn_id=%s cause=%s",
					account.ID,
					turn,
					truncateOpenAIWSLogValue(sessionConnID, openAIWSIDValueMaxLen),
					truncateOpenAIWSLogValue(pingErr.Error(), openAIWSLogValueMaxLen),
				)
				if forcePreferredConn {
					// 携带 function_call_output 的请求不能丢弃 previous_response_id：
					// 上游 API 需要 response chain 来匹配 tool_result 与之前的 tool_use，
					// 除非 replay input 已经包含与每个 tool_result 匹配的 tool_use 上下文。
					hasFCOutput := hasFunctionCallOutput
					hasReplayToolContext := hasFCOutput &&
						currentTurnReplayInputExists &&
						openAIWSRawItemsHaveToolCallContextForOutputs(currentTurnReplayInput)
					if !turnPrevRecoveryTried && currentPreviousResponseID != "" && currentTurnReplayInputComplete && (!hasFCOutput || hasReplayToolContext) {
						updatedPayload, removed, dropErr := dropPreviousResponseIDFromRawPayload(currentPayload)
						if dropErr != nil || !removed {
							reason := "not_removed"
							if dropErr != nil {
								reason = "drop_error"
							}
							logOpenAIWSModeInfo(
								"ingress_ws_preflight_ping_recovery_skip account_id=%d turn=%d conn_id=%s reason=%s previous_response_id=%s",
								account.ID,
								turn,
								truncateOpenAIWSLogValue(sessionConnID, openAIWSIDValueMaxLen),
								normalizeOpenAIWSLogValue(reason),
								truncateOpenAIWSLogValue(currentPreviousResponseID, openAIWSIDValueMaxLen),
							)
						} else {
							updatedWithInput, setInputErr := setProjectedReplayInput(
								updatedPayload,
								currentTurnReplayInput,
								currentTurnReplayInputExists,
							)
							if setInputErr != nil {
								logOpenAIWSModeInfo(
									"ingress_ws_preflight_ping_recovery_skip account_id=%d turn=%d conn_id=%s reason=set_full_input_error previous_response_id=%s cause=%s",
									account.ID,
									turn,
									truncateOpenAIWSLogValue(sessionConnID, openAIWSIDValueMaxLen),
									truncateOpenAIWSLogValue(currentPreviousResponseID, openAIWSIDValueMaxLen),
									truncateOpenAIWSLogValue(setInputErr.Error(), openAIWSLogValueMaxLen),
								)
							} else {
								logOpenAIWSModeInfo(
									"ingress_ws_preflight_ping_recovery account_id=%d turn=%d conn_id=%s action=drop_previous_response_id_retry previous_response_id=%s has_function_call_output=%v has_replay_tool_context=%v",
									account.ID,
									turn,
									truncateOpenAIWSLogValue(sessionConnID, openAIWSIDValueMaxLen),
									truncateOpenAIWSLogValue(currentPreviousResponseID, openAIWSIDValueMaxLen),
									hasFCOutput,
									hasReplayToolContext,
								)
								turnPrevRecoveryTried = true
								setCurrentPayload(updatedWithInput)
								setOpenAIRequestIntegrityRecovery(c, "history_replay")
								resetSessionLease(true)
								skipBeforeTurn = true
								continue
							}
						}
					}
					if hasFCOutput && currentPreviousResponseID != "" {
						reason := "function_call_output_missing_replay_context"
						if hasReplayToolContext {
							reason = "function_call_output_replay_not_applied"
						}
						logOpenAIWSModeInfo(
							"ingress_ws_preflight_ping_recovery_skip account_id=%d turn=%d conn_id=%s reason=%s action=fail_close previous_response_id=%s has_replay_tool_context=%v",
							account.ID,
							turn,
							truncateOpenAIWSLogValue(sessionConnID, openAIWSIDValueMaxLen),
							reason,
							truncateOpenAIWSLogValue(currentPreviousResponseID, openAIWSIDValueMaxLen),
							hasReplayToolContext,
						)
					}
					resetSessionLease(true)
					return NewOpenAIWSClientCloseError(
						coderws.StatusPolicyViolation,
						"upstream continuation connection is unavailable; please restart the conversation",
						pingErr,
					)
				}
				resetSessionLease(true)

				acquiredLease, acquireErr := acquireTurnLease(turn, preferredConnID, forcePreferredConn, false)
				if acquireErr != nil {
					return fmt.Errorf("acquire upstream websocket after preflight ping fail: %w", acquireErr)
				}
				sessionLease = acquiredLease
				sessionConnID = strings.TrimSpace(sessionLease.ConnID())
				if storeDisabled {
					pinSessionConn(sessionConnID)
				}
			}
		}
		connID := sessionConnID
		if currentPreviousResponseID != "" {
			chainedFromLast := expectedPrev != "" && currentPreviousResponseID == expectedPrev
			currentPreviousResponseIDKind := ClassifyOpenAIPreviousResponseIDKind(currentPreviousResponseID)
			logOpenAIWSModeInfo(
				"ingress_ws_turn_chain account_id=%d turn=%d conn_id=%s previous_response_id=%s previous_response_id_kind=%s last_turn_response_id=%s chained_from_last=%v preferred_conn_id=%s header_session_id=%s header_conversation_id=%s has_turn_state=%v turn_state_len=%d has_prompt_cache_key=%v store_disabled=%v",
				account.ID,
				turn,
				truncateOpenAIWSLogValue(connID, openAIWSIDValueMaxLen),
				truncateOpenAIWSLogValue(currentPreviousResponseID, openAIWSIDValueMaxLen),
				normalizeOpenAIWSLogValue(currentPreviousResponseIDKind),
				truncateOpenAIWSLogValue(expectedPrev, openAIWSIDValueMaxLen),
				chainedFromLast,
				truncateOpenAIWSLogValue(preferredConnID, openAIWSIDValueMaxLen),
				openAIWSSessionHeaderValueForLog(baseAcquireReq.Headers, pinnedIdentityDigest),
				openAIWSOutboundIdentityHeaderValueForLog(baseAcquireReq.Headers, "conversation_id", pinnedIdentityDigest),
				turnState != "",
				len(turnState),
				openAIWSPayloadStringFromRaw(currentPayload, "prompt_cache_key") != "",
				storeDisabled,
			)
		}

		allowPrevResponseRecovery := !turnPrevRecoveryTried &&
			s.openAIWSIngressPreviousResponseRecoveryEnabled() &&
			currentPreviousResponseID != "" &&
			currentTurnReplayInputComplete &&
			!hasCurrentOrReplayFunctionCallOutput(currentPayload)
		result, relayErr := sendAndRelay(turn, sessionLease, currentPayload, currentPayloadBytes, currentOriginalModel, currentImageBillingModel, currentImageSizeTier, currentImageInputSize, currentRequestedReasoningEffort, currentServiceTierPolicy, allowPrevResponseRecovery)
		if relayErr != nil {
			lastTurnClean = false
			if isOpenAIWSSessionPreempted(ctx) {
				sessionLease.MarkBroken()
				return errOpenAIWSSessionPreempted
			}
			if nativeControl.interruptedTurn() {
				telemetry.finish(false)
				if hooks != nil && hooks.AfterTurn != nil {
					hooks.AfterTurn(turn, nil, nativeControl.cleanupError())
				}
				sessionLease.MarkBroken()
				return nativeControl.cleanupError()
			}
			var rejectedFieldErr *openAIWSRejectedFieldRetryError
			if errors.As(relayErr, &rejectedFieldErr) && rejectedFieldErr != nil && len(rejectedFieldErr.body) > 0 {
				telemetry.finish(true)
				setCurrentPayload(append([]byte(nil), rejectedFieldErr.body...))
				skipBeforeTurn = true
				continue
			}
			if recoverIngressPrevResponseNotFound(relayErr, turn, connID, currentTurnReplayInputComplete) {
				telemetry.finish(true)
				continue
			}
			if retryIngressTurn(relayErr, turn, connID) {
				telemetry.finish(true)
				continue
			}
			var failover *UpstreamFailoverError
			telemetry.finish(errors.As(relayErr, &failover))
			finalErr := relayErr
			if unwrapped := errors.Unwrap(relayErr); unwrapped != nil {
				finalErr = unwrapped
			}
			if hooks != nil && hooks.AfterTurn != nil {
				hooks.AfterTurn(turn, nil, finalErr)
			}
			sessionLease.MarkBroken()
			return finalErr
		}
		turnRetry = 0
		turnPrevRecoveryTried = false
		lastTurnFinishedAt = time.Now()
		lastTurnClean = true
		cyberRejected := GetOpsCyberPolicy(c) != nil
		if hooks != nil && hooks.AfterTurn != nil {
			hooks.AfterTurn(turn, result, nil)
		}
		bodyObservation.CompleteCurrent()
		if nativeControl.mustRetire() {
			resetSessionLease(true)
			if nativeControl.clientGone() {
				return nil
			}
			return nativeControl.cleanupError()
		}
		if cyberRejected {
			resetSessionLease(true)
			closeOpenAIWSCyberPolicyClient(clientConn)
			return nil
		}
		if result == nil {
			return errors.New("websocket turn result is nil")
		}
		accountFailoverReplay.Commit(result)
		responseID := strings.TrimSpace(result.RequestID)
		lastTurnResponseID = responseID
		timezoneReplay.Commit(currentTurnReplayInput)
		if contextWindowBoundary.WindowID != "" {
			lastTurnWindowID = contextWindowBoundary.WindowID
		}
		// 正文共享：currentPayload/currentTurnReplayInput 均不可变，历史直接引用；
		// collector 增量经 combine 合并（新头数组）。
		lastTurnReplayInput = currentTurnReplayInput
		lastTurnReplayInputExists = currentTurnReplayInputExists
		lastTurnReplayInputComplete = currentTurnReplayInputComplete && result.wsReplayOutputsComplete
		if result.wsReplayInputExists {
			lastTurnReplayInput = combineOpenAIWSReplayItems(lastTurnReplayInput, result.wsReplayInput)
			lastTurnReplayInputExists = true
		}
		timezoneReplay.Trim(lastTurnReplayInput)
		nextStrictState, strictStateErr := buildOpenAIWSIngressPreviousTurnStrictState(currentPayload, &comparableCache)
		if strictStateErr != nil {
			lastTurnStrictState = nil
			// strict 状态不可用时保留整份上一轮 payload 供慢路径比较。
			lastTurnPayload = currentPayload
			logOpenAIWSModeInfo(
				"ingress_ws_prev_response_strict_state_skip account_id=%d turn=%d conn_id=%s reason=build_error cause=%s",
				account.ID,
				turn,
				truncateOpenAIWSLogValue(connID, openAIWSIDValueMaxLen),
				truncateOpenAIWSLogValue(strictStateErr.Error(), openAIWSLogValueMaxLen),
			)
		} else {
			lastTurnStrictState = nextStrictState
			lastTurnPayload = nil
		}

		if !lineageBound {
			bindResponseLineage(responseID, connID)
		}
		if stateStore != nil && storeDisabled && sessionHash != "" {
			stateStore.BindSessionConn(groupID, sessionHash, connID, s.openAIWSSessionStickyTTL())
		}
		if connID != "" {
			preferredConnID = connID
		}

		nextClientMessage, readErr := readClientMessage()
		if readErr != nil {
			if isOpenAIWSSessionPreempted(ctx) {
				return errOpenAIWSSessionPreempted
			}
			if isOpenAIWSClientDisconnectError(readErr) {
				closeStatus, closeReason := summarizeOpenAIWSReadCloseError(readErr)
				logOpenAIWSModeInfo(
					"ingress_ws_client_closed account_id=%d conn_id=%s close_status=%s close_reason=%s",
					account.ID,
					truncateOpenAIWSLogValue(connID, openAIWSIDValueMaxLen),
					closeStatus,
					truncateOpenAIWSLogValue(closeReason, openAIWSHeaderValueMaxLen),
				)
				return nil
			}
			return fmt.Errorf("read client websocket request: %w", readErr)
		}

		nextPayload, parseErr := parseClientPayload(turn+1, nextClientMessage)
		if parseErr != nil {
			return parseErr
		}
		nextRoutingFields := gjson.GetManyBytes(nextPayload.payloadRaw, "model", "service_tier")
		frameCapture := captureOpenAIWSFrameIdentity(nextPayload.rawForHash, &OpenAIOAuthIdentityPlan{
			Capture: currentFrameCapture, RequestTurn: currentFrameCapture.RequestTurn, WireProfile: currentFrameCapture.WireProfile,
		})
		if pinnedIdentityModeEnabled {
			// Request turns are excluded from the socket digest. A change of
			// conversation, unlike a change of turn, invalidates the lease.
			frameCapture = captureOpenAIWSFrameIdentity(nextPayload.rawForHash, &pinnedIdentityPlan)
			candidateLogicalIdentity := frameCapture.Logical
			newPlan, identityErr := s.GetOrResolveOpenAIOAuthOutboundIdentity(ctx, c, account, frameCapture, OpenAIOAuthIdentityPlanOptions{
				TurnIdentityEnabled: pinnedIdentityPlan.TurnIdentityRequested,
				ProjectionMode:      pinnedIdentityPlan.ProjectionMode,
				InstallationPolicy:  pinnedIdentityPlan.InstallationPolicy,
			}, &pinnedIdentityPlan)
			if identityErr != nil {
				return NewOpenAIWSClientCloseError(
					coderws.StatusPolicyViolation,
					"unable to resolve websocket turn identity",
					identityErr,
				)
			}
			explicitLogicalChange := candidateLogicalIdentity.Explicit && strings.TrimSpace(candidateLogicalIdentity.SessionKey) != "" &&
				(!pinnedIdentityEnabled || !openAICodexLogicalTurnIdentityEqual(candidateLogicalIdentity, pinnedLogicalIdentity))
			if explicitLogicalChange && !newPlan.TurnIdentityEnabled {
				return NewOpenAIWSClientCloseError(
					coderws.StatusPolicyViolation,
					"unable to resolve websocket session identity for logical key change",
					nil,
				)
			}
			newPlan, identityErr = s.finalizeOpenAIOAuthWSWirePlan(c, account, newPlan, nextPayload.payloadRaw, openAIOAuthWSWireFinalizeOptions{
				FinalModel:       nextRoutingFields[0].String(),
				FinalServiceTier: nextRoutingFields[1].String(),
			})
			if identityErr != nil {
				return NewOpenAIWSClientCloseError(
					coderws.StatusPolicyViolation,
					openAIOAuthWSWireFinalizeErrorReason("unable to finalize websocket turn identity", identityErr),
					identityErr,
				)
			}
			updatedHeaders := cloneHeader(baseAcquireReq.Headers)
			if updatedHeaders == nil {
				return NewOpenAIWSClientCloseError(coderws.StatusPolicyViolation, "unable to rebuild websocket session identity headers", errors.New("base websocket headers are nil"))
			}
			stripOpenAILegacyResponsesBeta(updatedHeaders)
			applyOpenAICodexWSRoutingHint(updatedHeaders, account, newPlan)
			if _, applyErr := ApplyOpenAIOAuthIdentityPlan(updatedHeaders, nil, newPlan); applyErr != nil {
				return NewOpenAIWSClientCloseError(coderws.StatusPolicyViolation, "unable to rebuild websocket session identity headers", applyErr)
			}
			if pinnedIdentityPlan.DailyRoot.Enabled && newPlan.TurnIdentity.ThreadID != pinnedIdentityPlan.TurnIdentity.ThreadID {
				resetTurnHistory()
				lastTurnWindowID, turnState = "", ""
				updatedHeaders.Del(openAIWSTurnStateHeader)
			}
			s.guardOpenAICodexTurnStateEchoForPlan(c, account, newPlan, updatedHeaders, nil)
			newPlan.SocketDigest = openAIWSOutboundIdentityPlanDigest(updatedHeaders, newPlan)
			identityChangedForNextTurn = newPlan.SocketDigest != pinnedSocketDigest
			if identityChangedForNextTurn {
				// Turn-only changes keep the same digest. A stable tuple or client
				// identity change releases the old lease before the next acquire.
				resetSessionLease(false)
			}
			pinnedLogicalIdentity = candidateLogicalIdentity
			pinnedIdentity = newPlan.TurnIdentity
			pinnedIdentityEnabled = newPlan.TurnIdentityEnabled
			pinnedIdentityDigest = newPlan.SocketDigest
			pinnedSocketDigest = newPlan.SocketDigest
			pinnedIdentityPlan = newPlan
			SetOpenAIOAuthIdentityPlan(c, newPlan)
			if pinnedIdentityEnabled {
				setFingerprintObservationOutboundIdentity(c, pinnedIdentity)
			}
			baseAcquireReq.Headers = updatedHeaders
			baseAcquireReq.IdentityDigest = pinnedSocketDigest
		} else {
			// Legacy mode retains its historical per-prompt header update.
			if nextPayload.promptCacheKey != "" {
				updatedHeaders, updatedResolution, updHdrErr := s.buildOpenAIWSHeadersWithBody(
					ctx,
					c,
					account,
					token,
					wsDecision,
					isCodexCLI,
					turnState,
					strings.TrimSpace(c.GetHeader(openAIWSTurnMetadataHeader)),
					nextPayload.promptCacheKey,
					nextPayload.payloadRaw,
					true,
					nextRoutingFields[0].String(),
					nextRoutingFields[1].String(),
				)
				if updHdrErr != nil {
					logOpenAIWSModeInfo("ingress_ws_update_headers_failed account_id=%d err=%v", account.ID, updHdrErr)
				} else {
					baseAcquireReq.Headers = updatedHeaders
					baseAcquireReq.ReportedHeaders = updatedResolution.ReportedHeaders
				}
			}
		}
		if account.UsesOpenAICodexProtocol() && !pinnedIdentityModeEnabled {
			finalPlan, finalizeErr := s.finalizeOpenAIOAuthWSWirePlan(c, account, pinnedIdentityPlan, nextPayload.payloadRaw, openAIOAuthWSWireFinalizeOptions{
				FinalModel:       nextRoutingFields[0].String(),
				FinalServiceTier: nextRoutingFields[1].String(),
			})
			if finalizeErr != nil {
				return NewOpenAIWSClientCloseError(
					coderws.StatusPolicyViolation,
					openAIOAuthWSWireFinalizeErrorReason("unable to finalize websocket routing identity", finalizeErr),
					finalizeErr,
				)
			}
			pinnedIdentityPlan = finalPlan
			stripOpenAILegacyResponsesBeta(baseAcquireReq.Headers)
			applyOpenAICodexWSRoutingHint(baseAcquireReq.Headers, account, finalPlan)
			SetOpenAIOAuthIdentityPlan(c, finalPlan)
		}
		if account.UsesOpenAICodexProtocol() {
			mergedPayload, mergeErr := s.projectOpenAIOAuthWSFrame(c, account, pinnedIdentityPlan, nextPayload.payloadRaw)
			if mergeErr != nil {
				return NewOpenAIWSClientCloseError(coderws.StatusPolicyViolation, "unable to project websocket turn identity", mergeErr)
			}
			nextPayload.payloadRaw = mergedPayload
			nextPayload.payloadBytes = len(mergedPayload)
		}
		nextRouting := s.prepareOpenAIGuardianRouting(c, account, pinnedIdentityPlan, wsURL, baseAcquireReq.ProxyURL, baseAcquireReq.Headers, nextPayload.payloadRaw)
		if openAIGuardianRoutingPinID(nextRouting) != openAIGuardianRoutingPinID(baseAcquireReq.Routing) {
			identityChangedForNextTurn = true
			resetSessionLease(false)
		}
		baseAcquireReq.Routing = nextRouting
		if nextPayload.previousResponseID != "" {
			expectedPrev := strings.TrimSpace(lastTurnResponseID)
			chainedFromLast := expectedPrev != "" && nextPayload.previousResponseID == expectedPrev
			nextPreviousResponseIDKind := ClassifyOpenAIPreviousResponseIDKind(nextPayload.previousResponseID)
			logOpenAIWSModeInfo(
				"ingress_ws_next_turn_chain account_id=%d turn=%d next_turn=%d conn_id=%s previous_response_id=%s previous_response_id_kind=%s last_turn_response_id=%s chained_from_last=%v has_prompt_cache_key=%v store_disabled=%v",
				account.ID,
				turn,
				turn+1,
				truncateOpenAIWSLogValue(connID, openAIWSIDValueMaxLen),
				truncateOpenAIWSLogValue(nextPayload.previousResponseID, openAIWSIDValueMaxLen),
				normalizeOpenAIWSLogValue(nextPreviousResponseIDKind),
				truncateOpenAIWSLogValue(expectedPrev, openAIWSIDValueMaxLen),
				chainedFromLast,
				nextPayload.promptCacheKey != "",
				storeDisabled,
			)
		}
		if !identityChangedForNextTurn && stateStore != nil && nextPayload.previousResponseID != "" {
			if stickyConnID, ok := stateStore.GetResponseConn(nextPayload.previousResponseID); ok {
				if sessionConnID != "" && stickyConnID != "" && stickyConnID != sessionConnID {
					logOpenAIWSModeInfo(
						"ingress_ws_keep_session_conn account_id=%d turn=%d conn_id=%s sticky_conn_id=%s previous_response_id=%s",
						account.ID,
						turn,
						truncateOpenAIWSLogValue(sessionConnID, openAIWSIDValueMaxLen),
						truncateOpenAIWSLogValue(stickyConnID, openAIWSIDValueMaxLen),
						truncateOpenAIWSLogValue(nextPayload.previousResponseID, openAIWSIDValueMaxLen),
					)
				} else {
					preferredConnID = stickyConnID
				}
			}
		}
		baseAcquireReq.HandshakeObserver = freezeFingerprintObservationWSHandshake(c, account)
		// Keep an already borrowed physical socket on its original handshake.
		// A reconnect or later pool acquire must use this newly accepted frame's
		// frozen policy, while old prewarms retain their own factory snapshot.
		s.resetOpenAIWSResidencyHeaders(ctx, account, baseAcquireReq.Headers, wsSessionResolution.ResidencyBeforePolicy)
		baseAcquireReq.HeadersFactory = s.openAIWSHeadersFactory(ctx, account)
		baseAcquireReq.ConnectObserver = s.prepareCodexTelemetryConnect(ctx, account, baseAcquireReq.Headers, wsURL, strings.TrimSpace(gjson.GetBytes(nextPayload.payloadRaw, "model").String()))
		setCurrentPayload(nextPayload.payloadRaw)
		currentClientPayload = nextPayload.rawForHash
		currentAccountIdentitySource = nextPayload.accountFailoverSourceRaw
		currentFrameCapture = frameCapture
		currentOriginalModel = nextPayload.originalModel
		currentImageBillingModel = nextPayload.imageBillingModel
		currentImageSizeTier = nextPayload.imageSizeTier
		currentImageInputSize = nextPayload.imageInputSize
		currentRequestedReasoningEffort = nextPayload.requestedReasoningEffort
		currentServiceTierPolicy = nextPayload.serviceTierPolicy
		rejectedFieldRetryState = newOpenAIResponsesRejectedFieldRetryState(currentPayload)
		storeDisabled = s.isOpenAIWSStoreDisabledInRequestRaw(currentPayload, account)
		if !storeDisabled {
			unpinSessionConn(sessionConnID)
		}
		turn++
	}
}

func (s *OpenAIGatewayService) applyOpenAIWSHTTPBridgeDeliveredTurnState(
	c *gin.Context,
	account *Account,
	currentTurnState string,
	result *OpenAIForwardResult,
	identityPlan *OpenAIOAuthIdentityPlan,
) string {
	if result == nil || !result.wsClientOutputDelivered {
		return currentTurnState
	}
	bridgeTurnState := strings.TrimSpace(result.ResponseHeaders.Get(openAIWSTurnStateHeader))
	if bridgeTurnState == "" {
		return currentTurnState
	}
	// Keep bridge state connection-local; only delivered provenance is shared.
	if identityPlan != nil {
		s.noteOpenAICodexTurnStateProvenanceForPlan(c, account, bridgeTurnState, *identityPlan)
	} else {
		s.noteOpenAICodexTurnStateProvenance(c, account, bridgeTurnState)
	}
	return bridgeTurnState
}

type openAICodexWSCompactionDelivery struct {
	mode               CodexCompactionMode
	expectedPlan       OpenAIOAuthIdentityPlan
	delivery           openAICodexCompactionDelivery
	completedDelivered bool
	commitMu           sync.Mutex
	committed          bool
}

func openAICodexWSCompactionDeliveryForPlan(account *Account, plan OpenAIOAuthIdentityPlan) *openAICodexWSCompactionDelivery {
	mode, finalizedCompaction := OpenAICodexCompactionModeForFinalizedPlan(plan)
	if account == nil || !account.UsesOpenAICodexProtocol() ||
		!finalizedCompaction ||
		!plan.TurnIdentityRequested || !plan.TurnIdentityEnabled ||
		ValidateOpenAICodexWindowSnapshot(plan.Window) != nil ||
		!validOpenAICodexWindowMappingKey(plan.WindowMappingKey) ||
		!openAICodexRequestTurnSnapshotValidForWire(plan.RequestTurn, CodexWireRequestCompaction) {
		return nil
	}
	return &openAICodexWSCompactionDelivery{
		mode:         mode,
		expectedPlan: cloneOpenAIOAuthIdentityPlan(plan),
	}
}

// observeOpenAICodexWSCompactionDelivery is called only after the payload was
// successfully written downstream. Local Responses compaction requires a
// successful response.completed; remote modes retain their exactly-one compact
// item contract. A non-success terminal must never advance either mode.
func observeOpenAICodexWSCompactionDelivery(delivery *openAICodexWSCompactionDelivery, payload []byte) {
	if delivery == nil || len(payload) == 0 {
		return
	}
	eventType := strings.TrimSpace(gjson.GetBytes(payload, "type").String())
	if eventType == "response.completed" {
		status := strings.TrimSpace(gjson.GetBytes(payload, "response.status").String())
		if status != "" && status != "completed" {
			delivery.delivery.terminalFailed = true
			return
		}
		delivery.completedDelivered = true
	}
	if eventType == "response.done" {
		status := strings.TrimSpace(gjson.GetBytes(payload, "response.status").String())
		if status != "" && status != "completed" && status != "done" {
			delivery.delivery.terminalFailed = true
			return
		}
	}
	delivery.delivery.ObserveDeliveredEvent(payload)
}

func (delivery *openAICodexWSCompactionDelivery) Valid() bool {
	if delivery == nil || !delivery.delivery.ValidForMode(delivery.mode) {
		return false
	}
	return delivery.mode != CodexCompactionModeLocalResponses || delivery.completedDelivered
}

// commitOpenAICodexWSCompactionAfterDelivery advances the durable window only
// after the frozen physical mode's delivery contract has reached the client.
// Digest and CAS inputs always come from the immutable plan captured when the
// delivery was created; the caller-owned plan is used only to receive the CAS
// winner before the next response.create can be accepted.
func (s *OpenAIGatewayService) commitOpenAICodexWSCompactionAfterDelivery(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	plan *OpenAIOAuthIdentityPlan,
	delivery *openAICodexWSCompactionDelivery,
	turnState string,
) bool {
	if s == nil || plan == nil || delivery == nil || !delivery.Valid() {
		return false
	}
	delivery.commitMu.Lock()
	defer delivery.commitMu.Unlock()
	if delivery.committed {
		return false
	}
	expectedPlan := delivery.expectedPlan
	expectedMode, validExpectedPlan := OpenAICodexCompactionModeForFinalizedPlan(expectedPlan)
	if !validExpectedPlan || expectedMode != delivery.mode ||
		openAICodexWSCompactionDeliveryForPlan(account, expectedPlan) == nil {
		return false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	secret := ""
	if s.cfg != nil {
		secret = strings.TrimSpace(s.cfg.JWT.Secret)
	}
	expectedWindow := expectedPlan.Window
	digest, err := OpenAICodexCompactTurnDigest(
		secret,
		expectedPlan.CredentialOwnerNamespace,
		expectedPlan.APIKeyID,
		expectedWindow,
		expectedPlan.RequestTurn.ID,
	)
	if err != nil {
		logOpenAIWSModeInfo("codex_compact_window_digest_failed account_id=%d cause=%s", account.ID, truncateOpenAIWSLogValue(err.Error(), openAIWSLogValueMaxLen))
		return false
	}
	commitCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), openAICodexWindowStoreTimeout)
	result, err := s.CommitOpenAICodexWindowSnapshot(
		commitCtx,
		expectedPlan.WindowMappingKey,
		expectedWindow,
		digest,
	)
	cancel()
	if err != nil {
		logOpenAIWSModeInfo("codex_compact_window_commit_failed account_id=%d mapping_digest=%s cause=%s", account.ID, openAICodexMappingLogDigest(expectedPlan.WindowMappingKey), truncateOpenAIWSLogValue(err.Error(), openAIWSLogValueMaxLen))
		return false
	}
	bound, err := BindOpenAICodexWindowToPlan(*plan, result.Snapshot, expectedPlan.WindowMappingKey)
	if err != nil {
		logOpenAIWSModeInfo("codex_compact_window_bind_failed account_id=%d mapping_digest=%s cause=%s", account.ID, openAICodexMappingLogDigest(expectedPlan.WindowMappingKey), truncateOpenAIWSLogValue(err.Error(), openAIWSLogValueMaxLen))
		return false
	}
	*plan = bound
	delivery.committed = true
	SetOpenAIOAuthIdentityPlan(c, bound)
	if turnState = strings.TrimSpace(turnState); turnState != "" {
		s.noteOpenAICodexTurnStateProvenanceForPlan(c, account, turnState, bound)
	}
	return true
}
