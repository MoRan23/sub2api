package service

import (
	"encoding/json"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestDeepSeekResponsesReasoningLifecycle(t *testing.T) {
	const reasoning = `{"type":"reasoning","id":"r_lifecycle","content":[{"type":"reasoning_text","text":"原始推理"}],"summary":[],"signature":"signature","provider":{"n":9007199254740993}}`
	added := deepSeekTestFrame(`{"type":"response.output_item.added","output_index":0,"item":{"type":"reasoning","id":"r_lifecycle","content":[],"summary":[]}}`)
	done := deepSeekTestFrame(`{"type":"response.output_item.done","output_index":0,"item":` + reasoning + `}`)
	for _, prefix := range []string{"", added, done, added + done} {
		for _, terminalType := range []string{"completed", "incomplete"} {
			t.Run(terminalType+"/"+prefix, func(t *testing.T) {
				terminal := deepSeekTestFrame(`{"type":"response.` + terminalType + `","response":{"status":"` + terminalType + `","output":[` + reasoning + `,` + deepSeekForwardCallOne + `]}}`)
				var snapshot json.RawMessage
				wrapped := wrapDeepSeekResponsesBody(io.NopCloser(strings.NewReader(prefix+terminal)), "text/event-stream", func(_ string, _ []DeepSeekResponsesCall, value json.RawMessage) { snapshot = value })
				wire, err := io.ReadAll(wrapped)
				require.NoError(t, err)
				require.JSONEq(t, reasoning, string(snapshot))
				var events []gjson.Result
				forEachOpenAISSEFrame(string(wire), func(_ string, data []byte) { events = append(events, gjson.ParseBytes(data)) })
				require.Len(t, events, 3)
				require.Equal(t, "response.output_item.added", events[0].Get("type").String())
				require.Equal(t, "response.output_item.done", events[1].Get("type").String())
				require.JSONEq(t, reasoning, events[1].Get("item").Raw)
				require.Equal(t, "response."+terminalType, events[2].Get("type").String())
				require.True(t, strings.HasSuffix(string(wire), terminal))
				if prefix == added+done {
					require.Equal(t, prefix+terminal, string(wire))
				}
			})
		}
	}
}

func TestDeepSeekResponsesReasoningLifecycleKeepsStreamIndexes(t *testing.T) {
	const reasoning = `{"type":"reasoning","id":"r_index","content":[{"type":"reasoning_text","text":"raw"}],"summary":[]}`
	for _, knownIndex := range []bool{false, true} {
		prefix := deepSeekTestFrame(`{"type":"response.output_item.done","output_index":0,"item":` + deepSeekForwardCallOne + `}`)
		if knownIndex {
			prefix += deepSeekTestFrame(`{"type":"response.output_item.added","output_index":1,"item":{"type":"reasoning","id":"r_index","content":[],"summary":[]}}`)
		}
		wrapped := wrapDeepSeekResponsesBody(io.NopCloser(strings.NewReader(prefix+deepSeekTestFrame(`{"type":"response.completed","response":{"status":"completed","output":[`+reasoning+`]}}`))), "text/event-stream", nil)
		wire, err := io.ReadAll(wrapped)
		require.NoError(t, err)
		doneItems := newResponsesStreamOutputItems()
		forEachOpenAISSEFrame(string(wire), func(kind string, data []byte) {
			doneItems.Observe(data)
			if kind == "response.output_item.done" && gjson.GetBytes(data, "item.type").String() == "reasoning" {
				require.Equal(t, int64(1), gjson.GetBytes(data, "output_index").Int())
			}
			if kind == "response.completed" {
				normalized, _ := normalizeResponsesStreamingTerminalOutput(data, nil, doneItems, nil)
				require.Equal(t, "call_native_one", gjson.GetBytes(normalized, "response.output.0.call_id").String())
				require.Equal(t, "r_index", gjson.GetBytes(normalized, "response.output.1.id").String())
			}
		})
	}
}

func TestDeepSeekResponsesReasoningLifecycleSequenceNumbers(t *testing.T) {
	wire := deepSeekTestFrame(`{"type":"response.created","sequence_number":0,"response":{"id":"test"}}`) +
		deepSeekTestFrame(`{"type":"response.output_item.done","sequence_number":1,"output_index":0,"item":`+deepSeekForwardReasoning+`}`) +
		deepSeekTestFrame(`{"type":"response.output_text.delta","sequence_number":2,"output_index":1,"delta":"ok"}`) +
		deepSeekTestFrame(`{"type":"response.completed","sequence_number":3,"response":{"status":"completed","output":[`+deepSeekForwardReasoning+`]}}`)
	wrapped := wrapDeepSeekResponsesBody(io.NopCloser(strings.NewReader(wire)), "text/event-stream", nil)
	out, err := io.ReadAll(wrapped)
	require.NoError(t, err)
	var sequence int64
	forEachOpenAISSEFrame(string(out), func(_ string, data []byte) {
		require.Equal(t, sequence, gjson.GetBytes(data, "sequence_number").Int())
		sequence++
	})
	require.Equal(t, int64(5), sequence)
}

func TestDeepSeekResponsesReasoningLifecycleAllocatesDistinctIndexes(t *testing.T) {
	wire := deepSeekTestFrame(`{"type":"response.output_item.done","output_index":0,"item":`+deepSeekForwardCallOne+`}`) +
		deepSeekTestFrame(`{"type":"response.completed","response":{"status":"completed","output":[{"type":"reasoning","id":"first","content":[{"type":"reasoning_text","text":"first"}],"summary":[]},{"type":"reasoning","id":"second","content":[{"type":"reasoning_text","text":"second"}],"summary":[]}]}}`)
	for _, includeIDs := range []bool{true, false} {
		input := wire
		if !includeIDs {
			input = strings.ReplaceAll(strings.ReplaceAll(input, `,"id":"first"`, ""), `,"id":"second"`, "")
		}
		wrapped := wrapDeepSeekResponsesBody(io.NopCloser(strings.NewReader(input)), "text/event-stream", nil)
		out, err := io.ReadAll(wrapped)
		require.NoError(t, err)
		var indexes []int64
		forEachOpenAISSEFrame(string(out), func(kind string, data []byte) {
			if kind == "response.output_item.done" {
				indexes = append(indexes, gjson.GetBytes(data, "output_index").Int())
			}
		})
		require.Equal(t, []int64{0, 1, 2}, indexes)
	}
}
