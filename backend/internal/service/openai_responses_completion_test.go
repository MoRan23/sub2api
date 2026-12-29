//go:build unit

package service

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

const partialResponseRequest = `{"model":"gpt-5.6-sol","instructions":"Answer","stream":true,"input":[{"role":"user","content":"continue"}]}`

func forwardDeepSeekCompletion(t *testing.T, pass bool, stream string) (*OpenAIForwardResult, error, *gin.Context, string) {
	t.Helper()
	body := []byte(`{"model":"deepseek-v4.1-flash","store":false,"stream":true,"input":[{"role":"user","content":"continue"}]}`)
	resp := deepSeekForwardHTTPResponse(stream, "text/event-stream")
	resp.Header.Set("X-Request-Id", "req_delivery")
	upstream := &httpUpstreamRecorder{resp: resp}
	svc := openAIClientToolsTestService(upstream)
	svc.cache = &deepSeekForwardReplayCache{}
	account := deepSeekForwardAccount(PlatformOpenAI, APIProtocolResponses, pass, nil)
	delete(account.Extra, DeepSeekResponsesHistoryRepairExtraKey)
	c, rec := deepSeekForwardContext(body, "/v1/responses", OpenAIClientTransportHTTP)
	c.Request.Header.Set("User-Agent", "codex_cli_rs/0.180.0")
	result, err := svc.Forward(context.Background(), c, account, body)
	require.Len(t, upstream.requests, 1)
	return result, err, c, rec.Body.String()
}

func TestDeepSeekResponsesReasoningOnlyWithoutHistoryRepair(t *testing.T) {
	terminal := completionTestFrame("response.completed", `"response":{"id":"resp_first","status":"completed","output":[{"type":"reasoning","id":"rs_1","encrypted_content":"private_state"}],"usage":{"input_tokens":40,"output_tokens":9}}`)
	for _, pass := range []bool{false, true} {
		result, err, _, wire := forwardDeepSeekCompletion(t, pass, completionTestReasoning()+terminal)
		require.ErrorIs(t, err, errOpenAIReasoningOnly)
		require.False(t, result.SucceededForScheduling())
		require.EqualValues(t, 9, result.Usage.OutputTokens)
		require.Contains(t, wire, "先分析")
		require.Contains(t, wire, "response.failed")
		require.NotContains(t, wire, "response.completed")
		require.NotContains(t, wire, "private_")
	}
}

func TestDeepSeekResponsesEmptyTurnWithUsage(t *testing.T) {
	const usage = `"usage":{"input_tokens":140,"output_tokens":746}`
	const partial = `{"type":"function_call","id":"fc_1","call_id":"c1","name":"first","arguments":"{","status":"in_progress"}`
	for _, pass := range []bool{false, true} {
		for _, tc := range []struct{ name, prefix, terminal string }{
			{"empty", "", completionTestFrame("response.completed", `"response":{"status":"completed","output":[],`+usage+`}`)},
			{"blank", "", completionTestFrame("response.done", `"response":{"output":[{"type":"message","content":[{"type":"output_text","text":" "}]}],`+usage+`}`)},
			{"partial", completionTestFrame("response.output_item.added", `"output_index":0,"item":`+partial) + completionTestFrame("response.function_call_arguments.delta", `"output_index":0,"delta":"{"`), completionTestFrame("response.completed", `"response":{"output":[],`+usage+`}`)},
			{"unfinished", "", completionTestFrame("response.completed", `"response":{"output":[`+partial+`],`+usage+`}`)},
			{"sentinel", completionTestFrame("response.in_progress", `"response":{`+usage+`}`), "data: [DONE]\n\n"},
		} {
			t.Run(fmt.Sprintf("%s/pass=%t", tc.name, pass), func(t *testing.T) {
				result, err, c, wire := forwardDeepSeekCompletion(t, pass, tc.prefix+tc.terminal)
				require.Error(t, err)
				require.NotNil(t, result)
				require.True(t, result.PartialResponse)
				require.False(t, result.SucceededForScheduling())
				require.True(t, result.HasPartialUsage())
				classification := ""
				for _, field := range OpenAIStreamFailureLogFields(c) {
					if field.Key == "completion_classification" {
						classification = field.String
					}
				}
				require.Equal(t, "empty_completion", classification)
				require.EqualValues(t, 746, result.Usage.OutputTokens)
				require.EqualValues(t, 140, result.Usage.InputTokens)
				op, ok := GetOpsStreamError(c)
				require.True(t, ok)
				require.Equal(t, openAIEmptyCompletionCode, op.Code)
				require.Equal(t, 1, strings.Count(wire, `"type":"response.failed"`), wire)
				require.NotContains(t, wire, "response.completed")
				require.NotContains(t, wire, "response.done")
				require.NotContains(t, wire, "[DONE]")
				require.NotContains(t, wire, "after reasoning")
				require.NotContains(t, wire, "response.output_item.done")
			})
		}
	}
}

