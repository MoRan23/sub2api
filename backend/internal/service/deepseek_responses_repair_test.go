package service

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestDeepSeekResponsesHistoryUnchanged(t *testing.T) {
	body := []byte(`{ "model":"deepseek-flash", "input":[{"role":"user","content":"hello","future":{"n":1e+09}}], "unknown": null }`)
	out, err := prepareDeepSeekResponsesHistory(body, nil)
	require.NoError(t, err)
	require.Equal(t, body, out)
	require.Equal(t, &body[0], &out[0])
	require.Empty(t, deepSeekResponsesHistoryCalls(body))
	invalid := []byte(`{"input":[`)
	out, err = prepareDeepSeekResponsesHistory(invalid, nil)
	require.NoError(t, err)
	require.Equal(t, invalid, out)
}

func TestDeepSeekResponsesHistoryNormalizeRaw(t *testing.T) {
	body := []byte(`{"input":[{"id":"r1","type":"reasoning","content":[{"type":"text","text":"original","signature":"part-sig"}],"summary":null,"signature":"sig","encrypted_content":"cipher","future":{"n":1e+09}}, {"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"x":1e+09}`)
	out, err := prepareDeepSeekResponsesHistory(body, nil)
	require.NoError(t, err)
	require.Equal(t, "reasoning_text", gjson.GetBytes(out, "input.0.content.0.type").String())
	require.Equal(t, "original", gjson.GetBytes(out, "input.0.content.0.text").String())
	require.Equal(t, "part-sig", gjson.GetBytes(out, "input.0.content.0.signature").String())
	require.Equal(t, "sig", gjson.GetBytes(out, "input.0.signature").String())
	require.Equal(t, "cipher", gjson.GetBytes(out, "input.0.encrypted_content").String())
	require.Equal(t, "[]", gjson.GetBytes(out, "input.0.summary").Raw)
	require.Equal(t, `{"n":1e+09}`, gjson.GetBytes(out, "input.0.future").Raw)
	require.Equal(t, "1e+09", gjson.GetBytes(out, "x").Raw)
}

func TestDeepSeekResponsesHistoryMoveOnlyMatchedOutput(t *testing.T) {
	body := []byte(`{"input":[{"type":"function_call","call_id":"a","arguments":"{}"},{"role":"user","content":"next"},{"type":"function_call_output","call_id":"missing","output":"stay"},{"type":"function_call_output","call_id":"a","output":"move","extra":true},{"role":"user","content":"last"}]}`)
	out, err := prepareDeepSeekResponsesHistory(body, nil)
	require.NoError(t, err)
	require.Equal(t, "move", gjson.GetBytes(out, "input.1.output").String())
	require.True(t, gjson.GetBytes(out, "input.1.extra").Bool())
	require.Equal(t, "next", gjson.GetBytes(out, "input.2.content").String())
	require.Equal(t, "stay", gjson.GetBytes(out, "input.3.output").String())
	require.Equal(t, []DeepSeekResponsesCall{{OutputType: "function_call_output", CallID: "a"}, {OutputType: "function_call_output", CallID: "missing"}}, deepSeekResponsesHistoryCalls(body))
}

func TestDeepSeekResponsesHistoryBatchAndRestore(t *testing.T) {
	snapshot := json.RawMessage(`{"type":"reasoning","id":"r1","content":[{"type":"reasoning_text","text":"original"}],"summary":[],"signature":"signature","encrypted_content":"cipher","future":null}`)
	replay := map[DeepSeekResponsesCall]DeepSeekResponsesReplay{
		{OutputType: "function_call_output", CallID: "a"}:    {BatchID: "response1", Reasoning: snapshot},
		{OutputType: "custom_tool_call_output", CallID: "b"}: {BatchID: "response1", Reasoning: snapshot},
	}
	body := []byte(`{"input":[{"type":"function_call","call_id":"a"},{"type":"function_call_output","call_id":"a","output":"1"},{"type":"custom_tool_call","call_id":"b"},{"type":"custom_tool_call_output","call_id":"b","output":"2"}]}`)
	out, err := prepareDeepSeekResponsesHistory(body, replay)
	require.NoError(t, err)
	require.Equal(t, []string{"reasoning", "function_call", "custom_tool_call", "function_call_output", "custom_tool_call_output"}, deepSeekTestKinds(out))
	require.JSONEq(t, string(snapshot), gjson.GetBytes(out, "input.0").Raw)
	body = append([]byte(`{"reasoning":{"effort":"none"},`), body[1:]...)
	out, err = prepareDeepSeekResponsesHistory(body, replay)
	require.NoError(t, err)
	require.Equal(t, []string{"function_call", "custom_tool_call", "function_call_output", "custom_tool_call_output"}, deepSeekTestKinds(out))
}

