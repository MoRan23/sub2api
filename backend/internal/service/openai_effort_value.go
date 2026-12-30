package service

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// OpenAIEffortValue preserves the provider's string/uint64 union. Value is a
// decimal integer for number values; it never passes through float64.
type OpenAIEffortValue struct {
	Type  string `json:"type"`
	Value string `json:"value"`
}

func (v OpenAIEffortValue) valid() bool {
	if v.Type == "string" {
		return v.Value != "" && len(v.Value) <= maxReasoningEffortValueLen
	}
	if v.Type != "number" {
		return false
	}
	_, err := strconv.ParseUint(v.Value, 10, 64)
	return err == nil && v.Value != "" && !strings.ContainsAny(v.Value, "+-.eE")
}

func effortScalar(value gjson.Result) (OpenAIEffortValue, bool) {
	switch value.Type {
	case gjson.String:
		if value.Str != "" && len(value.Str) <= maxReasoningEffortValueLen {
			return OpenAIEffortValue{Type: "string", Value: strings.Clone(value.Str)}, true
		}
	case gjson.Number:
		if len(value.Raw) > 20 {
			return OpenAIEffortValue{}, false
		}
		v := OpenAIEffortValue{Type: "number", Value: value.Raw}
		if v.valid() {
			v.Value = strings.Clone(value.Raw)
			return v, true
		}
	}
	return OpenAIEffortValue{}, false
}

func effortScalarAny(value any) (OpenAIEffortValue, bool) {
	switch v := value.(type) {
	case string:
		if v == "" || len(v) > maxReasoningEffortValueLen {
			return OpenAIEffortValue{}, false
		}
		return OpenAIEffortValue{Type: "string", Value: strings.Clone(v)}, true
	case json.Number:
		e := OpenAIEffortValue{Type: "number", Value: string(v)}
		return e, e.valid()
	case uint64:
		return OpenAIEffortValue{Type: "number", Value: strconv.FormatUint(v, 10)}, true
	case float64:
		// Legacy map callers use json.Unmarshal. Only exactly representable
		// integers can be recovered; raw JSON paths retain the full uint64 range.
		if v >= 0 && v <= 9007199254740991 && v == float64(uint64(v)) {
			return OpenAIEffortValue{Type: "number", Value: strconv.FormatUint(uint64(v), 10)}, true
		}
	}
	return OpenAIEffortValue{}, false
}

type openAIEffortSelection struct {
	value     OpenAIEffortValue
	path      string
	override  bool
	unknown   bool
	oversized bool
}
type openAIEffortContextKey struct{}
type openAIEffortRequestState struct {
	previousID          string
	originalModel       string
	inherited           OpenAIResponseEffortState
	found               bool
	requested           OpenAIEffortValue
	effective           OpenAIEffortValue
	httpUpdatesFiltered bool
	override            bool
	selection           openAIEffortSelection
	prepared            bool
	pendingPersistent   bool
}

// selectOpenAIEffort scans input once without materializing its JSON tree.
// Shadowed historical updates are deliberately ignored, including invalid ones.
func selectOpenAIEffort(body []byte, state *openAIEffortRequestState) openAIEffortSelection {
	return selectOpenAIEffortForModel(body, state, "")
}

func selectOpenAIEffortForModel(body []byte, state *openAIEffortRequestState, resolvedModel string) openAIEffortSelection {
	selection := openAIEffortSelection{}
	index := 0
	view := parseRawJSONView(body)
	// Most requests have no configuration items. A vectorized byte search avoids
	// walking large message strings twice. Unicode escapes may spell the item
	// type differently, so their presence always takes the structural path.
	if bytes.Contains(body, []byte("configuration_update")) || bytes.Contains(body, []byte(`\u`)) {
		input := view.Get("input")
		if input.IsArray() {
			input.ForEach(func(_, item gjson.Result) bool {
				if item.Get("type").Str == "configuration_update" {
					if field := item.Get("reasoning.effort"); field.Exists() {
						value, _ := effortScalar(field)
						if selection.value.valid() && field.Type == gjson.String && !strings.EqualFold(value.Value, "disabled") &&
							len(field.Str) <= maxReasoningEffortValueLen && normalizeReasoningEffortMappingSource(value.Value) == "" {
							model := resolvedModel
							if model == "" {
								model = view.Get("model").Str
							}
							if openai.GPT63ModelID(model) != "" {
								index++
								return true
							}
						}
						selection = openAIEffortSelection{value: value, path: "input." + strconv.Itoa(index) + ".reasoning.effort", override: true, unknown: !value.valid(), oversized: field.Type == gjson.String && len(field.Str) > maxReasoningEffortValueLen}
					}
				}
				index++
				return true
			})
		}
	}
	if selection.path != "" {
		return selection
	}
	previous := strings.TrimSpace(view.Get("previous_response_id").Str)
	if previous != "" && (resolvedModel == "" || state != nil) {
		if state == nil || state.previousID != previous || !state.found {
			return openAIEffortSelection{unknown: true}
		}
		if state.inherited.Override {
			return openAIEffortSelection{value: state.inherited.Effort, override: true, unknown: !state.inherited.Effort.valid()}
		}
	}
	for _, path := range []string{"reasoning.effort", "reasoning_effort", "output_config.effort"} {
		field := view.Get(path)
		if field.Type == gjson.String && field.Str == "" {
			continue
		}
		if field.Exists() {
			value, ok := effortScalar(field)
			return openAIEffortSelection{value: value, path: path, unknown: !ok, oversized: field.Type == gjson.String && len(field.Str) > maxReasoningEffortValueLen}
		}
	}
	return selection
}

