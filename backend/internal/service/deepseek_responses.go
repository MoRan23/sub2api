package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"go.uber.org/zap"
)

const deepSeekResponsesCacheTimeout = 2 * time.Second

const DeepSeekResponsesHistoryRepairExtraKey = "deepseek_responses_history_repair"

func (a *Account) DeepSeekResponsesHistoryRepairEnabled() bool {
	return a != nil && a.Extra[DeepSeekResponsesHistoryRepairExtraKey] == true
}

type deepSeekResponsesReplayState struct {
	cache                   DeepSeekResponsesReplayCache
	scope                   string
	accountID               int64
	identitySource          string
	identityConflicts       []string
	suppressReasoningReplay bool
	codexStream             bool
	deliveryOnly            bool
	lookupStatus            string
	requestedRefs           int
	matchedRefs             int
	cachedReasoningRefs     int
}

func (state *deepSeekResponsesReplayState) repairsHistory() bool {
	return state != nil && !state.deliveryOnly
}

func deepSeekResponsesHTTPEnabled(c *gin.Context, account *Account, model, upstreamProtocol string, compact bool) bool {
	return account != nil && account.Type == AccountTypeAPIKey &&
		(account.Platform == PlatformOpenAI || account.Platform == PlatformDeepseek || account.Platform == PlatformMultimodal) &&
		GetOpenAIClientTransport(c) == OpenAIClientTransportHTTP && !compact &&
		upstreamProtocol == APIProtocolResponses && strings.HasPrefix(strings.ToLower(strings.TrimSpace(model)), "deepseek-")
}

func deepSeekResponsesReplayScope(c *gin.Context, account *Account, model, executionScope string) string {
	if c == nil || account == nil || account.ID <= 0 || executionScope == "" {
		return ""
	}
	key := getAPIKeyFromContext(c)
	if key == nil || key.ID <= 0 || key.UserID <= 0 {
		return ""
	}
	groupID := int64(0)
	if key.GroupID != nil {
		groupID = *key.GroupID
	}
	seed := fmt.Sprintf("%d\x00%d\x00%d\x00%s\x00%s\x00%d", key.UserID, key.ID, groupID, executionScope, model, account.ID)
	return fmt.Sprintf("%x", sha256.Sum256([]byte(seed)))
}

func (s *OpenAIGatewayService) newDeepSeekResponsesReplayState(c *gin.Context, account *Account, model, executionScope string, suppressReasoningReplay bool) *deepSeekResponsesReplayState {
	state := &deepSeekResponsesReplayState{accountID: account.ID, suppressReasoningReplay: suppressReasoningReplay}
	state.scope = deepSeekResponsesReplayScope(c, account, model, executionScope)
	if state.scope != "" {
		state.cache, _ = s.cache.(DeepSeekResponsesReplayCache)
	}
	return state
}

func (state *deepSeekResponsesReplayState) prepare(ctx context.Context, body []byte) ([]byte, error) {
	var replay map[DeepSeekResponsesCall]DeepSeekResponsesReplay
	state.lookupStatus = "no_identity"
	state.requestedRefs, state.matchedRefs, state.cachedReasoningRefs = 0, 0, 0
	if state.scope != "" {
		state.lookupStatus = "cache_unavailable"
	}
	if state.cache != nil {
		state.lookupStatus = "no_calls"
		calls := deepSeekResponsesHistoryCalls(body)
		state.requestedRefs = len(calls)
		if len(calls) > 0 {
			cacheCtx, cancel := context.WithTimeout(ctx, deepSeekResponsesCacheTimeout)
			loaded, err := state.cache.LoadDeepSeekResponsesReplay(cacheCtx, state.scope, calls)
			cancel()
			if err != nil {
				state.lookupStatus = "error"
				state.logCacheFailure(ctx, "load", err)
			}
			if err == nil {
				replay = loaded
				state.lookupStatus = "miss"
				state.matchedRefs = len(loaded)
				if len(loaded) > 0 {
					state.lookupStatus = "hit"
				}
				for _, cached := range loaded {
					if len(cached.Reasoning) > 0 {
						state.cachedReasoningRefs++
					}
				}
			}
			if err == nil && state.suppressReasoningReplay {
				// The shared ingress filter removes the compatible-provider "none"
				// placeholder. Retain batch ordering without restoring its reasoning.
				replay = make(map[DeepSeekResponsesCall]DeepSeekResponsesReplay, len(loaded))
				for call, cached := range loaded {
					replay[call] = DeepSeekResponsesReplay{BatchID: cached.BatchID}
				}
			}
		}
	}
	return prepareDeepSeekResponsesInput(body, replay, state.codexStream)
}

func (state *deepSeekResponsesReplayState) logMissingReasoning(ctx context.Context, status int, upstreamMessage string, request *http.Request, fallbackBody []byte) {
	if !state.repairsHistory() || status != http.StatusBadRequest || !strings.Contains(upstreamMessage, "reasoning_text") {
		return
	}
	if !strings.Contains(upstreamMessage, "must be passed back") && !strings.Contains(upstreamMessage, "required") && !strings.Contains(upstreamMessage, "missing") {
		return
	}
	wireBody := openAIUpstreamRequestBodySnapshot(request, fallbackBody)
	reasoningItems, rawReasoningItems, toolCalls, toolOutputs := 0, 0, 0, 0
	gjson.GetBytes(wireBody, "input").ForEach(func(_, item gjson.Result) bool {
		switch item.Get("type").String() {
		case "reasoning":
			reasoningItems++
			if deepSeekResponsesHasText([]byte(item.Raw)) {
				rawReasoningItems++
			}
		case "function_call", "local_shell_call", "custom_tool_call", "tool_search_call":
			toolCalls++
		case "function_call_output", "custom_tool_call_output", "tool_search_output":
			toolOutputs++
		}
		return true
	})
	logger.FromContext(ctx).With(state.diagnosticFields()...).Warn("deepseek.responses.missing_reasoning",
		zap.Bool("reasoning_replay_suppressed", state.suppressReasoningReplay),
		zap.Int("wire_reasoning_items", reasoningItems),
		zap.Int("wire_raw_reasoning_items", rawReasoningItems),
		zap.Int("wire_empty_reasoning_items", reasoningItems-rawReasoningItems),
		zap.Int("wire_tool_calls", toolCalls),
		zap.Int("wire_tool_outputs", toolOutputs),
		zap.Strings("tool_ref_fingerprints", state.toolReferenceDigests(deepSeekResponsesHistoryCalls(wireBody))),
	)
}

