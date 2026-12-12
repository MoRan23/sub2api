// Package openai provides helpers and types for OpenAI API integration.
package openai

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// Model represents an OpenAI model
type Model struct {
	ID          string `json:"id"`
	Object      string `json:"object"`
	Created     int64  `json:"created"`
	OwnedBy     string `json:"owned_by"`
	Type        string `json:"type"`
	DisplayName string `json:"display_name"`
}

// DefaultModels OpenAI models list
var DefaultModels = []Model{
	{ID: "gpt-5.6-sol", Object: "model", Created: 1780876800, OwnedBy: "openai", Type: "model", DisplayName: "GPT-5.6 Sol"},
	{ID: "gpt-6.3-astra", Object: "model", Created: 1796947200, OwnedBy: "openai", Type: "model", DisplayName: "GPT-6.3 Astra"},
	{ID: "gpt-6.2-sol", Object: "model", Created: 1794873600, OwnedBy: "openai", Type: "model", DisplayName: "GPT-6.2 Sol"},
	{ID: "gpt-6.2-astra", Object: "model", Created: 1794873600, OwnedBy: "openai", Type: "model", DisplayName: "GPT-6.2 Astra"},
	{ID: "gpt-6", Object: "model", Created: 1788480000, OwnedBy: "openai", Type: "model", DisplayName: "GPT-6 (Astra)"},
	{ID: "gpt-5.6", Object: "model", Created: 1780876800, OwnedBy: "openai", Type: "model", DisplayName: "GPT-5.6 (Sol)"},
	{ID: "gpt-5.6-terra", Object: "model", Created: 1780876800, OwnedBy: "openai", Type: "model", DisplayName: "GPT-5.6 Terra"},
	{ID: "gpt-5.6-luna", Object: "model", Created: 1780876800, OwnedBy: "openai", Type: "model", DisplayName: "GPT-5.6 Luna"},
	{ID: "gpt-6-astra", Object: "model", Created: 1788480000, OwnedBy: "openai", Type: "model", DisplayName: "GPT-6 Astra"},
	// The official Codex catalog does not provide a creation timestamp.
	{ID: "gpt-6.1-sol", Object: "model", Created: 0, OwnedBy: "openai", Type: "model", DisplayName: "GPT-6.1 Sol"},
	{ID: "gpt-6.1-terra", Object: "model", Created: 0, OwnedBy: "openai", Type: "model", DisplayName: "GPT-6.1 Terra"},
	{ID: "gpt-6-sol", Object: "model", Created: 1790121600, OwnedBy: "openai", Type: "model", DisplayName: "GPT-6 Sol"},
	{ID: "gpt-6-luna", Object: "model", Created: 1790121600, OwnedBy: "openai", Type: "model", DisplayName: "GPT-6 Luna"},
	{ID: "gpt-5.5", Object: "model", Created: 1776873600, OwnedBy: "openai", Type: "model", DisplayName: "GPT-5.5"},
	{ID: "gpt-5.3-codex-spark", Object: "model", Created: 1735689600, OwnedBy: "openai", Type: "model", DisplayName: "GPT-5.3 Codex Spark"},
	{ID: "codex-auto-review", Object: "model", Created: 1776902400, OwnedBy: "openai", Type: "model", DisplayName: "Codex Auto Review"},
	{ID: "gpt-5.2", Object: "model", Created: 1733875200, OwnedBy: "openai", Type: "model", DisplayName: "GPT-5.2"},
	{ID: "gpt-image-1", Object: "model", Created: 1733875200, OwnedBy: "openai", Type: "model", DisplayName: "GPT Image 1"},
	{ID: "gpt-image-1.5", Object: "model", Created: 1735689600, OwnedBy: "openai", Type: "model", DisplayName: "GPT Image 1.5"},
	{ID: "gpt-image-2", Object: "model", Created: 1738368000, OwnedBy: "openai", Type: "model", DisplayName: "GPT Image 2"},
	{ID: "gpt-image-2.5-flare", Object: "model", Created: 1788825600, OwnedBy: "openai", Type: "model", DisplayName: "GPT Image 2.5 Flare"},
	{ID: "gpt-image-2.5-sunburst", Object: "model", Created: 1788825600, OwnedBy: "openai", Type: "model", DisplayName: "GPT Image 2.5 Sunburst"},
	{ID: "gpt-image-2.6-flare", Object: "model", Created: 1793750400, OwnedBy: "openai", Type: "model", DisplayName: "GPT Image 2.6 Flare"},
	{ID: "gpt-image-2.6-sunburst", Object: "model", Created: 1793750400, OwnedBy: "openai", Type: "model", DisplayName: "GPT Image 2.6 Sunburst"},
}