func TestDeepSeekResponsesHistoryIncompleteOrDifferentBatchUnchanged(t *testing.T) {
	for _, tc := range []struct {
		name   string
		body   string
		batchB string
	}{
		{"different batches", `{"input":[{"type":"function_call","call_id":"a"},{"type":"function_call_output","call_id":"a"},{"type":"function_call","call_id":"b"},{"type":"function_call_output","call_id":"b"}]}`, "other"},
		{"missing output", `{"input":[{"type":"function_call","call_id":"a"},{"type":"function_call_output","call_id":"a"},{"type":"function_call","call_id":"b"}]}`, "same"},
		{"duplicate call", `{"input":[{"type":"function_call","call_id":"a"},{"type":"function_call_output","call_id":"a"},{"type":"function_call","call_id":"a"},{"type":"function_call_output","call_id":"b"}]}`, "same"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			replay := map[DeepSeekResponsesCall]DeepSeekResponsesReplay{
				{OutputType: "function_call_output", CallID: "a"}: {BatchID: "same"},
				{OutputType: "function_call_output", CallID: "b"}: {BatchID: tc.batchB},
			}
			out, err := prepareDeepSeekResponsesHistory([]byte(tc.body), replay)
			require.NoError(t, err)
			require.Equal(t, tc.body, string(out))
		})
	}
}

func TestDeepSeekResponsesHistoryOriginalTextWins(t *testing.T) {
	replay := map[DeepSeekResponsesCall]DeepSeekResponsesReplay{
		{OutputType: "function_call_output", CallID: "a"}: {BatchID: "one", Reasoning: json.RawMessage(`{"type":"reasoning","id":"r1","content":[{"type":"reasoning_text","text":"cached"}],"summary":[]}`)},
	}
	for _, original := range []string{"", "client original"} {
		t.Run(original, func(t *testing.T) {
			body := []byte(`{"input":[{"type":"reasoning","id":"r1","content":[{"type":"reasoning_text","text":"` + original + `","signature":"keep"}],"summary":[],"signature":"outer"},{"type":"function_call","call_id":"a"}]}`)
			out, err := prepareDeepSeekResponsesHistory(body, replay)
			require.NoError(t, err)
			want := original
			if want == "" {
				want = "cached"
			}
			require.Equal(t, want, gjson.GetBytes(out, "input.0.content.0.text").String())
			require.Equal(t, "keep", gjson.GetBytes(out, "input.0.content.0.signature").String())
			require.Equal(t, "outer", gjson.GetBytes(out, "input.0.signature").String())
		})
	}
}

func deepSeekTestKinds(body []byte) []string {
	var kinds []string
	gjson.GetBytes(body, "input").ForEach(func(_, item gjson.Result) bool {
		kinds = append(kinds, item.Get("type").String())
		return true
	})
	return kinds
}

func TestDeepSeekResponsesJSONSnapshot(t *testing.T) {
	body := `{"id":"response-json","status":"completed","output":[{"type":"reasoning","id":"r1","content":[{"type":"text","text":"raw","signature":"part"}],"signature":"outer","encrypted_content":"cipher","future":null},{"type":"custom_tool_call","call_id":"call1","input":"do not retain"}],"usage":{"input_tokens":12,"output_tokens":3},"unknown":{"n":1e+09}}`
	calls := 0
	wrapped := wrapDeepSeekResponsesBody(io.NopCloser(strings.NewReader(body)), "application/json; charset=utf-8", func(batchID string, keys []DeepSeekResponsesCall, snapshot json.RawMessage) {
		calls++
		require.NotEmpty(t, batchID)
		require.NotEqual(t, "response-json", batchID)
		require.Equal(t, []DeepSeekResponsesCall{{OutputType: "custom_tool_call_output", CallID: "call1"}}, keys)
		require.Equal(t, "outer", gjson.GetBytes(snapshot, "signature").String())
		require.Equal(t, "cipher", gjson.GetBytes(snapshot, "encrypted_content").String())
		require.Equal(t, "part", gjson.GetBytes(snapshot, "content.0.signature").String())
		require.Equal(t, "null", gjson.GetBytes(snapshot, "future").Raw)
	})
	out, err := io.ReadAll(wrapped)
	require.NoError(t, err)
	require.Equal(t, 1, calls)
	require.Equal(t, "reasoning_text", gjson.GetBytes(out, "output.0.content.0.type").String())
	require.Equal(t, `{"input_tokens":12,"output_tokens":3}`, gjson.GetBytes(out, "usage").Raw)
	require.Equal(t, `{"n":1e+09}`, gjson.GetBytes(out, "unknown").Raw)
}

