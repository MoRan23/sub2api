package service

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// A terminal event that arrives with an empty output must be rebuilt from the
// items the stream reported, not from delta accumulation. The accumulator
// models only one reasoning and one message, so rebuilding through it collapses
// a multi-item turn into a single fabricated message.
func TestNormalizeResponsesStreamingTerminalOutputPreservesReportedItems(t *testing.T) {
	doneItems := newResponsesStreamOutputItems()

	doneItems.Observe([]byte(`{
		"type":"response.output_item.done",
		"output_index":0,
		"item":{"id":"rs_1","type":"reasoning","summary":[{"type":"summary_text","text":"thinking"}],"encrypted_content":"opaque"}
	}`))
	doneItems.Observe([]byte(`{
		"type":"response.output_item.done",
		"output_index":1,
		"item":{"id":"msg_1","type":"message","status":"completed","phase":"final_answer","role":"assistant","content":[{"type":"output_text","text":"shipped","annotations":[],"logprobs":[]}]}
	}`))

	normalized, changed := normalizeResponsesStreamingTerminalOutput(
		[]byte(`{"type":"response.completed","response":{"status":"completed","output":[]}}`),
		nil,
		doneItems,
		nil,
	)
	require.True(t, changed)

	output := gjson.GetBytes(normalized, "response.output")
	require.True(t, output.IsArray())
	require.Len(t, output.Array(), 2, "both reported items must survive")

	require.Equal(t, "reasoning", gjson.GetBytes(normalized, "response.output.0.type").String())
	require.Equal(t, "rs_1", gjson.GetBytes(normalized, "response.output.0.id").String())
	require.Equal(t, "opaque", gjson.GetBytes(normalized, "response.output.0.encrypted_content").String(),
		"fields the gateway does not model must survive verbatim")

	require.Equal(t, "message", gjson.GetBytes(normalized, "response.output.1.type").String())
	require.Equal(t, "msg_1", gjson.GetBytes(normalized, "response.output.1.id").String(),
		"the reported id must be reused, not regenerated")
	require.Equal(t, "completed", gjson.GetBytes(normalized, "response.output.1.status").String())
	require.Equal(t, "final_answer", gjson.GetBytes(normalized, "response.output.1.phase").String())
	require.Equal(t, "shipped", gjson.GetBytes(normalized, "response.output.1.content.0.text").String())
}

// Items are ordered by output_index, not by arrival order.
func TestResponsesStreamOutputItemsOrderByOutputIndex(t *testing.T) {
	doneItems := newResponsesStreamOutputItems()
	doneItems.Observe([]byte(`{"type":"response.output_item.done","output_index":2,"item":{"id":"c","type":"message"}}`))
	doneItems.Observe([]byte(`{"type":"response.output_item.done","output_index":0,"item":{"id":"a","type":"reasoning"}}`))

	built, ok := doneItems.BuildOutput(nil)
	require.True(t, ok)
	require.Equal(t, "a", gjson.GetBytes(built, "0.id").String())
	require.Equal(t, "c", gjson.GetBytes(built, "1.id").String())
}

// A stream that never reports a done item keeps the previous rebuild path.
func TestNormalizeResponsesStreamingTerminalOutputIgnoresNonDoneEvents(t *testing.T) {
	doneItems := newResponsesStreamOutputItems()
	doneItems.Observe([]byte(`{"type":"response.output_item.added","output_index":0,"item":{"id":"msg_1","type":"message"}}`))
	doneItems.Observe([]byte(`{"type":"response.output_text.delta","output_index":0,"delta":"hi"}`))
	require.False(t, doneItems.HasItems())

	raw := []byte(`{"type":"response.completed","response":{"status":"completed","output":[]}}`)
	normalized, changed := normalizeResponsesStreamingTerminalOutput(raw, nil, doneItems, nil)
	require.False(t, changed)
	require.Equal(t, string(raw), string(normalized))
}