// DefaultModelIDs returns the default model ID list
func DefaultModelIDs() []string {
	ids := make([]string, len(DefaultModels))
	for i, m := range DefaultModels {
		ids[i] = m.ID
	}
	return ids
}

// DefaultTestModel default model for testing OpenAI accounts
const DefaultTestModel = "gpt-5.6-sol"

// CodexUsageProbeModel is the model used for OAuth Codex usage probes.
const CodexUsageProbeModel = "codex-auto-review"

// DefaultInstructions is the retained GPT-5-Codex template for legacy Codex
// model catalog entries, account probes, and requests without client instructions.
//
//go:embed instructions.txt
var DefaultInstructions string

// instructionsGPT51 / instructionsGPT52 are retained compatibility templates:
// these older models are absent from the current official models manifest.
//
//go:embed instructions_gpt5_1.txt
var instructionsGPT51 string

//go:embed instructions_gpt5_2.txt
var instructionsGPT52 string

// Mainstream templates below match model_messages.instructions_template in
// openai/codex codex-rs/models-manager/models.json at rust-v0.173.0. The three GPT-5.6
// variants and codex-auto-review share one template. GPT-6.1 Terra explicitly
// shares Astra's identical main template; its other policies remain independent.
// Daybreak keeps its existing local templates.
// Synthetic catalogs, account probes, and Responses requests without client
// instructions use the same model-specific templates.
//
//go:embed instructions_gpt5_5.txt
var instructionsGPT55 string

//go:embed instructions_gpt5_6.txt
var instructionsGPT56 string

//go:embed instructions_gpt6_astra.txt
var instructionsGPT6Astra string

//go:embed instructions_gpt6_sol.txt
var instructionsGPT6Sol string

//go:embed instructions_gpt6_luna.txt
var instructionsGPT6Luna string

//go:embed instructions_daybreak_blue.txt
var instructionsDaybreakBlue string

//go:embed instructions_daybreak_red.txt
var instructionsDaybreakRed string

// CodexGPT63AstraMetadata is the official descriptor synced from openai/codex
// rust-v0.177.3, codex-rs/models-manager/models.json.
//
//go:embed codex_gpt63_astra.json
var CodexGPT63AstraMetadata []byte

// Complete descriptors from openai/codex rust-v0.173.0, with the existing
// available_access_programs, Sol audio declaration, and compatibility extensions preserved.
// They describe models, not the selected account's authorization.
//
//go:embed codex_gpt62_sol.json
var CodexGPT62SolMetadata []byte

//go:embed codex_gpt62_astra.json
var CodexGPT62AstraMetadata []byte

// Decode templates once; request normalization must not parse a full descriptor.
var instructionsGPT63Astra = codexInstructionsTemplate(CodexGPT63AstraMetadata)
var instructionsGPT62Sol = codexInstructionsTemplate(CodexGPT62SolMetadata)
var instructionsGPT62Astra = codexInstructionsTemplate(CodexGPT62AstraMetadata)

