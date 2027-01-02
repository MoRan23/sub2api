package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
	"go.uber.org/zap"
)

const (
	openAIEmptyCompletionCode    = "upstream_empty_completion"
	openAIEmptyCompletionMessage = "Upstream response ended after reasoning without an answer or a tool call. Please retry."
)

var (
	errOpenAIReasoningOnly = errors.New(openAIEmptyCompletionMessage)
	errOpenAIEmptyTurn     = errors.New("Upstream response ended without an answer or a tool call. Please retry.")
)

func isOpenAIEmptyTurn(err error) bool {
	return errors.Is(err, errOpenAIReasoningOnly) || errors.Is(err, errOpenAIEmptyTurn)
}

// IsOpenAIReasoningOnlyFailure identifies a turn already finalized as a partial response.
func IsOpenAIReasoningOnlyFailure(err error) bool {
	return errors.Is(err, errOpenAIReasoningOnly)
}

// Per HTTP attempt, owned by the SSE writer. A completed write is a retry
// boundary, not evidence that the model supplied a usable answer.
type responsesStreamCompletion struct {
	deepSeek                bool
	physicalOutputStarted   bool
	semanticOutputSeen      bool
	reasoningSeen           bool
	toolCall                bool
	incompleteTool          bool
	reasoningBytesForwarded int64
	pendingReasoningBytes   int64
	terminalEvent           string
	nextSequence            int64
}

func (s *responsesStreamCompletion) emptyError() error {
	if s.reasoningSeen {
		return errOpenAIReasoningOnly
	}
	return errOpenAIEmptyTurn
}

func (s *responsesStreamCompletion) canRetryEmpty(c *gin.Context, started bool, usage *OpenAIUsage) bool {
	return !openAIStreamClientOutputStarted(c, started) && s.pendingReasoningBytes == 0 &&
		!(s.deepSeek && openAIUsageHasTokens(usage))
}

func responsesToolCallComplete(item gjson.Result, strict bool) bool {
	if strings.TrimSpace(item.Get("call_id").String()) == "" || strings.TrimSpace(item.Get("name").String()) == "" {
		return false
	}
	status := item.Get("status").String()
	if status == "incomplete" || (strict && status != "" && status != "completed") {
		return false
	}
	if item.Get("type").String() == "custom_tool_call" {
		return item.Get("input").Type == gjson.String
	}
	args := item.Get("arguments")
	return args.Type == gjson.String && (!strict || gjson.Valid(args.Str))
}

func (s *responsesStreamCompletion) observeItem(item gjson.Result, finished bool) {
	switch typ := item.Get("type").String(); typ {
	case "reasoning":
		s.reasoningSeen = true
	case "message":
		s.semanticOutputSeen = s.semanticOutputSeen || openAIResponsesMessageItemHasVisibleText(item)
	case "function_call", "custom_tool_call":
		if !finished || !responsesToolCallComplete(item, s.deepSeek) {
			s.incompleteTool = true
			return
		}
		s.semanticOutputSeen = true
		s.toolCall = true
	case "image_generation_call":
		s.semanticOutputSeen = s.semanticOutputSeen || item.Get("result").String() != ""
	case "":
		return
	default:
		s.semanticOutputSeen = s.semanticOutputSeen || finished || openAIStreamItemHasVisibleOutput(item)
	}
}

func (s *responsesStreamCompletion) observe(data []byte, kind string) {
	if seq := gjson.GetBytes(data, "sequence_number"); seq.Type == gjson.Number && seq.Int() >= s.nextSequence {
		s.nextSequence = seq.Int() + 1
	}
	if openAIStreamEventTypeIsTerminal(kind) || kind == "[DONE]" {
		s.terminalEvent = kind
	}
	switch kind {
	case "response.output_item.added", "response.output_item.done":
		s.observeItem(gjson.GetBytes(data, "item"), kind == "response.output_item.done")
	case "response.completed", "response.done", "response.incomplete":
		if output, ok := openAIResponsesCompletedOutput(data); ok {
			output.ForEach(func(_, item gjson.Result) bool {
				s.observeItem(item, true)
				return true
			})
		}
	case "response.output_text.delta", "response.refusal.delta", "response.audio.delta", "response.output_audio.delta":
		s.semanticOutputSeen = s.semanticOutputSeen || strings.TrimSpace(gjson.GetBytes(data, "delta").String()) != ""
	case "response.output_text.done", "response.refusal.done":
		s.semanticOutputSeen = s.semanticOutputSeen || strings.TrimSpace(gjson.GetBytes(data, "text").String()) != "" ||
			strings.TrimSpace(gjson.GetBytes(data, "refusal").String()) != ""
	case "response.content_part.added", "response.content_part.done":
		part := gjson.GetBytes(data, "part")
		switch part.Get("type").String() {
		case "reasoning_text", "summary_text":
			s.reasoningSeen = true
		case "output_text", "text":
			s.semanticOutputSeen = s.semanticOutputSeen || strings.TrimSpace(part.Get("text").String()) != ""
		case "refusal":
			s.semanticOutputSeen = s.semanticOutputSeen || strings.TrimSpace(part.Get("refusal").String()) != ""
		}
	default:
		if strings.HasPrefix(kind, "response.reasoning") {
			s.reasoningSeen = true
		}
	}
}