func TestDeepSeekResponsesCodexRetryHistory(t *testing.T) {
	const summary = `{"type":"reasoning","id":"rs_retry","summary":[{"type":"summary_text","text":"last thought"}],"content":null,"encrypted_content":null}`
	const user = `{"type":"message","role":"user","content":"continue"}`
	const tool = `{"type":"function_call_output","call_id":"call_native_one","output":"done"}`
	const answer = `{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}`
	for _, pass := range []bool{false, true} {
		for _, tc := range []struct {
			name, history, want string
			otherClient         bool
		}{
			{"user retry", user + "," + summary + "," + summary, user, false},
			{"tool retry", deepSeekForwardCallOne + "," + tool + "," + summary, deepSeekForwardCallOne + "," + tool, false},
			{"paired", user + "," + summary + "," + answer, "", false},
			{"signed", user + "," + strings.Replace(summary, `"content":null`, `"signature":"sig","content":null`, 1), "", false},
			{"encrypted", user + "," + strings.Replace(summary, `"encrypted_content":null`, `"encrypted_content":"keep"`, 1), "", false},
			{"raw", user + "," + deepSeekForwardReasoning, "", false},
			{"other client", user + "," + summary, "", true},
		} {
			t.Run(fmt.Sprintf("%s/pass=%t", tc.name, pass), func(t *testing.T) {
				body := []byte(`{"model":"deepseek-v4.1-flash","stream":true,"store":false,"input":[` + tc.history + `]}`)
				c, _ := deepSeekForwardContext(body, "/v1/responses", OpenAIClientTransportHTTP)
				if !tc.otherClient {
					c.Request.Header.Set("User-Agent", "codex_cli_rs/0.180.0")
				}
				stream := completionTestFrame("response.completed", `"response":{"id":"resp_retry","output":[`+answer+`]}`)
				upstream := &httpUpstreamRecorder{resp: deepSeekForwardHTTPResponse(stream, "text/event-stream")}
				svc := openAIClientToolsTestService(upstream)
				disableOpenAIForwardFixtureNormalization(svc)
				_, err := svc.Forward(context.Background(), c, deepSeekForwardAccount(PlatformOpenAI, APIProtocolResponses, pass, nil), body)
				require.NoError(t, err)
				want := tc.want
				if want == "" {
					want = tc.history
				}
				require.JSONEq(t, "["+want+"]", gjson.GetBytes(upstream.lastBody, "input").Raw)
			})
		}
	}
}

func TestDeepSeekResponsesTerminalDeliveryAcrossTwoHops(t *testing.T) {
	const message = `{"type":"message","id":"msg_1","role":"assistant","phase":"final_answer","content":[{"type":"output_text","text":"answer"}]}`
	const custom = `{"type":"custom_tool_call","id":"ct_1","name":"edit","call_id":"call_custom","input":"example"}`
	const refusal = `{"type":"message","role":"assistant","content":[{"type":"refusal","refusal":"declined"}]}`
	for _, pass := range []bool{false, true} {
		for _, kind := range []string{"response.completed", "response.done"} {
			t.Run(fmt.Sprintf("%s/pass=%t", kind, pass), func(t *testing.T) {
				wire := completionTestFrame("response.output_item.done", `"sequence_number":0,"output_index":0,"item":`+deepSeekForwardCallOne) +
					completionTestFrame("response.output_item.added", `"sequence_number":1,"output_index":5,"item":{"type":"custom_tool_call","id":"ct_1","call_id":"call_custom","name":"edit","input":""}`) +
					completionTestFrame(kind, `"sequence_number":2,"response":{"id":"resp_delivery","status":"completed","error":{},"output":[`+
						strings.Join([]string{deepSeekForwardReasoning, message, deepSeekForwardCallTwo, custom, refusal, strings.Replace(deepSeekForwardCallOne, "fc_native_one", "fc_other_id", 1)}, ",")+`],"usage":{"input_tokens":10,"output_tokens":20,"total_tokens":30}}`)
				for _, hop := range []bool{pass, !pass} {
					result, err, _, forwarded := forwardDeepSeekCompletion(t, hop, wire)
					require.NoError(t, err)
					require.True(t, result.SucceededForScheduling())
					require.EqualValues(t, 20, result.Usage.OutputTokens)
					require.NotContains(t, forwarded, "native-encrypted")
					require.NotContains(t, forwarded, "native reasoning")
					var items []string
					var sequence int64
					var last string
					indexes := make(map[int64]bool)
					forEachOpenAISSEFrame(forwarded, func(event string, data []byte) {
						last = event
						frame := gjson.ParseBytes(data)
						require.Equal(t, sequence, frame.Get("sequence_number").Int(), forwarded)
						sequence++
						if event != "response.output_item.done" {
							return
						}
						idx := frame.Get("output_index").Int()
						require.False(t, indexes[idx], forwarded)
						indexes[idx] = true
						item := frame.Get("item")
						if item.Get("type").String() == "reasoning" {
							return
						}
						if item.Get("type").String() == "custom_tool_call" {
							require.EqualValues(t, 5, idx)
						}
						items = append(items, item.Raw)
					})
					require.Equal(t, "response.completed", last)
					require.Len(t, items, 5, forwarded)
					for i, want := range []string{deepSeekForwardCallOne, message, deepSeekForwardCallTwo, custom, refusal} {
						require.JSONEq(t, want, items[i])
					}
					wire = forwarded
				}
			})
		}
	}
}

