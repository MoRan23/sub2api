package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

const OpenAIEndpointCapabilityDeepSeekTools OpenAIEndpointCapability = "deepseek_tools"

// DeepSeekToolResponse is kept only until the HTTP/Alpha response is delivered.
// Billing retains scalar evidence, never Body or upstream headers.
type DeepSeekToolResponse struct {
	StatusCode int
	Body       []byte
	CallID     string
	Duration   time.Duration
	Billable   bool
}

func deepSeekToolResponseBillable(operation string, body []byte) (bool, error) {
	switch operation {
	case "search":
		var response struct {
			Results *[]json.RawMessage `json:"results"`
			Error   json.RawMessage    `json:"error"`
		}
		if err := json.Unmarshal(body, &response); err != nil || response.Results == nil || (len(response.Error) > 0 && string(response.Error) != "null") {
			return false, errors.New("invalid DeepSeek Search response")
		}
		for _, result := range *response.Results {
			if len(result) == 0 || result[0] != '{' {
				return false, errors.New("invalid DeepSeek Search result")
			}
		}
		return len(*response.Results) > 0, nil
	case "fetch":
		var response struct {
			Content *string         `json:"content"`
			Error   json.RawMessage `json:"error"`
		}
		if err := json.Unmarshal(body, &response); err != nil || response.Content == nil || (len(response.Error) > 0 && string(response.Error) != "null") {
			return false, errors.New("invalid DeepSeek Fetch response")
		}
		return strings.TrimSpace(*response.Content) != "", nil
	}
	return false, errors.New("unsupported DeepSeek tool operation")
}

// ForwardDeepSeekTool makes one physical call. Callers own bounded scheduling
// retries and settle only a complete nonempty HTTP 200 response.
func (s *OpenAIGatewayService) ForwardDeepSeekTool(ctx context.Context, c *gin.Context, account *Account, operation string, body []byte) (*DeepSeekToolResponse, error) {
	if !account.SupportsOpenAIEndpointCapability(OpenAIEndpointCapabilityDeepSeekTools) {
		return nil, errors.New("account does not support DeepSeek tools")
	}
	if operation != "search" && operation != "fetch" {
		return nil, errors.New("unsupported DeepSeek tool operation")
	}
	baseURL, err := s.validateUpstreamBaseURL(account.GetOpenAIBaseURL())
	if err != nil {
		return nil, err
	}
	token, _, err := s.GetAccessToken(ctx, account)
	if err != nil {
		return nil, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, buildOpenAIEndpointURL(baseURL, "/v1/tools/"+operation), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json")
	result := &DeepSeekToolResponse{CallID: uuid.NewString()}
	started := time.Now()
	response, err := s.doOpenAIUpstream(request, OpenAIOutboundRouteForAccount(c, account).ProxyURL, account)
	if err != nil {
		return nil, s.handleOpenAIUpstreamTransportError(ctx, c, account, err, true)
	}
	defer response.Body.Close()
	result.StatusCode = response.StatusCode
	result.Body, err = readUpstreamResponseBodyLimited(response.Body, resolveUpstreamResponseReadLimit(s.cfg))
	result.Duration = time.Since(started)
	if err != nil {
		if errors.Is(err, ErrUpstreamResponseBodyTooLarge) {
			return nil, fmt.Errorf("read DeepSeek tool response: %w", err)
		}
		return nil, s.handleOpenAIUpstreamTransportError(ctx, c, account, err, true)
	}
	if response.StatusCode == http.StatusOK {
		result.Billable, err = deepSeekToolResponseBillable(operation, result.Body)
		if err != nil {
			return nil, err
		}
		return result, nil
	}
	if marked, _, _ := detectOpenAICyberPolicy(result.Body); marked {
		return result, nil
	}
	if response.StatusCode == http.StatusTooManyRequests || response.StatusCode >= http.StatusInternalServerError || response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden {
		response.Body = io.NopCloser(bytes.NewReader(result.Body))
		disabled := s.handleFailoverSideEffects(ctx, response, account, result.Body, "")
		retryable := !disabled && account.IsPoolMode() && account.IsPoolModeRetryableStatus(response.StatusCode)
		message := sanitizeUpstreamErrorMessage(extractUpstreamErrorMessage(result.Body))
		return nil, newOpenAIUpstreamFailoverError(response.StatusCode, response.Header, result.Body, message, retryable)
	}
	return result, nil
}
