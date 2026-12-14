package webdelegate

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/tidwall/gjson"
)

type Call struct {
	ID   string          `json:"id"`
	Name string          `json:"name"`
	Args json.RawMessage `json:"args"`
}

type Source struct {
	URL     string `json:"url"`
	Title   string `json:"title,omitempty"`
	Snippet string `json:"snippet,omitempty"`
}

type Result struct {
	Text    string          `json:"content,omitempty"`
	Sources []Source        `json:"sources,omitempty"`
	Error   string          `json:"error,omitempty"`
	Native  json.RawMessage `json:"-"`
	Cause   error           `json:"-"`
}

type Executed struct {
	Call   Call   `json:"call"`
	Result Result `json:"result"`
}

// Turn retains the assistant output verbatim for private continuations. Only
// Visible is rendered to the caller, never the internal function envelopes.
type Turn struct {
	Calls      []Call
	External   []string
	Assistant  []json.RawMessage
	Visible    []json.RawMessage
	JSON       []byte
	ResponseID string
	Usage      json.RawMessage
	Failed     bool
}

func (r *Request) Decode(data []byte) (*Turn, error) {
	if !gjson.ValidBytes(data) {
		return nil, fmt.Errorf("invalid %s response", r.Protocol)
	}
	root := gjson.ParseBytes(data)
	t := &Turn{JSON: data, ResponseID: root.Get("id").String(), Usage: raw(root.Get("usage"))}
	if root.Get("error").IsObject() || root.Get("status").String() == "failed" || root.Get("status").String() == "incomplete" {
		t.Failed = true
	}
	switch r.Protocol {
	case Responses:
		root.Get("output").ForEach(func(_, item gjson.Result) bool {
			t.Assistant = append(t.Assistant, raw(item))
			if item.Get("type").String() == "function_call" && t.record(r, item, "call_id", "name", "arguments") {
				return true
			}
			t.Visible = append(t.Visible, raw(item))
			return true
		})
	case Messages:
		reason := root.Get("stop_reason").String()
		t.Failed = t.Failed || reason == "max_tokens" || reason == "refusal"
		root.Get("content").ForEach(func(_, item gjson.Result) bool {
			t.Assistant = append(t.Assistant, raw(item))
			if item.Get("type").String() == "tool_use" && t.record(r, item, "id", "name", "input") {
				return true
			}
			t.Visible = append(t.Visible, raw(item))
			return true
		})
	case Chat:
		msg := root.Get("choices.0.message")
		reason := root.Get("choices.0.finish_reason").String()
		t.Failed = t.Failed || reason == "length" || reason == "content_filter"
		t.Assistant = []json.RawMessage{raw(msg)}
		msg.Get("tool_calls").ForEach(func(_, item gjson.Result) bool {
			if !t.record(r, item, "id", "function.name", "function.arguments") {
				t.Visible = append(t.Visible, raw(item))
			}
			return true
		})
	}
	return t, nil
}

func (t *Turn) record(r *Request, item gjson.Result, idField, nameField, argField string) bool {
	name, id := item.Get(nameField).String(), item.Get(idField).String()
	if _, ok := r.Tools[name]; !ok {
		t.External = append(t.External, id)
		return false
	}
	args := item.Get(argField)
	payload := raw(args)
	if args.Type == gjson.String {
		payload = json.RawMessage(args.Str)
	}
	if !gjson.ValidBytes(payload) || !gjson.ParseBytes(payload).IsObject() {
		payload = json.RawMessage("{}")
	}
	t.Calls = append(t.Calls, Call{ID: id, Name: name, Args: payload})
	return true
}

func (t *Turn) Mixed() bool { return len(t.Calls) > 0 && len(t.External) > 0 }

func (r *Request) acceptResults(t *Turn, executed []Executed) []json.RawMessage {
	var visible []json.RawMessage
	for _, step := range executed {
		tool := r.Tools[step.Call.Name]
		result := step.Result
		hash := sha256.Sum256([]byte(t.ResponseID + "\x00" + step.Call.ID))
		switch r.Protocol {
		case Responses:
			status := "completed"
			if result.Error != "" {
				status = "failed"
			}
			sourceList := make([]map[string]string, 0, len(result.Sources))
			for _, source := range result.Sources {
				sourceList = append(sourceList, map[string]string{"type": "url", "url": source.URL})
			}
			action := encoded(struct {
				Type    string              `json:"type"`
				Query   string              `json:"query"`
				Sources []map[string]string `json:"sources"`
			}{Search, gjson.GetBytes(step.Call.Args, "query").String(), sourceList})
			if tool.Operation == Fetch {
				action = encoded(map[string]string{"type": "open_page", "url": gjson.GetBytes(step.Call.Args, "url").String()})
			}
			visible = append(visible, encoded(struct {
				Type   string          `json:"type"`
				ID     string          `json:"id"`
				Status string          `json:"status"`
				Action json.RawMessage `json:"action"`
			}{"web_search_call", fmt.Sprintf("ws_%x", hash[:12]), status, action}))
		case Messages:
			id := fmt.Sprintf("srvtoolu_%x", hash[:12])
			use := encoded(struct {
				Type  string          `json:"type"`
				ID    string          `json:"id"`
				Name  string          `json:"name"`
				Input json.RawMessage `json:"input"`
			}{"server_tool_use", id, tool.ClientName, step.Call.Args})
			var sources []json.RawMessage
			for _, src := range result.Sources {
				sources = append(sources, encoded(map[string]string{"type": "web_search_result", "url": src.URL, "title": src.Title}))
			}
			content := json.RawMessage(rawArray(sources))
			if tool.Operation == Fetch {
				document := encoded(struct {
					Type   string            `json:"type"`
					Source map[string]string `json:"source"`
				}{"document", map[string]string{"type": "text", "media_type": "text/plain", "data": result.Text}})
				content = encoded(struct {
					Type    string          `json:"type"`
					URL     string          `json:"url"`
					Content json.RawMessage `json:"content"`
				}{"web_fetch", gjson.GetBytes(step.Call.Args, "url").String(), document})
			}
			kind := "web_" + tool.Operation + "_tool_result"
			if result.Error != "" {
				content = encoded(map[string]string{"type": kind + "_error", "error_code": "unavailable"})
			}
			out := encoded(struct {
				Type    string          `json:"type"`
				ID      string          `json:"tool_use_id"`
				Content json.RawMessage `json:"content"`
			}{kind, id, content})
			visible = append(visible, use, out)
		}
	}
	return visible
}

