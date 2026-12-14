package webdelegate

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/tidwall/gjson"
)

// Session spans the hidden model rounds of one HTTP request. Events are
// forwarded as they arrive, except for private tools and the terminal envelope.
type Session struct {
	Request    *Request
	Emit       func([]byte) error
	history    []json.RawMessage
	sources    []Source
	usage      json.RawMessage
	responseID string
	sequence   int
	nextIndex  int
	started    bool
	chatText   strings.Builder
}

// PublicResponseID follows the id sent in response.created for streamed
// continuations, even when later model turns use distinct upstream IDs.
func (s *Session) PublicResponseID(turn *Turn) string {
	if s.responseID != "" {
		return s.responseID
	}
	return turn.ResponseID
}

func (s *Session) emit(kind string, data []byte) error {
	if s.Request.Protocol == Responses {
		data = set(data, "sequence_number", []byte(strconv.Itoa(s.sequence)))
		s.sequence++
		if s.responseID != "" && gjson.GetBytes(data, "response_id").Exists() {
			data = set(data, "response_id", encoded(s.responseID))
		}
	}
	frame := make([]byte, 0, len(data)+len(kind)+17)
	if kind != "" {
		frame = append(frame, "event: "...)
		frame = append(frame, kind...)
		frame = append(frame, '\n')
	}
	frame = append(frame, "data: "...)
	frame = append(frame, data...)
	frame = append(frame, '\n', '\n')
	return s.Emit(frame)
}

func (s *Session) Ping() error {
	if s.Request.Protocol == Messages {
		return s.emit("ping", []byte(`{"type":"ping"}`))
	}
	return s.Emit([]byte(": keep-alive\n\n"))
}

func (s *Session) Fail(message string) error {
	errBody := encoded(map[string]string{"type": "web_tool_error", "message": message})
	if s.Request.Protocol == Chat {
		if err := s.emit("", set([]byte("{}"), "error", errBody)); err != nil {
			return err
		}
		return s.emit("", []byte("[DONE]"))
	}
	if s.Request.Protocol == Responses {
		return s.emit("error", encoded(map[string]string{"type": "error", "code": "web_tool_error", "message": message}))
	}
	return s.emit("error", set([]byte(`{"type":"error"}`), "error", errBody))
}

