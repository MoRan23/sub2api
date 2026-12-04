package service

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
)

const deepSeekResponsesCacheTimeout = 2 * time.Second

type deepSeekResponsesReplayState struct {
	cache                   DeepSeekResponsesReplayCache
	scope                   string
	accountID               int64
	suppressReasoningReplay bool
}

func deepSeekResponsesHTTPEnabled(c *gin.Context, account *Account, model, upstreamProtocol string, compact bool) bool {
	return account != nil && account.Type == AccountTypeAPIKey &&
		(account.Platform == PlatformOpenAI || account.Platform == PlatformDeepseek) &&
		GetOpenAIClientTransport(c) == OpenAIClientTransportHTTP && !compact &&
		upstreamProtocol == APIProtocolResponses && strings.HasPrefix(strings.ToLower(strings.TrimSpace(model)), "deepseek-")
}

func deepSeekResponsesReplayScope(c *gin.Context, account *Account, model, executionScope string) string {
	if c == nil || account == nil || account.ID <= 0 || executionScope == "" {
		return ""
	}
	key := getAPIKeyFromContext(c)
	if key == nil || key.ID <= 0 || key.UserID <= 0 {
		return ""
	}
	groupID := int64(0)
	if key.GroupID != nil {
		groupID = *key.GroupID
	}
	seed := fmt.Sprintf("%d\x00%d\x00%d\x00%s\x00%s\x00%d", key.UserID, key.ID, groupID, executionScope, model, account.ID)
	return fmt.Sprintf("%x", sha256.Sum256([]byte(seed)))
}

func (s *OpenAIGatewayService) newDeepSeekResponsesReplayState(c *gin.Context, account *Account, model, executionScope string, suppressReasoningReplay bool) *deepSeekResponsesReplayState {
	state := &deepSeekResponsesReplayState{accountID: account.ID, suppressReasoningReplay: suppressReasoningReplay}
	state.scope = deepSeekResponsesReplayScope(c, account, model, executionScope)
	if state.scope != "" {
		state.cache, _ = s.cache.(DeepSeekResponsesReplayCache)
	}
	return state
}

func (state *deepSeekResponsesReplayState) prepare(ctx context.Context, body []byte) ([]byte, error) {
	var replay map[DeepSeekResponsesCall]DeepSeekResponsesReplay
	if state.cache != nil {
		calls := deepSeekResponsesHistoryCalls(body)
		if len(calls) > 0 {
			cacheCtx, cancel := context.WithTimeout(ctx, deepSeekResponsesCacheTimeout)
			loaded, err := state.cache.LoadDeepSeekResponsesReplay(cacheCtx, state.scope, calls)
			cancel()
			if err != nil {
				state.logCacheFailure("load", err)
			}
			if err == nil {
				replay = loaded
			}
			if err == nil && state.suppressReasoningReplay {
				// The shared ingress filter removes the compatible-provider "none"
				// placeholder. Retain batch ordering without restoring its reasoning.
				replay = make(map[DeepSeekResponsesCall]DeepSeekResponsesReplay, len(loaded))
				for call, cached := range loaded {
					replay[call] = DeepSeekResponsesReplay{BatchID: cached.BatchID}
				}
			}
		}
	}
	return prepareDeepSeekResponsesHistory(body, replay)
}

func (state *deepSeekResponsesReplayState) wrap(resp *http.Response) {
	if state == nil {
		return
	}
	resp.Body = wrapDeepSeekResponsesBody(resp.Body, resp.Header.Get("Content-Type"), func(batchID string, calls []DeepSeekResponsesCall, reasoning json.RawMessage) {
		if state.cache == nil {
			return
		}
		// The callback runs while the current response is consumed, before its
		// terminal reaches the client. Freeze the attempt scope and bound Redis
		// independently of a downstream disconnect; no extra draining is started.
		cacheCtx, cancel := context.WithTimeout(context.Background(), deepSeekResponsesCacheTimeout)
		defer cancel()
		if err := state.cache.StoreDeepSeekResponsesReplay(cacheCtx, state.scope, batchID, calls, reasoning); err != nil {
			state.logCacheFailure("store", err)
		}
	})
}

func (state *deepSeekResponsesReplayState) logCacheFailure(operation string, err error) {
	logger.L().Warn("deepseek responses replay cache failed",
		zap.String("operation", operation),
		zap.Int64("account_id", state.accountID),
		zap.String("error_type", fmt.Sprintf("%T", err)),
	)
}