func codexInstructionsTemplate(metadata []byte) string {
	var descriptor struct {
		ModelMessages struct {
			InstructionsTemplate string `json:"instructions_template"`
		} `json:"model_messages"`
	}
	if err := json.Unmarshal(metadata, &descriptor); err != nil || descriptor.ModelMessages.InstructionsTemplate == "" {
		panic("invalid bundled Codex instructions template")
	}
	return descriptor.ModelMessages.InstructionsTemplate
}

// CodexGPT61SolMetadata is the complete official descriptor from openai/codex
// rust-v0.173.0, codex-rs/models-manager/models.json.
// Its instruction template is decoded once below.
//
//go:embed codex_gpt61_sol.json
var CodexGPT61SolMetadata []byte

var instructionsGPT61Sol = codexInstructionsTemplate(CodexGPT61SolMetadata)

// CodexGPT61TerraMetadata preserves the upstream descriptor as a reference for
// catalog compatibility checks. Runtime defaults use the local bundled catalog
// and apply account capability policy after loading its model metadata.
//
//go:embed codex_gpt61_terra.json
var CodexGPT61TerraMetadata []byte

// latestCodexInstructions retains the existing GPT-5.5 fallback for models
// without a known template; it is not evidence of an upstream model mapping.
func latestCodexInstructions() string {
	if v := strings.TrimSpace(instructionsGPT55); v != "" {
		return instructionsGPT55
	}
	return DefaultInstructions
}

// CanonicalizeOpenAIModelAliasSpelling normalizes provider prefixes, case,
// separators, and known compact spellings used by OpenAI model aliases.
func CanonicalizeOpenAIModelAliasSpelling(model string) string {
	model = strings.TrimSpace(model)
	if slash := strings.LastIndexByte(model, '/'); slash >= 0 {
		model = strings.TrimSpace(model[slash+1:])
	}
	model = strings.ToLower(model)
	if model == "" {
		return ""
	}

	normalized := strings.ReplaceAll(model, "_", "-")
	normalized = strings.Join(strings.Fields(normalized), "-")
	for strings.Contains(normalized, "--") {
		normalized = strings.ReplaceAll(normalized, "--", "-")
	}

	if strings.HasPrefix(normalized, "gpt5") {
		normalized = "gpt-5" + strings.TrimPrefix(normalized, "gpt5")
	}
	if !strings.HasPrefix(normalized, "gpt-") && !strings.Contains(normalized, "codex") {
		return ""
	}

	replacements := []struct {
		from string
		to   string
	}{
		{"gpt-5.4mini", "gpt-5.4-mini"},
		{"gpt-5.4nano", "gpt-5.4-nano"},
		{"gpt-5.3-codexspark", "gpt-5.3-codex-spark"},
		{"gpt-5.3codexspark", "gpt-5.3-codex-spark"},
		{"gpt-5.3codex", "gpt-5.3-codex"},
	}
	for _, replacement := range replacements {
		normalized = strings.ReplaceAll(normalized, replacement.from, replacement.to)
	}
	return normalized
}

