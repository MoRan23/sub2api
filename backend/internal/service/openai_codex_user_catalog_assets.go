package service

import (
	"bytes"
	_ "embed"
	"encoding/json"

	"github.com/tidwall/sjson"
)

// Complete offline fallback verified against local Codex 0.177.4, retaining
// the local Daybreak descriptors and GPT-6.2 Sol audio declaration.
// Unlike the legacy synthesis defaults, this preserves every official field,
// including instructions and explicit nulls. It is metadata, not account access
// evidence, and must never be observed by the OAuth capability cache.
//
//go:embed openai_codex_official_catalog.json
var bundledOfficialCodexCatalogBaseJSON []byte

// Index the complete bundled descriptors once, retaining the raw JSON fields.
// The immutable index also covers a model missing from a successful older public
// snapshot. Neither these bytes nor their tiers are account capability evidence.
var bundledOfficialCodexCatalogJSON, bundledOfficialCodexDescriptors = loadBundledOfficialCodexCatalog()

func loadBundledOfficialCodexCatalog() ([]byte, map[string]json.RawMessage) {
	var catalog map[string]json.RawMessage
	if err := json.Unmarshal(bundledOfficialCodexCatalogBaseJSON, &catalog); err != nil {
		panic("invalid bundled official Codex catalog")
	}
	var models []json.RawMessage
	if err := json.Unmarshal(catalog["models"], &models); err != nil {
		panic("invalid bundled official Codex models")
	}

	index := make(map[string]json.RawMessage, len(models))
	for _, raw := range models {
		var model struct {
			Slug string `json:"slug"`
		}
		if err := json.Unmarshal(raw, &model); err != nil || model.Slug == "" || index[model.Slug] != nil {
			panic("invalid or duplicate bundled official Codex model")
		}
		index[model.Slug] = raw
	}
	var err error
	if catalog["models"], err = json.Marshal(models); err != nil {
		panic(err)
	}
	body, err := json.Marshal(catalog)
	if err != nil {
		panic(err)
	}
	return body, index
}

// The administrator-supplied descriptors deliberately take precedence over
// automatic catalogs. Keep these resources complete; do not infer account
// authorization from their advertised tools or access programs.
//
//go:embed openai_codex_gpt_5.6_cyber.json
var codexGPT56CyberDescriptorJSON []byte

//go:embed openai_codex_gpt_6_cyber.json
var codexGPT6CyberDescriptorJSON []byte

const deepSeekFlashCyberCatalogModel = "deepseek-flash-cyber"

//go:embed deepseek_flash_cyber_catalog.json
var deepSeekFlashCyberDescriptorJSON []byte

var deepSeekFlashCyberDescriptorFields = loadDeepSeekFlashCyberDescriptor()

// Only the tools and prompt are shared. The complete Cyber descriptor remains
// opt-in; other DeepSeek models keep their own context and reasoning settings.
var deepSeekCodexInstructions = parseRawJSONView(deepSeekFlashCyberDescriptorFields["base_instructions"]).String()
var deepSeekCodexInstructionsJSON, _ = json.Marshal(deepSeekCodexInstructions)

func usesDeepSeekCodexProfile(modelID string) bool {
	return isDeepSeekCodexModel(codexProviderQualifiedModelID(modelID))
}

func applyDeepSeekCodexProfile(fields map[string]json.RawMessage) (bool, error) {
	changed := false
	for _, key := range []string{"tool_mode", "apply_patch_tool_type", "supports_search_tool", "web_search_tool_type", "base_instructions"} {
		value := deepSeekFlashCyberDescriptorFields[key]
		if key == "base_instructions" {
			value = deepSeekCodexInstructionsJSON
		}
		if !bytes.Equal(fields[key], value) {
			fields[key] = value
			changed = true
		}
	}
	messages := fields["model_messages"]
	if parseRawJSONView(messages).Get("instructions_template").Raw == string(deepSeekCodexInstructionsJSON) {
		return changed, nil
	}
	updated, err := sjson.SetRawBytes(messages, "instructions_template", deepSeekCodexInstructionsJSON)
	if err != nil {
		return false, err
	}
	fields["model_messages"] = updated
	return true, nil
}

func loadDeepSeekFlashCyberDescriptor() map[string]json.RawMessage {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(deepSeekFlashCyberDescriptorJSON, &fields); err != nil {
		panic("invalid DeepSeek Flash Cyber descriptor")
	}
	var slug string
	if json.Unmarshal(fields["slug"], &slug) != nil || slug != deepSeekFlashCyberCatalogModel {
		panic("invalid DeepSeek Flash Cyber descriptor slug")
	}
	return fields
}

func projectDeepSeekFlashCyberDescriptor(publicID string) (json.RawMessage, error) {
	if publicID == deepSeekFlashCyberCatalogModel {
		return deepSeekFlashCyberDescriptorJSON, nil
	}
	fields := make(map[string]json.RawMessage, len(deepSeekFlashCyberDescriptorFields))
	for name, value := range deepSeekFlashCyberDescriptorFields {
		fields[name] = value
	}
	fields["slug"], _ = json.Marshal(publicID)
	fields["display_name"], _ = json.Marshal(publicID)
	return json.Marshal(fields)
}

// codexUserModelDescriptorOverride returns immutable descriptor bytes. Callers
// must decode or copy them before applying public aliases or shell projection.
// Model aliases and variants are resolved by the caller; arbitrary prefixes
// must not gain the Cyber descriptor.
func codexUserModelDescriptorOverride(modelID string) (json.RawMessage, bool) {
	switch modelID {
	case "gpt-5.6-cyber":
		return json.RawMessage(codexGPT56CyberDescriptorJSON), true
	case "gpt-6-cyber":
		return json.RawMessage(codexGPT6CyberDescriptorJSON), true

	default:
		return nil, false
	}
}
