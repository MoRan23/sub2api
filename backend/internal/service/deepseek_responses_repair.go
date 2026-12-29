package service

import (
	"bufio"
	"bytes"
	"encoding/json"

	"io"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/google/uuid"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
	"go.uber.org/zap"
)

const (
	deepSeekResponsesSnapshotLimit    = 64 << 10
	deepSeekResponsesObservationLimit = 2 << 20
)

func deepSeekResponsesCall(item gjson.Result) DeepSeekResponsesCall {
	kind := item.Get("type").String()
	switch kind {
	case "function_call", "local_shell_call":
		kind = "function_call_output"
	case "custom_tool_call":
		kind = "custom_tool_call_output"
	case "tool_search_call":
		kind = "tool_search_output"
	case "function_call_output", "custom_tool_call_output", "tool_search_output":
	default:
		return DeepSeekResponsesCall{}
	}
	return DeepSeekResponsesCall{OutputType: kind, CallID: strings.Clone(item.Get("call_id").String())}
}

func deepSeekResponsesHistoryCalls(body []byte) []DeepSeekResponsesCall {
	var calls []DeepSeekResponsesCall
	seen := make(map[DeepSeekResponsesCall]struct{})
	gjson.GetBytes(body, "input").ForEach(func(_, item gjson.Result) bool {
		call := deepSeekResponsesCall(item)
		if call.CallID == "" {
			return true
		}
		if _, exists := seen[call]; !exists {
			seen[call] = struct{}{}
			calls = append(calls, call)
		}
		return true
	})
	return calls
}

type deepSeekResponsesHistoryItem struct {
	raw  json.RawMessage
	kind string
	role string
	call DeepSeekResponsesCall
}

func prepareDeepSeekResponsesHistory(body []byte, replay map[DeepSeekResponsesCall]DeepSeekResponsesReplay) ([]byte, error) {
	return prepareDeepSeekResponsesInput(body, replay, false)
}

func prepareDeepSeekResponsesInput(body []byte, replay map[DeepSeekResponsesCall]DeepSeekResponsesReplay, codexStream bool) ([]byte, error) {
	hasHistory := false
	gjson.GetBytes(body, "input.#.type").ForEach(func(_, kind gjson.Result) bool {
		switch kind.String() {
		case "reasoning", "function_call", "local_shell_call", "custom_tool_call", "tool_search_call":
			hasHistory = true
		}
		return !hasHistory
	})
	if !hasHistory {
		return body, nil
	}
	input := gjson.GetBytes(body, "input")
	if !input.IsArray() {
		return body, nil
	}
	var items []deepSeekResponsesHistoryItem
	changed := false
	input.ForEach(func(_, item gjson.Result) bool {
		raw := json.RawMessage(item.Raw)
		kind := item.Get("type").String()
		if kind == "reasoning" {
			normalized := normalizeDeepSeekResponsesReasoning(raw, nil)
			changed = changed || !bytes.Equal(raw, normalized)
			raw = normalized
		}
		items = append(items, deepSeekResponsesHistoryItem{raw: raw, kind: kind, role: item.Get("role").String(), call: deepSeekResponsesCall(item)})
		return true
	})
	if codexStream {
		end := len(items)
		for end > 1 && items[end-1].kind == "reasoning" && isCodexDisplaySummary(items[end-1].raw) {
			end--
		}
		if end < len(items) {
			previous := items[end-1]
			if previous.role == "user" || (previous.call.CallID != "" && previous.kind == previous.call.OutputType) {
				items = items[:end]
				changed = true
			}
		}
	}
	items, moved := orderDeepSeekResponsesOutputs(items)
	changed = changed || moved
	items, moved = orderDeepSeekResponsesLateReasoning(items, replay)
	changed = changed || moved
	changed = groupDeepSeekResponsesBatch(items, replay) || changed
	if gjson.GetBytes(body, "reasoning.effort").String() != "none" && len(replay) != 0 {
		items, moved = restoreDeepSeekResponsesReasoning(items, replay)
		changed = changed || moved
	}
	if !changed {
		return body, nil
	}
	raw := make([]json.RawMessage, len(items))
	for i := range items {
		raw[i] = items[i].raw
	}
	return sjson.SetRawBytes(body, "input", joinDeepSeekResponsesRaw(raw))
}

// Codex persists display-only reasoning before receiving response.failed.
// Only its null-attachment shape is disposable when retrying the last input.
func isCodexDisplaySummary(raw []byte) bool {
	item := gjson.ParseBytes(raw)
	if item.Get("content").Raw != "null" || item.Get("encrypted_content").Raw != "null" || !item.Get("summary.0").Exists() {
		return false
	}
	valid := true
	item.ForEach(func(key, _ gjson.Result) bool {
		switch key.Str {
		case "type", "id", "summary", "content", "encrypted_content":
			return true
		}
		valid = false
		return false
	})
	item.Get("summary").ForEach(func(_, part gjson.Result) bool {
		valid = valid && part.Get("type").String() == "summary_text" && part.Get("text").Type == gjson.String && len(part.Map()) == 2
		return valid
	})
	return valid
}