func deepSeekTestFrame(payload string) string { return "data: " + payload + "\n\n" }

func TestDeepSeekResponsesSSERecoverBeforeTerminal(t *testing.T) {
	delta := deepSeekTestFrame(`{"type":"response.reasoning_text.delta","output_index":0,"item_id":"r1","content_index":0,"delta":"raw "}`)
	done := deepSeekTestFrame(`{"type":"response.reasoning_text.done","output_index":0,"item_id":"r1","content_index":0,"text":"raw final"}`)
	part := deepSeekTestFrame(`{"type":"response.content_part.done","output_index":0,"item_id":"r1","content_index":0,"part":{"type":"reasoning_text","text":"raw final","signature":"part-sig","unknown":true}}`)
	item := deepSeekTestFrame(`{"type":"response.output_item.done","output_index":0,"item":{"type":"reasoning","id":"r1","content":[],"summary":[],"signature":"sig","encrypted_content":"cipher"}}`)
	tool := deepSeekTestFrame(`{"type":"response.output_item.done","output_index":1,"item":{"type":"function_call","call_id":"call1","arguments":"private arguments"}}`)
	terminal := deepSeekTestFrame(`{"type":"response.completed","response":{"id":"resp1","status":"completed","output":[{"type":"reasoning","id":"r1","summary":[],"signature":"terminal-sig","unknown":{"a":null}},{"type":"function_call","call_id":"call1","arguments":"private arguments"}],"usage":{"input_tokens":2}}}`)
	callback := 0
	wrapped := wrapDeepSeekResponsesBody(io.NopCloser(strings.NewReader(delta+done+part+item+tool+terminal)), "text/event-stream", func(batch string, keys []DeepSeekResponsesCall, snapshot json.RawMessage) {
		callback++
		require.NotEmpty(t, batch)
		require.NotEqual(t, "resp1", batch)
		require.Equal(t, []DeepSeekResponsesCall{{OutputType: "function_call_output", CallID: "call1"}}, keys)
		require.Equal(t, "raw final", gjson.GetBytes(snapshot, "content.0.text").String())
		require.Equal(t, "terminal-sig", gjson.GetBytes(snapshot, "signature").String())
		require.Equal(t, "part-sig", gjson.GetBytes(snapshot, "content.0.signature").String())
		require.Equal(t, `{"a":null}`, gjson.GetBytes(snapshot, "unknown").Raw)
	})
	var output bytes.Buffer
	buf := make([]byte, 65536)
	for {
		n, err := wrapped.Read(buf)
		if bytes.Contains(buf[:n], []byte(`"type":"response.completed"`)) {
			require.Equal(t, 1, callback)
		}
		output.Write(buf[:n])
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
	}
	require.Equal(t, 1, callback)
	require.True(t, strings.HasPrefix(output.String(), delta+done+part))
	require.Contains(t, output.String(), `"encrypted_content":"cipher"`)
	require.Contains(t, output.String(), `"content":[{"type":"reasoning_text","text":"raw final","signature":"part-sig","unknown":true}]`)
}

type deepSeekResponsesGatedReader struct {
	frame  string
	reads  int
	closed bool
}

func (r *deepSeekResponsesGatedReader) Read(p []byte) (int, error) {
	r.reads++
	if r.reads != 1 {
		return 0, errors.New("read past first tool frame")
	}
	return copy(p, r.frame), nil
}
func (r *deepSeekResponsesGatedReader) Close() error { r.closed = true; return nil }

