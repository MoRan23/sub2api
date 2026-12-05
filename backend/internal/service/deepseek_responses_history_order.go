package service

import "github.com/tidwall/gjson"

// Some clients append a late reasoning done event after the tool calls. Move
// that item ahead of its calls only when replay identifies the entire batch.
func orderDeepSeekResponsesLateReasoning(items []deepSeekResponsesHistoryItem, replay map[DeepSeekResponsesCall]DeepSeekResponsesReplay) ([]deepSeekResponsesHistoryItem, bool) {
	ordered := items
	changed := false
	if len(replay) == 0 {
		return ordered, false
	}
	for i, item := range items {
		if item.kind != "reasoning" || i == 0 || items[i-1].call.CallID == "" || items[i-1].kind == items[i-1].call.OutputType {
			continue
		}
		id := gjson.GetBytes(item.raw, "id").String()
		if id == "" {
			continue
		}
		start := i
		batch := replay[items[i-1].call].BatchID
		valid := batch != ""
		for start > 0 && items[start-1].call.CallID != "" && items[start-1].kind != items[start-1].call.OutputType {
			cached := replay[items[start-1].call]
			if cached.BatchID != batch || gjson.GetBytes(cached.Reasoning, "id").String() != id {
				valid = false
				break
			}
			start--
		}
		if !valid {
			continue
		}
		if !changed {
			ordered = append([]deepSeekResponsesHistoryItem(nil), items...)
			changed = true
		}
		copy(ordered[start+1:i+1], items[start:i])
		ordered[start] = item
	}
	return ordered, changed
}