func TestDeepSeekResponsesCodexTerminalBoundaries(t *testing.T) {
	const text = `{"type":"message","id":"msg_1","role":"assistant","content":[{"type":"output_text","text":"event: response.done"}]}`
	for _, pass := range []bool{false, true} {
		t.Run(fmt.Sprintf("pass=%t", pass), func(t *testing.T) {
			completed := completionTestFrame("response.completed", `"response":{"id":"resp_eof","output":[`+text+`]}`)
			_, err, _, wire := forwardDeepSeekCompletion(t, pass, strings.TrimRight(completed, "\n"))
			require.NoError(t, err)
			require.Contains(t, wire, `"type":"response.output_item.done"`)
			require.Contains(t, wire, `"type":"response.completed"`)

			blank := completionTestFrame("response.output_item.done", `"output_index":2,"item":{"type":"message","id":"msg_1","role":"assistant","content":[]}`)
			_, err, _, wire = forwardDeepSeekCompletion(t, pass, blank+completed)
			require.NoError(t, err)
			require.Contains(t, wire, `"output_index":2,"item":`+text)
			require.Equal(t, 1, strings.Count(wire, `"type":"response.output_item.done"`), wire)

			topLevel := completionTestFrame("response.done", `"sequence_number":3,"id":"resp_flat","output":[`+text+`],"usage":{"input_tokens":2,"output_tokens":5,"total_tokens":7}`)
			result, err, _, wire := forwardDeepSeekCompletion(t, pass, topLevel)
			require.NoError(t, err)
			require.EqualValues(t, 5, result.Usage.OutputTokens)
			require.Equal(t, 1, strings.Count(wire, `"type":"response.output_item.done"`))
			terminal := deepSeekForwardClientResponse(t, wire, true)
			require.Equal(t, "resp_flat", terminal.Get("id").String())
			require.EqualValues(t, 7, terminal.Get("usage.total_tokens").Int())
			require.JSONEq(t, text, terminal.Get("output.0").Raw)

			item := completionTestFrame("response.output_item.done", `"output_index":0,"item":`+text)
			done := "event:response.done\r\ndata: " + `{"type":"response.done","response":{"id":"resp_done","status":"completed"}}` + "\r\n\r\n"
			_, err, _, wire = forwardDeepSeekCompletion(t, pass, item+done)
			require.NoError(t, err)
			require.Regexp(t, "(?m)^event: *response\\.completed\\r?$", wire)
			require.Contains(t, wire, `"type":"response.completed"`)
			require.Contains(t, wire, `"text":"event: response.done"`)
			require.Equal(t, 1, strings.Count(wire, `"type":"response.output_item.done"`))

			incomplete := completionTestFrame("response.incomplete", `"response":{"id":"resp_limit","status":"incomplete","incomplete_details":{"reason":"max_output_tokens"}}`)
			_, err, _, wire = forwardDeepSeekCompletion(t, pass, completionTestReasoning()+incomplete+"data: [DONE]\n\n")
			require.NoError(t, err)
			require.Contains(t, wire, "response.incomplete")
			require.NotContains(t, wire, openAIEmptyCompletionCode)
		})
	}
}

