package service

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/stretchr/testify/require"
)

func TestUserCatalogBundledOfficialSnapshotIsComplete(t *testing.T) {
	var catalog struct {
		Models []map[string]json.RawMessage `json:"models"`
	}
	require.NoError(t, json.Unmarshal(bundledOfficialCodexCatalogJSON, &catalog))
	require.Len(t, catalog.Models, 15)
	require.Len(t, bundledOfficialCodexDescriptors, 15)
	require.Len(t, bundledCodexModelDefaults, 15)
	seen := make(map[string]bool, len(catalog.Models))
	for _, model := range catalog.Models {
		var slug string
		require.NoError(t, json.Unmarshal(model["slug"], &slug))
		require.NotEmpty(t, slug)
		require.False(t, seen[slug], "duplicate model %s", slug)
		seen[slug] = true
		var messages map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(model["model_messages"], &messages))
		var instructions string
		require.NoError(t, json.Unmarshal(messages["instructions_template"], &instructions))
		require.NotEmpty(t, instructions, "complete instructions for %s", slug)
	}
	for _, slug := range []string{
		"gpt-6.3-astra", "gpt-6.2-sol", "gpt-6.2-astra", "gpt-6-astra", "gpt-6.1-sol", "gpt-6.1-terra",
		"gpt-6-sol", "gpt-6-luna", "gpt-5.6-sol", "gpt-5.6-terra", "gpt-5.6-luna",
		"gpt-daybreak-blue-latest", "gpt-daybreak-red-latest", "gpt-5.5", "codex-auto-review",
	} {
		require.True(t, seen[slug], "missing model %s", slug)
	}
}

func TestGPT62AstraBundledDescriptionsMatchCodex(t *testing.T) {
	for name, raw := range map[string]json.RawMessage{
		"model":    openai.CodexGPT62AstraMetadata,
		"defaults": bundledCodexModelDefaults["gpt-6.2-astra"],
		"catalog":  bundledOfficialCodexDescriptors["gpt-6.2-astra"],
	} {
		var model struct {
			Description string `json:"description"`
		}
		require.NoError(t, json.Unmarshal(raw, &model))
		require.Equal(t, "Previous generation model for complex coding and professional work.", model.Description, name)
	}
}

func TestGPT62And63GroupCatalogUsesCompleteFallbackWithoutReplacingLiveFields(t *testing.T) {
	for _, model := range []string{"gpt-6.3-astra", "gpt-6.2-sol", "gpt-6.2-astra"} {
		t.Run(model, func(t *testing.T) {
			raw, sourceID := selectOpenAIGroupCodexDescriptor(model, model, nil, nil, nil)
			require.Equal(t, model, sourceID)
			require.NotEmpty(t, raw)
			projected, err := projectOfficialCodexDescriptor(raw, model, sourceID, nil, codexModelMetadataOverride{audioInput: true})
			require.NoError(t, err)
			var got map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(projected, &got))
			var before, after map[string]any
			require.NoError(t, json.Unmarshal(raw, &before))
			require.NoError(t, json.Unmarshal(projected, &after))
			before["shell_type"] = "unified_exec"
			before["visibility"] = "list"
			require.Equal(t, before, after, "preserve complete official JSON values")
			require.Equal(t, model, string(bytes.Trim(got["slug"], `"`)))
			require.Equal(t, `"unified_exec"`, string(got["shell_type"]))
			var gotMessages map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(got["model_messages"], &gotMessages))
			require.Contains(t, gotMessages, "permissions")
			require.NotNil(t, got["model_messages"], "full official descriptor preserves nested fields")
			var messages struct {
				Instructions string `json:"instructions_template"`
			}
			require.NoError(t, json.Unmarshal(got["model_messages"], &messages))
			require.NotEmpty(t, messages.Instructions)

			live := json.RawMessage(`{"slug":"` + model + `","context_window":123456,"unknown":null,"service_tiers":[]}`)
			for _, source := range []string{"fixed", "oauth", "public"} {
				catalog := map[string]json.RawMessage{model: live}
				var fixed, oauth, public map[string]json.RawMessage
				switch source {
				case "fixed":
					fixed = catalog
				case "oauth":
					oauth = catalog
				case "public":
					public = catalog
				}
				selected, _ := selectOpenAIGroupCodexDescriptor(model, "gpt-6.2-astra", fixed, oauth, public)
				require.Equal(t, live, selected, "live %s fields win over bundled metadata", source)
			}
			alias, aliasSource := selectOpenAIGroupCodexDescriptor("private-model", model, nil, nil, nil)
			require.Equal(t, model, aliasSource)
			require.Equal(t, raw, alias)
		})
	}
}