func TestDeepSeekResponsesToolDeltaImmediatelyUnchanged(t *testing.T) {
	for _, kind := range []string{"response.function_call_arguments.delta", "response.custom_tool_call_input.delta", "response.output_text.delta"} {
		t.Run(kind, func(t *testing.T) {
			frame := "event: " + kind + "\r\nid: 9\r\ndata: { \"type\":\"" + kind + "\", \"delta\":\"chunk\" }\r\n\r\n"
			body := &deepSeekResponsesGatedReader{frame: frame}
			wrapped := wrapDeepSeekResponsesBody(body, "text/event-stream", nil)
			buf := make([]byte, len(frame))
			n, err := wrapped.Read(buf)
			require.NoError(t, err)
			require.Equal(t, frame, string(buf[:n]))
			require.Equal(t, 1, body.reads)
			require.NoError(t, wrapped.Close())
			require.True(t, body.closed)
		})
	}
}

func TestDeepSeekResponsesSSEFailureAndTruncation(t *testing.T) {
	for _, body := range []string{
		deepSeekTestFrame(`{"type":"response.failed","response":{"id":"failed","status":"failed","error":{"message":"failure"}}}`),
		`data: {"type":"response.completed","response":{"output":[]}}`,
		deepSeekTestFrame(`{"type":"response.reasoning_text.delta","output_index":0,"content_index":0,"delta":"partial"}`),
	} {
		called := false
		wrapped := wrapDeepSeekResponsesBody(io.NopCloser(strings.NewReader(body)), "text/event-stream", func(string, []DeepSeekResponsesCall, json.RawMessage) { called = true })
		out, err := io.ReadAll(wrapped)
		require.NoError(t, err)
		require.Equal(t, body, string(out))
		require.False(t, called)
	}
}

func TestDeepSeekResponsesSnapshotBoundsAndAmbiguity(t *testing.T) {
	for _, tc := range []struct {
		name      string
		reasoning []string
	}{
		{"summary alone", []string{`{"type":"reasoning","id":"r","summary":[{"type":"summary_text","text":"do not fabricate"}]}`}},
		{"multiple reasoning", []string{`{"type":"reasoning","id":"r1","content":[{"type":"reasoning_text","text":"one"}]}`, `{"type":"reasoning","id":"r2","content":[{"type":"reasoning_text","text":"two"}]}`}},
		{"large snapshot", []string{`{"type":"reasoning","id":"r","content":[{"type":"reasoning_text","text":"` + strings.Repeat("x", deepSeekResponsesSnapshotLimit) + `"}]}`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"status":"completed","output":[` + strings.Join(tc.reasoning, ",") + `,{"type":"function_call","call_id":"a"}]}`
			called := false
			wrapped := wrapDeepSeekResponsesBody(io.NopCloser(strings.NewReader(body)), "application/json", func(batch string, calls []DeepSeekResponsesCall, snapshot json.RawMessage) {
				called = true
				require.NotEmpty(t, batch)
				require.Len(t, calls, 1)
				require.Empty(t, snapshot)
			})
			_, err := io.ReadAll(wrapped)
			require.NoError(t, err)
			require.True(t, called)
		})
	}
}

func TestDeepSeekResponsesSSEObservationLimitPassesThrough(t *testing.T) {
	delta := deepSeekTestFrame(`{"type":"response.reasoning_text.delta","output_index":0,"delta":"` + strings.Repeat("x", deepSeekResponsesObservationLimit+1) + `"}`)
	terminal := deepSeekTestFrame(`{"type":"response.incomplete","response":{"id":"r","status":"incomplete","output":[{"type":"reasoning","id":"reason","content":[],"summary":[]},{"type":"function_call","call_id":"a"}]}}`)
	called := 0
	wrapped := wrapDeepSeekResponsesBody(io.NopCloser(strings.NewReader(delta+terminal)), "text/event-stream", func(_ string, calls []DeepSeekResponsesCall, snapshot json.RawMessage) {
		called++
		require.Len(t, calls, 1)
		require.Empty(t, snapshot)
	})
	out, err := io.ReadAll(wrapped)
	require.NoError(t, err)
	require.Equal(t, delta+terminal, string(out))
	require.Equal(t, 0, called)
}
