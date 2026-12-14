package service

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/webdelegate"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

type webToolBatch struct {
	IDs   []string               `json:"ids"`
	Steps []webdelegate.Executed `json:"steps"`
}

type WebToolReplayCache interface {
	SaveWebToolBatch(context.Context, []string, []byte) error
	LoadWebToolBatch(context.Context, []string) ([]byte, error)
}

// Only mixed batches need a cross-request store. With stateless clients bind
// the continuation to the visible user message in addition to the tool ID.
func webToolReplayKeys(c *gin.Context, apiKey *APIKey, account *Account, req *webdelegate.Request, ids []string, responseID string) []string {
	if len(ids) == 0 || apiKey == nil || apiKey.GroupID == nil || account == nil {
		return nil
	}
	execution := resolveDeepSeekResponsesIdentity(c, req.Body, apiKey.ID).executionScope
	if execution != "" {
		// An explicit session must never fall through to a shared response ID.
		responseID = ""
	}
	if execution == "" {
		path := "messages"
		if req.Protocol == webdelegate.Responses {
			path = "input"
		}
		input := gjson.GetBytes(req.Body, path)
		message := input.Str
		input.ForEach(func(_, item gjson.Result) bool {
			if item.Get("role").Str != "user" {
				return true
			}
			content := item.Get("content")
			if content.Type == gjson.String {
				message = content.Str
				return true
			}
			content.ForEach(func(_, block gjson.Result) bool {
				if text := block.Get("text").Str; text != "" {
					message = text
				}
				return true
			})
			return true
		})
		if message != "" {
			execution = fmt.Sprintf("message:%x", sha256.Sum256([]byte(message)))
		}
	}
	base := fmt.Sprintf("%d/%d/%d/%d/%s/%q/", apiKey.UserID, apiKey.ID, *apiKey.GroupID, account.ID, req.Protocol, gjson.GetBytes(req.Body, "model").Str)
	var keys []string
	for _, id := range ids[:min(len(ids), 32)] {
		if strings.TrimSpace(id) == "" {
			continue
		}
		if execution != "" {
			keys = append(keys, fmt.Sprintf("%x", sha256.Sum256([]byte(base+execution+"\x00"+id))))
		}
		if responseID != "" {
			keys = append(keys, fmt.Sprintf("%x", sha256.Sum256([]byte(base+"response:"+responseID+"\x00"+id))))
		}
	}
	return keys
}

func (s *OpenAIGatewayService) StoreWebToolBatch(c *gin.Context, key *APIKey, account *Account, req *webdelegate.Request, ids []string, responseID string, steps []webdelegate.Executed) error {
	store, ok := s.cache.(WebToolReplayCache)
	keys := webToolReplayKeys(c, key, account, req, ids, responseID)
	if !ok || len(keys) == 0 {
		return errors.New("mixed web tool continuation unavailable")
	}
	data, err := json.Marshal(webToolBatch{IDs: ids, Steps: steps})
	if err != nil || len(data) > 512<<10 {
		return errors.New("invalid mixed web tool batch")
	}
	return store.SaveWebToolBatch(c.Request.Context(), keys, data)
}

func (s *OpenAIGatewayService) RestoreWebToolBatch(c *gin.Context, key *APIKey, account *Account, req *webdelegate.Request) error {
	store, ok := s.cache.(WebToolReplayCache)
	if !ok {
		return nil
	}
	ids := req.PendingIDs()
	if len(ids) == 0 {
		return nil
	}
	keys := webToolReplayKeys(c, key, account, req, ids, gjson.GetBytes(req.Body, "previous_response_id").Str)
	if len(keys) == 0 {
		return nil
	}
	data, err := store.LoadWebToolBatch(c.Request.Context(), keys)
	if err != nil || len(data) == 0 {
		return err
	}
	var batch webToolBatch
	if err := json.Unmarshal(data, &batch); err != nil {
		return err
	}
	for _, id := range batch.IDs {
		if slices.Contains(ids, id) && req.Restore(id, batch.Steps) {
			break
		}
	}
	return nil
}