// CodexBaseInstructionsForModel selects the official template for known models
// and established aliases. Older models and unknown names keep their existing
// compatibility fallback; no template is inferred from another new model.
func CodexBaseInstructionsForModel(model string) string {
	// Forwarding normally supplies the canonical slug. Keep this hot path free of
	// alias normalization and descriptor parsing.
	switch model {
	case "gpt-6.3-astra":
		return instructionsGPT63Astra
	case "gpt-6.2-sol":
		return instructionsGPT62Sol
	case "gpt-6.2-astra":
		return instructionsGPT62Astra
	}
	canonical := CanonicalizeOpenAIModelAliasSpelling(model)
	switch {
	case GPT63ModelID(canonical) == "gpt-6.3-astra":
		return instructionsGPT63Astra
	case GPT62ModelID(canonical) == "gpt-6.2-sol":
		return instructionsGPT62Sol
	case GPT62ModelID(canonical) == "gpt-6.2-astra":
		return instructionsGPT62Astra
	case IsKnownCodexModelVariant(canonical, "gpt-6") || IsKnownCodexModelVariant(canonical, "gpt-6-astra"):
		if v := strings.TrimSpace(instructionsGPT6Astra); v != "" {
			return instructionsGPT6Astra
		}
	case IsGPT61TerraModelSpelling(canonical):
		// The official Terra and Astra main templates are byte-for-byte identical.
		return instructionsGPT6Astra
	case strings.HasPrefix(canonical, "gpt-6.1-terra"):
		return latestCodexInstructions()
	case IsKnownCodexModelVariant(canonical, "gpt-5.6") || IsKnownCodexModelVariant(canonical, "gpt-5.6-sol") || IsKnownCodexModelVariant(canonical, "gpt-5.6-terra") || IsKnownCodexModelVariant(canonical, "gpt-5.6-luna"):
		return instructionsGPT56
	case IsKnownCodexModelVariant(canonical, "gpt-6-sol"):
		return instructionsGPT6Sol
	case IsKnownCodexModelVariant(canonical, "gpt-6.1-sol"):
		return instructionsGPT61Sol
	case IsKnownCodexModelVariant(canonical, "gpt-6-luna"):
		return instructionsGPT6Luna
	case canonical == "codex-auto-review":
		return instructionsGPT56
	case canonical == "gpt-daybreak-blue-latest":
		return instructionsDaybreakBlue
	case canonical == "gpt-daybreak-red-latest":
		return instructionsDaybreakRed
	case strings.Contains(canonical, "codex"):
		return DefaultInstructions
	case strings.HasPrefix(canonical, "gpt-5.5"):
		return latestCodexInstructions()
	case strings.HasPrefix(canonical, "gpt-5.2"):
		if v := strings.TrimSpace(instructionsGPT52); v != "" {
			return instructionsGPT52
		}
	case strings.HasPrefix(canonical, "gpt-5.1"):
		if v := strings.TrimSpace(instructionsGPT51); v != "" {
			return instructionsGPT51
		}
	}
	return latestCodexInstructions()
}

// IsKnownCodexModelVariant recognizes only established effort, snapshot and
// compact variants. A model with an arbitrary suffix must not inherit another
// model's request normalization, capabilities or instruction template.
func IsKnownCodexModelVariant(model, family string) bool {
	canonical := CanonicalizeOpenAIModelAliasSpelling(model)
	canonical = strings.TrimSuffix(canonical, "-openai-compact")
	if canonical == family {
		return true
	}
	suffix, ok := strings.CutPrefix(canonical, family+"-")
	if !ok {
		return false
	}
	switch suffix {
	case "none", "minimal", "low", "medium", "high", "xhigh", "max":
		return true
	case "ultra":
		return family != "gpt-6.3-astra"
	}
	if len(suffix) != len("2006-01-02") {
		return false
	}
	_, err := time.Parse("2006-01-02", suffix)
	return err == nil
}

// IsGPT6SolOrLunaModelSpelling shares the same strict alias recognition as the
// model catalog and reasoning compatibility paths.
func IsGPT6SolOrLunaModelSpelling(model string) bool {
	return IsKnownCodexModelVariant(model, "gpt-6-sol") ||
		IsKnownCodexModelVariant(model, "gpt-6-luna")
}

// GPT63ModelID returns the published model ID for dated snapshots and local
// effort/compact spellings. Keep disabled effort suffixes identifiable for
// request validation. Codex CLI UI aliases ("ultra", "persistent") are
// intentionally excluded from raw API model/effort spellings because Codex
// resolves them client-side.
func GPT63ModelID(model string) string {
	const id = "gpt-6.3-astra"
	if model == id || (strings.Contains(model, "6.3") && IsKnownCodexModelVariant(model, id)) {
		return id
	}
	return ""
}