func currentOpenAIEffortState(ctx context.Context) *openAIEffortRequestState {
	if ctx == nil {
		return nil
	}
	value, _ := ctx.Value(openAIEffortContextKey{}).(*openAIEffortRequestState)
	return value
}

// EffectiveOpenAIReasoningEffort returns the effective final scalar captured by
// policy resolution, including opaque provider values. Unknown stays nil.
func EffectiveOpenAIReasoningEffort(ctx context.Context) *string {
	state := currentOpenAIEffortState(ctx)
	if state == nil || !state.effective.valid() {
		return nil
	}
	value := state.effective.Value
	return &value
}

func forwardedOpenAIEffortValue(value OpenAIEffortValue, model string) string {
	if !value.valid() {
		return ""
	}
	if value.Type == "number" {
		return value.Value
	}
	if normalized := normalizeOpenAIUsageReasoningEffort(value.Value, model); normalized != "" {
		return normalized
	}
	if strings.EqualFold(strings.TrimSpace(value.Value), "disabled") {
		return ""
	}
	return value.Value
}

func effectiveOpenAIEffortForBody(ctx context.Context, body []byte, models ...string) *string {
	if state := currentOpenAIEffortState(ctx); state != nil {
		value := state.effective
		if len(body) > 0 {
			selected := selectOpenAIEffort(body, state)
			if !selected.override && openai.GPT63ModelID(firstNonEmpty(models...)) != "" && hasResponsesExperimentalPersistent(body) {
				persistent := ReasoningEffortPersistent
				return &persistent
			}
			value = selected.value
		}
		if !value.valid() {
			if state.selection.unknown {
				return nil
			}
			return extractOpenAIReasoningEffortFromBody(nil, append(models, state.originalModel)...)
		}
		text := forwardedOpenAIEffortValue(value, firstNonEmpty(models...))
		if text == "" {
			return nil
		}
		return &text
	}
	return extractOpenAIReasoningEffortFromBody(body, models...)
}

func EffectiveOpenAIReasoningEffortForBody(ctx context.Context, body []byte, models ...string) *string {
	return effectiveOpenAIEffortForBody(ctx, body, models...)
}

func OpenAIReasoningEffortContextResolved(ctx context.Context) bool {
	return currentOpenAIEffortState(ctx) != nil
}

func freezeOpenAIForwardRequestedReasoningEffort(result *OpenAIForwardResult, ctx context.Context) {
	if result == nil || !OpenAIReasoningEffortContextResolved(ctx) {
		return
	}
	result.RequestedReasoningEffort = RequestedReasoningEffortFromContextForModels(ctx, result.UpstreamModel, result.BillingModel, result.Model)
	result.RequestedReasoningEffortResolved = true
}

// CaptureFinalOpenAIReasoningEffort captures only the final small scalar after
// compatibility rewrites, before forwarding publishes the turn to observers.
func CaptureFinalOpenAIReasoningEffort(ctx context.Context, body []byte) {
	state := currentOpenAIEffortState(ctx)
	if state == nil || len(body) == 0 {
		return
	}
	selected := selectOpenAIEffort(body, state)
	state.effective, state.override = selected.value, selected.override
}

func updateEffortSelection(body []byte, selected openAIEffortSelection, value string) ([]byte, error) {
	if selected.path != "" {
		return sjson.SetBytes(body, selected.path, value)
	}
	update := map[string]any{"type": "configuration_update", "reasoning": map[string]any{"effort": value}}
	input := parseRawJSONView(body).Get("input")
	if input.Type == gjson.String {
		return sjson.SetBytes(body, "input", []any{map[string]any{"role": "user", "content": input.Str}, update})
	}
	if !input.Exists() || input.Type == gjson.Null {
		return sjson.SetBytes(body, "input", []any{update})
	}
	if !input.IsArray() {
		return body, &ReasoningEffortContinuationError{Reason: "input must be a string or array to apply an inherited effort override"}
	}
	return sjson.SetBytes(body, "input.-1", update)
}

