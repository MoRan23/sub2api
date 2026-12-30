package service

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

func codexHTTPOptionsRejection(message string) *http.Response {
	return &http.Response{
		StatusCode: http.StatusBadRequest,
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(strings.NewReader(message)),
	}
}

const missingInstructions400 = `{"error":{"message":"Missing required parameter: 'instructions'.","param":"instructions","code":"missing_required_parameter"}}`

func TestCodexHTTPOptionsRetryLimits(t *testing.T) {
	for _, test := range []struct {
		name, upstreamError string
		status, attempts    int
	}{
		{"required", missingInstructions400, 400, 2},
		{"detail", `{"detail":"Instructions are required"}`, 400, 2},
		{"nested", `{"error":{"message":"instructions is required","param":"input.0.instructions"}}`, 400, 1},
		{"unrelated", `{"error":{"message":"Invalid instructions"}}`, 400, 1},
		{"wrong status", missingInstructions400, 422, 1},
		{"already sent", missingInstructions400, 400, 1},
		{"visible output", missingInstructions400, 400, 1},
		{"api key", missingInstructions400, 400, 1},
		{"personal access token", missingInstructions400, 400, 1},
		{"truncated", strings.TrimSuffix(missingInstructions400, "}"), 400, 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			account := newOpenAIIdentityPathOAuthAccount(65)
			switch test.name {
			case "api key":
				account = newOpenAIIdentityPathAPIKeyAccount(65)
			case "personal access token":
				account = newOpenAIIdentityPathPATAccount(65)
			}
			body := []byte(`{"model":"gpt-6.2-sol","stream":true,"instructions":"","input":[{"type":"message","role":"developer","content":"existing"},{"role":"user","content":"hi"}]}`)
			if test.name == "already sent" {
				body = []byte(`{"model":"gpt-6.2-sol","stream":true,"instructions":"stay","input":"hi"}`)
			}
			c, _ := newOpenAIIdentityPathContext(t, "/v1/responses", body, 65)
			first := codexHTTPOptionsRejection(test.upstreamError)
			first.StatusCode = test.status
			upstream := &httpUpstreamRecorder{responses: []*http.Response{first, codexHTTPOptionsRejection(missingInstructions400)}}
			svc, _ := newOpenAIIdentityPathService(t, false, upstream)
			svc.accountRepo = newAuthorizedOpenAIOAuthTestRepo(account)
			if test.name == "visible output" {
				_, err := c.Writer.WriteString("data: delivered\n\n")
				require.NoError(t, err)
			}
			_, err := svc.Forward(context.Background(), c, account, body)
			require.Error(t, err)
			require.Len(t, upstream.requests, test.attempts)
			if test.name == "already sent" || test.name == "api key" || test.name == "personal access token" {
				require.Equal(t, gjson.GetBytes(body, "instructions").Raw, gjson.GetBytes(upstream.decodedBody(t, 0), "instructions").Raw)
			}
		})
	}
}

