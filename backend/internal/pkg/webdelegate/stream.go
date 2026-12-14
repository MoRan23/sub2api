package webdelegate

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/tidwall/gjson"
)

const MaxBufferedBytes = 32 << 20

type streamBlock struct {
	index     int
	item      json.RawMessage
	hidden    bool
	args      strings.Builder
	text      strings.Builder
	signature strings.Builder
	reasoning strings.Builder
	summary   strings.Builder
}

// Stream owns just one upstream response. Text is streamed immediately;
// reconstructed assistant blocks are used only if another round is needed.
type Stream struct {
	session          *Session
	blocks           map[int]*streamBlock
	remaining        []byte
	terminal         json.RawMessage
	opening          json.RawMessage
	usage            json.RawMessage
	chatContent      strings.Builder
	chatReasoning    strings.Builder
	chatReasoningKey string
	chatFinish       json.RawMessage
	done             bool
	upstreamFailed   bool
	buffered         int
}

func (s *Session) NewStream() *Stream {
	return &Stream{session: s, blocks: make(map[int]*streamBlock)}
}

func (s *Stream) block(index int) *streamBlock {
	if b, ok := s.blocks[index]; ok {
		return b
	}
	b := &streamBlock{index: -1}
	s.blocks[index] = b
	return b
}

func (s *Stream) blockIndex(b *streamBlock) []byte {
	if b.index < 0 {
		b.index = s.session.nextIndex
		s.session.nextIndex++
	}
	return []byte(strconv.Itoa(b.index))
}

func (s *Stream) consumeFrame(frame []byte) error {
	event, data := SplitEvent(frame)
	if len(data) == 0 {
		if bytes.HasPrefix(frame, []byte(":")) {
			return s.session.Ping()
		}
		return nil
	}
	if bytes.Equal(data, []byte("[DONE]")) {
		s.done = true
		return nil
	}
	if !gjson.ValidBytes(data) {
		return errors.New("malformed upstream web tool stream")
	}
	root := gjson.ParseBytes(data)
	if typ := root.Get("type").Str; typ != "" {
		event = typ
	}
	if event == "error" || event == "response.failed" || root.Get("error").IsObject() {
		s.upstreamFailed = true
		// The handler emits one terminal error. Do not expose private
		// function arguments from a provider's diagnostic response.
		return nil
	}
	switch s.session.Request.Protocol {
	case Responses:
		return s.responseEvent(event, data, root)
	case Messages:
		return s.messageEvent(event, data, root)
	}
	return s.chatEvent(data, root)
}

// Retain only incomplete frames. Resume scanning at the last possible
// delimiter instead of copying or rescanning an entire partial item per chunk.
func (s *Stream) Write(data []byte) error {
	offset := 0
	owned := len(s.remaining) > 0
	if owned {
		offset = max(0, len(s.remaining)-2)
		data = append(s.remaining, data...)
		s.remaining = nil
	}
	for offset < len(data) {
		distance := bytes.IndexByte(data[offset:], '\n')
		if distance < 0 {
			break
		}
		n := offset + distance
		offset = n + 1
		if offset < len(data) && data[offset] == '\r' {
			offset++
		}
		if offset >= len(data) || data[offset] != '\n' {
			continue
		}
		if n > MaxBufferedBytes {
			return errors.New("web tool stream frame too large")
		}
		if err := s.consumeFrame(data[:n]); err != nil {
			return err
		}
		if s.buffered > MaxBufferedBytes {
			return errors.New("web tool assistant turn too large")
		}
		data = data[offset+1:]
		offset = 0
		owned = false
	}
	if len(data) > MaxBufferedBytes {
		return errors.New("web tool stream frame too large")
	}
	if owned {
		s.remaining = data
		return nil
	}
	if len(data) > 0 {
		s.remaining = bytes.Clone(data)
	}
	return nil
}

