package service

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func codexClientWindowPathUUID(t *testing.T) string {
	t.Helper()
	id, err := uuid.NewV7()
	require.NoError(t, err)
	return id.String()
}

func codexClientWindowPathBody(t *testing.T, ws bool, session string, number uint64, first, current, previous string, includeBlock bool) []byte {
	t.Helper()
	metadata, err := json.Marshal(map[string]any{
		"session_id": session, "thread_id": session,
		"turn_id": codexClientWindowPathUUID(t), "request_kind": "turn",
		"window_id":     fmt.Sprintf("%s:%d", session, number),
		"window_number": number, "context_window_id": current,
	})
	require.NoError(t, err)
	input := []any{}
	if includeBlock {
		input = append(input, map[string]any{
			"type": "message", "role": "developer",
			"content": []any{map[string]any{
				"type": "input_text", "text": contextWindowBodyPathBlock(first, current, previous),
			}},
		})
	}
	input = append(input, map[string]any{"role": "user", "content": "Continue the task."})
	body := map[string]any{
		"model": "gpt-5.4", "stream": true, "input": input,
		"client_metadata": map[string]any{openAIWSTurnMetadataHeader: string(metadata)},
	}
	if ws {
		body["type"] = "response.create"
	}
	encoded, err := json.Marshal(body)
	require.NoError(t, err)
	return encoded
}

// Build at the same transport seams as production. In particular, the bridge
// actually forwards its HTTP request through the in-process upstream recorder.
func codexClientWindowPathBuild(t *testing.T, transport string, svc *OpenAIGatewayService, upstream *httpUpstreamRecorder, account *Account, c *gin.Context, body []byte) ([]byte, OpenAIOAuthIdentityPlan) {
	t.Helper()
	if svc.accountRepo == nil {
		svc.accountRepo = newAuthorizedOpenAIOAuthTestRepo(account)
	}
	// HTTP and WS ingress capture once before routing; retain the same immutable
	// capture when rebuilding an already-started physical attempt.
	if _, captured := OpenAIOAuthIdentityCaptureFromContext(c); !captured {
		SetOpenAIOAuthIdentityCapture(c, CaptureOpenAIOAuthIdentity(c, body, ""))
	}
	var outbound []byte
	switch transport {
	case "http", "oauth_passthrough":
		var req *http.Request
		var err error
		if transport == "http" {
			req, err = svc.buildUpstreamRequest(c.Request.Context(), c, account, body, "oauth-token", true, "", false)
		} else {
			req, err = svc.buildUpstreamRequestOpenAIPassthrough(c.Request.Context(), c, account, body, "oauth-token")
		}
		require.NoError(t, err)
		require.NotContains(t, req.URL.Path, "/compact")
		outbound = readOpenAIIdentityPathRequestBody(t, req)
	case "websocket":
		c.Request.Method = http.MethodGet
		_, resolution, err := svc.buildOpenAIWSHeadersWithBody(c.Request.Context(), c, account, "oauth-token", OpenAIWSProtocolDecision{Transport: OpenAIUpstreamTransportResponsesWebsocketV2}, true, "", "", "", body, true)
		require.NoError(t, err)
		plan, err := svc.finalizeOpenAIOAuthWSWirePlan(c, account, resolution.OutboundIdentityPlan, body, openAIOAuthWSWireFinalizeOptions{FinalModel: "gpt-5.4"})
		require.NoError(t, err)
		outbound, err = svc.projectOpenAIOAuthWSFrame(c, account, plan, body)
		require.NoError(t, err)
	case "websocket_http_bridge":
		c.Request.Method = http.MethodGet
		upstream.resp = openAICompatSSECompletedResponse("resp_client_window_bridge", "gpt-5.4")
		frames := 0
		result, err := svc.proxyOpenAIWSHTTPBridgeTurn(c.Request.Context(), c, account, "oauth-token", body, len(body), "gpt-5.4", "", "", "", "", 1, nil, func([]byte) error { frames++; return nil })
		require.NoError(t, err)
		require.NotNil(t, result)
		require.Positive(t, frames)
		require.NotNil(t, upstream.lastReq)
		require.NotContains(t, upstream.lastReq.URL.Path, "/compact")
		outbound = bytes.Clone(upstream.lastBody)
		require.False(t, gjson.GetBytes(outbound, "type").Exists())
	default:
		t.Fatalf("unsupported test transport %q", transport)
	}
	plan, ok := OpenAIOAuthIdentityPlanFromContext(c)
	require.True(t, ok)
	require.True(t, plan.WireProfile.Finalized)
	require.Equal(t, CodexWireRequestTurn, plan.WireProfile.RequestKind)
	require.False(t, HasCompactionTriggerInInput(outbound))
	return outbound, plan
}