func TestDeepSeekResponsesTerminalCustomToolRestored(t *testing.T) {
	const call = `{"type":"function_call","id":"fc_1","call_id":"call_custom","name":"exec","arguments":"{\"input\":\"pwd\"}","status":"completed"}`
	body := []byte(`{"model":"deepseek-v4.1-flash","stream":true,"tools":[{"type":"custom","name":"exec"}],"input":[{"role":"user","content":"print the directory"}]}`)
	stream := completionTestFrame("response.completed", `"response":{"id":"resp_custom","output":[`+deepSeekForwardReasoning+`,`+call+`]}`)
	for _, pass := range []bool{false, true} {
		t.Run(fmt.Sprintf("pass=%t", pass), func(t *testing.T) {
			upstream := &httpUpstreamRecorder{resp: deepSeekForwardHTTPResponse(stream, "text/event-stream")}
			svc := openAIClientToolsTestService(upstream)
			disableOpenAIForwardFixtureNormalization(svc)
			c, rec := deepSeekForwardContext(body, "/v1/responses", OpenAIClientTransportHTTP)
			c.Request.Header.Set("User-Agent", "codex_cli_rs/0.180.0")
			result, err := svc.Forward(context.Background(), c, deepSeekForwardAccount(PlatformOpenAI, APIProtocolResponses, pass, nil), body)
			require.NoError(t, err)
			require.True(t, result.SucceededForScheduling())
			require.Equal(t, "function", gjson.GetBytes(upstream.lastBody, "tools.0.type").String())
			wire := rec.Body.String()
			require.NotContains(t, wire, "native-encrypted")
			done := 0
			forEachOpenAISSEFrame(wire, func(event string, data []byte) {
				if event != "response.output_item.done" || gjson.GetBytes(data, "item.type").String() == "reasoning" {
					return
				}
				done++
				require.Equal(t, "custom_tool_call", gjson.GetBytes(data, "item.type").String())
				require.Equal(t, "call_custom", gjson.GetBytes(data, "item.call_id").String())
				require.Equal(t, "pwd", gjson.GetBytes(data, "item.input").String())
			})
			require.Equal(t, 1, done, wire)
		})
	}
}

func completionTestFrame(kind, fields string) string {
	return "event: " + kind + "\ndata: " + `{"type":"` + kind + `",` + fields + "}\n\n"
}

func completionTestReasoning() string {
	return completionTestFrame("response.created", `"response":{"id":"resp_first","created_at":1234567890,"status":"in_progress"},"sequence_number":0`) +
		completionTestFrame("response.output_item.added", `"output_index":0,"item":{"id":"rs_1","type":"reasoning","encrypted_content":"private_cipher","summary":[]},"sequence_number":1`) +
		completionTestFrame("response.reasoning_summary_part.added", `"item_id":"rs_1","summary_index":0,"part":{"type":"summary_text","text":""},"sequence_number":2`) +
		completionTestFrame("response.reasoning_summary_text.delta", `"item_id":"rs_1","summary_index":0,"delta":"先分析","opaque":"private_blob","sequence_number":3`)
}

func completionTestForward(t *testing.T, passthrough bool, stream string) (*OpenAIForwardResult, error, *gin.Context, string) {
	t.Helper()
	resp := deepSeekForwardHTTPResponse(stream, "text/event-stream")
	resp.Header.Set("X-Request-Id", "req_partial")
	upstream := &httpUpstreamRecorder{resp: resp}
	account := instructionsEchoOAuthAccount(passthrough)
	svc := newOpenAIImageGenerationControlTestService(upstream)
	svc.accountRepo = newAuthorizedOpenAIOAuthTestRepo(account)
	c, rec := newOpenAIImageGenerationControlTestContext(true, "codex_cli_rs/0.180.0")
	result, err := svc.Forward(context.Background(), c, account, []byte(partialResponseRequest))
	require.Len(t, upstream.requests, 1)
	return result, err, c, rec.Body.String()
}

