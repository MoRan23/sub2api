package service

import (
	"io"
	"net/http"
	"strings"

	"github.com/tidwall/gjson"
)

// orderCodexResponsesRoutingFields keeps routing fields ahead of large histories
// without re-encoding tool schemas, ciphertext, unknown fields, or JSON numbers.
func orderCodexResponsesRoutingFields(body []byte) []byte {
	root := parseRawJSONView(body)
	if !root.IsObject() {
		return body
	}
	root.Index = 0 // ForEach offsets below refer to root.Raw, including leading whitespace removal.
	type fieldSpan struct {
		start, end, position int
	}
	var routing [3]fieldSpan
	// Three routing fields can split the untouched members into at most four
	// contiguous spans. Keeping these spans avoids parsing large histories twice.
	var remaining [4]fieldSpan
	remainingCount := 0
	inRemainingSpan := false
	seen := uint8(0)
	duplicate := false
	position := 0
	root.ForEach(func(key, value gjson.Result) bool {
		index := codexRoutingFieldIndex(key.Str)
		if index < 0 {
			if !inRemainingSpan {
				remaining[remainingCount].start = key.Index
				remainingCount++
				inRemainingSpan = true
			}
			remaining[remainingCount-1].end = value.Index + len(value.Raw)
			position++
			return true
		}
		inRemainingSpan = false
		bit := uint8(1 << index)
		if seen&bit != 0 {
			duplicate = true
			return false
		}
		seen |= bit
		routing[index] = fieldSpan{key.Index, value.Index + len(value.Raw), position}
		position++
		// With all routing fields already at the front, nothing after them can
		// require a move. Even duplicate keys later must keep the original body.
		return !(seen == 7 && routing[0].position == 0 && routing[1].position == 1 && routing[2].position == 2)
	})
	if duplicate {
		return body
	}
	ordered := true
	nextPosition := 0
	for index, field := range routing {
		if seen&(1<<index) == 0 {
			continue
		}
		ordered = ordered && field.position == nextPosition
		nextPosition++
	}
	if ordered || !gjson.ValidBytes(body) {
		return body
	}

	out := make([]byte, 0, len(body))
	out = append(out, '{')
	appendField := func(start, end int) {
		if len(out) > 1 {
			out = append(out, ',')
		}
		out = append(out, root.Raw[start:end]...)
	}
	for index, field := range routing {
		if seen&(1<<index) != 0 {
			appendField(field.start, field.end)
		}
	}
	for _, field := range remaining[:remainingCount] {
		appendField(field.start, field.end)
	}
	return append(out, '}')
}

func codexRoutingFieldIndex(key string) int {
	switch key {
	case "model":
		return 0
	case "stream":
		return 1
	case "service_tier":
		return 2
	default:
		return -1
	}
}

func prepareCodexResponsesRoutingOrder(request *http.Request, account *Account) error {
	if account == nil || !account.UsesOpenAICodexProtocol() || !isCodexResponsesUpstreamRequest(request) || request.GetBody == nil {
		return nil
	}
	for name, values := range request.Header {
		if !strings.EqualFold(name, "Content-Encoding") {
			continue
		}
		for _, value := range values {
			if strings.TrimSpace(value) != "" {
				return nil
			}
		}
	}
	var body []byte
	switch snapshot := request.Body.(type) {
	case *openAIRequestBodySnapshotReader:
		body = snapshot.snapshot
	default:
		var err error
		body, err = readOpenAIUpstreamRequestBodySnapshot(request)
		if err != nil {
			return err
		}
	}
	ordered := orderCodexResponsesRoutingFields(body)
	if len(body) == 0 || &ordered[0] == &body[0] {
		return nil
	}
	// Reordering owns this new buffer; unlike caller-owned finalizer input it
	// needs no extra clone before becoming the immutable replay snapshot.
	ordered = ordered[:len(ordered):len(ordered)]
	request.Body = newOpenAIRequestBodySnapshotReader(ordered)
	request.GetBody = func() (io.ReadCloser, error) {
		return newOpenAIRequestBodySnapshotReader(ordered), nil
	}
	request.ContentLength = int64(len(ordered))
	deleteOpenAIHeaderEqualFold(request.Header, "Content-Length")
	return nil
}
