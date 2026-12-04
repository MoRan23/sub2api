package service

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

const deepSeekResponsesDeltaOnlyAdded = `{"type":"response.output_item.added","output_index":0,"item":{"type":"reasoning","id":"r_delta","content":[],"summary":[],"signature":"upstream-signature","provider":{"n":9007199254740993}}}`
const deepSeekResponsesDeltaOnlyText = `{"type":"response.reasoning_text.delta","output_index":0,"item_id":"r_delta","content_index":0,"delta":"raw reasoning"}`

func deepSeekResponsesDeltaOnlyStream() string {
	return deepSeekTestFrame(deepSeekResponsesDeltaOnlyAdded) +
		deepSeekTestFrame(deepSeekResponsesDeltaOnlyText) +
		deepSeekTestFrame(`{"type":"response.content_part.done","output_index":0,"item_id":"r_delta","content_index":0,"part":{"type":"reasoning_text","text":"raw reasoning","signature":"part-signature"}}`) +
		deepSeekTestFrame(`{"type":"response.output_item.done","output_index":1,"item":`+deepSeekForwardCallOne+`}`)
}

func TestDeepSeekResponsesDeltaOnlyForwardRestoresTerminalAndReplay(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, platform := range []string{PlatformOpenAI, PlatformDeepseek} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", platform, stream), func(t *testing.T) {
				upstream := &httpUpstreamRecorder{responses: []*http.Response{
					deepSeekForwardHTTPResponse(deepSeekResponsesDeltaOnlyStream()+deepSeekTestFrame(`{"type":"response.completed","response":{"id":"batch","status":"completed","output":[`+deepSeekForwardCallOne+`],"usage":{}}}`), "text/event-stream"),
					deepSeekForwardHTTPResponse(`{"id":"next","status":"completed","output":[],"usage":{}}`, "application/json"),
				}}
				cache := &deepSeekForwardReplayCache{}
				svc := openAIClientToolsTestService(upstream)
				svc.cache = cache
				disableOpenAIForwardFixtureNormalization(svc)
				account := deepSeekForwardAccount(platform, APIProtocolResponses, false, nil)
				body := []byte(fmt.Sprintf(`{"model":"deepseek-flash-cyber","stream":%t,"input":[{"role":"user","content":"run tool"}]}`, stream))
				c, recorder := deepSeekForwardContext(body, "/v1/responses", OpenAIClientTransportHTTP)
				_, err := svc.Forward(context.Background(), c, account, body)
				require.NoError(t, err)
				response := deepSeekForwardClientResponse(t, recorder.Body.String(), stream)
				reasoning := response.Get("output.0")
				require.Equal(t, "raw reasoning", reasoning.Get("content.0.text").String())
				require.Equal(t, "part-signature", reasoning.Get("content.0.signature").String())
				require.Equal(t, "upstream-signature", reasoning.Get("signature").String())
				require.Equal(t, "9007199254740993", reasoning.Get("provider.n").Raw)
				require.Equal(t, "call_native_one", response.Get("output.1.call_id").String())
				if stream {
					require.Contains(t, recorder.Body.String(), deepSeekTestFrame(deepSeekResponsesDeltaOnlyAdded))
					require.Contains(t, recorder.Body.String(), deepSeekTestFrame(deepSeekResponsesDeltaOnlyText))
				}
				body = []byte(`{"model":"deepseek-flash-cyber","stream":false,"input":[` + deepSeekForwardCallOne + `,{"type":"function_call_output","call_id":"call_native_one","output":"done"}]}`)
				c, _ = deepSeekForwardContext(body, "/v1/responses", OpenAIClientTransportHTTP)
				_, err = svc.Forward(context.Background(), c, account, body)
				require.NoError(t, err)
				require.JSONEq(t, reasoning.Raw, gjson.GetBytes(upstream.lastBody, "input.0").Raw)
				loads, stores := cache.counts()
				require.Positive(t, loads)
				require.Positive(t, stores)
			})
		}
	}
}