func requireCodexClientWindowPathProjection(t *testing.T, body []byte, plan OpenAIOAuthIdentityPlan, clientIDs ...string) {
	t.Helper()
	require.NoError(t, ValidateOpenAICodexWindowSnapshot(plan.Window))
	nested := gjson.GetBytes(body, "client_metadata.x-codex-turn-metadata").String()
	windowNumber := gjson.Get(nested, "window_number")
	require.Equal(t, gjson.Number, windowNumber.Type)
	require.Equal(t, plan.Window.Number, windowNumber.Uint())
	require.Equal(t, plan.Window.WindowID(), gjson.Get(nested, "window_id").String())
	require.Equal(t, plan.Window.ContextWindowID, gjson.Get(nested, "context_window_id").String())
	require.Equal(t, contextWindowBodyPathBlock(plan.Window.FirstContextWindowID, plan.Window.ContextWindowID, plan.Window.PreviousContextWindowID), gjson.GetBytes(body, "input.0.content.0.text").String())
	for _, clientID := range clientIDs {
		if clientID != "" {
			require.NotContains(t, string(body), clientID, "client window IDs must not escape through body or metadata")
		}
	}
}

func TestOpenAICodexClientWindowPathsTokenBudgetRollover(t *testing.T) {
	for _, transport := range []string{"http", "oauth_passthrough", "websocket", "websocket_http_bridge"} {
		t.Run(transport, func(t *testing.T) {
			upstream := &httpUpstreamRecorder{}
			svc, _ := newOpenAIIdentityPathService(t, true, upstream)
			// Existing identity convergence also handles client rollovers when the
			// newly added PAT History/Notes feature remains disabled.
			require.False(t, svc.settingService.IsOpenAICodexPATContextManagementEnabled(context.Background()))
			account := newOpenAIIdentityPathOAuthAccount(927300)
			svc.accountRepo = newAuthorizedOpenAIOAuthTestRepo(account)
			session := codexClientWindowPathUUID(t)
			clientIDs := []string{codexClientWindowPathUUID(t), codexClientWindowPathUUID(t), codexClientWindowPathUUID(t)}
			isWS := transport == "websocket" || transport == "websocket_http_bridge"
			var plans []OpenAIOAuthIdentityPlan
			var contexts []*gin.Context
			var bodies [][]byte
			for number := uint64(0); number < 3; number++ {
				previous := ""
				if number > 0 {
					previous = clientIDs[number-1]
				}
				body := codexClientWindowPathBody(t, isWS, session, number, clientIDs[0], clientIDs[number], previous, true)
				original := bytes.Clone(body)
				c, _ := newOpenAIIdentityPathContext(t, "/v1/responses", body, 927301)
				outbound, plan := codexClientWindowPathBuild(t, transport, svc, upstream, account, c, body)
				require.Equal(t, number, plan.Window.Number, "TokenBudget rollover must advance without any compact request")
				requireCodexClientWindowPathProjection(t, outbound, plan, clientIDs...)
				require.Equal(t, original, body)
				if number == 0 {
					require.Equal(t, plan.Window.ContextWindowID, plan.Window.FirstContextWindowID)
					require.Empty(t, plan.Window.PreviousContextWindowID)
				} else {
					require.Equal(t, plans[0].Window.FirstContextWindowID, plan.Window.FirstContextWindowID)
					require.Equal(t, plans[number-1].Window.ContextWindowID, plan.Window.PreviousContextWindowID)
					require.NotEqual(t, plans[number-1].Window.ContextWindowID, plan.Window.ContextWindowID)
					require.Equal(t, plans[0].Window.ThreadID, plan.Window.ThreadID)
					require.Equal(t, plans[0].WindowMappingKey, plan.WindowMappingKey)
				}
				plans = append(plans, plan)
				contexts = append(contexts, c)
				bodies = append(bodies, body)

				// A new inbound request with the same client window is idempotent.
				retry, _ := newOpenAIIdentityPathContext(t, "/v1/responses", body, 927301)
				retriedBody, retryPlan := codexClientWindowPathBuild(t, transport, svc, upstream, account, retry, body)
				require.Equal(t, plan.Window, retryPlan.Window)
				requireCodexClientWindowPathProjection(t, retriedBody, retryPlan, clientIDs...)
			}

			// Physical retries retain their original immutable snapshot even after
			// two later client windows have become current in the shared store.
			for number, c := range contexts {
				outbound, retryPlan := codexClientWindowPathBuild(t, transport, svc, upstream, account, c, bodies[number])
				require.Equal(t, plans[number].Window, retryPlan.Window)
				requireCodexClientWindowPathProjection(t, outbound, retryPlan, clientIDs...)
			}
		})
	}
}