func TestUserCatalogOfficialDescriptorsAreListed(t *testing.T) {
	for _, slug := range []string{"gpt-5.6-sol", "gpt-5.6-terra"} {
		for _, tc := range []struct {
			name       string
			visibility json.RawMessage
		}{
			{name: "hide", visibility: json.RawMessage(`"hide"`)},
			{name: "none", visibility: json.RawMessage(`"none"`)},
			{name: "null", visibility: json.RawMessage(`null`)},
			{name: "missing"},
			{name: "list", visibility: json.RawMessage(`"list"`)},
		} {
			for _, publicID := range []string{slug, "private-model"} {
				t.Run(slug+"/"+tc.name+"/"+publicID, func(t *testing.T) {
					var expected map[string]json.RawMessage
					require.NoError(t, json.Unmarshal(bundledOfficialCodexDescriptors[slug], &expected))
					delete(expected, "visibility")
					if tc.visibility != nil {
						expected["visibility"] = tc.visibility
					}
					raw, err := json.Marshal(expected)
					require.NoError(t, err)
					original := string(raw)
					projected, err := projectOfficialCodexDescriptor(raw, publicID, slug, nil, codexModelMetadataOverride{audioInput: true})
					require.NoError(t, err)
					expected["slug"], err = json.Marshal(publicID)
					require.NoError(t, err)
					if publicID != slug {
						expected["display_name"] = expected["slug"]
					}
					expected["shell_type"] = json.RawMessage(`"unified_exec"`)
					expected["visibility"] = json.RawMessage(`"list"`)
					expectedJSON, err := json.Marshal(expected)
					require.NoError(t, err)
					require.JSONEq(t, string(expectedJSON), string(projected))
					require.Equal(t, original, string(raw), "source descriptor stays immutable")
				})
			}
		}
	}
}

func TestUserCatalogCyberDescriptorsPreserveDeclaredCapabilities(t *testing.T) {
	for _, slug := range []string{"gpt-5.6-cyber", "gpt-6-cyber"} {
		t.Run(slug, func(t *testing.T) {
			raw, ok := codexUserModelDescriptorOverride(slug)
			require.True(t, ok)
			var descriptor struct {
				Slug       string `json:"slug"`
				Shell      string `json:"shell_type"`
				Lite       bool   `json:"use_responses_lite"`
				Search     bool   `json:"supports_search_tool"`
				ToolMode   string `json:"tool_mode"`
				Context    int    `json:"context_window"`
				MaxContext int    `json:"max_context_window"`
				Reasoning  []struct {
					Effort string `json:"effort"`
				} `json:"supported_reasoning_levels"`
				Messages map[string]json.RawMessage `json:"model_messages"`
			}
			require.NoError(t, json.Unmarshal(raw, &descriptor))
			require.Equal(t, slug, descriptor.Slug)
			require.Equal(t, "unified_exec", descriptor.Shell)
			require.True(t, descriptor.Lite)
			require.True(t, descriptor.Search)
			require.Equal(t, "code_mode_only", descriptor.ToolMode)
			require.Equal(t, 272000, descriptor.Context)
			require.Equal(t, 872000, descriptor.MaxContext)
			efforts := make([]string, len(descriptor.Reasoning))
			for i, level := range descriptor.Reasoning {
				efforts[i] = level.Effort
			}
			require.Equal(t, []string{"low", "medium", "high", "xhigh", "max", "ultra"}, efforts)
			require.NotEmpty(t, descriptor.Messages["instructions_template"])
			require.JSONEq(t, "null", string(descriptor.Messages["permissions"]))
		})
	}
	for _, unknown := range []string{"gpt-6", "gpt-6-cyber-custom", "gpt-5.6-cyber-preview"} {
		_, ok := codexUserModelDescriptorOverride(unknown)
		require.False(t, ok)
	}
}