// Extend the original request, not a provider-rewritten copy. This preserves
// reasoning/signatures, all input item bytes, tool order and client call IDs.
func (r *Request) Continue(t *Turn, steps []Executed, stop bool) {
	var results []json.RawMessage
	for _, step := range steps {
		results = append(results, toolOutput(r.Protocol, step))
	}
	switch r.Protocol {
	case Responses:
		input := gjson.GetBytes(r.Body, "input")
		if input.Type == gjson.String {
			r.Body = set(r.Body, "input", rawArray([]json.RawMessage{encoded(map[string]string{"role": "user", "content": input.Str})}))
		}
		r.appendArray("input", append(t.Assistant, results...))
	case Messages:
		r.appendArray("messages", []json.RawMessage{message("assistant", t.Assistant), message("user", results)})
	case Chat:
		r.appendArray("messages", append(t.Assistant, results...))
	}
	if r.allowedPath != "" {
		if gjson.GetBytes(r.Body, r.allowedPath+".mode").Str == "required" {
			r.Body = set(r.Body, r.allowedPath+".mode", []byte(`"auto"`))
		}
	}
	if r.allowedPath == "" && (r.Forced || gjson.ParseBytes(r.OriginalChoice).Str == "required" || gjson.GetBytes(r.OriginalChoice, "type").Str == "any") {
		r.Body = remove(r.Body, "tool_choice")
		r.allowed = nil
	}
	r.Forced = false
	if !stop {
		return
	}
	remaining := func(path string) []json.RawMessage {
		var keep []json.RawMessage
		gjson.GetBytes(r.Body, path).ForEach(func(_, decl gjson.Result) bool {
			name := decl.Get("name").Str
			if r.Protocol == Chat {
				name = decl.Get("function.name").Str
			}
			if _, internal := r.Tools[name]; !internal {
				keep = append(keep, raw(decl))
			}
			return true
		})
		return keep
	}
	keep := remaining("tools")
	if len(keep) == 0 {
		r.Body = remove(remove(remove(r.Body, "tools"), "parallel_tool_calls"), "tool_choice")
		return
	}
	r.Body = set(r.Body, "tools", rawArray(keep))
	if r.allowedPath != "" {
		path := r.allowedPath + ".tools"
		allowed := remaining(path)
		if len(allowed) == 0 {
			r.Body = set(r.Body, "tool_choice", []byte(`"none"`))
			return
		}
		r.Body = set(r.Body, path, rawArray(allowed))
	}
}

func (r *Request) appendArray(path string, items []json.RawMessage) {
	current := gjson.GetBytes(r.Body, path)
	tail := rawArray(items)
	if !current.IsArray() || len(current.Raw) <= 2 || strings.TrimSpace(current.Raw[1:len(current.Raw)-1]) == "" {
		r.Body = set(r.Body, path, tail)
		return
	}
	combined := make([]byte, 0, len(current.Raw)+len(tail))
	combined = append(combined, current.Raw[:len(current.Raw)-1]...)
	combined = append(combined, ',')
	combined = append(combined, tail[1:]...)
	r.Body = set(r.Body, path, combined)
}

func message(role string, content []json.RawMessage) json.RawMessage {
	return json.RawMessage(fmt.Sprintf(`{"role":"%s","content":%s}`, role, rawArray(content)))
}

func toolOutput(p Protocol, step Executed) json.RawMessage {
	id, content := step.Call.ID, string(encoded(step.Result))
	switch p {
	case Messages:
		obj := encoded(map[string]string{"type": "tool_result", "tool_use_id": id, "content": content})
		if step.Result.Error != "" {
			return set(obj, "is_error", []byte("true"))
		}
		return obj
	case Responses:
		return encoded(map[string]string{"type": "function_call_output", "call_id": id, "output": content})
	}
	return encoded(map[string]string{"role": "tool", "tool_call_id": id, "content": content})
}