func orderDeepSeekResponsesOutputs(items []deepSeekResponsesHistoryItem) ([]deepSeekResponsesHistoryItem, bool) {
	calls := make(map[DeepSeekResponsesCall]int)
	outputs := make(map[DeepSeekResponsesCall]int)
	nextMessage := make([]int, len(items))
	next := len(items)
	for i := len(items) - 1; i >= 0; i-- {
		nextMessage[i] = next
		if (items[i].kind == "message" || items[i].kind == "") && (items[i].role == "user" || items[i].role == "developer") {
			next = i
		}
		if items[i].call.CallID == "" {
			continue
		}
		target := calls
		if items[i].kind == items[i].call.OutputType {
			target = outputs
		}
		if _, exists := target[items[i].call]; exists {
			target[items[i].call] = -1
			continue
		}
		target[items[i].call] = i
	}
	before := make(map[int][]int)
	moved := make(map[int]bool)
	for i := range items {
		item := items[i]
		if item.call.CallID == "" || item.kind != item.call.OutputType || outputs[item.call] < 0 {
			continue
		}
		call, exists := calls[item.call]
		if !exists || call < 0 || call >= i || nextMessage[call] >= i {
			continue
		}
		before[nextMessage[call]] = append(before[nextMessage[call]], i)
		moved[i] = true
	}
	if len(moved) == 0 {
		return items, false
	}
	ordered := make([]deepSeekResponsesHistoryItem, 0, len(items))
	for i := range items {
		for _, index := range before[i] {
			ordered = append(ordered, items[index])
		}
		if !moved[i] {
			ordered = append(ordered, items[i])
		}
	}
	return ordered, true
}

func groupDeepSeekResponsesBatch(items []deepSeekResponsesHistoryItem, replay map[DeepSeekResponsesCall]DeepSeekResponsesReplay) bool {
	changed := false
	for start := 0; start < len(items); {
		batch := replay[items[start].call].BatchID
		if items[start].call.CallID == "" || batch == "" {
			start++
			continue
		}
		end := start + 1
		for end < len(items) && items[end].call.CallID != "" && replay[items[end].call].BatchID == batch {
			end++
		}
		block := items[start:end]
		if len(block) < 4 || len(block)%2 != 0 {
			start = end
			continue
		}
		counts := make(map[DeepSeekResponsesCall]int)
		valid := true
		outSeen := false
		needsOrder := false
		for _, item := range block {
			if item.kind == item.call.OutputType {
				counts[item.call] += 2
				outSeen = true
				continue
			}
			counts[item.call]++
			needsOrder = needsOrder || outSeen
		}
		for _, count := range counts {
			valid = valid && count == 3
		}
		valid = valid && len(counts)*2 == len(block)
		if valid && needsOrder {
			ordered := make([]deepSeekResponsesHistoryItem, 0, len(block))
			for _, item := range block {
				if item.kind != item.call.OutputType {
					ordered = append(ordered, item)
				}
			}
			for _, item := range block {
				if item.kind == item.call.OutputType {
					ordered = append(ordered, item)
				}
			}
			copy(block, ordered)
			changed = true
		}
		start = end
	}
	return changed
}

func restoreDeepSeekResponsesReasoning(items []deepSeekResponsesHistoryItem, replay map[DeepSeekResponsesCall]DeepSeekResponsesReplay) ([]deepSeekResponsesHistoryItem, bool) {
	out := make([]deepSeekResponsesHistoryItem, 0, len(items))
	seen := make(map[string]bool)
	last := -1
	changed := false
	for _, item := range items {
		if item.kind == "reasoning" {
			last = len(out)
		}
		if item.kind == item.call.OutputType && item.call.CallID != "" || (item.kind == "message" || item.kind == "") && item.role != "assistant" {
			last = -1
		}
		cached := replay[item.call]
		if item.call.CallID != "" && item.kind != item.call.OutputType && deepSeekResponsesHasText(cached.Reasoning) {
			id := gjson.GetBytes(cached.Reasoning, "id").String()
			key := cached.BatchID
			if id != "" {
				key = id
			}
			if last >= 0 {
				current := out[last].raw
				currentID := gjson.GetBytes(current, "id").String()
				if currentID == id || currentID == "" && !deepSeekResponsesHasText(current) {
					filled := normalizeDeepSeekResponsesReasoning(mergeDeepSeekResponsesMissing(current, cached.Reasoning), deepSeekResponsesParts(cached.Reasoning))
					changed = changed || !bytes.Equal(current, filled)
					out[last].raw = filled
					seen[key] = true
				}
			}
			if last < 0 && !seen[key] {
				out = append(out, deepSeekResponsesHistoryItem{raw: cached.Reasoning, kind: "reasoning"})
				last = len(out) - 1
				seen[key] = true
				changed = true
			}
		}
		out = append(out, item)
	}
	return out, changed
}

func joinDeepSeekResponsesRaw(items []json.RawMessage) []byte {
	length := 2
	for _, item := range items {
		length += len(item) + 1
	}
	out := make([]byte, 0, length)
	out = append(out, '[')
	for i, item := range items {
		if i != 0 {
			out = append(out, ',')
		}
		out = append(out, item...)
	}
	return append(out, ']')
}