// The terminal event can arrive with a non-empty but truncated output: the
// stream reported two items and the terminal carries only the message.
func TestNormalizeResponsesStreamingTerminalOutputRepairsTruncatedOutput(t *testing.T) {
	doneItems := newResponsesStreamOutputItems()
	doneItems.Observe([]byte(`{
		"type":"response.output_item.done","output_index":0,
		"item":{"id":"rs_real","type":"reasoning","status":"in_progress","summary":[]}
	}`))
	doneItems.Observe([]byte(`{
		"type":"response.output_item.done","output_index":1,
		"item":{"id":"msg_real","type":"message","status":"completed","role":"assistant","content":[{"type":"output_text","text":"shipped","annotations":[],"logprobs":[]}]}
	}`))

	normalized, changed := normalizeResponsesStreamingTerminalOutput([]byte(`{
		"type":"response.completed",
		"response":{"status":"completed","output":[{"type":"message","role":"assistant","id":"msg_real","status":"completed","content":[{"type":"output_text","text":"shipped","annotations":[],"logprobs":[]}]}]}
	}`), nil, doneItems, nil)
	require.True(t, changed)

	require.Len(t, gjson.GetBytes(normalized, "response.output").Array(), 2)
	require.Equal(t, "reasoning", gjson.GetBytes(normalized, "response.output.0.type").String())
	require.Equal(t, "rs_real", gjson.GetBytes(normalized, "response.output.0.id").String())
	require.Equal(t, "msg_real", gjson.GetBytes(normalized, "response.output.1.id").String())
}

// A terminal output that is already complete is never rewritten.
func TestNormalizeResponsesStreamingTerminalOutputLeavesCompleteOutputAlone(t *testing.T) {
	doneItems := newResponsesStreamOutputItems()
	doneItems.Observe([]byte(`{
		"type":"response.output_item.done","output_index":0,
		"item":{"id":"msg_real","type":"message","status":"completed"}
	}`))

	for _, output := range []string{
		`[{"type":"message","id":"msg_real","status":"completed","vendor":"keep"}]`,
		`[{"type":"reasoning","id":"rs_1"},{"type":"message","id":"msg_real","status":"completed","vendor":"keep"}]`,
		`[{"type":"message","status":"completed","vendor":"keep"}]`,
	} {
		raw := []byte(`{"type":"response.completed","response":{"status":"completed","output":` + output + `}}`)
		normalized, changed := normalizeResponsesStreamingTerminalOutput(raw, nil, doneItems, nil)
		require.False(t, changed)
		require.Equal(t, &raw[0], &normalized[0])
		require.Equal(t, string(raw), string(normalized))
	}
}

func TestResponsesStreamOutputItemsCoversAlignedOutputAllocations(t *testing.T) {
	const itemCount = 32
	for _, test := range []struct {
		name     string
		done     string
		terminal string
		allocs   float64
	}{
		{"identical raw items", `{"type":"function_call","name":"tool_%d"}`, `{"type":"function_call","name":"tool_%d"}`, 0},
		{"matching item IDs", `{"type":"function_call","id":"fc_%d"}`, `{"type":"function_call","id":"fc_%d","status":"completed"}`, itemCount},
		{"matching call IDs", `{"type":"function_call","call_id":"call_%d"}`, `{"type":"function_call","call_id":"call_%d","status":"completed"}`, itemCount},
	} {
		t.Run(test.name, func(t *testing.T) {
			doneItems := newResponsesStreamOutputItems()
			terminal := make([]gjson.Result, 0, itemCount)
			for index := 0; index < itemCount; index++ {
				doneItems.Observe([]byte(fmt.Sprintf(`{"type":"response.output_item.done","output_index":%d,"item":%s}`, index, fmt.Sprintf(test.done, index))))
				terminal = append(terminal, gjson.Parse(fmt.Sprintf(test.terminal, index)))
			}
			require.True(t, doneItems.CoversOutput(terminal))
			allocs := testing.AllocsPerRun(20, func() {
				doneItems.CoversOutput(terminal)
			})
			require.LessOrEqual(t, allocs, test.allocs, "aligned output must not allocate coverage maps")
			t.Logf("%d aligned items: %.0f allocations", itemCount, allocs)
		})
	}
}