func TestResponsesReasoningPartialUsageRecordedOnce(t *testing.T) {
	terminal := completionTestFrame("response.completed", `"response":{"id":"resp_first","status":"completed","output":[{"type":"reasoning"}],"usage":{"input_tokens":40,"output_tokens":9}}`)
	result, err, c, _ := completionTestForward(t, false, completionTestReasoning()+terminal)
	require.ErrorIs(t, err, errOpenAIReasoningOnly)
	require.NotNil(t, result)
	require.False(t, result.SucceededForScheduling())
	op, ok := GetOpsStreamError(c)
	require.True(t, ok)
	require.True(t, op.CountTowardsSLA)
	require.Equal(t, http.StatusBadGateway, op.IntendedStatus)

	usageRepo := &openAIRecordUsageLogRepoStub{inserted: true}
	userRepo := &openAIRecordUsageUserRepoStub{}
	svc := newOpenAIRecordUsageServiceForTest(usageRepo, userRepo, &openAIRecordUsageSubRepoStub{}, nil)
	swapInOpenAILadderCatalog(t, svc)
	ctx := context.WithValue(context.Background(), ctxkey.ClientRequestID, "partial-client")
	require.NoError(t, svc.RecordUsage(ctx, &OpenAIRecordUsageInput{
		Result: result, APIKey: openAIRecordUsageAPIKeyWithGroup(svc, 1001, false),
		User: &User{ID: 2001}, Account: instructionsEchoOAuthAccount(false),
	}))
	require.Equal(t, 1, usageRepo.calls)
	require.Equal(t, "client:partial-client", usageRepo.lastLog.RequestID)
	require.Equal(t, 40, usageRepo.lastLog.InputTokens)
	require.Equal(t, 9, usageRepo.lastLog.OutputTokens)
	require.Positive(t, usageRepo.lastLog.ActualCost)
	require.Equal(t, 1, userRepo.deductCalls)
}

func TestResponsesReasoningOnlyPartialUsage(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, pass := range []bool{false, true} {
		for _, kind := range []string{"response.completed", "response.done", "[DONE]"} {
			t.Run(fmt.Sprintf("%s/pass=%t", kind, pass), func(t *testing.T) {
				terminal := completionTestFrame(kind, `"sequence_number":4,"response":{"id":"resp_first","status":"completed","output":[{"type":"reasoning","encrypted_content":"private_state"}],"usage":{"input_tokens":40,"output_tokens":9,"output_tokens_details":{"reasoning_tokens":9}}}`)
				if kind == "[DONE]" {
					terminal = completionTestFrame("response.in_progress", `"response":{"id":"resp_first","usage":{"input_tokens":40,"output_tokens":9}}`) + "data: [DONE]\n\n"
				}
				stream := completionTestReasoning() + terminal + completionTestFrame("response.output_text.delta", `"delta":"second answer"`) + "data: [DONE]\n\n"
				result, err, c, wire := completionTestForward(t, pass, stream)
				require.ErrorIs(t, err, errOpenAIReasoningOnly)
				var retry *UpstreamFailoverError
				require.False(t, errors.As(err, &retry))
				require.NotNil(t, result)
				require.EqualValues(t, 40, result.Usage.InputTokens)
				require.EqualValues(t, 9, result.Usage.OutputTokens)
				require.Equal(t, "req_partial", result.RequestID)
				require.True(t, result.PartialResponse)
				require.False(t, result.SucceededForScheduling())
				fields := OpenAIStreamFailureLogFields(c)
				require.NotEmpty(t, fields)
				for _, f := range fields {
					switch f.Key {
					case "semantic_output_seen":
						require.Zero(t, f.Integer)
					case "physical_output_started":
						require.EqualValues(t, 1, f.Integer)
					case "terminal_event":
						require.Equal(t, kind, f.String)
					case "reasoning_bytes_forwarded":
						require.EqualValues(t, len("先分析"), f.Integer)
					case "completion_classification":
						require.Equal(t, "reasoning_only_incomplete", f.String)
					case "upstream_request_id":
						require.Equal(t, result.RequestID, f.String)
					}
				}
				require.True(t, IsResponseCommitted(c))
				op, ok := GetOpsStreamError(c)
				require.True(t, ok)
				require.True(t, op.CountTowardsSLA)
				require.Equal(t, http.StatusBadGateway, op.IntendedStatus)
				require.Equal(t, openAIEmptyCompletionCode, op.Code)
				for _, unwanted := range []string{"private_", "second answer", "response.completed", "response.done", "[DONE]"} {
					require.NotContains(t, wire, unwanted)
				}
				require.Equal(t, 1, strings.Count(wire, "event: response.failed"))
				require.Contains(t, wire, "先分析")
				require.Less(t, strings.Index(wire, "先分析"), strings.Index(wire, "event: response.failed"))
				_, payload, _ := strings.Cut(wire, "event: response.failed\ndata: ")
				failed := gjson.Get(payload, "response")
				require.Equal(t, "resp_first", failed.Get("id").String())
				require.Equal(t, "failed", failed.Get("status").String())
				require.Equal(t, openAIEmptyCompletionCode, failed.Get("error.code").String())
			})
		}
	}
}

