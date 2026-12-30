package service

import (
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

const (
	openAIHTTPProtocolPlanKey            = "openai_http_protocol_plan"
	OpenAIOutputReplayExtraKey           = "openai_output_token_replay"
	OpenAIConcurrentSummariesExtraKey    = "openai_concurrent_reasoning_summaries"
	OpenAIReasoningEffortUpdatesExtraKey = "openai_reasoning_effort_updates"
)

func usesOpenAIOAuthHTTPOptions(account *Account) bool {
	return account != nil && account.IsOpenAIOAuth() && !account.IsOpenAIPersonalAccessToken() && !account.IsOpenAIAgentIdentity()
}

// A physical HTTP attempt uses one final-model capability decision throughout
// identity projection, wire preparation and transmission. No cached state may
// select or change its account's configured egress.
type openAIHTTPProtocolPlan struct {
	accountID               int64
	model                   string
	capabilities            CodexModelCapabilities
	outputReplay            bool
	concurrentSummaries     bool
	effortUpdates           bool
	strictSchema            string
	cacheTTL                string
	explicitReplay          bool
	explicitSummaryDelivery bool
	countryRoute            string
	country                 string
}

func newOpenAIHTTPProtocolPlan(account *Account, model string, caps CodexModelCapabilities, source []byte) openAIHTTPProtocolPlan {
	plan := openAIHTTPProtocolPlan{
		accountID: account.ID, model: model, capabilities: caps,
		outputReplay:        account.Extra[OpenAIOutputReplayExtraKey] == true,
		concurrentSummaries: account.Extra[OpenAIConcurrentSummariesExtraKey] != false,
		effortUpdates:       account.Extra[OpenAIReasoningEffortUpdatesExtraKey] != false,
	}
	plan.captureClientOptions(source)
	return plan
}

func (s *OpenAIGatewayService) freezeOpenAIHTTPProtocol(c *gin.Context, account *Account, model string, body []byte) {
	if s == nil || c == nil || !usesOpenAIOAuthHTTPOptions(account) {
		return
	}
	if isOpenAIResponsesCompactPath(c) || gjson.GetBytes(body, "generate").Type == gjson.False {
		return
	}
	model = strings.TrimSpace(model)
	if model == "" {
		return
	}
	if raw, ok := c.Get(openAIHTTPProtocolPlanKey); ok {
		if prev, valid := raw.(openAIHTTPProtocolPlan); valid {
			if prev.accountID == account.ID && prev.model == model {
				return
			}
			if prev.accountID != account.ID {
				ResetOpenAIRequestTimezoneTargets(c)
			}
		}
	}
	capabilities := effectiveCodexHTTPModelCapabilities(account, model, s.openAICodexModelCapabilities(openAICodexModelCapabilitiesNamespace(account), model), explicitOpenAIResponsesLiteHTTP(c, nil) || isOpenAIResponsesLiteWebSocketPayload(body))
	c.Set(openAIHTTPProtocolPlanKey, newOpenAIHTTPProtocolPlan(account, model, capabilities, body))
}

func (s *OpenAIGatewayService) prepareOpenAIHTTPProtocol(c *gin.Context, account *Account, body []byte, protocol, defaultModel string) {
	model := strings.TrimSpace(gjson.GetBytes(body, "model").String())
	switch protocol {
	case "messages":
		model = normalizeOpenAIModelForUpstream(account, resolveOpenAIForwardModel(account, NormalizeOpenAICompatRequestedModel(model), defaultModel))
	case "chat":
		model = normalizeOpenAIModelForUpstream(account, resolveOpenAIForwardModel(account, model, defaultModel))
	default:
		model = s.resolveOpenAIResponsesHTTPFinalModel(c, account, model)
	}
	s.freezeOpenAIHTTPProtocol(c, account, model, body)
}

// Match forwarding before model-sensitive normalization. Passthrough preserves
// the wire model except for compact fallback; normal Responses applies mapping.
func (s *OpenAIGatewayService) resolveOpenAIResponsesHTTPFinalModel(c *gin.Context, account *Account, model string) string {
	if shouldForwardOpenAIResponsesViaRawChatCompletions(account) {
		return resolveOpenAIAccountUpstreamModelForRequest(account, model, false)
	}
	if isOpenAIResponsesCompactPath(c) {
		if compactModel := s.resolveOpenAICompactFallbackModel(account, model); compactModel != "" {
			return compactModel
		}
	}
	if account != nil && account.IsOpenAIPassthroughEnabled() {
		return model
	}
	_, model = resolveOpenAIForwardMappedModels(account, model, isOpenAIResponsesCompactPath(c))
	return model
}

func frozenOpenAIHTTPModelCapabilities(c *gin.Context, account *Account, model string) (CodexModelCapabilities, bool) {
	plan, ok := frozenOpenAIHTTPProtocol(c, account, model)
	return plan.capabilities, ok
}

func frozenOpenAIHTTPProtocol(c *gin.Context, account *Account, model string) (openAIHTTPProtocolPlan, bool) {
	if c == nil || account == nil {
		return openAIHTTPProtocolPlan{}, false
	}
	raw, _ := c.Get(openAIHTTPProtocolPlanKey)
	plan, ok := raw.(openAIHTTPProtocolPlan)
	if !ok || plan.accountID != account.ID || plan.model != strings.TrimSpace(model) {
		return openAIHTTPProtocolPlan{}, false
	}
	return plan, true
}

func (s *OpenAIGatewayService) prepareOpenAIHTTPBridgeProtocol(c *gin.Context, account *Account, body, originalFrame []byte) ([]byte, *RequestTimezoneState) {
	if c == nil {
		return body, nil
	}
	source := body
	if len(originalFrame) > 0 {
		c.Set(openAIHTTPProtocolPlanKey, nil)
		ResetOpenAIRequestTimezoneTargets(c)
		source = originalFrame
	}
	s.freezeOpenAIHTTPProtocol(c, account, gjson.GetBytes(body, "model").String(), source)
	// Bridge turns retain the physical account route. A new connection/account
	// clears that route through the ordinary ingress path.
	FreezeOpenAIOutboundRoute(c, account)
	state, _ := RequestTimezoneStateFromContext(c)
	return body, state
}