func deepSeekResponsesHasText(raw []byte) bool {
	found := false
	gjson.GetBytes(raw, "content").ForEach(func(_, part gjson.Result) bool {
		kind := part.Get("type").String()
		found = (kind == "reasoning_text" || kind == "text") && part.Get("text").String() != ""
		return !found
	})
	return found
}

func deepSeekResponsesParts(raw []byte) map[int]json.RawMessage {
	parts := make(map[int]json.RawMessage)
	gjson.GetBytes(raw, "content").ForEach(func(index, part gjson.Result) bool {
		if part.Get("type").String() == "reasoning_text" && part.Get("text").String() != "" {
			parts[int(index.Int())] = json.RawMessage(part.Raw)
		}
		return true
	})
	return parts
}

func mergeDeepSeekResponsesMissing(current, cached []byte) []byte {
	present := make(map[string]bool)
	gjson.ParseBytes(current).ForEach(func(key, _ gjson.Result) bool {
		present[key.String()] = true
		return true
	})
	var additions []byte
	gjson.ParseBytes(cached).ForEach(func(key, value gjson.Result) bool {
		if present[key.String()] {
			return true
		}
		if len(present) != 0 || len(additions) != 0 {
			additions = append(additions, ',')
		}
		additions = append(additions, key.Raw...)
		additions = append(additions, ':')
		additions = append(additions, value.Raw...)
		return true
	})
	if len(additions) == 0 {
		return current
	}
	end := bytes.LastIndexByte(current, '}')
	if end < 0 {
		return current
	}
	out := make([]byte, 0, len(current)+len(additions))
	out = append(out, current[:end]...)
	out = append(out, additions...)
	return append(out, current[end:]...)
}

func normalizeDeepSeekResponsesReasoning(raw []byte, observed map[int]json.RawMessage) []byte {
	var parts []json.RawMessage
	changed := false
	gjson.GetBytes(raw, "content").ForEach(func(index, part gjson.Result) bool {
		value := []byte(part.Raw)
		kind := part.Get("type").String()
		if kind == "text" {
			value, _ = sjson.SetBytes(value, "type", "reasoning_text")
			changed = true
		}
		if (kind == "text" || kind == "reasoning_text" || kind == "") && len(observed[int(index.Int())]) != 0 {
			value = mergeDeepSeekResponsesMissing(value, observed[int(index.Int())])
			if part.Get("text").String() == "" {
				value, _ = sjson.SetRawBytes(value, "text", []byte(gjson.GetBytes(observed[int(index.Int())], "text").Raw))
				value, _ = sjson.SetBytes(value, "type", "reasoning_text")
			}
			changed = changed || !bytes.Equal(value, []byte(part.Raw))
		}
		parts = append(parts, value)
		return true
	})
	indices := make([]int, 0, len(observed))
	for index := range observed {
		if index >= len(parts) {
			indices = append(indices, index)
		}
	}
	sort.Ints(indices)
	for _, index := range indices {
		parts = append(parts, observed[index])
		changed = true
	}
	if changed {
		raw, _ = sjson.SetRawBytes(raw, "content", joinDeepSeekResponsesRaw(parts))
	}
	if !gjson.GetBytes(raw, "summary").IsArray() {
		raw, _ = sjson.SetRawBytes(raw, "summary", []byte("[]"))
	}
	return raw
}

// A response wrapper observes only the reasoning and call identities needed by a later request.
// It never waits for tool completion before forwarding a tool event.
func wrapDeepSeekResponsesBody(body io.ReadCloser, contentType string, onComplete func(string, []DeepSeekResponsesCall, json.RawMessage)) io.ReadCloser {
	contentType = strings.ToLower(strings.TrimSpace(strings.SplitN(contentType, ";", 2)[0]))
	if contentType != "text/event-stream" && contentType != "application/json" {
		return body
	}
	wrapped := &deepSeekResponsesBody{body: body, stream: contentType == "text/event-stream", observer: deepSeekResponsesObserver{onComplete: onComplete}}
	if wrapped.stream {
		wrapped.reader = bufio.NewReaderSize(body, 32<<10)
	}
	return wrapped
}

type deepSeekResponsesBody struct {
	body            io.ReadCloser
	reader          *bufio.Reader
	stream          bool
	pending         []byte
	passthrough     io.Reader
	err             error
	observer        deepSeekResponsesObserver
	onObservation   func(deepSeekResponsesObservation)
	waitForDelivery bool
	deliveryFields  []zap.Field
}

type deepSeekResponsesObservation struct {
	Status         string
	ToolCalls      int
	ReasoningItems int
	ReasoningBytes int
}

func (r *deepSeekResponsesBody) reportObservation(closed bool, readErr error) {
	r.observer.mu.Lock()
	defer r.observer.mu.Unlock()
	r.reportObservationLocked(closed, readErr)
}