func TestResponsesReasoningDisplayEventsBeforeFailure(t *testing.T) {
	for _, tc := range []struct{ event, fields string }{
		{"response.reasoning_text.delta", `"item_id":"rs1","content_index":0,"delta":"可见","encrypted_content":"private_cipher"`},
		{"response.reasoning_text.done", `"item_id":"rs1","content_index":0,"text":"可见","opaque":"private_attachment"`},
		{"response.reasoning_summary_text.done", `"item_id":"rs1","summary_index":0,"text":"可见","opaque":"private_attachment"`},
		{"response.output_item.done", `"item":{"type":"reasoning","id":"rs1","summary":[{"type":"summary_text","text":"可见","opaque":"private_summary"}],"encrypted_content":"private_cipher"}`},
	} {
		for _, pass := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/pass=%t", tc.event, pass), func(t *testing.T) {
				stream := completionTestFrame("response.created", `"response":{"id":"resp1"}`) +
					completionTestFrame(tc.event, tc.fields) + "data: [DONE]\n\n"
				_, err, c, wire := completionTestForward(t, pass, stream)
				require.ErrorIs(t, err, errOpenAIReasoningOnly)
				require.Contains(t, wire, "可见")
				require.NotContains(t, wire, "private_")
				require.NotContains(t, wire, "[DONE]")
				require.Contains(t, wire, "event: response.failed")
				for _, field := range OpenAIStreamFailureLogFields(c) {
					if field.Key == "reasoning_bytes_forwarded" {
						require.EqualValues(t, len("可见"), field.Integer)
					}
				}
			})
		}
	}
}

func TestResponsesReasoningWithProduct(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, pass := range []bool{true, false} {
		for _, tc := range []struct {
			name, delta, final, expected string
		}{
			{"text", completionTestFrame("response.output_text.delta", `"delta":"hello","output_index":1,"content_index":0`), "", "hello"},
			{"refusal", completionTestFrame("response.refusal.delta", `"delta":"cannot do that"`), "", "cannot do that"},
			{"message", "", `{"type":"message","content":[{"type":"output_text","text":"terminal answer"}]}`, "terminal answer"},
			{"function", completionTestFrame("response.output_item.done", `"output_index":1,"item":{"type":"function_call","call_id":"call_1","name":"read","arguments":"{}"}`), "", "call_1"},
			{"custom", "", `{"type":"custom_tool_call","name":"exec","call_id":"call_custom","input":"hi"}`, "call_custom"},
			{"image", "", `{"type":"image_generation_call","id":"ig_0","status":"completed","result":"aW1hZ2U="}`, "aW1hZ2U="},
			{"other", "", `{"type":"web_search_call","id":"ws_1","status":"completed"}`, "ws_1"},
		} {
			t.Run(fmt.Sprintf("%s/pass=%t", tc.name, pass), func(t *testing.T) {
				output := `{"type":"reasoning","encrypted_content":"private_terminal"}`
				if tc.final != "" {
					output += "," + tc.final
				}
				stream := completionTestReasoning() + tc.delta + completionTestFrame("response.completed", `"response":{"id":"resp_first","status":"completed","output":[`+output+`],"usage":{"input_tokens":40,"output_tokens":14}}`)
				result, err, c, wire := completionTestForward(t, pass, stream)
				require.NoError(t, err)
				require.EqualValues(t, 14, result.Usage.OutputTokens)
				require.Contains(t, wire, tc.expected)
				require.Contains(t, wire, "先分析")
				require.Contains(t, wire, "event: response.completed")
				require.NotContains(t, wire, "response.failed")
				require.NotContains(t, wire, "private_")
				require.Empty(t, GetOpsStreamErrors(c))
			})
		}
	}
}

