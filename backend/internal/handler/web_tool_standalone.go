package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/Wei-Shaw/sub2api/internal/pkg/webdelegate"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/google/uuid"
	"github.com/tidwall/gjson"
)

// This request is itself the tool call. Only the target has a physical
// upstream call, reservation and usage row. Never run a primary model turn.
func (e *webExecution) standalone(ctx context.Context, operation string, body []byte) (*service.DeepSeekToolResponse, error) {
	var q webdelegate.Query
	switch operation {
	case webdelegate.Alpha:
		session := strings.TrimSpace(gjson.GetBytes(body, "id").Str)
		id := e.parent
		if session != "" {
			scope := fmt.Appendf(nil, "web:alpha:%d:%d:%d:%d:%s", e.key.UserID, e.key.ID, e.key.Group.ID, e.cfg.TargetGroupID, session)
			id = uuid.NewSHA1(uuid.NameSpaceURL, scope).String()
		}
		q = webdelegate.StandaloneAlpha(body, id)
	default:
		q = webdelegate.StandaloneDeepSeek(operation, body)
	}
	result := e.execute(ctx, q, 1)
	if result.Cause != nil {
		if rejection, ok := result.Cause.(*deepSeekToolHTTPError); ok && q.IsNative(webdelegate.Direct) {
			return &service.DeepSeekToolResponse{StatusCode: rejection.status, Body: result.Native}, rejection
		}
		return nil, result.Cause
	}
	if result.Error != "" {
		status := http.StatusBadGateway
		switch result.Error {
		case "web_tool_blocked":
			status = http.StatusForbidden
		case "target_unavailable", "no_available_provider", "reference_storage_unavailable":
			status = http.StatusServiceUnavailable
		case "search_timeout":
			status = http.StatusGatewayTimeout
		case "invalid_search_commands":
			status = http.StatusBadRequest
		}
		return nil, &deepSeekToolHTTPError{status, "Delegated web tool: " + result.Error}
	}
	return &service.DeepSeekToolResponse{StatusCode: http.StatusOK, Body: q.StandaloneResponse(result)}, nil
}

// Convert each operation once using the existing reference store. A partially
// completed batch must never be replayed wholesale on the next provider.
func (e *webExecution) alphaViaDeepSeek(ctx context.Context, pricing *service.WebToolPricing, q webdelegate.Query, round int) webdelegate.Result {
	if e.handler.deepSeekAlpha == nil {
		return webdelegate.Result{Error: "reference_storage_unavailable"}
	}
	scope := service.DeepSeekAlphaScope{UserID: e.key.UserID, APIKeyID: e.key.ID, GroupID: e.key.Group.ID}
	var completed atomic.Bool
	var firstFailure sync.Once
	var failure webdelegate.Result
	response, err := e.handler.deepSeekAlpha.Execute(ctx, scope, q.Payload(webdelegate.Alpha, "", ""), func(ctx context.Context, operation string, payload []byte) ([]byte, error) {
		tool := webdelegate.StandaloneDeepSeek(operation, payload)
		result := e.dispatch(ctx, pricing, tool, round)
		if result.Error != "" {
			firstFailure.Do(func() { failure = result })
			return nil, errors.New(result.Error)
		}
		completed.Store(true)
		return tool.StandaloneResponse(result), nil
	})
	if errors.Is(err, service.ErrDeepSeekAlphaReferenceStorageUnavailable) {
		return webdelegate.Result{Error: "reference_storage_unavailable"}
	}
	if err != nil {
		return webdelegate.Result{Error: "invalid_search_commands"}
	}
	if !completed.Load() && failure.Error != "" {
		return failure
	}
	data, err := json.Marshal(response)
	if err != nil {
		return webdelegate.Result{Error: "invalid_tool_result"}
	}
	return webdelegate.Result{Native: data}
}