// All usage reported to the caller describes primary model rounds only.
// Delegated provider charges are recorded separately by the gateway.
func sumUsage(previous, current json.RawMessage) json.RawMessage {
	if len(previous) == 0 {
		return current
	}
	if len(current) == 0 {
		return previous
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(previous, &fields) != nil || fields == nil {
		return current
	}
	gjson.ParseBytes(current).ForEach(func(k, v gjson.Result) bool {
		old := fields[k.Str]
		if v.IsObject() {
			fields[k.Str] = sumUsage(old, raw(v))
			return true
		}
		if v.Type == gjson.Number && gjson.ParseBytes(old).Type == gjson.Number {
			fields[k.Str] = json.RawMessage(strconv.FormatInt(gjson.ParseBytes(old).Int()+v.Int(), 10))
			return true
		}
		fields[k.Str] = raw(v)
		return true
	})
	return encoded(fields)
}

func (s *Session) publicResponse(body []byte) []byte {
	if gjson.GetBytes(body, "tools").Exists() {
		if len(s.Request.OriginalTools) > 0 {
			body = set(body, "tools", s.Request.OriginalTools)
		}
		if len(s.Request.OriginalTools) == 0 {
			body = remove(body, "tools")
		}
	}
	if gjson.GetBytes(body, "tool_choice").Exists() {
		if len(s.Request.OriginalChoice) > 0 {
			body = set(body, "tool_choice", s.Request.OriginalChoice)
		}
		if len(s.Request.OriginalChoice) == 0 {
			body = remove(body, "tool_choice")
		}
	}
	if s.responseID != "" && gjson.GetBytes(body, "id").Exists() {
		body = set(body, "id", encoded(s.responseID))
	}
	return body
}

// Advance records an intermediate turn or finalizes the public response. The
// caller executes only calls returned by Decode, never anything from history.
func (s *Session) Advance(t *Turn, steps []Executed, last bool) ([]byte, error) {
	s.usage = sumUsage(s.usage, t.Usage)
	if s.Request.Protocol != Chat {
		s.history = append(s.history, t.Visible...)
	}
	if s.Request.Protocol == Chat && s.Emit == nil {
		s.chatText.WriteString(gjson.GetBytes(t.JSON, "choices.0.message.content").Str)
	}
	for _, step := range steps {
		s.sources = append(s.sources, step.Result.Sources...)
	}
	activity := s.Request.acceptResults(t, steps)
	s.history = append(s.history, activity...)
	if s.Emit != nil {
		for _, item := range activity {
			if err := s.activity(item); err != nil {
				return nil, err
			}
		}
	}
	if !last {
		return nil, nil
	}
	body := t.JSON
	switch s.Request.Protocol {
	case Responses:
		body = s.publicResponse(body)
		body = set(body, "output", rawArray(s.history))
	case Messages:
		body = set(body, "content", rawArray(s.history))
		if s.responseID != "" {
			body = set(body, "id", encoded(s.responseID))
		}
	case Chat:
		if s.chatText.Len() > 0 {
			body = set(body, "choices.0.message.content", encoded(s.chatText.String()))
		}
		if len(t.Calls) > 0 {
			body = remove(body, "choices.0.message.tool_calls")
			if len(t.Visible) > 0 {
				body = set(body, "choices.0.message.tool_calls", rawArray(t.Visible))
			}
		}
		if len(s.sources) > 0 {
			body = set(body, "citations", s.citations())
		}
	}
	if len(s.usage) > 0 {
		body = set(body, "usage", s.usage)
	}
	return body, nil
}

func (s *Session) citations() []byte {
	seen := make(map[string]bool)
	urls := make([]string, 0, len(s.sources))
	for _, src := range s.sources {
		if src.URL != "" && !seen[src.URL] {
			urls = append(urls, src.URL)
			seen[src.URL] = true
		}
	}
	return encoded(urls)
}

func (s *Session) activity(item json.RawMessage) error {
	idx := s.nextIndex
	s.nextIndex++
	if s.Request.Protocol == Messages {
		start := []byte(fmt.Sprintf(`{"type":"content_block_start","index":%d}`, idx))
		if err := s.emit("content_block_start", set(start, "content_block", item)); err != nil {
			return err
		}
		return s.emit("content_block_stop", []byte(fmt.Sprintf(`{"type":"content_block_stop","index":%d}`, idx)))
	}
	for _, event := range []string{"response.output_item.added", "response.web_search_call.in_progress", "response.web_search_call.searching", "response.web_search_call.completed", "response.output_item.done"} {
		frame := []byte(fmt.Sprintf(`{"type":%q,"output_index":%d}`, event, idx))
		switch event {
		case "response.output_item.added":
			frame = set(frame, "item", set(item, "status", []byte(`"in_progress"`)))
		case "response.output_item.done":
			frame = set(frame, "item", item)
		default:
			if gjson.GetBytes(item, "status").Str == "failed" {
				continue
			}
			frame = set(frame, "item_id", encoded(gjson.GetBytes(item, "id").String()))
		}
		if err := s.emit(event, frame); err != nil {
			return err
		}
	}
	return nil
}

// SplitEvent accepts both LF and CRLF streams, including multi-line data.
func SplitEvent(frame []byte) (string, []byte) {
	var event string
	var data []byte
	multiline := false
	for len(frame) > 0 {
		line, rest, _ := bytes.Cut(frame, []byte("\n"))
		frame = rest
		line = bytes.TrimSuffix(line, []byte("\r"))
		if payload, ok := bytes.CutPrefix(line, []byte("event:")); ok {
			event = strings.TrimSpace(string(payload))
		}
		if payload, ok := bytes.CutPrefix(line, []byte("data:")); ok {
			payload = bytes.TrimPrefix(payload, []byte(" "))
			if data != nil {
				if !multiline {
					data = bytes.Clone(data)
					multiline = true
				}
				data = append(append(data, '\n'), payload...)
				continue
			}
			data = payload
		}
	}
	return event, data
}