func TestResponsesReasoningCodexReconnect(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, pass := range []bool{true, false} {
		t.Run(fmt.Sprintf("pass=%t", pass), func(t *testing.T) {
			reader, writer := io.Pipe()
			defer reader.Close()
			done := make(chan error, 2)
			var attempts atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				attempt := attempts.Add(1)
				resp := deepSeekForwardHTTPResponse(completionTestFrame("response.output_text.delta", `"delta":"answer"`)+completionTestFrame("response.completed", `"response":{"id":"resp_next","status":"completed"}`), "text/event-stream")
				if attempt == 1 {
					resp.Body = reader
				}
				svc := newOpenAIImageGenerationControlTestService(&httpUpstreamRecorder{resp: resp})
				c, _ := gin.CreateTestContext(w)
				c.Request = r
				acct := instructionsEchoOAuthAccount(pass)
				if pass {
					_, err := svc.handleStreamingResponsePassthrough(r.Context(), resp, c, acct, time.Now(), "gpt-5.6-sol", "gpt-5.6-sol")
					done <- err
					return
				}
				_, err := svc.handleStreamingResponse(r.Context(), resp, c, acct, time.Now(), "gpt-5.6-sol", "gpt-5.6-sol")
				done <- err
			}))
			defer server.Close()
			defer writer.Close()
			client := server.Client()
			client.Timeout = 5 * time.Second
			go func() { _, _ = io.WriteString(writer, completionTestReasoning()) }()
			first, err := client.Post(server.URL+"/v1/responses", "application/json", strings.NewReader(partialResponseRequest))
			require.NoError(t, err)
			defer first.Body.Close()
			scanner := bufio.NewScanner(first.Body)
			readEvent := func(kind string) gjson.Result {
				t.Helper()
				var frame openAICompatSSEFrameParser
				for scanner.Scan() {
					event, ok := frame.AddLine(scanner.Text())
					if !ok {
						continue
					}
					payload := gjson.Parse(event.Data)
					if payload.Get("type").String() == kind {
						return payload
					}
					require.NotEqual(t, "response.completed", payload.Get("type").String())
				}
				t.Fatalf("missing %s: %v", kind, scanner.Err())
				return gjson.Result{}
			}
			visible := readEvent("response.reasoning_summary_text.delta")
			require.Equal(t, "先分析", visible.Get("delta").String())
			require.EqualValues(t, 0, visible.Get("summary_index").Int())
			_, err = io.WriteString(writer, completionTestFrame("response.completed", `"response":{"id":"resp_first","status":"completed","output":[]}`))
			require.NoError(t, err)
			require.NoError(t, writer.Close())
			failed := readEvent("response.failed")
			require.Equal(t, "failed", failed.Get("response.status").String())
			require.Equal(t, openAIEmptyCompletionCode, failed.Get("response.error.code").String())
			require.ErrorIs(t, <-done, errOpenAIReasoningOnly)
			require.False(t, scanner.Scan())
			require.NoError(t, scanner.Err())
			second, err := client.Post(server.URL+"/v1/responses", "application/json", strings.NewReader(partialResponseRequest))
			require.NoError(t, err)
			defer second.Body.Close()
			answer, err := io.ReadAll(second.Body)
			require.NoError(t, err)
			require.NoError(t, <-done)
			require.Contains(t, string(answer), "answer")
			require.Contains(t, string(answer), "response.completed")
			require.NotContains(t, string(answer), "resp_first")
			require.EqualValues(t, 2, attempts.Load())
		})
	}
}

func TestResponsesReasoningHTTPBridgePartialUsage(t *testing.T) {
	for _, terminal := range []string{
		completionTestFrame("response.completed", `"response":{"id":"resp_first","status":"completed","output":[],"usage":{"input_tokens":7,"output_tokens":3}}`),
		"data: [DONE]\n\n",
	} {
		stream := completionTestReasoning() + terminal
		upstream := &httpUpstreamRecorder{resp: deepSeekForwardHTTPResponse(stream, "text/event-stream")}
		svc := newOpenAIImageGenerationControlTestService(upstream)
		account := instructionsEchoOAuthAccount(false)
		svc.accountRepo = newAuthorizedOpenAIOAuthTestRepo(account)
		c, _ := newOpenAIImageGenerationControlTestContext(true, "codex_cli_rs/0.180.0")
		payload := []byte(`{"type":"response.create","model":"gpt-5","input":"hi"}`)
		var frames []string
		result, err := svc.proxyOpenAIWSHTTPBridgeTurn(context.Background(), c, account, "fixture", payload, len(payload), "gpt-5", "", "", "", "", 1, nil, func(message []byte) error {
			frames = append(frames, string(message))
			return nil
		})
		require.ErrorIs(t, err, errOpenAIReasoningOnly)
		require.NotNil(t, result)
		require.False(t, result.SucceededForScheduling())
		require.True(t, result.PartialResponse)
		require.Equal(t, strings.Contains(terminal, "usage"), result.HasPartialUsage())
		op, marked := GetOpsStreamError(c)
		require.True(t, marked)
		require.Equal(t, result.RequestID, op.TurnResponseID)
		require.Equal(t, "response.failed", result.UpstreamTerminalEvent)
		wire := strings.Join(frames, "\n")
		require.Contains(t, wire, "先分析")
		require.NotContains(t, wire, "private_")
		require.NotContains(t, wire, "response.completed")
		last := frames[len(frames)-1]
		require.Equal(t, "response.failed", gjson.Get(last, "type").String())
		require.Equal(t, openAIEmptyCompletionCode, gjson.Get(last, "response.error.code").String())
		require.Equal(t, "resp_first", gjson.Get(last, "response.id").String())
		require.Len(t, upstream.requests, 1)
	}
}