func TestDeepSeekResponsesDeltaOnlyCaptureBoundaries(t *testing.T) {
	complete := deepSeekTestFrame(`{"type":"response.completed","response":{"id":"batch","status":"completed","output":[` + deepSeekForwardCallOne + `]}}`)
	for _, tc := range []struct {
		name, stream string
		completed    bool
	}{
		{"interrupted", deepSeekResponsesDeltaOnlyStream(), false},
		{"failed", deepSeekResponsesDeltaOnlyStream() + deepSeekTestFrame(`{"type":"response.failed","response":{"status":"failed","output":[]}}`), false},
		{"cancelled", deepSeekResponsesDeltaOnlyStream() + deepSeekTestFrame(`{"type":"response.cancelled","response":{"status":"cancelled","output":[]}}`), false},
		{"summary alone", deepSeekTestFrame(`{"type":"response.output_item.added","output_index":0,"item":{"type":"reasoning","id":"r_delta","summary":[{"type":"summary_text","text":"not raw reasoning"}]}}`) + complete, true},
		{"ambiguous reasoning", deepSeekResponsesDeltaOnlyStream() + deepSeekTestFrame(`{"type":"response.output_item.added","output_index":2,"item":{"type":"reasoning","id":"r_other"}}`) + complete, true},
		{"large snapshot", strings.ReplaceAll(deepSeekResponsesDeltaOnlyStream(), "raw reasoning", strings.Repeat("x", deepSeekResponsesSnapshotLimit)) + complete, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			completed := false
			wrapped := wrapDeepSeekResponsesBody(io.NopCloser(strings.NewReader(tc.stream)), "text/event-stream", func(_ string, _ []DeepSeekResponsesCall, snapshot json.RawMessage) {
				completed = true
				require.Empty(t, snapshot)
			})
			_, err := io.ReadAll(wrapped)
			require.NoError(t, err)
			require.Equal(t, tc.completed, completed)
		})
	}
}

func TestDeepSeekResponsesDeltaOnlyTerminalOrderingAndAuthority(t *testing.T) {
	const message = `{"type":"message","role":"assistant","content":[{"type":"output_text","text":"before tools"}]}`
	const authoritative = `{"type":"reasoning","id":"r_delta","content":[{"type":"reasoning_text","text":"authoritative text"}],"summary":[],"signature":"terminal-signature"}`
	for _, finalReasoning := range []string{"", authoritative} {
		t.Run("terminal="+finalReasoning, func(t *testing.T) {
			stream := strings.ReplaceAll(deepSeekResponsesDeltaOnlyStream(), `"output_index":1`, `"output_index":2`)
			stream = strings.ReplaceAll(stream, `"output_index":0`, `"output_index":1`)
			output := message + "," + deepSeekForwardCallOne
			if finalReasoning != "" {
				output = message + "," + finalReasoning + "," + deepSeekForwardCallOne
			}
			stream += deepSeekTestFrame(`{"type":"response.completed","response":{"status":"completed","output":[` + output + `]}}`)
			var snapshot json.RawMessage
			wrapped := wrapDeepSeekResponsesBody(io.NopCloser(strings.NewReader(stream)), "text/event-stream", func(_ string, _ []DeepSeekResponsesCall, reasoning json.RawMessage) {
				snapshot = bytes.Clone(reasoning)
			})
			out, err := io.ReadAll(wrapped)
			require.NoError(t, err)
			response := deepSeekForwardClientResponse(t, string(out), true)
			require.Equal(t, "message", response.Get("output.0.type").String())
			require.Equal(t, "reasoning", response.Get("output.1.type").String())
			require.Equal(t, "function_call", response.Get("output.2.type").String())
			require.JSONEq(t, response.Get("output.1").Raw, string(snapshot))
			if finalReasoning != "" {
				require.Equal(t, "authoritative text", gjson.GetBytes(snapshot, "content.0.text").String())
				require.Equal(t, "terminal-signature", gjson.GetBytes(snapshot, "signature").String())
			}
		})
	}
}