func (r *deepSeekResponsesBody) reportObservationLocked(closed bool, readErr error) {
	if r.onObservation == nil || r.waitForDelivery {
		return
	}
	status := r.observer.status
	if status == "" {
		status = "missing_terminal"
		if closed && readErr == nil {
			status = "closed_before_terminal"
		}
		if readErr != nil && readErr != io.EOF {
			status = "read_error"
		}
	}
	report := deepSeekResponsesObservation{Status: status, ToolCalls: len(r.observer.calls), ReasoningItems: len(r.observer.reasoning)}
	for _, item := range r.observer.reasoning {
		report.ReasoningBytes += len(item)
	}
	callback := r.onObservation
	r.onObservation = nil
	callback(report)
}

func (r *deepSeekResponsesBody) Close() error {
	err := r.body.Close()
	r.reportObservation(true, nil)
	return err
}

func (r *deepSeekResponsesBody) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	for len(r.pending) == 0 && r.err == nil {
		if r.passthrough != nil {
			n, err := r.passthrough.Read(p)
			if err != nil {
				r.reportObservation(false, err)
			}
			return n, err
		}
		if !r.stream {
			r.pending, r.err = io.ReadAll(io.LimitReader(r.body, deepSeekResponsesObservationLimit+1))
			if len(r.pending) > deepSeekResponsesObservationLimit {
				r.passthrough = r.body
				r.observer.stopForSizeLimit()
				break
			}
			if r.err == nil {
				r.observer.mu.Lock()
				r.pending = r.observer.response(r.pending, true)
				r.observer.mu.Unlock()
				r.err = io.EOF
			}
			break
		}
		var frame []byte
		lineContinued := false
		for {
			line, err := r.reader.ReadSlice('\n')
			if len(frame)+len(line) > deepSeekResponsesObservationLimit {
				r.observer.stopForSizeLimit()
				if err != nil && err != bufio.ErrBufferFull {
					frame = append(frame, line...)
					r.err = err
					break
				}
				r.passthrough = io.MultiReader(bytes.NewReader(bytes.Clone(line)), r.reader)
				break
			}
			standaloneComment := len(frame) == 0 && bytes.HasPrefix(line, []byte(":")) && err == nil
			frame = append(frame, line...)
			if standaloneComment {
				break
			}
			if err == bufio.ErrBufferFull {
				lineContinued = true
				continue
			}
			if err != nil {
				// The gateway's line reader also accepts a final data line at EOF.
				if err == io.EOF && len(frame) != 0 && r.observer.outputLifecycle != nil {
					frame = r.observer.frame(frame)
				}
				r.err = err
				break
			}
			if !lineContinued && (bytes.Equal(line, []byte("\n")) || bytes.Equal(line, []byte("\r\n"))) {
				frame = r.observer.frame(frame)
				break
			}
			lineContinued = false
		}
		r.pending = frame
	}
	if len(r.pending) != 0 {
		n := copy(p, r.pending)
		r.pending = r.pending[n:]
		return n, nil
	}
	r.reportObservation(false, r.err)
	return 0, r.err
}

type deepSeekResponsesText struct {
	text  strings.Builder
	final json.RawMessage
}

type deepSeekResponsesLifecycle struct {
	index int
	added bool
	done  bool
}

type deepSeekResponsesObserver struct {
	mu         sync.Mutex
	onComplete func(string, []DeepSeekResponsesCall, json.RawMessage)

	calls                    []DeepSeekResponsesCall
	seenCalls                map[DeepSeekResponsesCall]bool
	parts                    map[string]map[int]*deepSeekResponsesText
	identities               map[string]string
	itemIDs                  map[string]string
	reasoning                map[string]json.RawMessage
	reasoningLifecycle       map[string]deepSeekResponsesLifecycle
	outputLifecycle          map[string]deepSeekResponsesLifecycle
	codexClient              bool
	deliveryOnly             bool
	occupiedOutputIndexes    map[int]bool
	terminalReasoningIndexes []int
	stream                   bool
	sequenceOffset           int64
	reasoningIndex           int
	retained                 int
	disabled                 bool
	finished                 bool
	status                   string
}

func (o *deepSeekResponsesObserver) stopForSizeLimit() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.onComplete = nil
	o.calls = nil
	o.seenCalls = nil
	o.parts = nil
	o.identities = nil
	o.itemIDs = nil
	o.reasoning = nil
	o.reasoningLifecycle = nil
	o.outputLifecycle = nil
	o.occupiedOutputIndexes = nil
	o.disabled = true
	o.finished = true
	o.status = "size_limit"
}

func (o *deepSeekResponsesObserver) retain(size int) bool {
	if o.disabled {
		return false
	}
	o.retained += size
	if o.retained > deepSeekResponsesObservationLimit {
		o.disabled = true
		o.status = "size_limit"
		o.parts = nil
		o.reasoning = nil
		return false
	}
	return true
}