func TestResponsesReasoningUnfinishedToolIsNotProduct(t *testing.T) {
	for _, frame := range []string{
		completionTestFrame("response.output_item.added", `"item":{"type":"function_call","call_id":"c1","name":"read","arguments":"{"}`),
		completionTestFrame("response.output_item.done", `"item":{"type":"custom_tool_call","call_id":"c1","name":"exec"}`),
		completionTestFrame("response.output_item.done", `"item":{"type":"function_call","call_id":"c1","name":"read","status":"incomplete","arguments":"{"}`),
	} {
		stream := completionTestReasoning() + frame + completionTestFrame("response.completed", `"response":{"id":"resp_first","status":"completed","output":[]}`)
		_, err, _, wire := completionTestForward(t, false, stream)
		require.ErrorIs(t, err, errOpenAIReasoningOnly)
		require.Contains(t, wire, openAIEmptyCompletionCode)
	}
}

func TestResponsesReasoningTerminalBoundaries(t *testing.T) {
	for _, pass := range []bool{false, true} {
		t.Run(fmt.Sprintf("pass=%t", pass), func(t *testing.T) {
			hidden := completionTestFrame("response.output_item.done", `"item":{"type":"reasoning","encrypted_content":"private_state","content":[{"type":"reasoning_text","text":"private_raw"}]}`)
			hidden += completionTestFrame("response.reasoning_encrypted_content.delta", `"delta":"private_cipher"`)
			completed := completionTestFrame("response.completed", `"response":{"id":"resp_first","output":[{"type":"reasoning","summary":[]}],"usage":{"input_tokens":5,"output_tokens":7}}`)
			_, err, _, wire := completionTestForward(t, pass, hidden+completed)
			var failover *UpstreamFailoverError
			require.ErrorAs(t, err, &failover)
			require.Empty(t, wire)
			_, err, _, wire = completionTestForward(t, pass, completionTestReasoning()+hidden+completionTestFrame("response.incomplete", `"response":{"id":"resp_first","status":"incomplete","incomplete_details":{"reason":"max_output_tokens"}}`))
			require.NoError(t, err)
			require.Contains(t, wire, "response.incomplete")
			require.NotContains(t, wire, openAIEmptyCompletionCode)
			require.NotContains(t, wire, "private_")
			_, err, _, wire = completionTestForward(t, pass, completionTestReasoning()+completionTestFrame("response.failed", `"response":{"id":"resp_first","status":"failed","error":{"type":"server_error","code":"upstream_error","message":"server failed"}}`))
			require.Error(t, err)
			require.NotErrorIs(t, err, errOpenAIReasoningOnly)
			require.Contains(t, wire, "response.failed")
			require.NotContains(t, wire, openAIEmptyCompletionCode)
			_, err, _, wire = completionTestForward(t, pass, completionTestReasoning()+completionTestFrame("response.output_item.done", `"item":{"type":"custom_tool_call","name":"exec","input":"no id"}`)+completed)
			require.ErrorIs(t, err, errOpenAIReasoningOnly)
			require.Contains(t, wire, openAIEmptyCompletionCode)

			stream := completionTestReasoning() + completed
			upstream := &httpUpstreamRecorder{resp: deepSeekForwardHTTPResponse(stream, "text/event-stream")}
			acct := instructionsEchoOAuthAccount(pass)
			svc := newOpenAIImageGenerationControlTestService(upstream)
			svc.accountRepo = newAuthorizedOpenAIOAuthTestRepo(acct)
			c, rec := newOpenAIImageGenerationControlTestContext(true, "codex_cli_rs/0.180.0")
			c.Writer = &openAIRawStreamDisconnectedWriter{c.Writer}
			result, err := svc.Forward(context.Background(), c, acct, []byte(partialResponseRequest))
			require.Error(t, err)
			require.False(t, errors.As(err, &failover))
			require.NotNil(t, result)
			require.True(t, result.ClientDisconnect)
			require.EqualValues(t, 7, result.Usage.OutputTokens)
			require.Empty(t, rec.Body.String())
			require.Empty(t, GetOpsStreamErrors(c))
		})
	}
}
