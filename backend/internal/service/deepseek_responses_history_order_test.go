package service

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestDeepSeekResponsesHistoryOrdersLateReasoning(t *testing.T) {
	const cached = `{"type":"reasoning","id":"r1","content":[{"type":"reasoning_text","text":"cached"}],"summary":[],"signature":"cached-signature"}`
	const client = `{"type":"reasoning","id":"r1","content":[{"type":"reasoning_text","text":"client text","signature":"part"}],"summary":[],"signature":"client-signature","future":{"n":9007199254740993}}`
	replay := map[DeepSeekResponsesCall]DeepSeekResponsesReplay{
		{OutputType: "function_call_output", CallID: "a"}:    {BatchID: "batch", Reasoning: json.RawMessage(cached)},
		{OutputType: "custom_tool_call_output", CallID: "b"}: {BatchID: "batch", Reasoning: json.RawMessage(cached)},
	}
	for _, test := range []struct {
		name  string
		calls string
		kinds []string
	}{
		{"single call", `{"type":"function_call","call_id":"a","arguments":"{}"}`, []string{"reasoning", "function_call", "function_call_output"}},
		{"parallel calls", `{"type":"function_call","call_id":"a","arguments":"{}"},{"type":"custom_tool_call","call_id":"b","input":"keep"}`, []string{"reasoning", "function_call", "custom_tool_call", "function_call_output"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			body := []byte(`{"input":[` + test.calls + `,` + client + `,{"type":"function_call_output","call_id":"a","output":"ok"}]}`)
			out, err := prepareDeepSeekResponsesHistory(body, replay)
			require.NoError(t, err)
			require.Equal(t, test.kinds, deepSeekTestKinds(out))
			require.Equal(t, client, gjson.GetBytes(out, "input.0").Raw)
			require.Equal(t, "a", gjson.GetBytes(out, "input.1.call_id").String())
			require.Equal(t, "{}", gjson.GetBytes(out, "input.1.arguments").String())
			if test.name == "parallel calls" {
				require.Equal(t, "b", gjson.GetBytes(out, "input.2.call_id").String())
				require.Equal(t, "keep", gjson.GetBytes(out, "input.2.input").String())
			}
		})
	}
}

func TestDeepSeekResponsesHistoryLateReasoningRespectsBoundaries(t *testing.T) {
	const cached = `{"type":"reasoning","id":"r1","content":[{"type":"reasoning_text","text":"cached"}],"summary":[]}`
	const client = `{"type":"reasoning","id":"r1","content":[{"type":"reasoning_text","text":"client"}],"summary":[]}`
	for _, test := range []struct {
		name     string
		middle   string
		batchB   string
		cachedB  string
		clientID string
	}{
		{name: "user message", middle: `{"role":"user","content":"next"},`, clientID: "r1"},
		{name: "developer message", middle: `{"type":"message","role":"developer","content":"next"},`, clientID: "r1"},
		{name: "tool result", middle: `{"type":"function_call_output","call_id":"a","output":"ok"},`, clientID: "r1"},
		{name: "different client reasoning ID", clientID: "other"},
		{name: "missing client reasoning ID"},
		{name: "different batch", middle: `{"type":"custom_tool_call","call_id":"b"},`, batchB: "other", cachedB: cached, clientID: "r1"},
		{name: "different cached reasoning ID", middle: `{"type":"custom_tool_call","call_id":"b"},`, batchB: "batch", cachedB: strings.ReplaceAll(cached, `"r1"`, `"other"`), clientID: "r1"},
		{name: "missing call cache", middle: `{"type":"custom_tool_call","call_id":"b"},`, clientID: "r1"},
	} {
		t.Run(test.name, func(t *testing.T) {
			replay := map[DeepSeekResponsesCall]DeepSeekResponsesReplay{
				{OutputType: "function_call_output", CallID: "a"}: {BatchID: "batch", Reasoning: json.RawMessage(cached)},
			}
			if test.batchB != "" {
				replay[DeepSeekResponsesCall{OutputType: "custom_tool_call_output", CallID: "b"}] = DeepSeekResponsesReplay{BatchID: test.batchB, Reasoning: json.RawMessage(test.cachedB)}
			}
			late := strings.ReplaceAll(client, `"r1"`, `"`+test.clientID+`"`)
			body := []byte(`{"input":[{"type":"function_call","call_id":"a"},` + test.middle + late + `]}`)
			out, err := prepareDeepSeekResponsesHistory(body, replay)
			require.NoError(t, err)
			items := gjson.GetBytes(out, "input").Array()
			require.Equal(t, late, items[len(items)-1].Raw, "the client's late reasoning must remain after the boundary")
			require.Equal(t, "a", gjson.GetBytes(out, "input.1.call_id").String())
		})
	}
}

func TestDeepSeekResponsesHistoryLateReasoningAlreadyOrdered(t *testing.T) {
	const reasoning = `{"type":"reasoning","id":"r1","content":[{"type":"reasoning_text","text":"client"}],"summary":[]}`
	call := DeepSeekResponsesCall{OutputType: "function_call_output", CallID: "a"}
	replay := map[DeepSeekResponsesCall]DeepSeekResponsesReplay{call: {BatchID: "batch", Reasoning: json.RawMessage(reasoning)}}
	body := []byte(`{"input":[` + reasoning + `,{"type":"function_call","call_id":"a"},{"type":"function_call_output","call_id":"a","output":"ok"}]}`)
	out, err := prepareDeepSeekResponsesHistory(body, replay)
	require.NoError(t, err)
	require.Equal(t, body, out)
	require.Equal(t, &body[0], &out[0])
	items := []deepSeekResponsesHistoryItem{
		{kind: "reasoning", raw: json.RawMessage(reasoning)},
		{kind: "function_call", call: call},
		{kind: "function_call_output", call: call},
	}
	require.Zero(t, testing.AllocsPerRun(20, func() {
		orderDeepSeekResponsesLateReasoning(items, replay)
	}))
}
