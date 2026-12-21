package service

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/claude"
	mm "github.com/Wei-Shaw/sub2api/internal/pkg/multimodal"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/tidwall/gjson"
)

type multimodalProbe struct {
	model     mm.Model
	operation string
	spec      mm.Spec
}

func (s *AccountTestService) multimodalProbes(ctx context.Context, a *Account) (map[string]multimodalProbe, error) {
	if s.openAIGatewayService == nil || s.openAIGatewayService.Multimodal == nil || a.Type != AccountTypeAPIKey || a.GetOpenAIProtocolAPIKey() == "" {
		return nil, ErrMediaUpstream
	}
	svc := s.openAIGatewayService.Multimodal
	states, err := svc.load(ctx, []int64{a.ID})
	if err != nil {
		return nil, err
	}
	state := states[a.ID]
	if state.Revision != mediaRevision(a) || state.Catalog.Version == "" {
		state, err = svc.syncAccount(ctx, a)
		if err != nil {
			return nil, err
		}
	}
	if strings.Contains(state.LastError, "authorization") {
		return nil, ErrMediaUpstream
	}
	plan, err := a.MultimodalPlan()
	if err != nil {
		return nil, err
	}
	candidate := mediaAccount{account: a, catalog: state.Catalog}
	probes := make(map[string]multimodalProbe)
	now := time.Now()
	for name := range candidate.names() {
		m := state.Catalog.Models[a.GetMappedModel(name)]
		if m.Pending {
			continue
		}
		m.Protocols = m.SupportedProtocols()
		for _, op := range m.Protocols {
			p := multimodalProbe{model: m, operation: op}
			switch {
			case m.Kind == mm.Text && isNativeUpstreamProtocol(op):
			case m.Kind == mm.Image && op == "images/generations", m.Kind == mm.Video && op == "videos/tasks":
				p.spec = m.TestSpec(op)
			default:
				continue
			}
			if plan.AllowPaid || plan.Covers(m.ID, p.spec, now) {
				probes[name] = p
			}
			break
		}
	}
	return probes, nil
}

type MultimodalTestModel struct {
	claude.Model
	Protocols []string `json:"protocols,omitempty"`
}

func (s *AccountTestService) FetchMultimodalTestModels(ctx context.Context, a *Account) ([]MultimodalTestModel, error) {
	probes, err := s.multimodalProbes(ctx, a)
	if err != nil {
		return nil, err
	}
	models := make([]MultimodalTestModel, 0, len(probes))
	for name, p := range probes {
		label := name
		if p.spec.Resolution != "" {
			label += " · " + p.spec.Resolution
		}
		if p.spec.Seconds > 0 {
			label += fmt.Sprintf(" · %gs", p.spec.Seconds)
		}
		row := MultimodalTestModel{Model: claude.Model{ID: name, Type: p.model.Kind, DisplayName: label}}
		if p.model.Kind == mm.Text {
			row.Protocols = p.model.Protocols
		}
		models = append(models, row)
	}
	sort.Slice(models, func(i, j int) bool { return models[i].ID < models[j].ID })
	return models, nil
}

func (s *AccountTestService) testMultimodalModel(c *gin.Context, a *Account, name, prompt, protocol string) error {
	ctx, cancel := context.WithTimeout(c.Request.Context(), 10*time.Minute)
	defer cancel()
	probes, err := s.multimodalProbes(ctx, a)
	if err != nil {
		return s.sendErrorAndEnd(c, "Cannot load the account's model catalog")
	}
	p, ok := probes[name]
	if !ok {
		return s.sendErrorAndEnd(c, "Model unavailable for this account or plan")
	}
	if protocol != "" {
		if p.model.Kind != mm.Text || !slices.Contains(p.model.Protocols, protocol) {
			return s.sendErrorAndEnd(c, "Unsupported test protocol for this model")
		}
		p.operation = protocol
	}
	prompt = strings.TrimSpace(prompt)
	if prompt == "" {
		prompt = map[string]string{mm.Text: defaultGeminiTextTestPrompt, mm.Image: defaultOpenAIImageTestPrompt, mm.Video: defaultGrokVideoTestPrompt}[p.model.Kind]
	}
	s.sendEvent(c, TestEvent{Type: "test_start", Model: name, Code: p.operation})
	switch p.model.Kind {
	case mm.Text:
		err = s.testMultimodalText(ctx, c, a, p, prompt)
	default:
		err = s.testMultimodalMedia(ctx, c, a, p, prompt)
	}
	if err != nil {
		var status mediaHTTPError
		switch {
		case errors.As(err, &status):
			return s.sendErrorAndEnd(c, fmt.Sprintf("Model test failed: HTTP %d", status))
		case errors.Is(err, context.DeadlineExceeded):
			return s.sendErrorAndEnd(c, "Model test timed out. A submitted task may still be running.")
		case errors.Is(err, errMultimodalTestTask):
			return s.sendErrorAndEnd(c, "Generation task failed or was cancelled")
		case errors.Is(err, mm.ErrSpec):
			return s.sendErrorAndEnd(c, "Test parameters do not match the model or account plan")
		default:
			return s.sendErrorAndEnd(c, "Model test failed: no valid output received")
		}
	}
	s.sendEvent(c, TestEvent{Type: "test_complete", Success: true, Model: name, Code: "model"})
	return nil
}