func (o *deepSeekResponsesObserver) itemKey(id string, index int) string {
	indexKey := "index:" + strconv.Itoa(index)
	idKey := "id:" + id
	if o.identities == nil {
		o.identities = make(map[string]string)
	}
	key := o.identities[indexKey]
	if index < 0 {
		key = ""
	}
	if id != "" && o.identities[idKey] != "" {
		known := o.identities[idKey]
		if key != "" && key != known {
			// Disjoint observations cannot be safely ordered after their identities merge.
			o.disabled = true
			o.status = "ambiguous_identity"
			o.parts = nil
			o.reasoning = nil
		}
		key = known
	}
	if key == "" {
		key = indexKey
		if id != "" {
			key = idKey
		}
	}
	if index >= 0 {
		o.identities[indexKey] = key
	}
	if id != "" {
		if o.itemIDs == nil {
			o.itemIDs = make(map[string]string)
		}
		if oldID := o.itemIDs[key]; oldID != "" && oldID != id {
			o.disabled = true
			o.status = "ambiguous_identity"
			o.parts = nil
			o.reasoning = nil
		}
		o.itemIDs[key] = strings.Clone(id)
		o.identities[idKey] = key
	}
	return key
}

func (o *deepSeekResponsesObserver) observeText(event gjson.Result, kind string) {
	if o.disabled || o.deliveryOnly {
		return
	}
	text := event.Get("delta").String()
	var final json.RawMessage
	if kind == "response.reasoning_text.done" {
		text = event.Get("text").String()
		final, _ = json.Marshal(struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}{"reasoning_text", text})
	}
	if kind == "response.content_part.done" {
		part := event.Get("part")
		if part.Get("type").String() != "reasoning_text" {
			return
		}
		text = part.Get("text").String()
		final = json.RawMessage(part.Raw)
	}
	if text == "" || !o.retain(len(text)+len(final)) {
		return
	}
	indexValue := event.Get("output_index")
	outputIndex := -1
	if indexValue.Exists() {
		outputIndex = int(indexValue.Int())
	}
	key := o.itemKey(event.Get("item_id").String(), outputIndex)
	if o.disabled {
		return
	}
	o.noteReasoningIndex(key, outputIndex)
	if o.parts == nil {
		o.parts = make(map[string]map[int]*deepSeekResponsesText)
	}
	if o.parts[key] == nil {
		o.parts[key] = make(map[int]*deepSeekResponsesText)
	}
	index := int(event.Get("content_index").Int())
	part := o.parts[key][index]
	if part == nil {
		part = &deepSeekResponsesText{}
		o.parts[key][index] = part
	}
	if len(final) != 0 {
		part.final = final
		part.text.Reset()
		return
	}
	if len(part.final) == 0 {
		part.text.WriteString(text)
	}
}

func (o *deepSeekResponsesObserver) item(raw []byte, index int) []byte {
	item := gjson.ParseBytes(raw)
	kind := item.Get("type").String()
	if o.deliveryOnly {
		if kind == "reasoning" && !o.disabled {
			o.noteReasoningIndex(o.itemKey(item.Get("id").String(), index), index)
		}
		return raw
	}
	call := deepSeekResponsesCall(item)
	if call.CallID != "" && kind != call.OutputType {
		if o.seenCalls == nil {
			o.seenCalls = make(map[DeepSeekResponsesCall]bool)
		}
		if !o.seenCalls[call] {
			o.seenCalls[call] = true
			o.calls = append(o.calls, call)
		}
	}
	if kind != "reasoning" || o.disabled {
		return raw
	}
	key := o.itemKey(item.Get("id").String(), index)
	if o.disabled {
		return raw
	}
	if o.stream {
		o.noteReasoningIndex(key, index)
	}
	observed := make(map[int]json.RawMessage)
	parts := o.parts[key]
	for contentIndex, part := range parts {
		if len(part.final) != 0 {
			observed[contentIndex] = part.final
			continue
		}
		if part.text.Len() != 0 {
			observed[contentIndex], _ = json.Marshal(struct {
				Type string `json:"type"`
				Text string `json:"text"`
			}{"reasoning_text", part.text.String()})
		}
	}
	if previous := o.reasoning[key]; previous != nil {
		raw = mergeDeepSeekResponsesMissing(raw, previous)
		for contentIndex, part := range deepSeekResponsesParts(previous) {
			if observed[contentIndex] == nil {
				observed[contentIndex] = part
			}
		}
	}
	normalized := normalizeDeepSeekResponsesReasoning(raw, observed)
	if !o.retain(len(normalized)) {
		return raw
	}
	if o.reasoning == nil {
		o.reasoning = make(map[string]json.RawMessage)
	}
	o.reasoning[key] = normalized
	o.reasoningIndex = index
	return normalized
}

func (o *deepSeekResponsesObserver) complete() {
	if o.finished {
		return
	}
	o.finished = true
	if o.onComplete == nil {
		return
	}

	var snapshot json.RawMessage
	if !o.disabled && len(o.reasoning) == 1 {
		for _, item := range o.reasoning {
			if len(item) <= deepSeekResponsesSnapshotLimit && deepSeekResponsesHasText(item) {
				snapshot = item
			}
		}
	}
	o.onComplete(uuid.NewString(), o.calls, snapshot)
}

