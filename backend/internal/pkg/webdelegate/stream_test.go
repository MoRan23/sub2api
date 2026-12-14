package webdelegate

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func readSSETurn(t *testing.T, sess *Session, events ...string) (*Turn, *Stream) {
	t.Helper()
	stream := sess.NewStream()
	var body bytes.Buffer
	for i, event := range events {
		sep := "\n\n"
		if i%2 == 0 {
			sep = "\r\n\r\n"
		}
		body.WriteString("data: " + event + sep)
	}
	for body.Len() > 0 {
		n := min(7, body.Len())
		require.NoError(t, stream.Write(body.Next(n)))
	}
	turn, err := stream.End()
	require.NoError(t, err)
	return turn, stream
}

func TestTwoTurnSSE(t *testing.T) {
	for _, tt := range []struct {
		p                        Protocol
		request, done, usagePath string
		first, second            []string
	}{
		{Responses, `{"model":"d","input":"question","tools":[{"type":"web_search"}],"stream":true}`, "event: response.completed", "response.usage.input_tokens",
			[]string{
				`{"type":"response.created","response":{"id":"resp_a","tools":[{"type":"function","name":"sub2_web_search"}]}}`,
				`{"type":"response.output_item.added","output_index":0,"item":{"type":"reasoning","id":"rs1","content":[{"type":"reasoning_text","text":"think"}]}}`,
				`{"type":"response.reasoning_text.delta","output_index":0,"delta":"think"}`,
				`{"type":"response.output_item.added","output_index":1,"item":{"type":"function_call","id":"fc1","call_id":"a1","name":"sub2_web_search","arguments":""}}`,
				`{"type":"response.function_call_arguments.delta","output_index":1,"delta":"{\"query\":"}`,
				`{"type":"response.function_call_arguments.delta","output_index":1,"delta":"\"news\"}"}`,
				`{"type":"response.completed","response":{"id":"resp_a","output":[],"usage":{"input_tokens":3,"output_tokens":2}}}`,
			}, []string{
				`{"type":"response.created","response":{"id":"resp_b"}}`,
				`{"type":"response.output_item.added","output_index":0,"item":{"id":"msg","type":"message","role":"assistant","content":[]}}`,
				`{"type":"response.output_text.delta","delta":"answer","output_index":0,"item_id":"msg"}`,
				`{"type":"response.completed","response":{"id":"resp_b","status":"completed","output":[{"type":"message","role":"assistant","id":"msg","content":[{"type":"output_text","text":"answer"}]}],"usage":{"input_tokens":4,"output_tokens":2}}}`,
			}},
		{Messages, `{"model":"d","messages":[{"role":"user","content":"question"}],"stream":true,"tools":[{"type":"web_search_20250305","name":"web_search"}]}`, "event: message_stop", "usage.input_tokens",
			[]string{
				`{"type":"message_start","message":{"id":"msg1","role":"assistant","usage":{"input_tokens":3}}}`,
				`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`,
				`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"think"}}`,
				`{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig"}}`,
				`{"type":"content_block_stop","index":0}`,
				`{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"a1","name":"sub2_web_search","input":{}}}`,
				`{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"query\":\"news\"}"}}`,
				`{"type":"content_block_stop","index":1}`,
				`{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":2}}`,
				`{"type":"message_stop"}`,
			}, []string{
				`{"type":"message_start","message":{"id":"msg2","role":"assistant","usage":{"input_tokens":4}}}`,
				`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
				`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"answer"}}`,
				`{"type":"content_block_stop","index":0}`,
				`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":2}}`,
				`{"type":"message_stop"}`,
			}},
		{Chat, `{"model":"d","messages":[{"role":"user","content":"question"}],"web_search_options":{},"stream":true,"stream_options":{"include_usage":true}}`, "data: [DONE]", "usage.prompt_tokens",
			[]string{
				`{"id":"c1","choices":[{"index":0,"delta":{"role":"assistant","reasoning_content":"think","tool_calls":[{"index":0,"id":"a1","type":"function","function":{"name":"sub2_","arguments":""}}]}}]}`,
				`{"id":"c1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"name":"web_search","arguments":"{\"query\":\"news\"}"}}]},"finish_reason":"tool_calls"}]}`,
				`{"id":"c1","choices":[],"usage":{"prompt_tokens":3,"completion_tokens":2}}`,
				"[DONE]",
			}, []string{
				`{"id":"c2","choices":[{"index":0,"delta":{"role":"assistant","content":"answer"}}]}`,
				`{"id":"c2","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
				`{"id":"c2","choices":[],"usage":{"prompt_tokens":4,"completion_tokens":2}}`,
				"[DONE]",
			}},
	} {
		t.Run(string(tt.p), func(t *testing.T) {
			var wire bytes.Buffer
			r := Prepare(tt.p, []byte(tt.request))
			sess := &Session{Request: r, Emit: func(data []byte) error { _, err := wire.Write(data); return err }}
			first, _ := readSSETurn(t, sess, tt.first...)
			require.Len(t, first.Calls, 1)
			require.JSONEq(t, `{"query":"news"}`, string(first.Calls[0].Args))
			require.NotContains(t, wire.String(), tt.done)
			require.NotContains(t, wire.String(), "sub2_")
			steps := []Executed{{Call: first.Calls[0], Result: Result{Text: "facts", Sources: []Source{{URL: "https://example.org"}}}}}
			_, err := sess.Advance(first, steps, false)
			require.NoError(t, err)
			r.Continue(first, steps, true)
			require.True(t, gjson.ValidBytes(r.Body), string(r.Body))
			require.Contains(t, string(r.Body), "think")
			require.Contains(t, string(r.Body), "facts")
			require.False(t, gjson.GetBytes(r.Body, "tools").Exists())
			last, stream := readSSETurn(t, sess, tt.second...)
			require.Contains(t, wire.String(), "answer", "do not buffer normal text until Finish")
			envelope, err := sess.Advance(last, nil, true)
			require.NoError(t, err)
			require.NoError(t, stream.Finish(envelope))
			require.Equal(t, 1, strings.Count(wire.String(), tt.done))
			require.NotContains(t, wire.String(), "sub2_web")
			require.Contains(t, wire.String(), "https://example.org")
			var usage int64
			for _, frame := range bytes.Split(wire.Bytes(), []byte("\n\n")) {
				_, data := SplitEvent(frame)
				if len(data) == 0 || string(data) == "[DONE]" {
					continue
				}
				require.True(t, json.Valid(data), string(data))
				if v := gjson.GetBytes(data, tt.usagePath); v.Exists() {
					usage = v.Int()
				}
				if gjson.GetBytes(data, "type").Str == "response.reasoning_text.delta" {
					require.Equal(t, "rs1", gjson.GetBytes(data, "item_id").Str)
				}
			}
			require.Equal(t, int64(7), usage)
		})
	}
}

func TestMixedChatSSEPreservesFunctionIndex(t *testing.T) {
	var wire bytes.Buffer
	sess := &Session{Request: Prepare(Chat, []byte(`{"web_search_options":{},"stream":true}`)), Emit: func(data []byte) error { _, err := wire.Write(data); return err }}
	turn, stream := readSSETurn(t, sess, `{"id":"abc","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"web","function":{"name":"sub2_web_search","arguments":"{}"}},{"index":1,"id":"external","function":{"name":"local","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`, "[DONE]")
	require.True(t, turn.Mixed())
	resp, err := sess.Advance(turn, []Executed{{Call: turn.Calls[0]}}, true)
	require.NoError(t, err)
	require.NoError(t, stream.Finish(resp))
	_, data := SplitEvent(bytes.Split(wire.Bytes(), []byte("\n\n"))[0])
	require.True(t, json.Valid(data), wire.String())
	require.Equal(t, "external", gjson.GetBytes(data, "choices.0.delta.tool_calls.0.id").Str)
	require.Equal(t, "0", gjson.GetBytes(data, "choices.0.delta.tool_calls.0.index").Raw)
}

func TestIncompleteStreamDoesNotExecute(t *testing.T) {
	sess := &Session{Request: Prepare(Responses, []byte(`{"tools":[{"type":"web_search"}]}`)), Emit: func([]byte) error { return nil }}
	s := sess.NewStream()
	require.NoError(t, s.Write([]byte(`data: {"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","name":"sub2_web_search","call_id":"a1"}}`)))
	_, err := s.End()
	require.Error(t, err)
}