func TestUserCatalog0173ResourcesStayConsistent(t *testing.T) {
	for slug, raw := range bundledOfficialCodexDescriptors {
		t.Run(slug, func(t *testing.T) {
			var full, defaults map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(raw, &full))
			require.NoError(t, json.Unmarshal(bundledCodexModelDefaults[slug], &defaults))
			var messages map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(full["model_messages"], &messages))
			var instructions string
			require.NoError(t, json.Unmarshal(messages["instructions_template"], &instructions))
			require.Equal(t, openai.CodexBaseInstructionsForModel(slug), instructions)
			if base, present := full["base_instructions"]; present {
				var compatibilityInstructions string
				require.NoError(t, json.Unmarshal(base, &compatibilityInstructions))
				require.Equal(t, instructions, compatibilityInstructions)
			}

			delete(messages, "instructions_template")
			delete(full, "base_instructions")
			encodedMessages, err := json.Marshal(messages)
			require.NoError(t, err)
			full["model_messages"] = encodedMessages
			require.Len(t, defaults, len(full))
			for field, value := range full {
				require.JSONEq(t, string(value), string(defaults[field]), "slim catalog must preserve %s", field)
			}
		})
	}
	for slug, resource := range map[string][]byte{
		"gpt-6.1-sol": openai.CodexGPT61SolMetadata, "gpt-6.1-terra": openai.CodexGPT61TerraMetadata,
		"gpt-6.2-sol": openai.CodexGPT62SolMetadata, "gpt-6.2-astra": openai.CodexGPT62AstraMetadata,
	} {
		require.JSONEq(t, string(resource), string(bundledOfficialCodexDescriptors[slug]), slug)
	}
	// The upstream 6.3 resource only includes the nested instruction template.
	var astra map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(bundledOfficialCodexDescriptors["gpt-6.3-astra"], &astra))
	require.Contains(t, astra, "base_instructions")
	delete(astra, "base_instructions")
	raw, err := json.Marshal(astra)
	require.NoError(t, err)
	require.JSONEq(t, string(openai.CodexGPT63AstraMetadata), string(raw))
}

func TestUserCatalog0173SubpromptsAndNulls(t *testing.T) {
	for _, tc := range []struct {
		slug, channel, confirmation string
	}{
		{"gpt-6.2-sol", "analysis", "This is required even if the user has pre-approved the action."},
		{"gpt-6.2-astra", "commentary", "Approval covers retries, alternate flows for that action"},
	} {
		var descriptor struct {
			Messages struct {
				MultiAgent struct {
					Role map[string]string `json:"role"`
					Mode json.RawMessage   `json:"mode"`
				} `json:"multi_agent"`
				ConfirmationPolicies map[string]string `json:"confirmation_policies"`
				Variables            json.RawMessage   `json:"instructions_variables"`
				Permissions          json.RawMessage   `json:"permissions"`
			} `json:"model_messages"`
			AccessPrograms map[string]json.RawMessage `json:"available_access_programs"`
			CodeModeTools  json.RawMessage            `json:"multi_agent_tools_in_code_mode"`
		}
		require.NoError(t, json.Unmarshal(bundledOfficialCodexDescriptors[tc.slug], &descriptor))
		require.Contains(t, descriptor.Messages.MultiAgent.Role["root"], "messages in the "+tc.channel+" channel")
		require.Contains(t, descriptor.Messages.MultiAgent.Role["subagent"], "messages in the "+tc.channel+" channel")
		require.JSONEq(t, "null", string(descriptor.Messages.MultiAgent.Mode))
		require.JSONEq(t, "null", string(descriptor.Messages.Variables))
		require.JSONEq(t, "null", string(descriptor.Messages.Permissions))
		require.JSONEq(t, "null", string(descriptor.CodeModeTools))
		require.JSONEq(t, `["standard"]`, string(descriptor.AccessPrograms["cyber"]))
		require.JSONEq(t, `"unavailable_for_model"`, string(descriptor.AccessPrograms["daybreak_availability"]))
		for _, name := range []string{"browser_use", "computer_use"} {
			require.Contains(t, descriptor.Messages.ConfirmationPolicies[name], "# Computer/Browser Use Confirmation Policy")
			require.Contains(t, descriptor.Messages.ConfirmationPolicies[name], tc.confirmation)
		}
	}
}

func TestUserCatalogDaybreakRetainsLocalContract(t *testing.T) {
	for _, tc := range []struct {
		slug, name, effort string
		context, max       int
		apps               bool
	}{
		{"gpt-daybreak-blue-latest", "Daybreak Blue", "low", 272000, 872000, true},
		{"gpt-daybreak-red-latest", "Daybreak Red", "medium", 372000, 372000, false},
	} {
		var descriptor struct {
			Name       string `json:"display_name"`
			Visibility string `json:"visibility"`
			Specialty  string `json:"model_specialty"`
			Effort     string `json:"default_reasoning_level"`
			Context    int    `json:"context_window"`
			Max        int    `json:"max_context_window"`
			Apps       bool   `json:"include_apps_usage_instructions"`
			Plugins    bool   `json:"include_plugin_usage_instructions"`
		}
		require.NoError(t, json.Unmarshal(bundledOfficialCodexDescriptors[tc.slug], &descriptor))
		require.Equal(t, tc.name, descriptor.Name)
		require.Equal(t, "hide", descriptor.Visibility)
		require.Equal(t, "cyber", descriptor.Specialty)
		require.Equal(t, tc.effort, descriptor.Effort)
		require.Equal(t, tc.context, descriptor.Context)
		require.Equal(t, tc.max, descriptor.Max)
		require.Equal(t, tc.apps, descriptor.Apps)
		require.Equal(t, tc.apps, descriptor.Plugins)
	}
}