func (o *deepSeekResponsesObserver) response(raw []byte, terminal bool) []byte {
	if !gjson.ValidBytes(raw) {
		return raw
	}
	response := gjson.ParseBytes(raw)
	status := response.Get("status").String()
	if !response.IsObject() || (terminal && openAIResponsesCompletedHasError(raw)) || status == "failed" || status == "cancelled" {
		if terminal {
			o.status = "invalid_terminal"
			if status == "failed" || status == "cancelled" {
				o.status = status
			}
		}
		return raw
	}
	output := response.Get("output")
	if !output.IsArray() {
		if terminal {
			o.status = "invalid_terminal"
		}
		return raw
	}

	var items []json.RawMessage
	changed := false
	hasReasoning := false
	output.ForEach(func(index, item gjson.Result) bool {
		hasReasoning = hasReasoning || item.Get("type").String() == "reasoning"
		before := []byte(item.Raw)
		outputIndex := int(index.Int())
		if o.stream && item.Get("type").String() == "reasoning" {
			outputIndex = o.reasoningOutputIndex(item, outputIndex)
			o.terminalReasoningIndexes = append(o.terminalReasoningIndexes, outputIndex)
		}
		after := o.item(before, outputIndex)
		changed = changed || !bytes.Equal(before, after)
		items = append(items, after)
		return true
	})
	if !hasReasoning && !o.disabled && len(o.reasoning) == 1 && (status == "completed" || status == "incomplete" || status == "") {
		for _, item := range o.reasoning {
			index := o.reasoningIndex
			normalized := o.item(item, index)
			if o.disabled || !deepSeekResponsesHasText(normalized) {
				continue
			}
			if o.stream {
				o.terminalReasoningIndexes = append(o.terminalReasoningIndexes, index)
			}
			index = max(0, min(index, len(items)))
			items = append(items, nil)
			copy(items[index+1:], items[index:])
			items[index] = normalized
			changed = true
		}
	}
	if changed {
		raw, _ = sjson.SetRawBytes(raw, "output", joinDeepSeekResponsesRaw(items))
	}
	if terminal && (status == "completed" || status == "incomplete" || status == "") {
		if !o.disabled {
			o.status = "completed"
			if status == "incomplete" {
				o.status = status
			}
		}
		o.complete()
	}
	return raw
}

func (o *deepSeekResponsesObserver) frame(frame []byte) []byte {
	if o.finished {
		return frame
	}
	var payload []byte
	var eventType string
	for line := range bytes.SplitSeq(frame, []byte("\n")) {
		line = bytes.TrimSuffix(line, []byte("\r"))
		if bytes.HasPrefix(line, []byte("event:")) {
			eventType = string(bytes.TrimSpace(line[6:]))
		}
		if !bytes.HasPrefix(line, []byte("data:")) {
			continue
		}
		value := bytes.TrimPrefix(line[5:], []byte(" "))
		if payload == nil {
			payload = value[:len(value):len(value)]
			continue
		}
		payload = append(payload, '\n')
		payload = append(payload, value...)
	}
	kind := gjson.GetBytes(payload, "type").String()
	if kind == "" {
		kind = eventType
	}
	switch kind {
	case "response.reasoning_text.delta", "response.reasoning_text.done", "response.content_part.done", "response.output_item.added", "response.output_item.done", "response.completed", "response.done", "response.incomplete", "response.failed", "response.cancelled", "response.created", "response.in_progress":
	default:
		if o.sequenceOffset == 0 {
			return frame
		}
	}
	if !gjson.ValidBytes(payload) {
		return frame
	}
	return o.observeFrame(frame, payload, kind)
}