func (s *Stream) responseEvent(event string, data []byte, root gjson.Result) error {
	sess := s.session
	switch event {
	case "response.created", "response.in_progress":
		if event == "response.created" {
			if sess.started {
				return nil
			}
			sess.started = true
		}
		if sess.responseID == "" {
			sess.responseID = root.Get("response.id").String()
		}
		if response := root.Get("response"); response.IsObject() {
			data = set(data, "response", sess.publicResponse(raw(response)))
		}
		return sess.emit(event, data)
	case "response.completed", "response.done", "response.incomplete":
		s.terminal = raw(root.Get("response"))
		s.done = true
		return nil
	}
	if idx := root.Get("output_index"); idx.Exists() {
		b := s.block(int(idx.Int()))
		if item := root.Get("item"); item.IsObject() {
			b.item = raw(item)
			b.hidden = b.hidden || sess.isInternal(item.Get("name").String()) && item.Get("type").Str == "function_call"
			s.buffered += len(b.item)
		}
		if event == "response.function_call_arguments.delta" {
			delta := root.Get("delta").String()
			b.args.WriteString(delta)
			s.buffered += len(delta)
		}
		if event == "response.function_call_arguments.done" && root.Get("arguments").Exists() {
			b.args.Reset()
			b.args.WriteString(root.Get("arguments").String())
		}
		if b.hidden {
			return nil
		}
		if strings.HasPrefix(event, "response.function_call_arguments.") && len(b.item) == 0 {
			return nil
		}
		switch event {
		case "response.output_text.delta", "response.reasoning_text.delta", "response.reasoning_summary_text.delta":
			delta := root.Get("delta").Str
			switch event {
			case "response.reasoning_text.delta":
				b.reasoning.WriteString(delta)
			case "response.reasoning_summary_text.delta":
				b.summary.WriteString(delta)
			default:
				b.text.WriteString(delta)
			}
			s.buffered += len(delta)
		}
		data = set(data, "output_index", s.blockIndex(b))
		if !root.Get("item_id").Exists() && !root.Get("item").Exists() {
			if id := gjson.GetBytes(b.item, "id").Str; id != "" {
				data = set(data, "item_id", encoded(id))
			}
		}
	}
	return sess.emit(event, data)
}

func (s *Session) isInternal(name string) bool {
	_, ok := s.Request.Tools[name]
	return ok
}

func (s *Stream) messageEvent(event string, data []byte, root gjson.Result) error {
	sess := s.session
	switch event {
	case "message_start":
		s.opening = raw(root.Get("message"))
		s.usage = raw(root.Get("message.usage"))
		if sess.started {
			return nil
		}
		sess.started = true
		sess.responseID = root.Get("message.id").String()
	case "message_delta":
		s.terminal = bytes.Clone(data)
		if v := root.Get("usage"); v.IsObject() {
			v.ForEach(func(k, val gjson.Result) bool {
				s.usage = set(s.usage, k.Str, raw(val))
				return true
			})
		}
		return nil
	case "message_stop":
		s.done = true
		return nil
	case "content_block_start", "content_block_delta", "content_block_stop":
		b := s.block(int(root.Get("index").Int()))
		if event == "content_block_start" {
			item := root.Get("content_block")
			b.item = raw(item)
			b.hidden = item.Get("type").Str == "tool_use" && sess.isInternal(item.Get("name").String())
			s.buffered += len(b.item)
		}
		if event == "content_block_delta" {
			delta := root.Get("delta")
			switch delta.Get("type").Str {
			case "input_json_delta":
				b.args.WriteString(delta.Get("partial_json").String())
			case "thinking_delta":
				b.text.WriteString(delta.Get("thinking").String())
			case "text_delta":
				b.text.WriteString(delta.Get("text").String())
			case "signature_delta":
				b.signature.WriteString(delta.Get("signature").String())
			}
			s.buffered += len(delta.Raw)
		}
		if b.hidden {
			return nil
		}
		data = set(data, "index", s.blockIndex(b))
	}
	return sess.emit(event, data)
}