func TestDeepSeekResponsesHistoryRestoreFullPlaceholder(t *testing.T) {
	cached := json.RawMessage(`{"type":"reasoning","id":"r1","content":[{"type":"reasoning_text","text":"raw","part_signature":"part","unknown_part":{"n":1e+09}}],"summary":[],"signature":"cached","encrypted_content":"cipher","unknown":{"a":null}}`)
	for _, id := range []string{"r1", ""} {
		body := []byte(`{"input":[{"type":"reasoning","id":"` + id + `","content":[{"type":"text","text":"","local":true}],"summary":[],"signature":null},{"type":"function_call","call_id":"a"}]}`)
		out, err := prepareDeepSeekResponsesHistory(body, map[DeepSeekResponsesCall]DeepSeekResponsesReplay{{OutputType: "function_call_output", CallID: "a"}: {BatchID: "b", Reasoning: cached}})
		require.NoError(t, err)
		require.Equal(t, "raw", gjson.GetBytes(out, "input.0.content.0.text").String())
		require.Equal(t, "part", gjson.GetBytes(out, "input.0.content.0.part_signature").String())
		require.Equal(t, `{"n":1e+09}`, gjson.GetBytes(out, "input.0.content.0.unknown_part").Raw)
		require.True(t, gjson.GetBytes(out, "input.0.content.0.local").Bool())
		require.Equal(t, "null", gjson.GetBytes(out, "input.0.signature").Raw)
		require.Equal(t, "cipher", gjson.GetBytes(out, "input.0.encrypted_content").String())
		require.Equal(t, `{"a":null}`, gjson.GetBytes(out, "input.0.unknown").Raw)
	}
	body := []byte(`{"input":[{"type":"reasoning","id":"other","content":[],"summary":[]},{"type":"function_call","call_id":"a"}]}`)
	out, err := prepareDeepSeekResponsesHistory(body, map[DeepSeekResponsesCall]DeepSeekResponsesReplay{{OutputType: "function_call_output", CallID: "a"}: {Reasoning: cached}})
	require.NoError(t, err)
	require.Equal(t, body, out)
}

func TestDeepSeekResponsesSSEMixedIdentifiers(t *testing.T) {
	for _, added := range []bool{true, false} {
		for _, ids := range [][]string{{`"item_id":"reason1",`, ""}, {"", `"item_id":"reason1",`}} {
			stream := ""
			if added {
				stream = deepSeekTestFrame(`{"type":"response.output_item.added","output_index":0,"item":{"type":"reasoning","id":"reason1"}}`)
			}
			stream += deepSeekTestFrame(`{"type":"response.reasoning_text.delta",`+ids[0]+`"output_index":0,"content_index":0,"delta":"first "}`) +
				deepSeekTestFrame(`{"type":"response.reasoning_text.delta",`+ids[1]+`"output_index":0,"content_index":0,"delta":"second"}`) +
				deepSeekTestFrame(`{"type":"response.output_item.done","output_index":0,"item":{"type":"reasoning","content":[],"summary":[]}}`) +
				deepSeekTestFrame(`{"type":"response.completed","response":{"id":"batch","status":"completed","output":[{"type":"reasoning","content":[],"summary":[]},{"type":"function_call","call_id":"a"}]}}`)
			called := 0
			wrapped := wrapDeepSeekResponsesBody(io.NopCloser(strings.NewReader(stream)), "text/event-stream", func(_ string, _ []DeepSeekResponsesCall, snapshot json.RawMessage) {
				called++
				require.Equal(t, "first second", gjson.GetBytes(snapshot, "content.0.text").String())
			})
			out, err := io.ReadAll(wrapped)
			require.NoError(t, err)
			require.Equal(t, 1, called)
			require.Equal(t, 2, strings.Count(string(out), `"text":"first second"`))
		}
	}
}

func TestDeepSeekResponsesSSEEventHeaderAndMultilineData(t *testing.T) {
	stream := "event: response.content_part.done\r\ndata: {\"output_index\":0,\"content_index\":0,\"part\":{\"type\":\"reasoning_text\",\"text\":\"raw text\",\"signature\":\"part-sig\"}}\r\n\r\n" +
		"event: response.output_item.done\r\nid: keep-id\r\ndata: {\"output_index\":0,\n" +
		"data: \"item\":{\"type\":\"reasoning\",\"id\":\"r1\",\"content\":[{\"type\":\"reasoning_text\",\"text\":\"\"}],\"summary\":[]}}\r\n\r\n" +
		"event: response.incomplete\r\ndata: {\"response\":{\"id\":\"batch\",\"status\":\"incomplete\",\"output\":[{\"type\":\"reasoning\",\"id\":\"r1\",\"content\":[],\"summary\":[]}]}}\r\n\r\n"
	called := 0
	wrapped := wrapDeepSeekResponsesBody(io.NopCloser(strings.NewReader(stream)), "text/event-stream", func(_ string, _ []DeepSeekResponsesCall, snapshot json.RawMessage) {
		called++
		require.Equal(t, "raw text", gjson.GetBytes(snapshot, "content.0.text").String())
		require.Equal(t, "part-sig", gjson.GetBytes(snapshot, "content.0.signature").String())
	})
	out, err := io.ReadAll(wrapped)
	require.NoError(t, err)
	require.Equal(t, 1, called)
	require.Contains(t, string(out), "id: keep-id\r\n")
	for line := range strings.SplitSeq(string(out), "\n") {
		if strings.HasPrefix(line, "data:") {
			require.True(t, json.Valid([]byte(strings.TrimSpace(line[5:]))), line)
		}
	}
	require.Contains(t, string(out), `"text":"raw text","signature":"part-sig"`)
}