// ReasoningEffortContinuationError prevents an active cap from being bypassed
// through a missing continuation record or an unordered custom provider value.
type ReasoningEffortContinuationError struct{ Reason string }

func (e *ReasoningEffortContinuationError) Error() string {
	return "reasoning effort policy: " + e.Reason
}

func applyEffectiveOpenAIEffortPolicy(body []byte, state *openAIEffortRequestState, policy openAIReasoningEffortPolicy, resolvedModel string) ([]byte, bool, error) {
	var selected openAIEffortSelection
	if state != nil && state.prepared {
		selected = state.selection
	} else {
		selected = selectOpenAIEffortForModel(body, state, resolvedModel)
	}
	maxRank, hasMax := reasoningEffortRank(policy.maxEffort)
	if selected.oversized {
		return body, false, &ReasoningEffortContinuationError{Reason: "effort string exceeds the 64-byte limit"}
	}
	if selected.unknown && hasMax {
		return body, false, &ReasoningEffortContinuationError{Reason: "effective effort is unavailable; resend a complete request or an explicit configuration_update"}
	}
	if state != nil {
		state.requested = selected.value
		state.effective = selected.value
		state.override = selected.override
	}
	if !hasMax && len(policy.mappings) == 0 {
		return body, false, nil
	}
	requestModel := policy.model
	if requestModel == "" {
		requestModel = strings.TrimSpace(gjson.GetBytes(body, "model").Str)
	}
	if resolvedModel == "" {
		resolvedModel = firstNonEmpty(strings.TrimSpace(gjson.GetBytes(body, "model").Str), requestModel)
	}
	original := selected.value
	effective := original.Value
	mapping, mapped := selectTypedReasoningEffortMapping(policy.mappings, original, requestModel)
	if mapped {
		effective = mapping.To
	}
	if mapped && isReasoningEffortMappingDeny(effective) {
		requested := original.Value
		if original.Type == "string" {
			if known := normalizeReasoningEffortMappingSource(requested); known != "" {
				requested = known
			}
		}
		return body, false, &ReasoningEffortMappingDeniedError{Requested: requested}
	}
	if hasMax && openai.GPT63ModelID(resolvedModel) != "" {
		if (!mapped && strings.EqualFold(strings.TrimSpace(original.Value), "disabled")) || gjson.GetBytes(body, "reasoning.experimental.persistent").IsObject() {
			return capGPT63Persistent(body, selected, state, policy.maxEffort, policy.overLimit)
		}
	}
	if !original.valid() {
		return body, false, nil
	}
	rank, recognized := reasoningEffortRank(effective)
	opaque := original.Type == "number" || (normalizeReasoningEffortMappingSource(original.Value) == "" && original.Value != "none")
	if hasMax && opaque && (!mapped || strings.TrimSpace(mapping.Model) == "") {
		if state != nil && state.pendingPersistent && strings.EqualFold(strings.TrimSpace(original.Value), "disabled") {
			return body, false, nil
		}
		return body, false, &ReasoningEffortContinuationError{Reason: fmt.Sprintf("effort %q requires an explicit model-scoped mapping under this group's limit", original.Value)}
	}
	if recognized {
		effective = NormalizeMaxReasoningEffort(effective)
		if hasMax && rank > maxRank {
			if NormalizeMaxReasoningEffortOverLimit(policy.overLimit) == ReasoningEffortOverLimitDeny {
				return body, false, &ReasoningEffortOverLimitError{Requested: original.Value, Max: NormalizeMaxReasoningEffort(policy.maxEffort)}
			}
			effective = NormalizeMaxReasoningEffort(policy.maxEffort)
		}
	}
	changed := effective != original.Value || (mapped && original.Type == "number")
	if state != nil && changed {
		state.effective = OpenAIEffortValue{Type: "string", Value: effective}
	}
	if !changed {
		return body, false, nil
	}
	updated, err := updateEffortSelection(body, selected, effective)
	return updated, err == nil, err
}