func (s *Stream) chatEvent(data []byte, root gjson.Result) error {
	sess := s.session
	if usage := root.Get("usage"); usage.IsObject() {
		s.usage = raw(usage)
	}
	if !root.Get("choices.0").Exists() {
		return nil
	}
	if len(s.opening) == 0 {
		s.opening = remove(remove(data, "choices"), "usage")
		if sess.responseID == "" {
			sess.responseID = root.Get("id").String()
		}
	}
	if sess.responseID != "" {
		data = set(data, "id", encoded(sess.responseID))
	}
	delta := root.Get("choices.0.delta")
	if delta.Get("role").Exists() {
		if sess.started {
			data = remove(data, "choices.0.delta.role")
		}
		sess.started = true
	}
	s.chatContent.WriteString(delta.Get("content").String())
	for _, k := range []string{"reasoning_content", "reasoning", "reasoning_text"} {
		if v := delta.Get(k); v.Type == gjson.String {
			s.chatReasoningKey = k
			s.chatReasoning.WriteString(v.Str)
		}
	}
	s.buffered += len(delta.Raw)
	if calls := delta.Get("tool_calls"); calls.IsArray() {
		calls.ForEach(func(i, call gjson.Result) bool {
			index := i.Int()
			if v := call.Get("index"); v.Exists() {
				index = v.Int()
			}
			b := s.block(int(index))
			if len(b.item) == 0 {
				b.item = json.RawMessage(`{"type":"function","function":{}}`)
			}
			if id := call.Get("id").Str; id != "" {
				b.item = set(b.item, "id", encoded(id))
			}
			if name := call.Get("function.name").Str; name != "" {
				b.text.WriteString(name)
			}
			b.args.WriteString(call.Get("function.arguments").String())
			return true
		})
		data = remove(data, "choices.0.delta.tool_calls")
	}
	if reason := root.Get("choices.0.finish_reason"); reason.Type == gjson.String {
		s.chatFinish = raw(reason)
		data = set(data, "choices.0.finish_reason", []byte("null"))
	}
	if root.Get("usage").IsObject() {
		data = remove(data, "usage")
	}
	if len(gjson.GetBytes(data, "choices.0.delta").Map()) == 0 {
		return nil
	}
	return sess.emit("", data)
}

// Some endpoints send reasoning only through deltas. Preserve a complete
// item from the upstream when present, including opaque or signed fields.
func (b *streamBlock) completeReasoning(item json.RawMessage) json.RawMessage {
	if b.reasoning.Len()+b.summary.Len() == 0 || gjson.GetBytes(item, "type").Str != "reasoning" {
		return item
	}
	if b.reasoning.Len() > 0 && !gjson.GetBytes(item, "content.0").Exists() {
		item = set(item, "content", encoded([]map[string]string{{"type": "reasoning_text", "text": b.reasoning.String()}}))
	}
	if b.summary.Len() > 0 && !gjson.GetBytes(item, "summary.0").Exists() {
		item = set(item, "summary", encoded([]map[string]string{{"type": "summary_text", "text": b.summary.String()}}))
	}
	return item
}

func (s *Stream) items() []json.RawMessage {
	keys := make([]int, 0, len(s.blocks))
	for i := range s.blocks {
		keys = append(keys, i)
	}
	sort.Ints(keys)
	items := make([]json.RawMessage, 0, len(keys))
	for _, i := range keys {
		b := s.blocks[i]
		if len(b.item) == 0 {
			continue
		}
		item := b.item
		switch s.session.Request.Protocol {
		case Responses:
			item = b.completeReasoning(item)
			if b.args.Len() > 0 && gjson.GetBytes(item, "arguments").String() == "" {
				item = set(item, "arguments", encoded(b.args.String()))
			}
			if b.text.Len() > 0 && !gjson.GetBytes(item, "content.0").Exists() {
				item = set(item, "content", rawArray([]json.RawMessage{encoded(map[string]string{"type": "output_text", "text": b.text.String()})}))
			}
		case Messages:
			if b.args.Len() > 0 && gjson.Valid(b.args.String()) {
				item = set(item, "input", []byte(b.args.String()))
			}
			if b.text.Len() > 0 {
				key := "text"
				if gjson.GetBytes(item, "type").Str == "thinking" {
					key = "thinking"
				}
				item = set(item, key, encoded(gjson.GetBytes(item, key).String()+b.text.String()))
			}
			if b.signature.Len() > 0 {
				item = set(item, "signature", encoded(b.signature.String()))
			}
		case Chat:
			item = set(item, "function.name", encoded(b.text.String()))
			item = set(item, "function.arguments", encoded(b.args.String()))
		}
		items = append(items, item)
	}
	return items
}