type responsesDeliveryEvent struct {
	empty          bool
	hidden         bool
	suppress       bool
	projected      []byte
	reasoningBytes int64
}

func displayReasoningItem(item gjson.Result) ([]byte, int64) {
	summary := make([]map[string]string, 0)
	var size int64
	for _, part := range item.Get("summary").Array() {
		value := part.Get("text")
		if part.Get("type").String() == "summary_text" && value.Type == gjson.String && value.String() != "" {
			summary = append(summary, map[string]string{"type": "summary_text", "text": value.String()})
			size += int64(len(value.String()))
		}
	}
	safe := []byte(`{"type":"reasoning"}`)
	if id := item.Get("id"); id.Type == gjson.String {
		safe, _ = sjson.SetBytes(safe, "id", id.String())
	}
	safe, _ = sjson.SetBytes(safe, "summary", summary)
	return safe, size
}

// Observe the repaired protocol first. Never turn a replay attachment into a
// text delta. Project display events only; the observer sees the original item.
func (s *responsesStreamCompletion) inspect(data []byte, kind string, enabled bool) responsesDeliveryEvent {
	if bytes.Equal(bytes.TrimSpace(data), []byte("[DONE]")) {
		if s.terminalEvent != "" {
			return responsesDeliveryEvent{}
		}
		kind = "[DONE]"
	}
	s.observe(data, kind)
	if !enabled {
		return responsesDeliveryEvent{}
	}
	if s.emptyTurn(data, kind) {
		return responsesDeliveryEvent{empty: true}
	}
	switch kind {
	case "response.output_item.added", "response.output_item.done":
		item := gjson.GetBytes(data, "item")
		if item.Get("type").String() != "reasoning" {
			return responsesDeliveryEvent{}
		}
		safe, size := displayReasoningItem(item)
		payload, err := sjson.SetRawBytes(data, "item", safe)
		// Preserve the item start so clients can attach later summary deltas.
		// An attachment-only done event need not commit a buffered stream.
		return responsesDeliveryEvent{
			hidden:    size == 0 && kind == "response.output_item.done",
			projected: payload, suppress: err != nil, reasoningBytes: size,
		}
	case "response.completed", "response.done", "response.incomplete", "response.failed", "response.cancelled", "response.canceled", "response.created", "response.in_progress":
		if !bytes.Contains(data, []byte(`"reasoning"`)) {
			return responsesDeliveryEvent{}
		}
		payload := data
		var size int64
		for _, path := range []string{"response.output", "output"} {
			output := gjson.GetBytes(data, path)
			if !output.IsArray() {
				continue
			}
			var items []json.RawMessage
			original := output.Array()
			for i, item := range original {
				if item.Get("type").String() != "reasoning" {
					if items != nil {
						items = append(items, json.RawMessage(item.Raw))
					}
					continue
				}
				if items == nil {
					items = make([]json.RawMessage, 0, i+1)
					for _, prev := range original[:i] {
						items = append(items, json.RawMessage(prev.Raw))
					}
				}
				safe, n := displayReasoningItem(item)
				size += n
				items = append(items, safe)
			}
			if items != nil {
				var err error
				payload, err = sjson.SetBytes(payload, path, items)
				if err != nil {
					return responsesDeliveryEvent{suppress: true}
				}
			}
		}
		return responsesDeliveryEvent{projected: payload, reasoningBytes: size}
	case "response.content_part.added", "response.content_part.done":
		partType := gjson.GetBytes(data, "part.type").String()
		return responsesDeliveryEvent{suppress: partType == "reasoning_text" || partType == "summary_text"}
	}
	if !strings.HasPrefix(kind, "response.reasoning") {
		return responsesDeliveryEvent{}
	}
	fields := map[string]json.RawMessage{}
	for _, field := range []string{"type", "sequence_number", "output_index", "item_id", "summary_index", "content_index"} {
		if value := gjson.GetBytes(data, field); value.Type == gjson.Number || value.Type == gjson.String {
			fields[field] = json.RawMessage(value.Raw)
		}
	}
	var size int64
	switch kind {
	case "response.reasoning_summary_text.delta", "response.reasoning_text.delta",
		"response.reasoning_summary_text.done", "response.reasoning_text.done":
		field := "delta"
		if strings.HasSuffix(kind, ".done") {
			field = "text"
		}
		value := gjson.GetBytes(data, field)
		if value.Type != gjson.String {
			return responsesDeliveryEvent{suppress: true}
		}
		fields[field] = json.RawMessage(value.Raw)
		size = int64(len(value.String()))
	case "response.reasoning_summary_part.added":
		part := gjson.GetBytes(data, "part")
		if part.Exists() && part.Get("type").String() != "summary_text" {
			return responsesDeliveryEvent{suppress: true}
		}
		text := ""
		if value := part.Get("text"); value.Type == gjson.String {
			text = value.String()
		}
		fields["part"], _ = json.Marshal(map[string]string{"type": "summary_text", "text": text})
		size = int64(len(text))
	default:
		return responsesDeliveryEvent{suppress: true}
	}
	payload, err := json.Marshal(fields)
	return responsesDeliveryEvent{projected: payload, reasoningBytes: size, suppress: err != nil}
}

