package service

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

func isDeepSeekWebToolAccount(account *Account, model string) bool {
	if account == nil || account.Type != AccountTypeAPIKey {
		return false
	}
	return account.Platform == PlatformDeepseek || targetsDeepSeekAPIHost(account) || strings.HasPrefix(strings.ToLower(strings.TrimSpace(model)), "deepseek-")
}

func isDeepSeekFlashWebToolModel(model string) bool {
	switch strings.ToLower(strings.TrimSpace(model)) {
	case "deepseek-flash", "deepseek-flash-cyber":
		return true
	}
	return false
}

func isStandardResponsesWebSearch(typ string) bool {
	switch typ {
	case "web_search", "web_search_preview", "web_search_preview_2025_03_11":
		return true
	}
	return false
}

// normalizeDeepSeekResponsesWebTools only rewrites declarations. Input items,
// signatures and citations remain raw JSON for lossless conversation replay.
func normalizeDeepSeekResponsesWebTools(body []byte, model string) ([]byte, bool, error) {
	root := parseRawJSONView(body)
	tools := root.Get("tools")
	if !tools.IsArray() {
		return body, false, nil
	}
	flash := isDeepSeekFlashWebToolModel(model) || root.Get("model").String() == "deepseek-flash-cyber"
	native := false
	convert := false
	var validationErr error
	tools.ForEach(func(_, tool gjson.Result) bool {
		typ := tool.Get("type").String()
		isNative := typ == "deepseek_web_search" || typ == "deepseek_read_url"
		if (isNative || isStandardResponsesWebSearch(typ)) && tool.Get("external_web_access").Type == gjson.False {
			validationErr = fmt.Errorf("DeepSeek web tools require live search; external_web_access must be true")
			return false
		}
		native = native || isNative
		convert = convert || flash && isStandardResponsesWebSearch(typ)
		return true
	})
	if validationErr != nil {
		return body, false, validationErr
	}
	if !native && !convert {
		return body, false, nil
	}
	choice := root.Get("tool_choice")
	if choice.String() == "required" || choice.IsObject() && choice.Get("type").String() != "function" && choice.Get("type").String() != "custom" && choice.Get("type").String() != "tool_search" {
		return body, false, fmt.Errorf("DeepSeek native web tools cannot preserve this forced tool_choice; use auto, none, or a named client function")
	}
	tools.ForEach(func(_, tool gjson.Result) bool {
		typ := tool.Get("type").String()
		if !isStandardResponsesWebSearch(typ) {
			return true
		}
		if !flash {
			validationErr = fmt.Errorf("DeepSeek native web tools cannot be mixed with standard web_search for this model")
			return false
		}
		tool.ForEach(func(key, value gjson.Result) bool {
			switch key.String() {
			case "type":
				return true
			case "external_web_access":
				if value.Type == gjson.True {
					return true
				}
				validationErr = fmt.Errorf("DeepSeek Flash web_search requires live search; external_web_access must be true")
			default:
				if value.Type == gjson.Null {
					return true
				}
				validationErr = fmt.Errorf("DeepSeek Flash native web_search does not support %s; remove it or use a compatible search endpoint", key.String())
			}
			return validationErr == nil
		})
		return validationErr == nil
	})
	if validationErr != nil {
		return body, false, validationErr
	}
	seen := make(map[string]bool, 2)
	hasNativeSearch := false
	tools.ForEach(func(_, tool gjson.Result) bool {
		hasNativeSearch = hasNativeSearch || tool.Get("type").String() == "deepseek_web_search"
		return true
	})
	updated := make([]json.RawMessage, 0, len(tools.Array())+1)
	changed := false
	tools.ForEach(func(_, tool gjson.Result) bool {
		typ := tool.Get("type").String()
		if isStandardResponsesWebSearch(typ) {
			changed = true
			if !hasNativeSearch && !seen["deepseek_web_search"] {
				updated = append(updated, json.RawMessage(`{"type":"deepseek_web_search"}`))
				seen["deepseek_web_search"] = true
			}
			return true
		}
		if typ == "deepseek_web_search" || typ == "deepseek_read_url" {
			if seen[typ] {
				changed = true
				return true
			}
			seen[typ] = true
		}
		updated = append(updated, json.RawMessage(tool.Raw))
		return true
	})
	if convert && !seen["deepseek_read_url"] {
		updated = append(updated, json.RawMessage(`{"type":"deepseek_read_url"}`))
		changed = true
	}
	if !changed {
		return body, true, nil
	}
	encoded, err := json.Marshal(updated)
	if err != nil {
		return body, false, err
	}
	normalized, err := sjson.SetRawBytes(body, "tools", encoded)
	return normalized, true, err
}

func hasDeepSeekWebToolPayload(body []byte) bool {
	root := parseRawJSONView(body)
	found := false
	root.Get("tools").ForEach(func(_, tool gjson.Result) bool {
		typ := tool.Get("type").String()
		found = isStandardResponsesWebSearch(typ) || strings.HasPrefix(typ, "web_search_") || typ == "deepseek_web_search" || typ == "deepseek_read_url"
		return !found
	})
	if found {
		return true
	}
	isHistory := func(item gjson.Result) bool {
		switch item.Get("type").String() {
		case "web_search_call", "web_search_tool_result", "web_fetch_tool_result":
			return true
		case "server_tool_use":
			switch item.Get("name").String() {
			case "web_search", "web_fetch", "deepseek_web_search", "deepseek_read_url":
				return true
			}
		}
		return item.Get("server_tool_calls").Exists()
	}
	for _, field := range []string{"input", "messages"} {
		root.Get(field).ForEach(func(_, item gjson.Result) bool {
			found = isHistory(item)
			if found {
				return false
			}
			item.Get("content").ForEach(func(_, part gjson.Result) bool {
				found = isHistory(part)
				return !found
			})
			return !found
		})
		if found {
			return true
		}
	}
	return false
}

func validateDeepSeekWebToolProtocol(account *Account, body []byte, model, inbound, upstream string) error {
	if inbound == upstream || !isDeepSeekWebToolAccount(account, model) || !hasDeepSeekWebToolPayload(body) {
		return nil
	}
	return fmt.Errorf("DeepSeek web tools require matching client and upstream protocols (%s -> %s would lose search history); configure the matching upstream endpoint", inbound, upstream)
}

func writeDeepSeekWebToolError(c *gin.Context, inbound string, err error) error {
	MarkOpsClientBusinessLimited(c, OpsClientBusinessLimitedReasonLocalPolicyDenied)
	if inbound == APIProtocolAnthropic {
		writeAnthropicError(c, http.StatusBadRequest, "invalid_request_error", err.Error())
		return err
	}
	writeChatCompletionsError(c, http.StatusBadRequest, "invalid_request_error", err.Error())
	return err
}