// GPT62ModelID returns the published model ID for local effort and compact
// spellings. Keep disabled effort suffixes identifiable for request validation.
func GPT62ModelID(model string) string {
	switch model {
	case "gpt-6.2-sol", "gpt-6.2-astra":
		return model
	}
	canonical := CanonicalizeOpenAIModelAliasSpelling(model)
	for _, base := range []string{"gpt-6.2-sol", "gpt-6.2-astra"} {
		if IsKnownCodexModelVariant(canonical, base) {
			return base
		}
	}
	return ""
}

// IsGPT61SolModelSpelling recognizes the published model and local effort/compact
// spellings. Invalid effort suffixes remain identifiable for request validation.
func IsGPT61SolModelSpelling(model string) bool {
	return IsKnownCodexModelVariant(model, "gpt-6.1-sol")
}

// IsGPT61TerraModelSpelling recognizes only established Terra variants, without
// granting Astra's pricing or other family-specific behavior.
func IsGPT61TerraModelSpelling(model string) bool {
	return IsKnownCodexModelVariant(model, "gpt-6.1-terra")
}

// RequiresResponsesForToolCalls reports models whose tool calls are only
// available through the Responses API.
func RequiresResponsesForToolCalls(model string) bool {
	return GPT63ModelID(model) != "" || GPT62ModelID(model) != "" || IsGPT61SolModelSpelling(model) || IsGPT61TerraModelSpelling(model)
}

// ValidateGPT61SolReasoningEffort rejects disabled reasoning instead of silently
// increasing the client's requested effort on compatibility paths.
func ValidateGPT61SolReasoningEffort(model, effort string) error {
	if IsGPT61SolModelSpelling(model) {
		switch strings.ToLower(strings.TrimSpace(effort)) {
		case "none", "minimal":
			return fmt.Errorf("gpt-6.1-sol does not support reasoning effort %q; use low, medium, high, xhigh or max", effort)
		}
	}
	return nil
}

// ValidateGPT61TerraReasoningEffort rejects the unpublished minimal level;
// GPT-6.1 Terra accepts none through max.
func ValidateGPT61TerraReasoningEffort(model, effort string) error {
	if IsGPT61TerraModelSpelling(model) && strings.EqualFold(strings.TrimSpace(effort), "minimal") {
		return fmt.Errorf("gpt-6.1-terra does not support reasoning effort %q; use none, low, medium, high, xhigh or max", effort)
	}
	return nil
}

// ValidateGPT61ReasoningEffort applies the published effort scale of each
// GPT-6.1, GPT-6.2, and GPT-6.3 model.
func ValidateGPT61ReasoningEffort(model, effort string) error {
	if err := ValidateGPT63ReasoningEffort(model, effort); err != nil {
		return err
	}
	if err := ValidateGPT62ReasoningEffort(model, effort); err != nil {
		return err
	}
	if err := ValidateGPT61SolReasoningEffort(model, effort); err != nil {
		return err
	}
	return ValidateGPT61TerraReasoningEffort(model, effort)
}

// ValidateGPT63ReasoningEffort rejects disabled and minimal reasoning on GPT-6.3.
func ValidateGPT63ReasoningEffort(model, effort string) error {
	switch strings.ToLower(strings.TrimSpace(effort)) {
	case "none", "minimal":
		if base := GPT63ModelID(model); base != "" {
			return fmt.Errorf("%s does not support reasoning effort %q; use low, medium, high, xhigh or max", base, effort)
		}
	}
	return nil
}

// ValidateGPT62ReasoningEffort rejects disabled and minimal reasoning on GPT-6.2.
func ValidateGPT62ReasoningEffort(model, effort string) error {
	switch strings.ToLower(strings.TrimSpace(effort)) {
	case "none", "minimal":
		if base := GPT62ModelID(model); base != "" {
			return fmt.Errorf("%s does not support reasoning effort %q; use low, medium, high, xhigh or max", base, effort)
		}
	}
	return nil
}
