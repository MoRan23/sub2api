package apicompat

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestAnthropicToResponsesPreserveReasoningText(t *testing.T) {
	for _, signature := range []string{"", "provider-ciphertext"} {
		t.Run(signature, func(t *testing.T) {
			blocks, err := json.Marshal([]AnthropicContentBlock{
				{Type: "thinking", Thinking: "  client reasoning  ", Signature: signature},
				{Type: "text", Text: "answer"},
				{Type: "tool_use", ID: "fc_call_unchanged", Name: "first", Input: json.RawMessage(`{}`)},
			})
			require.NoError(t, err)
			req := &AnthropicRequest{Model: "deepseek-flash", Messages: []AnthropicMessage{{Role: "assistant", Content: blocks}}}
			out, paths, err := AnthropicToResponsesWithOptionsAndPathMapping(req, AnthropicToResponsesOptions{PreserveReasoningText: true})
			require.NoError(t, err)
			require.Equal(t, "  client reasoning  ", gjson.GetBytes(out.Input, "0.content.0.text").String())
			require.Equal(t, signature, gjson.GetBytes(out.Input, "0.encrypted_content").String())
			require.Equal(t, "fc_call_unchanged", gjson.GetBytes(out.Input, "2.call_id").String())
			require.Equal(t, "input.1.content.0.text", paths["messages.0.content.1.text"])
			ordinary, err := AnthropicToResponses(req)
			require.NoError(t, err)
			require.NotContains(t, string(ordinary.Input), "client reasoning")
		})
	}
}

func TestResponsesToAnthropicProviderReplayLateReasoningDone(t *testing.T) {
	for _, tc := range []struct {
		name, delta, final string
		late, pendingTool  bool
		noSignature        bool
		signatureAtStart   bool
	}{
		{name: "reasoning done after tool done", delta: "raw ", final: "raw reasoning", late: true},
		{name: "reasoning done while tool open", delta: "raw ", final: "raw reasoning", late: true, pendingTool: true},
		{name: "divergent unicode final", delta: "a", final: "你好"},
		{name: "complete delta without new signature", delta: "raw reasoning", final: "raw reasoning", late: true, noSignature: true},
		{name: "complete delta with existing signature", delta: "raw reasoning", final: "raw reasoning", late: true, signatureAtStart: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := NewResponsesEventToAnthropicState()
			state.PreserveProviderReplay = true
			item := ResponsesOutput{Type: "reasoning", Content: []ResponsesContentPart{{Type: "reasoning_text", Text: tc.final}}, EncryptedContent: "late-ciphertext"}
			if tc.noSignature {
				item.EncryptedContent = ""
			}
			tool := ResponsesOutput{Type: "function_call", CallID: "fc_call_original", Name: "first", Arguments: `{"value":1}`}
			response := ResponsesResponse{ID: "late", Status: "completed", Output: []ResponsesOutput{item, tool}}
			var events []AnthropicStreamEvent
			convert := func(event ResponsesStreamEvent) []AnthropicStreamEvent {
				converted := ResponsesEventToAnthropicEvents(&event, state)
				events = append(events, converted...)
				return converted
			}
			convert(ResponsesStreamEvent{Type: "response.created", Response: &response})
			added := ResponsesOutput{Type: "reasoning"}
			if tc.signatureAtStart {
				added.EncryptedContent = item.EncryptedContent
			}
			convert(ResponsesStreamEvent{Type: "response.output_item.added", OutputIndex: 0, Item: &added})
			convert(ResponsesStreamEvent{Type: "response.reasoning_text.delta", OutputIndex: 0, Delta: tc.delta})
			if tc.late {
				typeName := "response.output_item.done"
				if tc.pendingTool {
					typeName = "response.output_item.added"
				}
				convert(ResponsesStreamEvent{Type: typeName, OutputIndex: 1, Item: &tool})
			}
			late := convert(ResponsesStreamEvent{Type: "response.output_item.done", OutputIndex: 0, Item: &item})
			if tc.noSignature || tc.signatureAtStart {
				require.Empty(t, late, "complete reasoning without a new signature must not be repeated")
			}
			if tc.pendingTool {
				require.Empty(t, late, "a late reasoning item must leave the tool block open")
				require.True(t, state.ContentBlockOpen)
				require.Equal(t, "tool_use", state.CurrentBlockType)
				convert(ResponsesStreamEvent{Type: "response.function_call_arguments.delta", OutputIndex: 1, Delta: tool.Arguments})
				convert(ResponsesStreamEvent{Type: "response.function_call_arguments.done", OutputIndex: 1, Arguments: tool.Arguments})
			}
			if !tc.late {
				convert(ResponsesStreamEvent{Type: "response.output_item.done", OutputIndex: 1, Item: &tool})
			}
			convert(ResponsesStreamEvent{Type: "response.completed", Response: &response})

			open := -1
			var blocks []AnthropicContentBlock
			arguments := make(map[int]string)
			for _, event := range events {
				switch event.Type {
				case "content_block_start":
					require.Equal(t, -1, open)
					require.Equal(t, len(blocks), *event.Index)
					open = *event.Index
					blocks = append(blocks, *event.ContentBlock)
				case "content_block_delta":
					require.Equal(t, open, *event.Index, "delta targeted a closed content block")
					switch event.Delta.Type {
					case "thinking_delta":
						require.Equal(t, "thinking", blocks[open].Type)
						blocks[open].Thinking += event.Delta.Thinking
					case "signature_delta":
						require.Equal(t, "thinking", blocks[open].Type)
						blocks[open].Signature += event.Delta.Signature
					case "input_json_delta":
						require.Equal(t, "tool_use", blocks[open].Type)
						arguments[open] += event.Delta.PartialJSON
					}
				case "content_block_stop":
					require.Equal(t, open, *event.Index)
					open = -1
				}
			}
			require.Equal(t, -1, open)
			completeThinking, toolCount, thinkingCount := 0, 0, 0
			for index := range blocks {
				if blocks[index].Type == "thinking" {
					thinkingCount++
					if blocks[index].Signature == item.EncryptedContent && blocks[index].Thinking == tc.final {
						completeThinking++
					}
				}
				if blocks[index].Type == "tool_use" {
					require.Equal(t, "fc_call_original", blocks[index].ID)
					require.JSONEq(t, tool.Arguments, arguments[index])
					blocks[index].Input = json.RawMessage(arguments[index])
					toolCount++
				}
			}
			require.Equal(t, 1, completeThinking)
			require.Equal(t, 1, toolCount)
			if tc.noSignature || tc.signatureAtStart {
				require.Equal(t, 1, thinkingCount)
			}
			content, err := json.Marshal(blocks)
			require.NoError(t, err)
			replayed, err := AnthropicToResponsesWithOptions(&AnthropicRequest{Model: "deepseek-flash", Messages: []AnthropicMessage{{Role: "assistant", Content: content}}}, AnthropicToResponsesOptions{PreserveReasoningText: true})
			require.NoError(t, err)
			thinkingIndex := thinkingCount - 1
			require.Equal(t, tc.final, gjson.ParseBytes(replayed.Input).Array()[thinkingIndex].Get("content.0.text").String())
			require.Equal(t, "fc_call_original", gjson.GetBytes(replayed.Input, `#(type=="function_call").call_id`).String())
		})
	}
}

