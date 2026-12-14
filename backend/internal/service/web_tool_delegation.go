package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
)

const WebToolDelegationKey = "web_tool_delegation"

// A zero TargetGroupID selects the group of this request, not the first
// membership of a shared account.
type WebToolDelegationConfig struct {
	Enabled            bool   `json:"enabled"`
	TargetGroupID      int64  `json:"target_group_id,omitempty"`
	Provider           string `json:"provider"`
	OpenAIModel        string `json:"openai_model,omitempty"`
	AllowModelFallback bool   `json:"allow_model_fallback"`
	MaxRounds          int    `json:"max_rounds"`
}

func (a *Account) WebToolConfig() (WebToolDelegationConfig, error) {
	if a == nil || a.Extra[WebToolDelegationKey] == nil {
		return WebToolDelegationConfig{}, nil
	}
	cfg := WebToolDelegationConfig{Provider: "auto", MaxRounds: 5, AllowModelFallback: true}
	data, err := json.Marshal(a.Extra[WebToolDelegationKey])
	if err != nil || json.Unmarshal(data, &cfg) != nil {
		return WebToolDelegationConfig{}, errors.New("invalid web_tool_delegation settings")
	}
	if !cfg.Enabled {
		return WebToolDelegationConfig{}, nil
	}
	cfg.OpenAIModel = strings.TrimSpace(cfg.OpenAIModel)
	if cfg.Provider != "auto" && cfg.Provider != PlatformDeepseek && cfg.Provider != PlatformOpenAI {
		return WebToolDelegationConfig{}, errors.New("invalid web tool provider")
	}
	if cfg.TargetGroupID < 0 || cfg.MaxRounds < 1 || cfg.MaxRounds > 10 {
		return WebToolDelegationConfig{}, errors.New("invalid web tool group or round limit (1–10)")
	}
	if cfg.Provider == PlatformOpenAI && cfg.OpenAIModel == "" {
		return WebToolDelegationConfig{}, errors.New("OpenAI search model is required")
	}
	return cfg, nil
}

func (s *adminServiceImpl) validateWebToolDelegation(ctx context.Context, account *Account) error {
	cfg, err := account.WebToolConfig()
	if err != nil {
		return infraerrors.BadRequest("INVALID_WEB_TOOL_DELEGATION", err.Error())
	}
	if !cfg.Enabled || cfg.TargetGroupID == 0 {
		return nil
	}
	group, err := s.groupRepo.GetByIDLite(ctx, cfg.TargetGroupID)
	if err != nil && !errors.Is(err, ErrGroupNotFound) {
		return err
	}
	if group == nil || !group.IsActive() || (group.Platform != PlatformDeepseek && group.Platform != PlatformOpenAI && group.Platform != PlatformComposite) {
		return infraerrors.BadRequest("INVALID_WEB_TOOL_TARGET", "Web tool target must be an active DeepSeek, OpenAI or composite group")
	}
	if group.Platform != PlatformComposite && cfg.Provider != "auto" && cfg.Provider != group.Platform {
		return infraerrors.BadRequest("INVALID_WEB_TOOL_PROVIDER", "Web tool provider is incompatible with the target group")
	}
	if group.Platform == PlatformOpenAI && cfg.OpenAIModel == "" {
		return infraerrors.BadRequest("WEB_TOOL_MODEL_REQUIRED", "OpenAI search model is required")
	}
	return nil
}

// WebToolDelegation contains scalar billing evidence only. Never persist tool
// arguments, URLs, search results or text from model turns in this field.
type WebToolDelegation struct {
	ParentID      string  `json:"parent_id"`
	Round         int     `json:"round"`
	Operation     string  `json:"operation"`
	TargetGroupID int64   `json:"target_group_id,omitempty"`
	TargetGroup   string  `json:"target_group,omitempty"`
	Provider      string  `json:"provider,omitempty"`
	Mode          string  `json:"mode,omitempty"`
	Calls         int     `json:"calls"`
	UnitPrice     float64 `json:"unit_price,omitempty"`
	ToolCost      float64 `json:"tool_cost"`
	TokenCost     float64 `json:"token_cost"`
	Failure       string  `json:"failure,omitempty"`
}

func (d *WebToolDelegation) snapshot() *WebToolDelegation {
	if d == nil {
		return nil
	}
	copy := *d
	copy.ParentID = strings.Clone(d.ParentID)
	copy.TargetGroup = strings.Clone(d.TargetGroup)
	copy.Provider = strings.Clone(d.Provider)
	copy.Operation = strings.Clone(d.Operation)
	copy.Mode = strings.Clone(d.Mode)
	copy.Failure = strings.Clone(d.Failure)
	return &copy
}

func (r *ForwardResult) AttachWebToolTurns(detail *WebToolDelegation, prior []*ForwardResult) {
	r.WebToolDelegation = detail
	r.WebToolTurns = prior
	r.RequestID = fmt.Sprintf("web_turn:%s:%d", detail.ParentID, detail.Round)
}

func (r *OpenAIForwardResult) AttachWebToolTurns(detail *WebToolDelegation, prior []*OpenAIForwardResult) {
	r.WebToolDelegation = detail
	r.WebToolTurns = prior
	r.RequestID = fmt.Sprintf("web_turn:%s:%d", detail.ParentID, detail.Round)
}