func (s *responsesStreamCompletion) emptyTurn(data []byte, kind string) bool {
	if (!s.reasoningSeen && !s.deepSeek) || s.semanticOutputSeen {
		return false
	}
	if kind == "[DONE]" {
		return true
	}
	if kind != "response.completed" && kind != "response.done" {
		return false
	}
	status := gjson.GetBytes(data, "response.status").String()
	if status == "" {
		status = gjson.GetBytes(data, "status").String()
	}
	switch status {
	case "failed", "incomplete", "cancelled", "canceled":
		return false
	}
	return !openAIResponsesCompletedHasError(data)
}

func (s *responsesStreamCompletion) flushed() {
	s.physicalOutputStarted = true
	s.reasoningBytesForwarded += s.pendingReasoningBytes
	s.pendingReasoningBytes = 0
}

func (s *responsesStreamCompletion) failureSource(terminal []byte) []byte {
	seq := s.nextSequence
	if n := gjson.GetBytes(terminal, "sequence_number"); n.Type == gjson.Number && n.Int() >= 0 {
		seq = n.Int()
	}
	return []byte(`{"error":{"type":"server_error","code":"` + openAIEmptyCompletionCode + `"},"sequence_number":` + strconv.FormatInt(seq, 10) + "}")
}

func (s *responsesStreamCompletion) failureSSE(responseID, model string, createdAt int64, terminal []byte) string {
	return buildOpenAIResponseFailedSSE(responseID, model, createdAt, s.failureSource(terminal), s.emptyError().Error())
}

func (svc *OpenAIGatewayService) markEmptyTurnFailure(c *gin.Context, account *Account, passthrough bool, requestID, turnResponseID, message string) {
	svc.recordOpenAIStreamUpstreamError(c, account, passthrough, requestID, openAIStreamFailedAfterOutputKind, nil, message)
	MarkOpsStreamErrorValue(c, OpsStreamError{
		ErrType: "upstream_error", Code: openAIEmptyCompletionCode, Message: message,
		IntendedStatus: http.StatusBadGateway, CountTowardsSLA: true, TurnResponseID: turnResponseID,
	})
	MarkResponseCommitted(c)
}

const openAIStreamFailureLogFieldsKey = "openai_stream_failure_log_fields"

func OpenAIStreamFailureLogFields(c *gin.Context) []zap.Field {
	value, _ := c.Get(openAIStreamFailureLogFieldsKey)
	fields, _ := value.([]zap.Field)
	return fields
}

func (s *responsesStreamCompletion) finish(ctx context.Context, c *gin.Context, requestID string, err error, disconnected bool) {
	body, _ := ctx.Value(deepSeekStreamDeliveryKey{}).(*deepSeekResponsesBody)
	if err == nil && !disconnected && body == nil {
		return
	}
	fields := s.diagnosticFields(requestID, err, disconnected)
	if body != nil {
		body.observer.mu.Lock()
		body.deliveryFields = fields
		body.waitForDelivery = false
		body.reportObservationLocked(true, err)
		body.observer.mu.Unlock()
	}
	if err != nil || disconnected {
		c.Set(openAIStreamFailureLogFieldsKey, fields)
		logger.FromContext(ctx).Debug("openai.responses.stream_failed", fields...)
	}
}

func (s *responsesStreamCompletion) diagnosticFields(requestID string, err error, disconnected bool) []zap.Field {
	classification := "success"
	switch {
	case !disconnected && errors.Is(err, errOpenAIEmptyTurn):
		classification = "empty_completion"
	case !disconnected && (errors.Is(err, errOpenAIReasoningOnly) || (s.reasoningSeen && !s.semanticOutputSeen && err != nil &&
		(s.terminalEvent == "response.completed" || s.terminalEvent == "response.done" || s.terminalEvent == "[DONE]"))):
		classification = "reasoning_only_incomplete"
	case err != nil || disconnected || s.terminalEvent == "response.failed" || s.terminalEvent == "error":
		classification = "upstream_failed"
	case s.toolCall:
		classification = "tool_call"
	}
	return []zap.Field{
		zap.String("completion_classification", classification),
		zap.Int64("reasoning_bytes_forwarded", s.reasoningBytesForwarded),
		zap.Bool("semantic_output_seen", s.semanticOutputSeen),
		zap.Bool("physical_output_started", s.physicalOutputStarted),
		zap.String("terminal_event", s.terminalEvent),
		zap.String("upstream_request_id", requestID),
		zap.Bool("client_disconnected", disconnected),
		zap.Bool("incomplete_tool_call", s.incompleteTool && !s.toolCall),
	}
}