func TestOpenAICodexClientWindowPathsSameWSConnectionFrames(t *testing.T) {
	for _, transport := range []string{"native_ws", "ws_v2_passthrough", "websocket_http_bridge"} {
		t.Run(transport, func(t *testing.T) {
			upstream := &httpUpstreamRecorder{}
			svc, _ := newOpenAIIdentityPathService(t, true, upstream)
			account := newOpenAIIdentityPathOAuthAccount(927306)
			svc.accountRepo = newAuthorizedOpenAIOAuthTestRepo(account)
			session := codexClientWindowPathUUID(t)
			clientIDs := []string{codexClientWindowPathUUID(t), codexClientWindowPathUUID(t), codexClientWindowPathUUID(t)}
			frames := []struct {
				body   []byte
				number uint64
				signal bool
			}{
				{codexClientWindowPathBody(t, true, session, 0, clientIDs[0], clientIDs[0], "", true), 0, true},
				{[]byte(`{"type":"response.create","model":"gpt-5.4","input":[{"role":"user","content":"continue"}]}`), 0, false},
				{codexClientWindowPathBody(t, true, session, 1, clientIDs[0], clientIDs[1], clientIDs[0], true), 1, true},
				{codexClientWindowPathBody(t, true, session, 2, clientIDs[0], clientIDs[2], clientIDs[1], false), 1, false},
				{codexClientWindowPathBody(t, true, session, 2, clientIDs[0], clientIDs[2], clientIDs[1], true), 2, true},
			}
			// One Gin context and pinned plan represent the established connection;
			// only the first frame gets the HTTP-aware ingress capture. Subsequent
			// frames follow the shared helper used by all three production loops.
			c, _ := newOpenAIIdentityPathContext(t, "/v1/responses", frames[0].body, 927307)
			c.Request.Method = http.MethodGet
			mode := OpenAIOAuthIdentityProjectionRegular
			if transport != "native_ws" {
				mode = OpenAIOAuthIdentityProjectionPassthrough
			}
			options := OpenAIOAuthIdentityPlanOptions{TurnIdentityEnabled: true, ProjectionMode: mode, InstallationPolicy: OpenAIOAuthInstallationAccountPin}
			project := func(body []byte, plan OpenAIOAuthIdentityPlan) ([]byte, OpenAIOAuthIdentityPlan) {
				if transport == "websocket_http_bridge" {
					upstream.resp = openAICompatSSECompletedResponse("resp_client_window_same_connection", "gpt-5.4")
					delivered := 0
					result, err := svc.proxyOpenAIWSHTTPBridgeTurn(c.Request.Context(), c, account, "oauth-token", body, len(body), "gpt-5.4", "", "", "", "", 1, nil, func([]byte) error { delivered++; return nil }, &plan)
					require.NoError(t, err)
					require.NotNil(t, result)
					require.Positive(t, delivered)
					require.NotContains(t, upstream.lastReq.URL.Path, "/compact")
					return bytes.Clone(upstream.lastBody), plan
				}
				final, err := svc.finalizeOpenAIOAuthWSWirePlan(c, account, plan, body, openAIOAuthWSWireFinalizeOptions{FinalModel: "gpt-5.4"})
				require.NoError(t, err)
				outbound, err := svc.projectOpenAIOAuthWSFrame(c, account, final, body)
				require.NoError(t, err)
				return outbound, final
			}
			var current *OpenAIOAuthIdentityPlan
			var plans []OpenAIOAuthIdentityPlan
			for index, frame := range frames {
				var capture OpenAIOAuthIdentityCapture
				if index == 0 {
					capture = CaptureOpenAIOAuthIdentity(c, frame.body, "")
				} else {
					capture = captureOpenAIWSFrameIdentity(frame.body, current)
					require.NotEqual(t, current.Capture.ContextWindowIDCandidate, capture.ContextWindowIDCandidate, "the next frame owns a fresh frozen candidate")
				}
				require.Equal(t, frame.signal, capture.ClientWindow.Valid)
				SetOpenAIOAuthIdentityCapture(c, capture)
				plan, err := svc.GetOrResolveOpenAIOAuthOutboundIdentity(c.Request.Context(), c, account, capture, options, current)
				require.NoError(t, err)
				outbound, plan := project(frame.body, plan)
				require.Equal(t, frame.number, plan.Window.Number)
				if frame.signal {
					requireCodexClientWindowPathProjection(t, outbound, plan, clientIDs...)
				} else {
					require.Equal(t, current.Window, plan.Window, "unmarked follow-up frames cannot replay the preceding signal")
				}
				if current != nil && current.Window.Number != plan.Window.Number {
					require.NotEqual(t, current.Window.ContextWindowID, plan.Window.ContextWindowID)
					require.Equal(t, current.Window.ContextWindowID, plan.Window.PreviousContextWindowID)
				}
				plans = append(plans, plan)
				current = &plans[len(plans)-1]
			}
			// A physical retry reuses the immutable frame capture and pinned plan,
			// even after subsequent frames advanced the shared server window.
			for index, frozen := range plans {
				SetOpenAIOAuthIdentityCapture(c, frozen.Capture)
				retried, err := svc.GetOrResolveOpenAIOAuthOutboundIdentity(c.Request.Context(), c, account, frozen.Capture, options, &frozen)
				require.NoError(t, err)
				outbound, retried := project(frames[index].body, retried)
				require.Equal(t, frozen.Window, retried.Window)
				if frames[index].signal {
					requireCodexClientWindowPathProjection(t, outbound, retried, clientIDs...)
				}
			}
		})
	}
}

