package webdelegate

import (
	"bytes"
	"encoding/json"
	"strings"

	"github.com/tidwall/gjson"
)

// Convert server-hosted history into inert context for upstreams that reject
// hosted items even when their declarations have already been replaced.
func (r *Request) rewriteHistory() {
	if !bytes.Contains(r.Body, []byte("web_search_call")) && !bytes.Contains(r.Body, []byte("server_tool_")) &&
		!bytes.Contains(r.Body, []byte("web_search_tool_result")) && !bytes.Contains(r.Body, []byte("web_fetch_tool_result")) {
		return
	}
	path := "messages"
	if r.Protocol == Responses {
		path = "input"
	}
	var history []json.RawMessage
	changed := false
	gjson.GetBytes(r.Body, path).ForEach(func(_, item gjson.Result) bool {
		data := raw(item)
		if item.Get("type").String() == "web_search_call" {
			data = preserveCacheControl(item, encoded(map[string]string{"role": "assistant", "content": webHistoryText(item)}))
			changed = true
		}
		if item.Get("server_tool_calls").Exists() {
			var keep []json.RawMessage
			item.Get("server_tool_calls").ForEach(func(_, call gjson.Result) bool {
				if operation(call.Get("name").String()) == "" && operation(call.Get("function.name").String()) == "" {
					keep = append(keep, raw(call))
				}
				return true
			})
			if len(keep) != len(item.Get("server_tool_calls").Array()) {
				data = remove(data, "server_tool_calls")
				if len(keep) > 0 {
					data = set(data, "server_tool_calls", rawArray(keep))
				}
				changed = true
			}
		}
		if parts := item.Get("content"); parts.IsArray() {
			var content []json.RawMessage
			mapped := false
			parts.ForEach(func(_, part gjson.Result) bool {
				kind := part.Get("type").String()
				if kind == "web_search_tool_result" || kind == "web_fetch_tool_result" || kind == "server_tool_use" && operation(part.Get("name").String()) != "" {
					text := encoded(map[string]string{"type": "text", "text": webHistoryText(part)})
					content = append(content, preserveCacheControl(part, text))
					mapped = true
					return true
				}
				content = append(content, raw(part))
				return true
			})
			if mapped {
				changed = true
				data = set(data, "content", rawArray(content))
			}
		}
		history = append(history, data)
		return true
	})
	if changed {
		r.Body = set(r.Body, path, rawArray(history))
	}
}

func webHistoryText(item gjson.Result) string {
	for _, path := range []string{"action", "input", "content"} {
		if v := item.Get(path); v.Exists() {
			return "Previous web tool " + path + ": " + v.Raw
		}
	}
	return "Previous web tool: " + item.Get("status").String()
}

// PendingIDs returns the most recent client tool results only. A mixed
// assistant turn stores one batch under each companion call ID.
func (r *Request) PendingIDs() []string {
	if !bytes.Contains(r.Body, []byte("function_call_output")) && !bytes.Contains(r.Body, []byte("tool_result")) &&
		!bytes.Contains(r.Body, []byte("tool_call_id")) {
		return nil
	}
	path := "messages"
	if r.Protocol == Responses {
		path = "input"
	}
	var ids []string
	gjson.GetBytes(r.Body, path).ForEach(func(_, item gjson.Result) bool {
		switch r.Protocol {
		case Responses:
			if item.Get("type").Str == "function_call_output" {
				ids = append(ids, item.Get("call_id").String())
				return true
			}
			if item.Get("role").Str == "user" || item.Get("type").Str == "function_call" {
				ids = nil
			}
		case Messages:
			if item.Get("role").Str == "assistant" {
				ids = nil
				return true
			}
			item.Get("content").ForEach(func(_, part gjson.Result) bool {
				if part.Get("type").Str == "tool_result" {
					ids = append(ids, part.Get("tool_use_id").String())
				}
				return true
			})
		case Chat:
			if item.Get("role").Str == "tool" {
				ids = append(ids, item.Get("tool_call_id").String())
				return true
			}
			ids = nil
		}
		return true
	})
	return ids
}

func (r *Request) Restore(id string, steps []Executed) bool {
	if id == "" || len(steps) == 0 {
		return false
	}
	path := "messages"
	if r.Protocol == Responses {
		path = "input"
	}
	var calls, outputs []json.RawMessage
	for _, step := range steps {
		if _, ok := r.Tools[step.Call.Name]; !ok || step.Call.ID == "" || !gjson.ValidBytes(step.Call.Args) {
			return false
		}
		calls = append(calls, r.replayedCall(step.Call))
		outputs = append(outputs, toolOutput(r.Protocol, step))
	}
	items := gjson.GetBytes(r.Body, path).Array()
	assistant, output := -1, -1
	for i, item := range items {
		switch r.Protocol {
		case Responses:
			if item.Get("call_id").String() != id {
				continue
			}
			switch item.Get("type").String() {
			case "function_call":
				assistant = i
			case "function_call_output":
				output = i
			}
		case Messages:
			item.Get("content").ForEach(func(_, block gjson.Result) bool {
				if block.Get("type").Str == "tool_use" && block.Get("id").String() == id {
					assistant = i
				}
				if block.Get("type").Str == "tool_result" && block.Get("tool_use_id").String() == id {
					output = i
				}
				return true
			})
		case Chat:
			item.Get("tool_calls").ForEach(func(_, call gjson.Result) bool {
				if call.Get("id").String() == id {
					assistant = i
				}
				return true
			})
			if item.Get("role").Str == "tool" && item.Get("tool_call_id").String() == id {
				output = i
			}
		}
	}
	if output < 0 || assistant >= output {
		return false
	}
	if assistant < 0 {
		if r.Protocol != Responses || gjson.GetBytes(r.Body, "previous_response_id").String() == "" {
			return false
		}
		// A stored upstream response already contains the private calls.
	}
	var merged []json.RawMessage
	for i, item := range items {
		data := raw(item)
		if i == assistant {
			switch r.Protocol {
			case Responses:
				merged = append(merged, calls...)
			case Messages:
				data = addParts(data, "content", calls, false)
			case Chat:
				data = addParts(data, "tool_calls", calls, false)
			}
		}
		if i == output && r.Protocol == Messages {
			data = addParts(data, "content", outputs, true)
		}
		if i == output && r.Protocol != Messages {
			merged = append(merged, outputs...)
		}
		merged = append(merged, data)
	}
	r.Body = set(r.Body, path, rawArray(merged))
	return true
}

func addParts(obj json.RawMessage, path string, parts []json.RawMessage, prepend bool) json.RawMessage {
	var values []json.RawMessage
	if prepend {
		values = append(values, parts...)
	}
	gjson.GetBytes(obj, path).ForEach(func(_, v gjson.Result) bool { values = append(values, raw(v)); return true })
	if !prepend {
		values = append(values, parts...)
	}
	return set(obj, path, rawArray(values))
}

func (r *Request) replayedCall(call Call) json.RawMessage {
	switch r.Protocol {
	case Responses:
		return encoded(map[string]string{"type": "function_call", "call_id": call.ID, "name": call.Name, "arguments": string(call.Args)})
	case Messages:
		value := encoded(map[string]string{"type": "tool_use", "id": call.ID, "name": call.Name})
		return set(value, "input", call.Args)
	}
	value := encoded(map[string]string{"id": call.ID, "type": "function"})
	return set(value, "function", encoded(map[string]string{"name": call.Name, "arguments": strings.TrimSpace(string(call.Args))}))
}
