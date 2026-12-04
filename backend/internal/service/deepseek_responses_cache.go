package service

import (
	"context"
	"encoding/json"
	"time"
)

const (
	DeepSeekResponsesReplayTTL               = 7 * 24 * time.Hour
	DeepSeekResponsesReplayMaxCalls          = 256
	DeepSeekResponsesReplayMaxReasoningBytes = 64 * 1024
)

type DeepSeekResponsesCall struct {
	OutputType string
	CallID     string
}

type DeepSeekResponsesReplay struct {
	BatchID   string
	Reasoning json.RawMessage
}

// DeepSeekResponsesReplayCache is an optional capability of the gateway cache.
// The caller supplies a scope containing its authenticated execution identity.
type DeepSeekResponsesReplayCache interface {
	LoadDeepSeekResponsesReplay(ctx context.Context, scope string, calls []DeepSeekResponsesCall) (map[DeepSeekResponsesCall]DeepSeekResponsesReplay, error)
	StoreDeepSeekResponsesReplay(ctx context.Context, scope string, batchID string, calls []DeepSeekResponsesCall, reasoning json.RawMessage) error
}
