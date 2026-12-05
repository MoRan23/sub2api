package service

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"go.uber.org/zap"
)

func BenchmarkDeepSeekResponsesReplayObservation(b *testing.B) {
	body := strings.Repeat("data: {\"type\":\"response.output_text.delta\",\"output_index\":0,\"delta\":\"hello world\"}\n\n", 512) + "data: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"output\":[]}}\n\n"
	ctx := logger.IntoContext(context.Background(), zap.NewNop())
	state := &deepSeekResponsesReplayState{}
	b.ReportAllocs()
	b.SetBytes(int64(len(body)))
	for b.Loop() {
		resp := deepSeekForwardHTTPResponse(body, "text/event-stream")
		state.wrap(ctx, resp)
		if _, err := io.Copy(io.Discard, resp.Body); err != nil {
			b.Fatal(err)
		}
		if err := resp.Body.Close(); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDeepSeekResponsesHistoryUnchanged(b *testing.B) {
	body := []byte(`{"model":"deepseek-flash","input":[{"role":"user","content":"` + strings.Repeat("plain input ", 4096) + `"}]}`)
	b.ReportAllocs()
	b.SetBytes(int64(len(body)))
	for b.Loop() {
		if _, err := prepareDeepSeekResponsesHistory(body, nil); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDeepSeekResponsesSSETextPassThrough(b *testing.B) {
	body := strings.Repeat("data: {\"type\":\"response.output_text.delta\",\"output_index\":0,\"delta\":\"hello world\"}\n\n", 512)
	b.ReportAllocs()
	b.SetBytes(int64(len(body)))
	for b.Loop() {
		wrapped := wrapDeepSeekResponsesBody(io.NopCloser(strings.NewReader(body)), "text/event-stream", nil)
		if _, err := io.Copy(io.Discard, wrapped); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDeepSeekResponsesHistoryReplay256Calls(b *testing.B) {
	var items []json.RawMessage
	replay := make(map[DeepSeekResponsesCall]DeepSeekResponsesReplay, 256)
	for i := range 256 {
		id := fmt.Sprintf("call-%d", i)
		batch := fmt.Sprintf("batch-%d", i/4)
		items = append(items, json.RawMessage(fmt.Sprintf(`{"type":"function_call","call_id":%q,"arguments":%q}`, id, strings.Repeat("input ", 170))))
		items = append(items, json.RawMessage(fmt.Sprintf(`{"type":"function_call_output","call_id":%q,"output":%q}`, id, strings.Repeat("output ", 146))))
		replay[DeepSeekResponsesCall{OutputType: "function_call_output", CallID: id}] = DeepSeekResponsesReplay{BatchID: batch, Reasoning: json.RawMessage(fmt.Sprintf(`{"type":"reasoning","id":%q,"content":[{"type":"reasoning_text","text":"raw reasoning"}],"summary":[]}`, batch))}
	}
	body := append([]byte(`{"input":`), joinDeepSeekResponsesRaw(items)...)
	body = append(body, '}')
	b.ReportAllocs()
	b.SetBytes(int64(len(body)))
	for b.Loop() {
		deepSeekResponsesHistoryCalls(body)
		if _, err := prepareDeepSeekResponsesHistory(body, replay); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDeepSeekResponsesSSEToolDelta(b *testing.B) {
	body := strings.Repeat("data: {\"type\":\"response.function_call_arguments.delta\",\"output_index\":1,\"delta\":\"{partial tool input}\"}\n\n", 512)
	b.ReportAllocs()
	b.SetBytes(int64(len(body)))
	for b.Loop() {
		wrapped := wrapDeepSeekResponsesBody(io.NopCloser(strings.NewReader(body)), "text/event-stream", nil)
		if _, err := io.Copy(io.Discard, wrapped); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDeepSeekResponsesSSEReasoning(b *testing.B) {
	body := strings.Repeat("data: {\"type\":\"response.reasoning_text.delta\",\"output_index\":0,\"content_index\":0,\"delta\":\"hello world\"}\n\n", 512) + "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"r1\",\"status\":\"completed\",\"output\":[{\"type\":\"reasoning\",\"id\":\"reason1\",\"content\":[]},{\"type\":\"function_call\",\"call_id\":\"a\"}]}}\n\n"
	b.ReportAllocs()
	b.SetBytes(int64(len(body)))
	for b.Loop() {
		wrapped := wrapDeepSeekResponsesBody(io.NopCloser(strings.NewReader(body)), "text/event-stream", nil)
		if _, err := io.Copy(io.Discard, wrapped); err != nil {
			b.Fatal(err)
		}
	}
}