func TestOpenAICodexClientWindowPathsGapRollbackAndBranch(t *testing.T) {
	for _, transport := range []string{"http", "oauth_passthrough", "websocket", "websocket_http_bridge"} {
		t.Run(transport, func(t *testing.T) {
			upstream := &httpUpstreamRecorder{}
			svc, _ := newOpenAIIdentityPathService(t, true, upstream)
			require.False(t, svc.settingService.IsOpenAICodexPATContextManagementEnabled(context.Background()))
			account := newOpenAIIdentityPathOAuthAccount(927304)
			svc.accountRepo = newAuthorizedOpenAIOAuthTestRepo(account)
			session := codexClientWindowPathUUID(t)
			first, skipped := codexClientWindowPathUUID(t), codexClientWindowPathUUID(t)
			gap, branch := codexClientWindowPathUUID(t), codexClientWindowPathUUID(t)
			clientIDs := []string{first, skipped, gap, branch}
			isWS := transport == "websocket" || transport == "websocket_http_bridge"
			steps := []struct {
				number            uint64
				current, previous string
			}{
				{0, first, ""},
				{2, gap, skipped},  // Two local compacts without an intervening request.
				{0, first, ""},     // Rewind restores the old client window.
				{1, branch, first}, // A new branch from the restored client window.
			}
			var plans []OpenAIOAuthIdentityPlan
			var contexts []*gin.Context
			var bodies [][]byte
			for index, step := range steps {
				body := codexClientWindowPathBody(t, isWS, session, step.number, first, step.current, step.previous, true)
				original := bytes.Clone(body)
				c, _ := newOpenAIIdentityPathContext(t, "/v1/responses", body, 927305)
				outbound, plan := codexClientWindowPathBuild(t, transport, svc, upstream, account, c, body)
				require.Equal(t, uint64(index), plan.Window.Number, "each accepted changed context advances one server generation, independent of the client ordinal")
				requireCodexClientWindowPathProjection(t, outbound, plan, clientIDs...)
				require.Equal(t, original, body)
				if index == 0 {
					require.Equal(t, plan.Window.ContextWindowID, plan.Window.FirstContextWindowID)
					require.Empty(t, plan.Window.PreviousContextWindowID)
				} else {
					require.Equal(t, plans[0].Window.FirstContextWindowID, plan.Window.FirstContextWindowID)
					require.Equal(t, plans[index-1].Window.ContextWindowID, plan.Window.PreviousContextWindowID)
					require.NotEqual(t, plans[index-1].Window.ContextWindowID, plan.Window.ContextWindowID)
					require.Equal(t, plans[0].Window.ThreadID, plan.Window.ThreadID)
					require.Equal(t, plans[0].WindowMappingKey, plan.WindowMappingKey)
				}
				plans = append(plans, plan)
				contexts = append(contexts, c)
				bodies = append(bodies, body)
				retry, _ := newOpenAIIdentityPathContext(t, "/v1/responses", body, 927305)
				retriedBody, retryPlan := codexClientWindowPathBuild(t, transport, svc, upstream, account, retry, body)
				require.Equal(t, plan.Window, retryPlan.Window)
				requireCodexClientWindowPathProjection(t, retriedBody, retryPlan, clientIDs...)
			}
			for index, c := range contexts {
				outbound, retryPlan := codexClientWindowPathBuild(t, transport, svc, upstream, account, c, bodies[index])
				require.Equal(t, plans[index].Window, retryPlan.Window, "physical retries retain the snapshot captured before later gaps and rewinds")
				requireCodexClientWindowPathProjection(t, outbound, retryPlan, clientIDs...)
			}
		})
	}
}

