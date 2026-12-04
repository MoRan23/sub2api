//go:build unit

package service

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

func BenchmarkOpenAIGroupAPIKeyCatalogHotEntry(b *testing.B) {
	_, repo := groupAPIKeyCatalogTestAccounts(1, 2, 3, 4, 5, 6, 7)
	bodies := make(map[int64]string, 7)
	for id := int64(1); id <= 7; id++ {
		bodies[id] = fmt.Sprintf(`{"models":[{"slug":"custom-%d","display_name":"Source %d","base_instructions":%q,"context_window":272000,"model_messages":{"tools":{"unknown_extension":null}}}]}`, id, id, strings.Repeat("x", 20<<10))
	}
	var httpCalls atomic.Int32
	svc := newCodexModelsAPIKeyTestService(&codexModelsHTTPUpstreamStub{do: func(_ *http.Request, _ string, id int64, _ int) (*http.Response, error) {
		httpCalls.Add(1)
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Etag": []string{fmt.Sprintf(`"source-%d"`, id)}},
			Body:       io.NopCloser(strings.NewReader(bodies[id])),
		}, nil
	}})
	svc.accountRepo = automaticCatalogIntegrationRepo{repo}
	group := &Group{ID: 1, Platform: PlatformOpenAI, ModelAllowlist: GroupModelAllowlist{Enabled: true, Models: []string{"custom-*"}}}
	ctx := context.Background()
	warm, _, err := svc.BuildOpenAIGroupModelsCatalog(ctx, group, "0.174.0", "", true)
	if err != nil {
		b.Fatal(err)
	}
	var manifest struct {
		Models []struct {
			BaseInstructions string `json:"base_instructions"`
		} `json:"models"`
	}
	if err := json.Unmarshal(warm.Body, &manifest); err != nil || len(manifest.Models) != 7 {
		b.Fatalf("automatic source catalog is incomplete: models=%d error=%v", len(manifest.Models), err)
	}
	for _, model := range manifest.Models {
		if len(model.BaseInstructions) != 20<<10 {
			b.Fatalf("automatic source prompt changed: %d bytes", len(model.BaseInstructions))
		}
	}
	warmHTTP, warmGets := httpCalls.Load(), repo.gets.Load()
	if warmHTTP != 7 {
		b.Fatalf("expected seven source fetches during warmup, got %d", warmHTTP)
	}
	b.ReportAllocs()
	for b.Loop() {
		response, _, err := svc.BuildOpenAIGroupModelsCatalog(ctx, group, "0.174.0", warm.ETag, true)
		if err != nil {
			b.Fatal(err)
		}
		if !response.NotModified || len(response.Body) != 0 {
			b.Fatal("hot entry did not return the cached 304 representation")
		}
		catalogBenchmarkResponse = response
	}
	if httpCalls.Load() != warmHTTP || repo.gets.Load() != warmGets {
		b.Fatalf("hot entry repeated I/O: HTTP %d -> %d, GetByID %d -> %d", warmHTTP, httpCalls.Load(), warmGets, repo.gets.Load())
	}
	b.ReportMetric(0, "http_calls/op")
	b.ReportMetric(0, "account_reads/op")
}