// At the routing boundary a public alias may still resolve to GPT-6.3. Only
// defer the special disabled value. All other opaque values keep their policy.
func ApplyOpenAIReasoningEffortBeforeRouting(ctx context.Context, body []byte) ([]byte, bool, error) {
	state := currentOpenAIEffortState(ctx)
	if state != nil && strings.EqualFold(strings.TrimSpace(state.selection.value.Value), "disabled") &&
		openai.GPT63ModelID(state.originalModel) == "" {
		state.pendingPersistent = true
	}
	out, changed, err := ApplyOpenAIReasoningEffortPolicyFromContext(ctx, body)
	if state != nil && changed {
		state.pendingPersistent = false
	}
	return out, changed, err
}

// Recheck only Persistent after mapping. The frame's typed effort mapping has
// already run, and applying it again could change a mapped value a second time.
func enforceResolvedPersistentCeiling(body []byte, model string, state *openAIEffortRequestState, maxEffort, overLimit string) ([]byte, bool, error) {
	if NormalizeMaxReasoningEffort(maxEffort) == "" {
		return body, false, nil
	}
	if openai.GPT63ModelID(model) == "" {
		if state != nil && state.pendingPersistent {
			return body, false, &ReasoningEffortContinuationError{Reason: "effort \"disabled\" requires an explicit model-scoped mapping under this group's limit"}
		}
		return body, false, nil
	}
	selected := selectOpenAIEffortForModel(body, state, model)
	if !isGPT63PersistentEffort(model, selected.value.Value) && !gjson.GetBytes(body, "reasoning.experimental.persistent").IsObject() {
		return body, false, nil
	}
	return capGPT63Persistent(body, selected, state, maxEffort, overLimit)
}

func capGPT63Persistent(body []byte, selected openAIEffortSelection, state *openAIEffortRequestState, maxEffort, overLimit string) ([]byte, bool, error) {
	limit := NormalizeMaxReasoningEffort(maxEffort)
	const path = "reasoning.experimental.persistent"
	explicit := gjson.GetBytes(body, path).IsObject()
	if NormalizeMaxReasoningEffortOverLimit(overLimit) == ReasoningEffortOverLimitDeny {
		if explicit {
			return body, false, &ReasoningEffortOverLimitError{Requested: "persistent", Max: limit}
		}
		return body, false, &ReasoningEffortOverLimitError{Requested: "disabled", Max: limit}
	}
	out := body
	if explicit {
		var err error
		out, err = sjson.DeleteBytes(out, path)
		if err != nil {
			return body, false, err
		}
		if len(gjson.GetBytes(out, "reasoning.experimental").Map()) == 0 {
			out, err = sjson.DeleteBytes(out, "reasoning.experimental")
			if err != nil {
				return body, false, err
			}
		}
		if !selected.override {
			selected.path = "reasoning.effort"
		}
	}
	out, err := updateEffortSelection(out, selected, limit)
	if err != nil {
		return body, false, err
	}
	if state != nil {
		state.effective = OpenAIEffortValue{Type: "string", Value: limit}
		state.override = selected.override
	}
	return out, true, nil
}

func explicitOpenAIEffortFromMap(body map[string]any, model string) (OpenAIEffortValue, bool) {
	var selected OpenAIEffortValue
	present := false
	if input, ok := body["input"].([]any); ok {
		for _, v := range input {
			if item, ok := v.(map[string]any); ok && item["type"] == "configuration_update" {
				if reasoning, ok := item["reasoning"].(map[string]any); ok {
					if field, exists := reasoning["effort"]; exists {
						value, _ := effortScalarAny(field)
						if strings.EqualFold(strings.TrimSpace(value.Value), "disabled") && openai.GPT63ModelID(model) == "" {
							continue
						}
						if raw, ok := field.(string); ok && selected.valid() && len(raw) <= maxReasoningEffortValueLen &&
							!strings.EqualFold(raw, "disabled") && normalizeReasoningEffortMappingSource(raw) == "" {
							if openai.GPT63ModelID(model) != "" {
								continue
							}
						}
						selected = value
						present = true
					}
				}
			}
		}
	}
	if present {
		return selected, true
	}
	if openai.GPT63ModelID(model) != "" && hasExperimentalPersistentInMap(body) {
		return OpenAIEffortValue{Type: "string", Value: ReasoningEffortPersistent}, true
	}
	if previous, ok := body["previous_response_id"].(string); ok && strings.TrimSpace(previous) != "" {
		return OpenAIEffortValue{}, true
	}
	for _, key := range []string{"reasoning", "reasoning_effort", "output_config"} {
		if key == "reasoning_effort" {
			if field, exists := body[key]; exists {
				value, _ := effortScalarAny(field)
				return value, true
			}
			continue
		}
		if object, ok := body[key].(map[string]any); ok {
			if field, exists := object["effort"]; exists {
				value, _ := effortScalarAny(field)
				return value, true
			}
		}
	}
	return OpenAIEffortValue{}, false
}