func (s *AccountTestService) testMultimodalText(ctx context.Context, c *gin.Context, a *Account, p multimodalProbe, prompt string) error {
	messages := []map[string]string{{"role": "user", "content": prompt}}
	body := struct {
		Model           string              `json:"model"`
		Stream          bool                `json:"stream"`
		Messages        []map[string]string `json:"messages,omitempty"`
		Input           string              `json:"input,omitempty"`
		MaxTokens       int                 `json:"max_tokens,omitempty"`
		MaxOutputTokens int                 `json:"max_output_tokens,omitempty"`
	}{Model: p.model.ID}
	path := "/v1/chat/completions"
	headers := http.Header{}
	switch p.operation {
	case APIProtocolResponses:
		path = "/v1/responses"
		body.Input, body.MaxOutputTokens = prompt, 1024
	case APIProtocolAnthropic:
		path = "/v1/messages"
		headers.Set("Anthropic-Version", "2023-06-01")
		body.Messages, body.MaxTokens = messages, 1024
	case APIProtocolChatCompletions:
		body.Messages, body.MaxTokens = messages, 1024
	default:
		return mm.ErrSpec
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	resp, err := s.openAIGatewayService.Multimodal.request(ctx, a, http.MethodPost, path, bytes.NewReader(raw), headers)
	if err != nil {
		return err
	}
	beginAccountTestResponseInfo(c, a, resp.Header)
	data, err := mediaJSON(resp, nil)
	if err != nil {
		return err
	}
	observeAccountTestResponseInfo(c, data)
	root := gjson.ParseBytes(data)
	if root.Get("error").IsObject() || root.Get("type").String() == "error" {
		return ErrMediaUpstream
	}
	var text strings.Builder
	writeParts := func(parts gjson.Result) {
		if parts.Type == gjson.String {
			text.WriteString(parts.String())
			return
		}
		for _, part := range parts.Array() {
			switch part.Get("type").String() {
			case "output_text", "text":
				text.WriteString(part.Get("text").String())
			}
		}
	}
	switch p.operation {
	case APIProtocolResponses:
		if status := root.Get("status").String(); status != "" && status != "completed" {
			return ErrMediaUpstream
		}
		for _, item := range root.Get("output").Array() {
			if item.Get("type").String() == "message" {
				writeParts(item.Get("content"))
			}
		}
		if text.Len() == 0 {
			writeParts(root.Get("output_text"))
		}
	case APIProtocolAnthropic:
		writeParts(root.Get("content"))
	case APIProtocolChatCompletions:
		writeParts(root.Get("choices.0.message.content"))
	}
	if strings.TrimSpace(text.String()) == "" {
		return ErrMediaUpstream
	}
	s.sendEvent(c, TestEvent{Type: "content", Text: text.String()})
	return nil
}

func (s *AccountTestService) testMultimodalMedia(ctx context.Context, c *gin.Context, a *Account, p multimodalProbe, prompt string) error {
	params := struct {
		Prompt     string  `json:"prompt"`
		Size       string  `json:"size,omitempty"`
		Resolution string  `json:"resolution,omitempty"`
		Duration   float64 `json:"duration,omitempty"`
	}{Prompt: prompt}
	switch p.model.Kind {
	case mm.Image:
		params.Size = p.spec.Resolution
	case mm.Video:
		params.Resolution, params.Duration = p.spec.Resolution, p.spec.Seconds
	}
	raw, err := json.Marshal(params)
	if err != nil {
		return err
	}
	payload, spec, err := p.model.Prepare(p.operation, raw)
	if err != nil {
		return err
	}
	plan, err := a.MultimodalPlan()
	if err != nil || !plan.AllowPaid && !plan.Covers(p.model.ID, spec, time.Now()) {
		return mm.ErrSpec
	}
	svc := s.openAIGatewayService.Multimodal
	data, err := svc.json(ctx, a, http.MethodPost, mediaPrefix+p.operation, payload, uuid.NewString())
	if err != nil {
		return err
	}
	task := &MediaTask{Snapshot: MediaSnapshot{Offer: mm.Offer{Kind: p.model.Kind}}}
	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()
	for {
		result := mm.TaskEnvelope(data)
		if !task.bindRemoteID(result) || result.Get("error").IsObject() {
			return ErrMediaUpstream
		}
		status := result.Get("status").String()
		switch status {
		case "succeeded", "completed":
			task.Result.Files = mediaFiles(p.model.Kind, result)
			return s.previewMultimodalResult(ctx, c, a, task)
		case "failed", "cancelled", "canceled", "expired", "error":
			return errMultimodalTestTask
		}
		if task.Attempts == 0 {
			s.sendEvent(c, TestEvent{Type: "status", Code: "generating"})
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			task.Attempts++
			if _, err := io.WriteString(c.Writer, ": waiting\n\n"); err != nil {
				return err
			}
			c.Writer.Flush()
		}
		data, err = svc.json(ctx, a, http.MethodGet, remoteTask(task), nil, "")
		if err != nil {
			return err
		}
	}
}

var errMultimodalTestTask = errors.New("generation failed or cancelled")

func (s *AccountTestService) previewMultimodalResult(ctx context.Context, c *gin.Context, a *Account, task *MediaTask) error {
	resp, err := s.openAIGatewayService.Multimodal.readMediaFile(ctx, a, task, "", "")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ErrMediaUpstream
	}
	const previewLimit = 16 << 20
	data, err := io.ReadAll(io.LimitReader(resp.Body, previewLimit+1))
	if err != nil {
		return err
	}
	kind := task.Snapshot.Offer.Kind
	mime := http.DetectContentType(data)
	if !strings.HasPrefix(mime, kind+"/") {
		return ErrMediaUpstream
	}
	if len(data) > previewLimit {
		s.sendEvent(c, TestEvent{Type: "status", Code: "preview_too_large"})
		return nil
	}
	url := "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(data)
	event := TestEvent{Type: kind, MimeType: mime}
	switch kind {
	case mm.Image:
		event.ImageURL = url
	case mm.Video:
		event.VideoURL = url
	}
	s.sendEvent(c, event)
	return nil
}