func TestCodexHTTPOptionsModelDecisions(t *testing.T) {
	const model = "gpt-6.2-sol"
	const enabled = `,"supports_reasoning_effort_updates":true,"supports_reasoning_summary_parameter":true`
	const disabled = `,"supports_reasoning_effort_updates":false,"supports_reasoning_summary_parameter":false`
	const explicit = `,"stream_options":{"reasoning_summary_delivery":"sequential_cutoff"},"include":["output.encrypted_content","output.encrypted_content"]`
	for _, tc := range []struct {
		name, manifest, extras, client string
		updates                        int
		effort                         string
		summary, replay                bool
	}{
		{"default", enabled, `{}`, "", 2, "high", true, false},
		{"unknown", "", "{}", "", 2, "high", false, false},
		{"unsupported", disabled, `{"openai_output_token_replay":true}`, explicit, 0, "low", false, true},
		{"only update removed", disabled, `{}`, "", 0, "", false, false},
		{"lower ceiling", disabled, `{}`, "", 0, "medium", false, false},
		{"switches", enabled, `{"openai_concurrent_reasoning_summaries":false,"openai_reasoning_effort_updates":false,"openai_output_token_replay":true}`, "", 3, "high", false, true},
		{"explicit", enabled, `{"openai_concurrent_reasoning_summaries":false}`, explicit, 2, "high", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			account := newOpenAIIdentityPathOAuthAccount(65)
			require.NoError(t, json.Unmarshal([]byte(tc.extras), &account.Extra))
			body := []byte(`{"model":"gpt-6.2-sol","stream":true,"reasoning":{"summary":"auto","effort":"low"},"input":[
				{"role":"developer","content":"keep"},
				{"type":"configuration_update","reasoning":{"effort":"low"}},
				{"type":"configuration_update","reasoning":{"effort":"medium"}},
				{"role":"user","content":"hi"},
				{"type":"configuration_update","reasoning":{"effort":"high"}}
			]` + tc.client + `}`)
			base := context.Background()
			switch tc.name {
			case "only update removed":
				body = []byte(strings.Replace(string(body), `"summary":"auto","effort":"low"`, `"summary":"auto"`, 1))
			case "lower ceiling":
				body = []byte(strings.Replace(string(body), `"summary":"auto","effort":"low"`, `"summary":"auto","effort":"high"`, 1))
				base = WithOpenAIReasoningEffortPolicy(base, "medium", nil, "")
			}
			c, _ := newOpenAIIdentityPathContext(t, "/v1/responses", body, 65)
			c.Set("api_key", &APIKey{ID: 65, UserID: 17})
			upstream := &httpUpstreamRecorder{resp: openAICompatSSECompletedResponse("resp_effort", model)}
			svc, _ := newOpenAIIdentityPathService(t, false, upstream)
			svc.accountRepo = newAuthorizedOpenAIOAuthTestRepo(account)
			account, err := ResolveOpenAIOAuthCredentialAccount(context.Background(), svc.accountRepo, account, "")
			require.NoError(t, err)
			svc.codexModelCapabilities.observeManifest(openAICodexModelCapabilitiesNamespace(account), []byte(`{"models":[{"slug":"gpt-6.2-sol"`+tc.manifest+`}]}`), time.Now())
			ctx, err := svc.PrepareOpenAIReasoningEffortContext(base, c, body, account)
			require.NoError(t, err)
			result, err := svc.Forward(ctx, c, account, body)
			require.NoError(t, err)
			sent := parseRawJSONView(upstream.decodedBody(t, 0))
			updates := sent.Get(`input.#(type=="configuration_update")#`).Array()
			require.Len(t, updates, tc.updates)
			if tc.updates == 2 {
				require.Equal(t, "medium", updates[0].Get("reasoning.effort").Str)
			}
			require.Equal(t, tc.summary, sent.Get("stream_options.reasoning_summary_delivery").Str == "sequential_cutoff")
			require.Equal(t, tc.replay, len(sent.Get(`include.#(=="output.encrypted_content")#`).Array()) == 1)
			if tc.effort == "" {
				require.Nil(t, result.ReasoningEffort)
			}
			if tc.effort != "" {
				require.NotNil(t, result.ReasoningEffort)
				require.Equal(t, tc.effort, *result.ReasoningEffort)
			}
			if tc.updates == 0 {
				require.Equal(t, tc.effort, sent.Get("reasoning.effort").Str)
			}
			require.NoError(t, svc.RecordOpenAIResponseEffort(ctx, c, body, "resp_effort", account))
			state, found, err := svc.getOpenAIWSStateStore().(OpenAIResponseEffortStore).GetResponseEffort(ctx, getOpenAIGroupIDFromContext(c), 17, "resp_effort")
			require.NoError(t, err)
			require.True(t, found)
			require.Equal(t, tc.effort, state.Effort.Value)
			require.Equal(t, tc.updates > 0, state.Override)
		})
	}
}