func (o *deepSeekResponsesObserver) observeFrame(frame, payload []byte, kind string) []byte {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.stream = true
	event := gjson.ParseBytes(payload)
	original := payload
	normalizeDone := false
	var before []byte
	if kind == "response.output_item.added" || kind == "response.output_item.done" {
		if index := event.Get("output_index"); index.Type == gjson.Number {
			if o.occupiedOutputIndexes == nil {
				o.occupiedOutputIndexes = make(map[int]bool)
			}
			o.occupiedOutputIndexes[int(index.Int())] = true
		}
		if o.outputLifecycle != nil && !o.disabled {
			item := event.Get("item")
			done := kind == "response.output_item.done"
			placeholder := done && !deepSeekOutputItemReady(item)
			o.rememberOutput(item, int(event.Get("output_index").Int()), done && !placeholder)
			if placeholder && o.codexClient {
				return nil
			}
		}
	}
	switch kind {
	case "response.reasoning_text.delta", "response.reasoning_text.done", "response.content_part.done":
		o.observeText(event, kind)
	case "response.output_item.added":
		item := event.Get("item")
		if !o.disabled && item.Get("type").String() == "reasoning" {
			index := int(event.Get("output_index").Int())
			o.item([]byte(item.Raw), index)
			if !o.disabled {
				key := o.itemKey(item.Get("id").String(), index)
				lifecycle := o.reasoningLifecycle[key]
				lifecycle.added = true
				o.reasoningLifecycle[key] = lifecycle
			}
		}
	case "response.output_item.done":
		item := event.Get("item")
		if item.IsObject() {
			index := int(event.Get("output_index").Int())
			normalized := o.item([]byte(item.Raw), index)
			if item.Get("type").String() == "reasoning" && !o.disabled {
				before = o.missingReasoningEvents(normalized, index, false, event.Get("sequence_number"))
				key := o.itemKey(item.Get("id").String(), index)
				lifecycle := o.reasoningLifecycle[key]
				lifecycle.done = true
				o.reasoningLifecycle[key] = lifecycle
			}
			if !bytes.Equal(normalized, []byte(item.Raw)) {
				payload, _ = sjson.SetRawBytes(payload, "item", normalized)
			}
		}
	case "response.completed", "response.done", "response.incomplete":
		response := event.Get("response")
		flat := !response.IsObject() && event.Get("output").IsArray() && o.outputLifecycle != nil
		if flat {
			response = event
		}
		if openAIResponsesCompletedHasError(payload) {
			o.status = "invalid_terminal"
			break
		}
		normalized := o.response([]byte(response.Raw), false)
		if response.IsObject() {
			if flat {
				payload = normalized
			}
			if !flat && !bytes.Equal(normalized, []byte(response.Raw)) {
				payload, _ = sjson.SetRawBytes(payload, "response", normalized)
			}
			status := response.Get("status").String()
			valid := status == "" || status == "completed" || status == "done" || status == "incomplete"
			success := valid && kind != "response.incomplete" && status != "incomplete"
			seq := event.Get("sequence_number")
			// Codex reads the response ID and usage from the nested envelope.
			if flat && o.codexClient && success {
				nested, _ := sjson.DeleteBytes(normalized, "type")
				nested, _ = sjson.DeleteBytes(nested, "sequence_number")
				payload, _ = sjson.SetRawBytes([]byte(`{"type":"response.completed"}`), "response", nested)
				if seq.Type == gjson.Number {
					payload, _ = sjson.SetBytes(payload, "sequence_number", seq.Int())
				}
			}
			normalizeDone = success && o.codexClient && kind == "response.done"
			if normalizeDone {
				payload, _ = sjson.SetBytes(payload, "type", "response.completed")
			}
			if valid && response.Get("output").IsArray() {
				if !o.disabled {
					reasoningIndex := 0
					gjson.GetBytes(normalized, "output").ForEach(func(index, item gjson.Result) bool {
						if item.Get("type").String() == "reasoning" {
							before = append(before, o.missingReasoningEvents([]byte(item.Raw), o.terminalReasoningIndexes[reasoningIndex], true, seq)...)
							reasoningIndex++
							return true
						}
						if success && o.outputLifecycle != nil {
							before = o.appendMissingOutput(before, item, int(index.Int()), seq)
						}
						return true
					})
					o.status = strings.TrimPrefix(kind, "response.")
				}
				o.complete()
			}
		}
		if o.status == "" {
			o.status = "invalid_terminal"
		}
	case "response.failed", "response.cancelled":
		o.finished = true
		o.status = strings.TrimPrefix(kind, "response.")
		o.parts = nil
		o.reasoning = nil

	}
	if o.sequenceOffset > 0 {
		if sequence := event.Get("sequence_number"); sequence.Type == gjson.Number {
			payload, _ = sjson.SetBytes(payload, "sequence_number", sequence.Int()+o.sequenceOffset)
		}
	}
	if bytes.Equal(original, payload) {
		if len(before) == 0 {
			return frame
		}
		return append(before, frame...)
	}
	if bytes.ContainsAny(payload, "\r\n") {
		var compact bytes.Buffer
		if json.Compact(&compact, payload) != nil {
			return frame
		}
		payload = compact.Bytes()
	}
	out := before
	written := false
	for len(frame) != 0 {
		end := bytes.IndexByte(frame, '\n') + 1
		if end == 0 {
			end = len(frame)
		}
		line := frame[:end]
		frame = frame[end:]
		if normalizeDone && bytes.HasPrefix(line, []byte("event:")) && bytes.Equal(bytes.TrimSpace(line[6:]), []byte("response.done")) {
			line = bytes.Replace(line, []byte("response.done"), []byte("response.completed"), 1)
		}
		if !bytes.HasPrefix(line, []byte("data:")) {
			out = append(out, line...)
			continue
		}
		if written {
			continue
		}
		written = true
		out = append(out, "data: "...)
		out = append(out, payload...)
		if bytes.HasSuffix(line, []byte("\r\n")) {
			out = append(out, '\r')
		}
		out = append(out, '\n')
	}
	return out
}

// Some upstreams only include the complete reasoning item in the terminal.
// Item lifecycle events let Responses clients retain that item for later turns.
func (o *deepSeekResponsesObserver) noteReasoningIndex(key string, index int) {
	if state, exists := o.reasoningLifecycle[key]; exists && state.index >= 0 {
		return
	}
	if index >= 0 {
		if o.occupiedOutputIndexes == nil {
			o.occupiedOutputIndexes = make(map[int]bool)
		}
		o.occupiedOutputIndexes[index] = true
	}
	if o.reasoningLifecycle == nil {
		o.reasoningLifecycle = make(map[string]deepSeekResponsesLifecycle)
	}
	o.reasoningLifecycle[key] = deepSeekResponsesLifecycle{index: index}
}