func (s *Stream) End() (*Turn, error) {
	if len(s.remaining) > 0 {
		if err := s.consumeFrame(s.remaining); err != nil {
			return nil, err
		}
		s.remaining = nil
	}
	if s.upstreamFailed {
		return nil, errors.New("upstream stream failed")
	}
	if !s.done && len(s.chatFinish) == 0 {
		return nil, errors.New("incomplete web tool stream")
	}
	var body []byte
	switch s.session.Request.Protocol {
	case Responses:
		if len(s.terminal) == 0 {
			return nil, errors.New("missing response.completed")
		}
		body = s.terminal
		if !gjson.GetBytes(body, "output.0").Exists() {
			body = set(body, "output", rawArray(s.items()))
			break
		}
		for index, b := range s.blocks {
			if b.reasoning.Len()+b.summary.Len() == 0 {
				continue
			}
			path := "output." + strconv.Itoa(index)
			item := raw(gjson.GetBytes(body, path))
			if complete := b.completeReasoning(item); !bytes.Equal(item, complete) {
				body = set(body, path, complete)
			}
		}
	case Messages:
		body = set(s.opening, "content", rawArray(s.items()))
		body = set(body, "stop_reason", encoded(gjson.GetBytes(s.terminal, "delta.stop_reason").String()))
	case Chat:
		assistant := encoded(map[string]string{"role": "assistant", "content": s.chatContent.String()})
		if s.chatReasoningKey != "" {
			assistant = set(assistant, s.chatReasoningKey, encoded(s.chatReasoning.String()))
		}
		if len(s.blocks) > 0 {
			assistant = set(assistant, "tool_calls", rawArray(s.items()))
		}
		body = set(s.opening, "choices.0.message", assistant)
		if len(s.chatFinish) > 0 {
			body = set(body, "choices.0.finish_reason", s.chatFinish)
		}
	}
	if len(s.usage) > 0 {
		body = set(body, "usage", s.usage)
	}
	return s.session.Request.Decode(body)
}

func (s *Stream) Finish(body []byte) error {
	sess := s.session
	switch sess.Request.Protocol {
	case Responses:
		event := "response.completed"
		if gjson.GetBytes(body, "status").String() == "incomplete" {
			event = "response.incomplete"
		}
		return sess.emit(event, set(encoded(map[string]string{"type": event}), "response", body))
	case Messages:
		delta := s.terminal
		if len(delta) == 0 {
			delta = []byte(`{"type":"message_delta","delta":{"stop_reason":"end_turn"}}`)
		}
		if len(sess.usage) > 0 {
			delta = set(delta, "usage", sess.usage)
		}
		if err := sess.emit("message_delta", delta); err != nil {
			return err
		}
		return sess.emit("message_stop", []byte(`{"type":"message_stop"}`))
	}
	base := s.opening
	if sess.responseID != "" {
		base = set(base, "id", encoded(sess.responseID))
	}
	if calls := gjson.GetBytes(body, "choices.0.message.tool_calls"); calls.IsArray() {
		var visible []json.RawMessage
		calls.ForEach(func(_, v gjson.Result) bool {
			visible = append(visible, set(raw(v), "index", []byte(strconv.Itoa(len(visible)))))
			return true
		})
		data := set(base, "choices", []byte(`[{"index":0,"delta":{},"finish_reason":null}]`))
		if err := sess.emit("", set(data, "choices.0.delta.tool_calls", rawArray(visible))); err != nil {
			return err
		}
	}
	finish := s.chatFinish
	if len(finish) == 0 {
		finish = []byte(`"stop"`)
	}
	data := set(base, "choices", []byte(fmt.Sprintf(`[{"index":0,"delta":{},"finish_reason":%s}]`, finish)))
	if len(sess.sources) > 0 {
		data = set(data, "citations", sess.citations())
	}
	if err := sess.emit("", data); err != nil {
		return err
	}
	if sess.Request.IncludeUsage && len(sess.usage) > 0 {
		if err := sess.emit("", set(set(base, "choices", []byte("[]")), "usage", sess.usage)); err != nil {
			return err
		}
	}
	return sess.emit("", []byte("[DONE]"))
}