func TestCodexHTTPOptionsRemoteCompactionV2(t *testing.T) {
	account := newOpenAIIdentityPathOAuthAccount(72)
	body := []byte(`{"model":"gpt-6.2-sol","stream":true,"instructions":"","request_country":"US","input":[{"type":"message","role":"developer","content":"keep me"},{"type":"message","role":"user","content":"hi"},{"type":"compaction_trigger"}]}`)
	c, _ := newOpenAIIdentityPathContext(t, "/v1/responses", body, 72)
	MarkOpenAINativeCompactionV2(c)
	c.Request.Header.Set("x-codex-beta-features", "remote_compaction_v2")
	upstream := &httpUpstreamRecorder{resp: deepSeekForwardHTTPResponse(deepSeekTestFrame(`{"type":"response.completed","response":{"id":"resp_compacted","output":[{"type":"compaction","encrypted_content":"summary"}],"usage":{"input_tokens":7,"output_tokens":3}}}`), "text/event-stream")}
	svc, _ := newOpenAIIdentityPathService(t, false, upstream)
	svc.accountRepo = newAuthorizedOpenAIOAuthTestRepo(account)
	_, err := svc.Forward(context.Background(), c, account, body)
	require.NoError(t, err)
	require.Len(t, upstream.requests, 1)
	wire := parseRawJSONView(upstream.lastBody)
	require.False(t, wire.Get("instructions").Exists())
	require.False(t, wire.Get("request_country").Exists())
	require.True(t, wire.Get(`input.#(type=="compaction_trigger")`).Exists())
	require.Contains(t, wire.Get("input").Raw, "keep me")
	require.Equal(t, "remote_compaction_v2", upstream.lastReq.Header.Get("x-codex-beta-features"))
}

func TestCodexHTTPOptionsCountryFollowsAttempt(t *testing.T) {
	resolver := NewOpenAIEgressLocationService(nil)
	t.Cleanup(resolver.Stop)
	svc := &OpenAIGatewayService{egressLocationService: resolver}
	c, _ := newOpenAIIdentityPathContext(t, "/v1/responses", nil, 65)
	account := egressTimezoneAccount(t, resolver, 91, "Asia/Tokyo", "Japan", "Tokyo", "Tokyo")
	country := func(a *Account) string {
		svc.freezeOpenAIHTTPProtocol(c, a, "gpt-6.2-sol", nil)
		plan, ok := frozenOpenAIHTTPProtocol(c, a, "gpt-6.2-sol")
		require.True(t, ok)
		return svc.codexHTTPMeasuredCountry(c, a, plan)
	}
	require.Equal(t, "JP", country(account))
	route := OpenAIOutboundRouteForAccount(c, account)
	resolver.ObserveResult(route, egressLocationTestInfo("203.0.113.8", time.Now()), nil)
	require.Equal(t, "JP", country(account), "retries stay pinned")
	other := *account
	other.ID++
	require.Equal(t, "DE", country(&other), "a new account resolves again")
	clearRoute := func(id int64, age time.Duration) {
		ClearOpenAIOutboundRoute(c)
		other.Proxy = &Proxy{ID: id, Protocol: "http", Host: "proxy.example", Port: 8000 + int(id)}
		other.ProxyID = &other.Proxy.ID
		resolver.ObserveResult(OpenAIEgressRoute{ProxyID: id, ProxyURL: other.Proxy.URL()}, egressLocationTestInfo("203.0.113.9", time.Now().Add(-age)), nil)
	}
	clearRoute(92, 2*time.Hour)
	require.Empty(t, country(&other), "expired exit")
	clearRoute(93, time.Minute)
	require.Equal(t, "DE", country(&other))
	require.Empty(t, country(newOpenAIIdentityPathOAuthAccount(94)), "the fallback is not a measured country")
}

