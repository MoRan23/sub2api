//go:build unit

package service

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

// Use fixed sources and the original call signature so the same fixture runs
// against the parent revision without depending on automatic-source support.
func BenchmarkOpenAIGroupModelsMetadata(b *testing.B) {
	models := []string{"gpt-5.6-sol", "gpt-5.6-terra", "gpt-5.6-luna", "gpt-6-sol", "gpt-6-astra", "gpt-6-luna", "gpt-6.1-sol"}
	type descriptor struct {
		Slug             string          `json:"slug"`
		DisplayName      string          `json:"display_name"`
		BaseInstructions string          `json:"base_instructions"`
		ContextWindow    int             `json:"context_window"`
		ShellType        string          `json:"shell_type"`
		ModelMessages    json.RawMessage `json:"model_messages"`
	}
	type standardModel struct {
		ID     string `json:"id"`
		Object string `json:"object"`
	}
	descriptors := make([]descriptor, len(models))
	standard := make([]standardModel, len(models))
	for i, model := range models {
		descriptors[i] = descriptor{
			Slug: model, DisplayName: model, BaseInstructions: strings.Repeat("x", 20<<10),
			ContextWindow: 272000, ShellType: "shell_command",
			ModelMessages: json.RawMessage(`{"tools":{"unknown_extension":null},"unknown_field":[1,null,true]}`),
		}
		standard[i] = standardModel{ID: model, Object: "model"}
	}
	raw, err := json.Marshal(struct {
		Models []descriptor `json:"models"`
	}{descriptors})
	if err != nil {
		b.Fatal(err)
	}
	listed, err := json.Marshal(struct {
		Object string          `json:"object"`
		Data   []standardModel `json:"data"`
	}{"list", standard})
	if err != nil {
		b.Fatal(err)
	}
	group := &Group{ID: 1, Platform: PlatformOpenAI}
	accounts := make([]Account, 2000)
	for i := range accounts {
		accounts[i] = groupCatalogAccount(int64(i+1), nil)
		accounts[i].PrepareSharedSnapshot()
	}
	official := &OpenAIModelsResponse{Body: raw, ETag: codexModelsManifestBodyETag(raw)}
	fixed := []pinnedOpenAIModelsResult{{
		account: &accounts[0],
		response: &OpenAIModelsResponse{
			Body: listed, ETag: codexModelsManifestBodyETag(listed),
			upstreamSourceBody: raw, sourceIdentity: "benchmark-fixed",
			sourceContentVersion: codexModelsManifestBodyETag(raw),
		},
	}}
	b.Run("rebuild_7x20KiB", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			response, _, err := buildOpenAIGroupModelsCatalog(group, accounts[:1], accounts[:1], fixed, official, official, "", true, &accounts[0])
			if err != nil {
				b.Fatal(err)
			}
			catalogBenchmarkResponse = response
		}
	})
	b.Run("cached_304_2000_accounts_7x20KiB", func(b *testing.B) {
		ctx := context.Background()
		svc := &OpenAIGatewayService{}
		warm, _, err := svc.cachedOpenAIGroupModelsCatalog(ctx, group, accounts, accounts, fixed, official, official, "", "client", "projection-version", true, &accounts[0])
		if err != nil {
			b.Fatal(err)
		}
		var manifest struct {
			Models []struct {
				BaseInstructions string `json:"base_instructions"`
			} `json:"models"`
		}
		if err := json.Unmarshal(warm.Body, &manifest); err != nil || len(manifest.Models) != len(models) {
			b.Fatalf("unexpected warm catalog: models=%d error=%v", len(manifest.Models), err)
		}
		for _, model := range manifest.Models {
			if len(model.BaseInstructions) != 20<<10 {
				b.Fatalf("warm catalog lost long prompt: %d bytes", len(model.BaseInstructions))
			}
		}
		conditional, _, err := svc.cachedOpenAIGroupModelsCatalog(ctx, group, accounts, accounts, fixed, official, official, warm.ETag, "client", "projection-version", true, &accounts[0])
		if err != nil || !conditional.NotModified || len(conditional.Body) != 0 {
			b.Fatalf("conditional catalog did not return 304: %v", err)
		}
		b.ReportAllocs()
		for b.Loop() {
			response, _, err := svc.cachedOpenAIGroupModelsCatalog(ctx, group, accounts, accounts, fixed, official, official, warm.ETag, "client", "projection-version", true, &accounts[0])
			if err != nil {
				b.Fatal(err)
			}
			catalogBenchmarkResponse = response
		}
	})
}