func TestNormalizeResponsesStreamingTerminalOutputMergesTruncatedItems(t *testing.T) {
	for _, test := range []struct {
		name     string
		done     []string
		terminal string
		want     string
	}{
		{
			name: "equal item count still preserves a missing tool",
			done: []string{
				`{"output_index":1,"item":{"type":"function_call","id":"fc_1","call_id":"call_1","name":"first","arguments":"{}"}}`,
			},
			terminal: `[{"type":"reasoning","id":"rs_1","encrypted_content":"opaque"}]`,
			want: `[
				{"type":"reasoning","id":"rs_1","encrypted_content":"opaque"},
				{"type":"function_call","id":"fc_1","call_id":"call_1","name":"first","arguments":"{}"}
			]`,
		},
		{
			name: "equal item count with reasoning and one of two tools",
			done: []string{
				`{"output_index":1,"item":{"type":"function_call","id":"fc_1","call_id":"call_1"}}`,
				`{"output_index":2,"item":{"type":"function_call","id":"fc_2","call_id":"call_2"}}`,
			},
			terminal: `[{"type":"reasoning","id":"rs_1"},{"type":"function_call","id":"fc_1","call_id":"call_1"}]`,
			want: `[
				{"type":"reasoning","id":"rs_1"},
				{"type":"function_call","id":"fc_1","call_id":"call_1"},
				{"type":"function_call","id":"fc_2","call_id":"call_2"}
			]`,
		},
		{
			name: "terminal-only reasoning precedes tools with later indexes",
			done: []string{
				`{"output_index":2,"item":{"type":"function_call","id":"fc_2","call_id":"call_2","name":"second","arguments":"{}"}}`,
				`{"output_index":1,"item":{"type":"function_call","id":"fc_1","call_id":"call_1","name":"first","arguments":"{}"}}`,
			},
			terminal: `[{"type":"reasoning","id":"rs_1","encrypted_content":"opaque","content":[{"type":"reasoning_text","text":"think"}],"signature":"terminal"}]`,
			want: `[
				{"type":"reasoning","id":"rs_1","encrypted_content":"opaque","content":[{"type":"reasoning_text","text":"think"}],"signature":"terminal"},
				{"type":"function_call","id":"fc_1","call_id":"call_1","name":"first","arguments":"{}"},
				{"type":"function_call","id":"fc_2","call_id":"call_2","name":"second","arguments":"{}"}
			]`,
		},
		{
			name: "terminal reasoning updates signature and retains done fields",
			done: []string{
				`{"output_index":0,"item":{"type":"reasoning","id":"rs_1","signature":"old","encrypted_content":"opaque","content":[{"type":"reasoning_text","text":"think"}],"vendor":9007199254740993}}`,
				`{"output_index":1,"item":{"type":"function_call","id":"fc_1","call_id":"call_1","arguments":"{}"}}`,
			},
			terminal: `[{"type":"reasoning","id":"rs_1","signature":"new","summary":[]}]`,
			want: `[
				{"type":"reasoning","id":"rs_1","signature":"new","encrypted_content":"opaque","content":[{"type":"reasoning_text","text":"think"}],"vendor":9007199254740993,"summary":[]},
				{"type":"function_call","id":"fc_1","call_id":"call_1","arguments":"{}"}
			]`,
		},
		{
			name: "terminal ciphertext wins and absent signature is restored",
			done: []string{
				`{"output_index":0,"item":{"type":"reasoning","id":"rs_1","signature":"done","encrypted_content":"old","content":[{"type":"reasoning_text","text":"think"}]}}`,
				`{"output_index":1,"item":{"type":"message","id":"msg_1"}}`,
			},
			terminal: `[{"type":"reasoning","id":"rs_1","encrypted_content":"new","content":[]}]`,
			want: `[
				{"type":"reasoning","id":"rs_1","signature":"done","encrypted_content":"new","content":[]},
				{"type":"message","id":"msg_1"}
			]`,
		},
		{
			name: "call ID merges a tool without duplicating it",
			done: []string{
				`{"output_index":0,"item":{"type":"function_call","id":"fc_old","call_id":"call_1","name":"first","arguments":"{}"}}`,
				`{"output_index":1,"item":{"type":"function_call","id":"fc_2","call_id":"call_2","name":"second","arguments":"{}"}}`,
			},
			terminal: `[{"type":"function_call","id":"fc_new","call_id":"call_1","status":"completed"}]`,
			want: `[
				{"type":"function_call","id":"fc_new","call_id":"call_1","name":"first","arguments":"{}","status":"completed"},
				{"type":"function_call","id":"fc_2","call_id":"call_2","name":"second","arguments":"{}"}
			]`,
		},
		{
			name: "different message IDs survive even with identical content",
			done: []string{
				`{"output_index":0,"item":{"type":"reasoning","id":"rs_1"}}`,
				`{"output_index":1,"item":{"type":"message","id":"msg_1","content":[{"type":"output_text","text":"same"}]}}`,
			},
			terminal: `[{"type":"message","id":"msg_2","content":[{"type":"output_text","text":"same"}]}]`,
			want: `[
				{"type":"reasoning","id":"rs_1"},
				{"type":"message","id":"msg_1","content":[{"type":"output_text","text":"same"}]},
				{"type":"message","id":"msg_2","content":[{"type":"output_text","text":"same"}]}
			]`,
		},
		{
			name: "anonymous reasoning matches the only reasoning item",
			done: []string{
				`{"output_index":0,"item":{"type":"reasoning","encrypted_content":"opaque","signature":"old"}}`,
				`{"output_index":1,"item":{"type":"function_call","id":"fc_1"}}`,
			},
			terminal: `[{"type":"reasoning","signature":"new"}]`,
			want: `[
				{"type":"reasoning","encrypted_content":"opaque","signature":"new"},
				{"type":"function_call","id":"fc_1"}
			]`,
		},
		{
			name: "anonymous tools use explicit output index",
			done: []string{
				`{"output_index":0,"item":{"type":"function_call","name":"first","arguments":"{}"}}`,
				`{"output_index":1,"item":{"type":"function_call","name":"second","arguments":"{}"}}`,
			},
			terminal: `[{"type":"function_call","output_index":1,"status":"completed"}]`,
			want: `[
				{"type":"function_call","name":"first","arguments":"{}"},
				{"type":"function_call","name":"second","arguments":"{}","output_index":1,"status":"completed"}
			]`,
		},
		{
			name: "ambiguous anonymous items remain distinct",
			done: []string{
				`{"output_index":0,"item":{"type":"reasoning","signature":"first"}}`,
				`{"output_index":1,"item":{"type":"reasoning","signature":"second"}}`,
			},
			terminal: `[{"type":"reasoning","signature":"terminal"}]`,
			want: `[
				{"type":"reasoning","signature":"first"},
				{"type":"reasoning","signature":"second"},
				{"type":"reasoning","signature":"terminal"}
			]`,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			doneItems := newResponsesStreamOutputItems()
			for _, done := range test.done {
				doneItems.Observe([]byte(`{"type":"response.output_item.done",` + done[1:]))
			}
			for _, eventType := range []string{"response.completed", "response.done", "response.incomplete", "response.cancelled", "response.canceled"} {
				normalized, changed := normalizeResponsesStreamingTerminalOutput(
					[]byte(fmt.Sprintf(`{"type":%q,"response":{"output":%s}}`, eventType, test.terminal)),
					nil, doneItems, nil,
				)
				require.True(t, changed, eventType)
				require.JSONEq(t, test.want, gjson.GetBytes(normalized, "response.output").Raw, eventType)
			}
		})
	}
}