func TestCodexHTTPOptionsStrictSchemaAndHistory(t *testing.T) {
	const schema = `{"type":"object","minProperties":1,"properties":{"list":{"items":{"enum":[9007199254740993]},"uniqueItems":true}}}`
	const history = `[{"type":"message","role":"developer","content":"leave me"},
	{"type":"message","role":"user","content":[{"type":"input_image","image_url":"https://example.com/a","detail":"original"}],"internal_chat_message_metadata_passthrough":{"executed_tool_calls":[{"tool_result":"private"}]}},
	{"type":"reasoning","summary":[{"type":"summary_text","text":"summary"}],"encrypted_content":"opaque"},
	{"type":"function_call","name":"read","call_id":"call_123","arguments":"{}"},
	{"type":"function_call_output","call_id":"call_123","output":[{"type":"input_image","image_url":"https://example.com/b","detail":"original"}]}]`
	for _, tc := range []struct{ name, manifest, detail string }{
		{"lite", `,"use_responses_lite":true,"supports_image_detail_original":true`, ""},
		{"unsupported", `,"supports_image_detail_original":false`, "high"},
		{"unknown", "", "original"},
		{"supported", `,"supports_image_detail_original":true`, "original"},
		{"chat", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			account := newOpenAIIdentityPathOAuthAccount(79)
			body := []byte(`{"model":"gpt-6.2-sol","stream":true,"input":` + history + `,"prompt_cache_options":{"ttl":"30m"},"text":{"format":{"type":"json_schema","name":"test","strict":true,"schema":` + schema + `}}}`)
			path := "/v1/responses"
			if tc.name == "chat" {
				path = "/v1/chat/completions"
				body = []byte(`{"model":"gpt-6.2-sol","stream":true,"messages":[{"role":"user","content":"hi"}],"prompt_cache_options":{"ttl":"30m"},"response_format":{"type":"json_schema","json_schema":{"name":"test","strict":true,"schema":` + schema + `}}}`)
			}
			c, _ := newOpenAIIdentityPathContext(t, path, body, 79)
			upstream := &httpUpstreamRecorder{resp: openAICompatSSECompletedResponse("resp_schema", "gpt-6.2-sol")}
			svc, _ := newOpenAIIdentityPathService(t, false, upstream)
			svc.accountRepo = newAuthorizedOpenAIOAuthTestRepo(account)
			account, err := ResolveOpenAIOAuthCredentialAccount(context.Background(), svc.accountRepo, account, "")
			require.NoError(t, err)
			svc.codexModelCapabilities.observeManifest(openAICodexModelCapabilitiesNamespace(account), []byte(`{"models":[{"slug":"gpt-6.2-sol"`+tc.manifest+`}]}`), time.Now())
			switch tc.name {
			case "chat":
				_, err = svc.ForwardAsChatCompletions(context.Background(), c, account, body, "", "")
			default:
				_, err = svc.Forward(context.Background(), c, account, body)
			}
			require.NoError(t, err)
			wire := parseRawJSONView(upstream.lastBody)
			require.Equal(t, "30m", wire.Get("prompt_cache_options.ttl").Str)
			require.True(t, wire.Get("text.format.strict").Bool())
			require.JSONEq(t, schema, wire.Get("text.format.schema").Raw)
			require.Equal(t, "9007199254740993", wire.Get("text.format.schema.properties.list.items.enum.0").Raw)
			if tc.name == "chat" {
				return
			}
			require.NotContains(t, wire.Get("input").Raw, "internal_chat_message_metadata_passthrough")
			require.Equal(t, "opaque", wire.Get(`input.#(type=="reasoning").encrypted_content`).Str)
			require.Equal(t, "summary", wire.Get(`input.#(type=="reasoning").summary.0.text`).Str)
			require.Equal(t, "fc_123", wire.Get(`input.#(type=="function_call").call_id`).Str)
			require.Equal(t, "fc_123", wire.Get(`input.#(type=="function_call_output").call_id`).Str)
			for _, path := range []string{`input.#(role=="user").content.0`, `input.#(type=="function_call_output").output.0`} {
				part := wire.Get(path)
				require.Equal(t, "input_image", part.Get("type").Str)
				require.Equal(t, tc.detail, part.Get("detail").Str)
				require.Equal(t, tc.detail != "", part.Get("detail").Exists())
			}
		})
	}
}

func TestCodexHTTPOptionsNoHistoryRetryAfterInstructions(t *testing.T) {
	for _, extras := range []string{`{}`, `{"openai_passthrough":true}`} {
		account := newOpenAIIdentityPathOAuthAccount(84)
		require.NoError(t, json.Unmarshal([]byte(extras), &account.Extra))
		body := []byte(`{"model":"gpt-6.2-sol","stream":true,"instructions":"","input":[{"type":"message","role":"developer","content":"existing"},{"type":"reasoning","summary":[],"encrypted_content":"opaque"},{"role":"user","content":"hi"}]}`)
		c, _ := newOpenAIIdentityPathContext(t, "/v1/responses", body, 84)
		upstream := &httpUpstreamRecorder{responses: []*http.Response{
			codexHTTPOptionsRejection(missingInstructions400),
			codexHTTPOptionsRejection(`{"error":{"message":"This request contains account-bound history or file references"}}`),
			openAICompatSSECompletedResponse("resp_unwanted", "gpt-6.2-sol"),
		}}
		svc, _ := newOpenAIIdentityPathService(t, false, upstream)
		svc.accountRepo = newAuthorizedOpenAIOAuthTestRepo(account)
		_, err := svc.Forward(context.Background(), c, account, body)
		require.Error(t, err)
		require.Len(t, upstream.requests, 2)
		require.Equal(t, `""`, gjson.GetBytes(upstream.lastBody, "instructions").Raw)
	}
}