func (state *deepSeekResponsesReplayState) diagnosticFields() []zap.Field {
	return []zap.Field{
		zap.Int64("account_id", state.accountID),
		zap.String("scope_fingerprint", state.scope[:min(16, len(state.scope))]),
		zap.String("identity_source", state.identitySource),
		zap.Strings("identity_conflict_sources", state.identityConflicts),
		zap.Bool("scope_present", state.scope != ""),
		zap.Bool("cache_enabled", state.cache != nil),
		zap.String("lookup_status", state.lookupStatus),
		zap.Int("cache_requested_refs", state.requestedRefs),
		zap.Int("cache_matched_refs", state.matchedRefs),
		zap.Int("cached_reasoning_refs", state.cachedReasoningRefs),
	}
}

func (state *deepSeekResponsesReplayState) toolReferenceDigests(calls []DeepSeekResponsesCall) []string {
	if state.scope == "" || len(calls) == 0 {
		return nil
	}
	calls = calls[max(0, len(calls)-8):]
	digests := make([]string, len(calls))
	for i, call := range calls {
		digest := sha256.Sum256([]byte(state.scope + "\x00" + call.OutputType + "\x00" + call.CallID))
		digests[i] = hex.EncodeToString(digest[:16])
	}
	return digests
}

func (state *deepSeekResponsesReplayState) wrap(ctx context.Context, resp *http.Response) {
	if state == nil {
		return
	}
	if state.deliveryOnly {
		// Terminal-only answers and tool calls still need SSE delivery without history repair.
		if body, ok := wrapDeepSeekResponsesBody(resp.Body, resp.Header.Get("Content-Type"), nil).(*deepSeekResponsesBody); ok && body.stream {
			body.observer.deliveryOnly = true
			body.observer.codexClient = state.codexStream
			resp.Body = body
		}
		return
	}
	requestLogger := logger.FromContext(ctx).With(state.diagnosticFields()...)
	storeStatus := "no_terminal"
	var storedRefs []string
	resp.Body = wrapDeepSeekResponsesBody(resp.Body, resp.Header.Get("Content-Type"), func(batchID string, calls []DeepSeekResponsesCall, reasoning json.RawMessage) {
		storeStatus = "cache_unavailable"
		if state.cache == nil {
			return
		}
		storeStatus = "no_calls"
		if len(calls) == 0 {
			return
		}
		// The callback runs while the current response is consumed, before its
		// terminal reaches the client. Freeze the attempt scope and bound Redis
		// independently of a downstream disconnect; no extra draining is started.
		cacheCtx, cancel := context.WithTimeout(context.Background(), deepSeekResponsesCacheTimeout)
		defer cancel()
		if err := state.cache.StoreDeepSeekResponsesReplay(cacheCtx, state.scope, batchID, calls, reasoning); err != nil {
			storeStatus = "error"
			requestLogger.Warn("deepseek responses replay cache failed", zap.String("operation", "store"), zap.String("error_type", fmt.Sprintf("%T", err)))
			return
		}
		storeStatus = "stored"
		storedRefs = state.toolReferenceDigests(calls)
	})
	wrapped, ok := resp.Body.(*deepSeekResponsesBody)
	if !ok {
		requestLogger.Info("deepseek.responses.replay_observed", zap.String("observation_status", "unsupported_content_type"), zap.String("store_status", "not_observed"))
		return
	}
	wrapped.observer.codexClient = state.codexStream
	wrapped.onObservation = func(observed deepSeekResponsesObservation) {
		requestLogger.With(wrapped.deliveryFields...).Info("deepseek.responses.replay_observed",
			zap.String("observation_status", observed.Status),
			zap.String("store_status", storeStatus),
			zap.Int("observed_tool_calls", observed.ToolCalls),
			zap.Int("observed_reasoning_items", observed.ReasoningItems),
			zap.Int("observed_reasoning_bytes", observed.ReasoningBytes),
			zap.Strings("tool_ref_fingerprints", storedRefs),
		)
	}
}

type deepSeekStreamDeliveryKey struct{}

// The reader can reach EOF ahead of the SSE writer. Defer only the diagnostic
// callback; protocol repair and replay storage must still run while reading.
func withDeepSeekStreamDelivery(ctx context.Context, resp *http.Response, stream bool) context.Context {
	body, ok := resp.Body.(*deepSeekResponsesBody)
	if !stream || !ok {
		return ctx
	}
	body.waitForDelivery = body.onObservation != nil
	body.observer.outputLifecycle = make(map[string]deepSeekResponsesLifecycle)
	return context.WithValue(ctx, deepSeekStreamDeliveryKey{}, body)
}

func (state *deepSeekResponsesReplayState) logCacheFailure(ctx context.Context, operation string, err error) {
	logger.FromContext(ctx).With(state.diagnosticFields()...).Warn("deepseek responses replay cache failed",
		zap.String("operation", operation),
		zap.String("error_type", fmt.Sprintf("%T", err)),
	)
}
