package service

import (
	"context"
	"testing"
)

func BenchmarkDeepSeekAlphaExecuteSingleQuery(b *testing.B) {
	benchmarkDeepSeekAlphaExecute(b,
		`{"id":"benchmark-session","model":"deepseek-flash-cyber","settings":{"allowed_callers":["direct"],"external_web_access":true,"search_context_size":"medium"},"commands":{"search_query":[{"q":"Go documentation"}],"response_length":"medium"}}`,
		"search: Go documentation\nNo search results returned.")
}

func BenchmarkDeepSeekAlphaExecuteFourQueries(b *testing.B) {
	benchmarkDeepSeekAlphaExecute(b,
		`{"id":"benchmark-session","model":"deepseek-flash-cyber","settings":{"allowed_callers":["direct"],"external_web_access":true,"search_context_size":"medium"},"commands":{"search_query":[{"q":"Go documentation"},{"q":"Go concurrency"},{"q":"Go testing"},{"q":"Go profiling"}],"response_length":"medium"}}`,
		"search: Go documentation\nNo search results returned.\n\nsearch: Go concurrency\nNo search results returned.\n\nsearch: Go testing\nNo search results returned.\n\nsearch: Go profiling\nNo search results returned.")
}

// One benchmark operation is one complete Alpha batch. Empty successful provider
// results isolate parsing, conversion, goroutine scheduling and output assembly
// from network, reference storage, account selection and billing costs.
func benchmarkDeepSeekAlphaExecute(b *testing.B, request, expectedOutput string) {
	b.Helper()
	adapter := NewDeepSeekAlphaAdapter(newDeepSeekAlphaMemoryReferences())
	scope := DeepSeekAlphaScope{UserID: 1, APIKeyID: 2, GroupID: 3}
	ctx := context.Background()
	body := []byte(request)
	emptyResults := []byte(`{"results":[]}`)
	call := func(context.Context, string, []byte) ([]byte, error) {
		return emptyResults, nil
	}
	response, err := adapter.Execute(ctx, scope, body, call)
	if err != nil {
		b.Fatal(err)
	}
	if response.Output != expectedOutput || len(response.Results) != 0 {
		b.Fatalf("unexpected initial output: %#v", response)
	}

	b.ReportAllocs()
	for b.Loop() {
		response, err = adapter.Execute(ctx, scope, body, call)
		if err != nil {
			b.Fatal(err)
		}
	}
	if response.Output != expectedOutput || len(response.Results) != 0 {
		b.Fatalf("unexpected final output: %#v", response)
	}
}