func TestCodexHTTPOptionsInstallationScope(t *testing.T) {
	const id = transportTestPinnedInstallationID
	for _, tc := range []struct{ name, auth, host, pin, bodyID string }{
		{"missing auth", "", "", id, id},
		{"unexpected host", "Bearer fixture", "other.example", id, id},
		{"invalid pin", "Bearer fixture", "", "invalid", "invalid"},
		{"different metadata", "Bearer fixture", "", id, "11111111-2222-4333-8444-555555555556"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodPost, chatgptCodexURL, nil)
			require.NoError(t, err)
			req.Host = tc.host
			req.Header.Set("Authorization", tc.auth)
			req.Header.Set(codexInstallationIDKey, "caller")
			req.Header.Set("x-oai-attestation", "unverified")
			plan := OpenAIOAuthIdentityPlan{InstallationEnabled: true, InstallationPolicy: OpenAIOAuthInstallationAccountPin, InstallationID: tc.pin}
			applyCodexHTTPInstallation(req, plan, []byte(`{"client_metadata":{"x-codex-installation-id":"`+tc.bodyID+`"}}`))
			require.Empty(t, req.Header.Get(codexInstallationIDKey))
			require.Empty(t, req.Header.Get("x-oai-attestation"))
		})
	}
}

func TestCodexHTTPOptionsProbeRetainsUpstreamReadError(t *testing.T) {
	account := newOpenAIIdentityPathOAuthAccount(64)
	body := []byte(`{"model":"gpt-6.2-sol","stream":true,"instructions":"","input":[{"role":"developer","content":"existing"},{"role":"user","content":"hi"}]}`)
	c, _ := newOpenAIIdentityPathContext(t, "/v1/responses", body, 64)
	rejection := codexHTTPOptionsRejection("")
	reader := &passthroughCloseTrackingReadCloser{Reader: io.MultiReader(strings.NewReader(missingInstructions400), iotest.ErrReader(io.ErrUnexpectedEOF))}
	rejection.Body = reader
	upstream := &httpUpstreamRecorder{resp: rejection}
	svc, _ := newOpenAIIdentityPathService(t, false, upstream)
	svc.accountRepo = newAuthorizedOpenAIOAuthTestRepo(account)
	svc.prepareOpenAIHTTPProtocol(c, account, body, "responses", "")
	req, err := svc.buildUpstreamRequest(c.Request.Context(), c, account, body, "oauth-token", true, "", false)
	require.NoError(t, err)
	resp, err := svc.doOpenAIResponsesHTTP(c, req, "", account, body, nil, openAIResponsesRejectedFieldRetryStateForRequest(c, body))
	require.NoError(t, err)
	raw, err := svc.readUpstreamErrorBodyWithError(resp)
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	require.Equal(t, missingInstructions400, string(raw))
	require.NoError(t, resp.Body.Close())
	require.True(t, reader.closed)
	require.Len(t, upstream.requests, 1)
}

