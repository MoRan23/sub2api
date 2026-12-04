package service

import (
	"encoding/json"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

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