func TestOpenAICodexClientWindowPathsUnmarkedTurnCannotAdvance(t *testing.T) {
	for _, transport := range []string{"http", "oauth_passthrough", "websocket", "websocket_http_bridge"} {
		t.Run(transport, func(t *testing.T) {
			upstream := &httpUpstreamRecorder{}
			svc, _ := newOpenAIIdentityPathService(t, true, upstream)
			account := newOpenAIIdentityPathOAuthAccount(927302)
			svc.accountRepo = newAuthorizedOpenAIOAuthTestRepo(account)
			session := codexClientWindowPathUUID(t)
			first, next := codexClientWindowPathUUID(t), codexClientWindowPathUUID(t)
			isWS := transport == "websocket" || transport == "websocket_http_bridge"
			var initial OpenAICodexWindowSnapshot
			for number, current := range []string{first, next} {
				body := codexClientWindowPathBody(t, isWS, session, uint64(number), first, current, first, false)
				c, _ := newOpenAIIdentityPathContext(t, "/v1/responses", body, 927303)
				outbound, plan := codexClientWindowPathBuild(t, transport, svc, upstream, account, c, body)
				require.Zero(t, plan.Window.Number, "ordinary turn metadata alone cannot request a rollover")
				require.False(t, gjson.GetBytes(outbound, `input.#(role=="developer")`).Exists(), "ordinary turns do not acquire a context-window carrier")
				if number == 0 {
					initial = plan.Window
				} else {
					require.Equal(t, initial, plan.Window)
				}
			}
		})
	}
}
