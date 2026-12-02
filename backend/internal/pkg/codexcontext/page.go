// Package codexcontext recognizes client-supplied Codex context without changing
// the request. Compatibility forwarding and prompt auditing share these rules.
package codexcontext

import (
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
)

var contextTagName = regexp.MustCompile(`^[A-Za-z0-9_]{1,128}$`)

var selectedPageName = regexp.MustCompile(`^codex_apps_selected_page_part_([1-9][0-9]*)_of_([1-9][0-9]*)$`)

// UntrustedOutput recognizes external context carried by Codex as a standalone
// named output. Forwarding and audit extraction share this exact boundary.
func UntrustedOutput(kind, namespace, name, output string, callID any, hasCallID bool) (string, bool) {
	if kind != "function_call_output" || namespace != "agent" {
		return "", false
	}
	if hasCallID {
		id, ok := callID.(string)
		if !ok || strings.TrimSpace(id) != "" {
			return "", false
		}
	}
	if name == "codex_apps_open_page" || selectedPageName.MatchString(name) {
		return PageOutput(kind, namespace, name, output, callID, hasCallID)
	}
	switch name {
	case "browser_info", "browser_tabs", "terminal_info", "goal_objective", "untrusted_context", "ide_context", "untrusted_content", "proposed_plan":
		if !ValidUntrustedContext(name, output) {
			return "", false
		}
		return "<external_" + name + ">" + output + "</external_" + name + ">", true
	}
	tag := "agent_context"
	if contextTagName.MatchString(name) {
		tag = name
	}
	return "<external_" + tag + ">" + output + "</external_" + tag + ">", true
}

func ValidUntrustedContext(name, output string) bool {
	switch name {
	case "browser_info", "browser_tabs", "terminal_info", "goal_objective", "untrusted_context", "ide_context":
		return strings.TrimSpace(output) != ""
	case "untrusted_content":
		return true
	case "proposed_plan":
		return output != ""
	default:
		return ValidPageContext(name, output)
	}
}

// PageOutput accepts only standalone desktop page context, never a model tool
// result identified by a nonempty call ID. The output remains untrusted text.
func PageOutput(kind, namespace, name, output string, callID any, hasCallID bool) (string, bool) {
	if kind != "function_call_output" || namespace != "agent" {
		return "", false
	}
	if hasCallID {
		id, ok := callID.(string)
		if !ok || strings.TrimSpace(id) != "" {
			return "", false
		}
	}
	if !ValidPageContext(name, output) {
		return "", false
	}
	return "<external_" + name + ">\n" + output + "\n</external_" + name + ">", true
}

func ValidPageContext(name, output string) bool {
	if name == "codex_apps_open_page" {
		return ValidPageSnapshot(output)
	}
	parts := selectedPageName.FindStringSubmatch(name)
	if len(parts) != 3 {
		return false
	}
	part, err := strconv.Atoi(parts[1])
	if err != nil {
		return false
	}
	total, err := strconv.Atoi(parts[2])
	if err != nil || part > total {
		return false
	}
	header, snapshot, ok := strings.Cut(output, "\n")
	if !ok || strings.TrimSuffix(header, "\r") != fmt.Sprintf("Companion Page snapshot part %d of %d:", part, total) || strings.TrimSpace(snapshot) == "" {
		return false
	}
	return total > 1 || ValidPageSnapshot(snapshot)
}

func ValidPageSnapshot(text string) bool {
	decoder := json.NewDecoder(strings.NewReader(text))
	if !consumeUniqueValue(decoder) {
		return false
	}
	if _, err := decoder.Token(); err != io.EOF {
		return false
	}
	var snapshot map[string]json.RawMessage
	if json.Unmarshal([]byte(text), &snapshot) != nil {
		return false
	}
	id, exists := snapshot["page_id"]
	if !exists {
		return false
	}
	if strings.TrimSpace(string(id)) == "null" {
		return true
	}
	var value string
	return json.Unmarshal(id, &value) == nil && strings.TrimSpace(value) != ""
}

func consumeUniqueValue(decoder *json.Decoder) bool {
	token, err := decoder.Token()
	if err != nil {
		return false
	}
	delim, ok := token.(json.Delim)
	if !ok {
		return true
	}
	switch delim {
	case '{':
		members := make(map[string]struct{})
		for decoder.More() {
			token, err := decoder.Token()
			key, ok := token.(string)
			if err != nil || !ok {
				return false
			}
			if _, duplicate := members[key]; duplicate {
				return false
			}
			members[key] = struct{}{}
			if !consumeUniqueValue(decoder) {
				return false
			}
		}
		end, err := decoder.Token()
		return err == nil && end == json.Delim('}')
	case '[':
		for decoder.More() {
			if !consumeUniqueValue(decoder) {
				return false
			}
		}
		end, err := decoder.Token()
		return err == nil && end == json.Delim(']')
	default:
		return false
	}
}
