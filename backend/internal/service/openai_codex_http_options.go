package service

import (
	"bytes"
	"context"
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const codexOutputReplayInclude = "output.encrypted_content"

// Converters may discard extensions or simplify JSON schemas before selecting
// the upstream transport. Retain only explicit protocol options, never history.
func (p *openAIHTTPProtocolPlan) captureClientOptions(body []byte) {
	parseRawJSONView(body).ForEach(func(key, value gjson.Result) bool {
		switch key.Str {
		case "include":
			p.explicitReplay = value.IsArray() && value.Get(`#(=="output.encrypted_content")`).Exists()
		case "stream_options":
			p.explicitSummaryDelivery = value.Get("reasoning_summary_delivery").Str == "sequential_cutoff"
		case "prompt_cache_options":
			if ttl := value.Get("ttl").Str; ttl == "30m" || ttl == "12h" {
				p.cacheTTL = strings.Clone(ttl)
			}
		case "text", "response_format", "output_config":
			format := value
			if key.Str != "response_format" {
				format = value.Get("format")
			}
			if format.Get("type").Str != "json_schema" {
				return true
			}
			if nested := format.Get("json_schema"); nested.IsObject() {
				format = nested
			}
			if schema := format.Get("schema"); format.Get("strict").Type == gjson.True && schema.IsObject() {
				p.strictSchema = strings.Clone(schema.Raw)
			}
		}
		return true
	})
}

func trustedOAuthResponsesRequest(req *http.Request) bool {
	return isCodexResponsesUpstreamRequest(req) && req.URL.User == nil && req.URL.Fragment == "" &&
		(req.Host == "" || strings.EqualFold(req.Host, req.URL.Host))
}

func applyCodexHTTPInstallation(req *http.Request, plan OpenAIOAuthIdentityPlan, body []byte) {
	deleteOpenAIHeaderEqualFold(req.Header, codexInstallationIDKey)
	// Responses has no verified, account-bound attestation source. In particular
	// neither caller-supplied values nor Live certificates are transferable.
	deleteOpenAIHeaderEqualFold(req.Header, "x-oai-attestation")
	if !trustedOAuthResponsesRequest(req) || !plan.InstallationEnabled || plan.InstallationPolicy != OpenAIOAuthInstallationAccountPin {
		return
	}
	auth := strings.Fields(req.Header.Get("Authorization"))
	if len(auth) != 2 || !strings.EqualFold(auth[0], "Bearer") {
		return
	}
	id := normalizeCodexInstallationID(plan.InstallationID)
	if id != "" && gjson.GetBytes(body, "client_metadata."+codexInstallationIDKey).Str == id {
		req.Header.Set(codexInstallationIDKey, id)
	}
}

func (s *OpenAIGatewayService) codexHTTPMeasuredCountry(c *gin.Context, account *Account, plan openAIHTTPProtocolPlan) string {
	_, snapshot := s.resolveOpenAIRequestTimezoneTarget(c, account)
	if snapshot == nil {
		return ""
	}
	if plan.countryRoute == snapshot.RouteKey {
		return plan.country
	}
	plan.countryRoute, plan.country = snapshot.RouteKey, ""
	if snapshot.Status == "fresh" && snapshot.Source == snapshot.RouteType+"_exit" && s.egressLocationService != nil {
		age := s.egressLocationService.now().Sub(snapshot.CheckedAt)
		if age >= 0 && age < openAIEgressLocationFreshTTL && snapshot.CountryCode != "XX" {
			// validOpenAIEgressGeo validates the two letters before publication.
			plan.country = snapshot.CountryCode
		}
	}
	if c != nil {
		c.Set(openAIHTTPProtocolPlanKey, plan)
	}
	return plan.country
}

func (p openAIHTTPProtocolPlan) normalizeReplay(body []byte, include gjson.Result) ([]byte, error) {
	if !include.Exists() || include.Type == gjson.Null {
		if p.outputReplay || p.explicitReplay {
			return sjson.SetBytes(body, "include", []string{codexOutputReplayInclude})
		}
		return body, nil
	}
	if !include.IsArray() {
		return body, nil
	}
	seen, duplicate := false, false
	var items []string
	include.ForEach(func(_, item gjson.Result) bool {
		if item.Str == codexOutputReplayInclude {
			if seen {
				duplicate = true
				return true
			}
			seen = true
		}
		items = append(items, item.Raw)
		return true
	})
	if duplicate {
		return sjson.SetRawBytes(body, "include", []byte("["+strings.Join(items, ",")+"]"))
	}
	if !seen && (p.outputReplay || p.explicitReplay) {
		return sjson.SetBytes(body, "include.-1", codexOutputReplayInclude)
	}
	return body, nil
}

func (p openAIHTTPProtocolPlan) normalizeImageDetails(item gjson.Result) (string, error) {
	raw := item.Raw
	for _, field := range []string{"content", "output"} {
		parts := item.Get(field)
		if !parts.IsArray() {
			continue
		}
		for index, part := range parts.Array() {
			detail := part.Get("detail")
			if part.Get("type").Str != "input_image" || !detail.Exists() {
				continue
			}
			path := field + "." + strconv.Itoa(index) + ".detail"
			var err error
			switch {
			case p.capabilities.UseResponsesLite:
				raw, err = sjson.Delete(raw, path)
			case detail.Str == "original":
				raw, err = sjson.Set(raw, path, "high")
			}
			if err != nil {
				return "", err
			}
		}
	}
	return raw, nil
}

func (p openAIHTTPProtocolPlan) normalizeInput(ctx context.Context, body []byte) ([]byte, error) {
	caps := p.capabilities
	adjustImages := caps.UseResponsesLite || (caps.SupportsImageDetailOriginal != nil && !*caps.SupportsImageDetailOriginal)
	if !bytes.Contains(body, []byte(responsesConfigurationUpdate)) && !(adjustImages && bytes.Contains(body, []byte("input_image"))) && !JSONMayEscapePlainASCII(body) {
		return body, nil
	}
	input := parseRawJSONView(body).Get("input")
	if !input.IsArray() {
		return body, nil
	}
	reject := caps.SupportsReasoningEffortUpdates != nil && !*caps.SupportsReasoningEffortUpdates
	var items []string
	var changed, dropped, previousUpdate bool
	var err error
	input.ForEach(func(_, item gjson.Result) bool {
		kind := item.Get("type").Str
		update := kind == responsesConfigurationUpdate
		if update && reject {
			changed = true
			dropped = dropped || item.Get("reasoning.effort").Exists()
			return true
		}
		if update && previousUpdate && p.effortUpdates {
			items[len(items)-1] = item.Raw
			changed = true
			return true
		}
		previousUpdate = update
		raw := item.Raw
		hasImageParts := kind == "message" || kind == "" || kind == "function_call_output" || kind == "custom_tool_call_output"
		if adjustImages && hasImageParts && (strings.Contains(raw, "detail") || strings.Contains(raw, `\u`)) {
			raw, err = p.normalizeImageDetails(item)
			if err != nil {
				return false
			}
			changed = changed || raw != item.Raw
		}
		items = append(items, raw)
		return true
	})
	if err != nil || !changed {
		return body, err
	}
	body = replaceOpenAIRawInput(body, input, items)
	// Removing an unsupported update reveals a previously inactive effort.
	// Apply the bound policy to that selection, not the stale input index.
	if dropped {
		state := currentOpenAIEffortState(ctx)
		if state != nil {
			state.httpUpdatesFiltered = true
		}
		if policy, ok := ctx.Value(openAIReasoningEffortPolicyContextKey{}).(openAIReasoningEffortPolicy); ok {
			var inherited *openAIEffortRequestState
			if state != nil {
				inherited = &openAIEffortRequestState{previousID: state.previousID, found: state.found, inherited: state.inherited}
			}
			var adjusted bool
			body, adjusted, err = applyBoundEffortPolicy(ctx, body, inherited, policy, p.model)
			if adjusted && inherited != nil && inherited.override {
				return nil, &ReasoningEffortContinuationError{Reason: "model cannot update inherited effort; resend a complete request"}
			}
		}
	}
	return body, err
}

func (p openAIHTTPProtocolPlan) normalizeHTTPBody(ctx context.Context, body []byte, country string) ([]byte, error) {
	view := parseRawJSONView(body)
	// Traverse the often large input only once when reading top-level options.
	var instructions, requestCountry, include, summary, stream, delivery, options gjson.Result
	view.ForEach(func(key, value gjson.Result) bool {
		switch key.Str {
		case "instructions":
			instructions = value
		case "request_country":
			requestCountry = value
		case "include":
			include = value
		case "reasoning":
			summary = value.Get("summary")
		case "stream":
			stream = value
		case "stream_options":
			delivery = value
		case "prompt_cache_options":
			options = value
		}
		return true
	})
	var err error
	if instructions.Type == gjson.String && instructions.Str == "" {
		body, err = sjson.DeleteBytes(body, "instructions")
		if err != nil {
			return nil, err
		}
	}
	if country != "" && requestCountry.Str != country {
		body, err = sjson.SetBytes(body, "request_country", country)
	}
	if country == "" && requestCountry.Exists() {
		body, err = sjson.DeleteBytes(body, "request_country")
	}
	if err != nil {
		return nil, err
	}
	body, err = p.normalizeReplay(body, include)
	if err != nil {
		return nil, err
	}
	summarySupport := p.capabilities.SupportsReasoningSummaryParameter
	validSummary := summary.Str == "auto" || summary.Str == "concise" || summary.Str == "detailed"
	switch {
	case summarySupport != nil && !*summarySupport:
		if summary.Exists() {
			body, err = sjson.DeleteBytes(body, "reasoning.summary")
			if err != nil {
				return nil, err
			}
		}
		if delivery.Exists() {
			body, err = sjson.DeleteBytes(body, "stream_options")
		}
	case stream.Type == gjson.True && !delivery.Exists() &&
		(p.explicitSummaryDelivery || p.concurrentSummaries && summarySupport != nil && validSummary):
		body, err = sjson.SetBytes(body, "stream_options.reasoning_summary_delivery", "sequential_cutoff")
	}
	if err != nil {
		return nil, err
	}
	ttl := options.Get("ttl").Str
	if ttl != "30m" && ttl != "12h" {
		ttl = p.cacheTTL
	}
	switch {
	case ttl == "" && options.Exists():
		body, err = sjson.DeleteBytes(body, "prompt_cache_options")
	case ttl != "" && options.Raw != `{"ttl":"`+ttl+`"}`:
		body, err = sjson.SetBytes(body, "prompt_cache_options", map[string]string{"ttl": ttl})
	}
	if err != nil {
		return nil, err
	}
	if p.strictSchema != "" {
		for _, path := range []string{"text.format", "response_format.json_schema", "response_format"} {
			format := view.Get(path)
			if format.Get("strict").Type == gjson.True && format.Get("schema").Raw != p.strictSchema {
				body, err = sjson.SetRawBytes(body, path+".schema", []byte(p.strictSchema))
				if err != nil {
					return nil, err
				}
				break
			}
		}
	}
	return p.normalizeInput(ctx, body)
}