func (o *deepSeekResponsesObserver) reasoningOutputIndex(item gjson.Result, fallback int) int {
	id := item.Get("id").String()
	key := o.identities["id:"+id]
	if id == "" {
		key = o.identities["index:"+strconv.Itoa(fallback)]
	}
	if state, exists := o.reasoningLifecycle[key]; exists && state.index >= 0 && (id != "" || state.added || state.done || len(o.parts[key]) > 0) {
		return state.index
	}
	for o.occupiedOutputIndexes[fallback] {
		fallback++
	}
	return fallback
}

func deepSeekOutputItemReady(item gjson.Result) bool {
	switch item.Get("type").String() {
	case "message":
		return openAIResponsesMessageItemHasVisibleText(item)
	case "function_call", "custom_tool_call":
		return responsesToolCallComplete(item, true)
	}
	return true
}

// Only real output_item events establish delivery. o.seenCalls also contains
// terminal items retained for replay, which a streaming client has not seen.
func (o *deepSeekResponsesObserver) rememberOutput(item gjson.Result, index int, done bool) {
	kind := item.Get("type").String()
	switch kind {
	case "message", "function_call", "custom_tool_call":
	default:
		return
	}
	id, call := item.Get("id").String(), item.Get("call_id").String()
	if !o.retain(len(id) + len(call) + 64) {
		return
	}
	state := deepSeekResponsesLifecycle{index: index, added: true, done: done}
	if id != "" {
		o.outputLifecycle["id:"+id] = state
	}
	if call != "" {
		o.outputLifecycle["call:"+call] = state
	}
	if id == "" && call == "" {
		o.outputLifecycle[kind+":"+strconv.Itoa(index)] = state
	}
}

func (o *deepSeekResponsesObserver) appendMissingOutput(events []byte, item gjson.Result, index int, seq gjson.Result) []byte {
	switch item.Get("type").String() {
	case "message", "function_call", "custom_tool_call":
	default:
		return events
	}
	if o.disabled || !deepSeekOutputItemReady(item) {
		return events
	}
	if explicit := item.Get("output_index"); explicit.Type == gjson.Number && explicit.Int() >= 0 {
		index = int(explicit.Int())
	}
	id, call := item.Get("id").String(), item.Get("call_id").String()
	state := o.outputLifecycle["id:"+id]
	byCall := o.outputLifecycle["call:"+call]
	if state.done || byCall.done {
		return events
	}
	if byCall.added {
		state = byCall
	}
	if id == "" && call == "" {
		state = o.outputLifecycle[item.Get("type").String()+":"+strconv.Itoa(index)]
		if state.done {
			return events
		}
	}
	if state.added {
		index = state.index
	}
	for !state.added && o.occupiedOutputIndexes[index] {
		index++
	}
	if o.occupiedOutputIndexes == nil {
		o.occupiedOutputIndexes = make(map[int]bool)
	}
	o.occupiedOutputIndexes[index] = true
	o.rememberOutput(item, index, true)
	if o.disabled {
		return events
	}
	return o.appendItemEvent(events, "response.output_item.done", index, []byte(item.Raw), seq)
}

func (o *deepSeekResponsesObserver) appendItemEvent(events []byte, kind string, index int, item []byte, sequence gjson.Result) []byte {
	var sequenceNumber *int64
	if sequence.Type == gjson.Number {
		value := sequence.Int() + o.sequenceOffset
		sequenceNumber = &value
		o.sequenceOffset++
	}
	data, _ := json.Marshal(struct {
		Type           string          `json:"type"`
		OutputIndex    int             `json:"output_index"`
		Item           json.RawMessage `json:"item"`
		SequenceNumber *int64          `json:"sequence_number,omitempty"`
	}{kind, index, item, sequenceNumber})
	events = append(events, "event: "...)
	events = append(events, kind...)
	events = append(events, "\ndata: "...)
	events = append(events, data...)
	return append(events, "\n\n"...)
}

func (o *deepSeekResponsesObserver) missingReasoningEvents(raw []byte, index int, complete bool, sequence gjson.Result) []byte {
	key := o.itemKey(gjson.GetBytes(raw, "id").String(), index)
	state := o.reasoningLifecycle[key]
	if o.disabled || state.done {
		return nil
	}
	events := make([]byte, 0, len(raw)+512)
	if !state.added {
		added, _ := sjson.SetRawBytes(raw, "content", []byte("[]"))
		added, _ = sjson.SetRawBytes(added, "summary", []byte("[]"))
		events = o.appendItemEvent(events, "response.output_item.added", index, added, sequence)
		state.added = true
	}
	if complete {
		events = o.appendItemEvent(events, "response.output_item.done", index, raw, sequence)
		state.done = true
	}
	o.reasoningLifecycle[key] = state
	return events
}