type deepSeekResponsesCountingReader struct {
	reader io.Reader
	bytes  int
}

func (r *deepSeekResponsesCountingReader) Read(p []byte) (int, error) {
	n, err := r.reader.Read(p)
	r.bytes += n
	return n, err
}
func (r *deepSeekResponsesCountingReader) Close() error { return nil }

func TestDeepSeekResponsesLargeBodyBoundedPassThrough(t *testing.T) {
	for _, contentType := range []string{"application/json", "text/event-stream"} {
		t.Run(contentType, func(t *testing.T) {
			body := `{"status":"completed","output":[{"type":"reasoning","content":[{"type":"reasoning_text","text":"` + strings.Repeat("x", 4*deepSeekResponsesObservationLimit) + `"}]}]}`
			if contentType == "text/event-stream" {
				body = "data: " + body + "\n\n" + deepSeekTestFrame(`{"type":"response.completed","response":{"output":[]}}`)
			}
			reader := &deepSeekResponsesCountingReader{reader: strings.NewReader(body)}
			called := false
			wrapped := wrapDeepSeekResponsesBody(reader, contentType, func(string, []DeepSeekResponsesCall, json.RawMessage) { called = true })
			first := make([]byte, 16)
			n, err := wrapped.Read(first)
			require.NoError(t, err)
			require.LessOrEqual(t, reader.bytes, deepSeekResponsesObservationLimit+(32<<10))
			rest, err := io.ReadAll(wrapped)
			require.NoError(t, err)
			require.Equal(t, body, string(append(first[:n], rest...)))
			require.False(t, called)
		})
	}
}

func TestDeepSeekResponsesCumulativeObservationLimit(t *testing.T) {
	delta := deepSeekTestFrame(`{"type":"response.reasoning_text.delta","output_index":0,"delta":"` + strings.Repeat("x", 8192) + `"}`)
	stream := strings.Repeat(delta, deepSeekResponsesObservationLimit/8192+1) + deepSeekTestFrame(`{"type":"response.completed","response":{"id":"batch","status":"completed","output":[{"type":"reasoning","content":[],"summary":[]},{"type":"function_call","call_id":"a"}]}}`)
	called := false
	wrapped := wrapDeepSeekResponsesBody(io.NopCloser(strings.NewReader(stream)), "text/event-stream", func(_ string, _ []DeepSeekResponsesCall, snapshot json.RawMessage) {
		called = true
		require.Empty(t, snapshot)
	})
	out, err := io.ReadAll(wrapped)
	require.NoError(t, err)
	require.Equal(t, stream, string(out))
	require.True(t, called)
}

func TestDeepSeekResponsesBatchIDsIndependentOfUpstream(t *testing.T) {
	body := `{"id":"reused-id","status":"completed","output":[{"type":"function_call","call_id":"a"}]}`
	var batches []string
	for range 2 {
		wrapped := wrapDeepSeekResponsesBody(io.NopCloser(strings.NewReader(body)), "application/json", func(batch string, _ []DeepSeekResponsesCall, _ json.RawMessage) { batches = append(batches, batch) })
		_, err := io.ReadAll(wrapped)
		require.NoError(t, err)
	}
	require.Len(t, batches, 2)
	require.NotEqual(t, batches[0], batches[1])
	require.NotEqual(t, "reused-id", batches[0])
}

func TestDeepSeekResponsesSSEHeartbeatImmediatelyUnchanged(t *testing.T) {
	reader := &deepSeekResponsesGatedReader{frame: ": keepalive\n"}
	wrapped := wrapDeepSeekResponsesBody(reader, "text/event-stream", nil)
	out := make([]byte, 64)
	n, err := wrapped.Read(out)
	require.NoError(t, err)
	require.Equal(t, ": keepalive\n", string(out[:n]))
	require.Equal(t, 1, reader.reads)
}