func TestCodexHTTPOptionsAllEntrypoints(t *testing.T) {
	for _, route := range []string{"responses", "passthrough", "chat", "messages", "bridge"} {
		t.Run(route, func(t *testing.T) {
			enableOpenAIIdentityPathFingerprintObservation(t)
			resolver := NewOpenAIEgressLocationService(nil)
			t.Cleanup(resolver.Stop)
			account := egressTimezoneAccount(t, resolver, 91, "Asia/Tokyo", "Japan", "Tokyo", "Tokyo")
			require.NoError(t, json.Unmarshal([]byte(`{"openai_output_token_replay":true,"codex_request_compression":true,"openai_installation_pin_enabled":true}`), &account.Extra))
			path := "/v1/responses"
			const model = "gpt-6.2-sol"
			const common = `"model":"gpt-6.2-sol","stream":true,"request_country":"DE","prompt_cache_options":{"ttl":"12h"}`
			const conversation = `"instructions":"","input":[{"type":"message","role":"developer","content":"Caller instructions"},{"role":"user","content":"hello"}]`
			body := []byte(`{` + common + `,` + conversation + `}`)
			switch route {
			case "passthrough":
				account.Extra["openai_passthrough"] = true
			case "chat", "messages":
				path = "/v1/chat/completions"
				if route == "messages" {
					path = "/v1/messages"
				}
				body = []byte(`{` + common + `,"max_tokens":32,"messages":[{"role":"user","content":"hello"}]}`)
			case "bridge":
				body = []byte(`{"type":"response.create",` + common + `,` + conversation + `}`)
			}
			c, _ := newOpenAIIdentityPathContext(t, path, body, 91)
			c.Request.Header.Set("x-oai-attestation", "client-proof")
			upstream := &httpUpstreamRecorder{responses: []*http.Response{
				codexHTTPOptionsRejection(missingInstructions400), openAICompatSSECompletedResponse("resp_options", model),
			}}
			svc, _ := newOpenAIIdentityPathService(t, false, upstream)
			svc.accountRepo = newAuthorizedOpenAIOAuthTestRepo(account)
			svc.egressLocationService = resolver
			ctx := context.Background()
			var result *OpenAIForwardResult
			var err error
			switch route {
			case "chat":
				result, err = svc.ForwardAsChatCompletions(ctx, c, account, body, "options", "")
			case "messages":
				result, err = svc.ForwardAsAnthropic(ctx, c, account, body, "options", "")
			case "bridge":
				capture := CaptureOpenAIOAuthIdentity(c, body, "")
				SetOpenAIOAuthIdentityCapture(c, capture)
				plan, planErr := svc.GetOrResolveOpenAIOAuthOutboundIdentity(ctx, c, account, capture,
					OpenAIOAuthIdentityPlanOptions{TurnIdentityEnabled: true, ProjectionMode: OpenAIOAuthIdentityProjectionPassthrough, InstallationPolicy: OpenAIOAuthInstallationAccountPin}, nil)
				require.NoError(t, planErr)
				result, err = svc.proxyOpenAIWSHTTPBridgeTurn(ctx, c, account, "oauth-token", body, len(body),
					model, "", "", "", "", 1, nil, func([]byte) error { return nil }, &plan)
			default:
				result, err = svc.Forward(ctx, c, account, body)
			}
			require.NoError(t, err, "attempts: %d", len(upstream.requests))
			require.Len(t, upstream.requests, 2)
			require.Equal(t, 5, result.Usage.InputTokens)
			require.Equal(t, 2, result.Usage.OutputTokens)
			observations := SnapshotFingerprintObservations(0)
			require.Len(t, observations, 2)
			for _, observation := range observations {
				require.Equal(t, account.ID, observation.AccountID)
				require.Equal(t, upstream.requests[0].Header.Get("session-id"), observation.SessionID)
			}
			first, retry := upstream.decodedBody(t, 0), upstream.decodedBody(t, 1)
			require.False(t, gjson.GetBytes(first, "instructions").Exists())
			require.Equal(t, "JP", gjson.GetBytes(first, "request_country").Str)
			require.Equal(t, "12h", gjson.GetBytes(first, "prompt_cache_options.ttl").Str)
			require.True(t, gjson.GetBytes(first, `include.#(=="output.encrypted_content")`).Exists())
			for _, req := range upstream.requests {
				require.Equal(t, "zstd", req.Header.Get("Content-Encoding"))
				require.Empty(t, req.Header.Get("x-oai-attestation"))
				require.NotEmpty(t, req.Header.Get(codexInstallationIDKey))
				require.Equal(t, gjson.GetBytes(first, "client_metadata."+codexInstallationIDKey).Str, req.Header.Get(codexInstallationIDKey))
				require.Equal(t, upstream.requests[0].Header.Get("session-id"), req.Header.Get("session-id"))
				require.Equal(t, upstream.requests[0].Header.Get("Authorization"), req.Header.Get("Authorization"))
			}
			expected, err := sjson.SetBytes(first, "instructions", "")
			require.NoError(t, err)
			require.JSONEq(t, string(expected), string(retry))
		})
	}
}