func TestResponsesToAnthropicPreserveProviderReplay(t *testing.T) {
	var response ResponsesResponse
	require.NoError(t, json.Unmarshal([]byte(`{"id":"ds","status":"completed","output":[{"type":"reasoning","content":[{"type":"reasoning_text","text":"raw reasoning"}],"summary":[{"type":"summary_text","text":"summary"}],"encrypted_content":"ciphertext"},{"type":"function_call","call_id":"fc_call_unchanged","name":"first","arguments":"{}"}]}`), &response))
	ordinary := ResponsesToAnthropic(&response, "model")
	require.Equal(t, "summary", ordinary.Content[0].Thinking)
	require.Equal(t, "call_unchanged", ordinary.Content[1].ID)
	preserved := ResponsesToAnthropic(&response, "model", true)
	require.Equal(t, "raw reasoning", preserved.Content[0].Thinking)
	require.Equal(t, "ciphertext", preserved.Content[0].Signature)
	require.Equal(t, "fc_call_unchanged", preserved.Content[1].ID)

	for _, delta := range []bool{false, true} {
		state := NewResponsesEventToAnthropicState()
		state.PreserveProviderReplay = true
		var events []AnthropicStreamEvent
		if delta {
			events = append(events, ResponsesEventToAnthropicEvents(&ResponsesStreamEvent{Type: "response.created", Response: &response}, state)...)
			events = append(events, ResponsesEventToAnthropicEvents(&ResponsesStreamEvent{Type: "response.output_item.added", OutputIndex: 0, Item: &response.Output[0]}, state)...)
			events = append(events, ResponsesEventToAnthropicEvents(&ResponsesStreamEvent{Type: "response.reasoning_summary_text.delta", OutputIndex: 0, Delta: "summary"}, state)...)
			events = append(events, ResponsesEventToAnthropicEvents(&ResponsesStreamEvent{Type: "response.reasoning_text.delta", OutputIndex: 0, Delta: "raw "}, state)...)
			events = append(events, ResponsesEventToAnthropicEvents(&ResponsesStreamEvent{Type: "response.output_item.done", OutputIndex: 0, Item: &response.Output[0]}, state)...)
		}
		events = append(events, ResponsesEventToAnthropicEvents(&ResponsesStreamEvent{Type: "response.completed", Response: &response}, state)...)
		var thinking strings.Builder
		toolID := ""
		for _, event := range events {
			if event.Delta != nil && event.Delta.Type == "thinking_delta" {
				thinking.WriteString(event.Delta.Thinking)
			}
			if event.ContentBlock != nil && event.ContentBlock.Type == "tool_use" {
				toolID = event.ContentBlock.ID
			}
		}
		require.Equal(t, "raw reasoning", thinking.String())
		require.Equal(t, "fc_call_unchanged", toolID)
		require.Equal(t, "message_start", events[0].Type)
		require.Equal(t, "message_stop", events[len(events)-1].Type)
	}
}
