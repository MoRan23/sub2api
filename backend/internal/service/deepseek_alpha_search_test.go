package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type deepSeekAlphaMemoryReferences struct {
	mu   sync.Mutex
	refs map[string]DeepSeekAlphaReference
}

func newDeepSeekAlphaMemoryReferences() *deepSeekAlphaMemoryReferences {
	return &deepSeekAlphaMemoryReferences{refs: make(map[string]DeepSeekAlphaReference)}
}
func (m *deepSeekAlphaMemoryReferences) Get(_ context.Context, scope DeepSeekAlphaScope, id string) (*DeepSeekAlphaReference, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	ref, ok := m.refs[fmt.Sprintf("%v/%s", scope, id)]
	if !ok {
		return nil, ErrDeepSeekAlphaReferenceNotFound
	}
	return &ref, nil
}
func (m *deepSeekAlphaMemoryReferences) Put(_ context.Context, scope DeepSeekAlphaScope, refs []DeepSeekAlphaReference) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, ref := range refs {
		m.refs[fmt.Sprintf("%v/%s", scope, ref.ID)] = ref
	}
	return nil
}

func TestDeepSeekAlphaSearchReferencesAndOperations(t *testing.T) {
	adapter := NewDeepSeekAlphaAdapter(newDeepSeekAlphaMemoryReferences())
	scope := DeepSeekAlphaScope{UserID: 1, APIKeyID: 2, GroupID: 3}
	var operations []string
	call := func(_ context.Context, operation string, body []byte) ([]byte, error) {
		operations = append(operations, operation)
		if operation == "search" {
			require.JSONEq(t, `{"query":"example","count":10}`, string(body))
			return []byte(`{"results":[{"url":"https://example.com/a","title":"Example","snippet":"A result"}]}`), nil
		}
		return []byte(`{"title":"Page","content":"first line\nneedle [next](/next)\nlast line"}`), nil
	}
	search, err := adapter.Execute(context.Background(), scope, []byte(`{"id":"session","model":"deepseek-flash-cyber","commands":{"search_query":[{"q":"example"}]}}`), call)
	require.NoError(t, err)
	require.Len(t, search.Results, 1)
	require.Contains(t, search.Output, "A result")
	ref := search.Results[0].RefID
	opened, err := adapter.Execute(context.Background(), scope, []byte(fmt.Sprintf(`{"id":"session","model":"deepseek-flash-cyber","commands":{"open":[{"ref_id":%q,"lineno":1}]}}`, ref)), call)
	require.NoError(t, err)
	require.Contains(t, opened.Output, "L1: needle 【0†next】")
	require.NotContains(t, opened.Output, "L0:")
	clicked, err := adapter.Execute(context.Background(), scope, []byte(fmt.Sprintf(`{"id":"session","model":"deepseek-flash-cyber","commands":{"click":[{"ref_id":%q,"id":0}]}}`, opened.Results[0].RefID)), func(_ context.Context, operation string, body []byte) ([]byte, error) {
		operations = append(operations, operation)
		require.JSONEq(t, `{"url":"https://example.com/next"}`, string(body))
		return []byte(`{"title":"Next","content":"another page"}`), nil
	})
	require.NoError(t, err)
	require.Contains(t, clicked.Output, "another page")
	found, err := adapter.Execute(context.Background(), scope, []byte(fmt.Sprintf(`{"id":"session","model":"deepseek-flash-cyber","commands":{"find":[{"ref_id":%q,"pattern":"missing"}]}}`, ref)), call)
	require.NoError(t, err)
	require.Contains(t, found.Output, "Pattern not found")
	require.Equal(t, []string{"search", "fetch", "fetch", "fetch"}, operations)
	scope.APIKeyID = 9
	_, err = adapter.Execute(context.Background(), scope, []byte(fmt.Sprintf(`{"id":"session","model":"deepseek-flash-cyber","commands":{"open":[{"ref_id":%q}]}}`, ref)), call)
	require.ErrorIs(t, err, ErrDeepSeekAlphaReferenceNotFound)
}

func TestDeepSeekAlphaCompatibilitySettings(t *testing.T) {
	for _, tc := range []struct {
		name     string
		settings string
	}{
		{"Codex default", `{"allowed_callers":["direct"],"external_web_access":true,"search_context_size":"low"}`},
		{"direct among known callers", `{"allowed_callers":["shell","direct","code_interpreter"]}`},
		{"omitted", `{}`},
		{"null", `{"allowed_callers":null}`},
		{"empty callers", `{"allowed_callers":[]}`},
		{"shell only", `{"allowed_callers":["shell"]}`},
		{"unknown caller", `{"allowed_callers":["direct","future_caller"]}`},
		{"string caller", `{"allowed_callers":"direct"}`},
		{"user location", `{"user_location":{"type":"approximate","country":"US","city":"New York"}}`},
		{"unmapped filters", `{"filters":{"allowed_domains":["example.com"]}}`},
		{"future metadata", `{"future_metadata":{"locale":"en-US","enabled":true}}`},
		{"unknown context size", `{"search_context_size":"future_size"}`},
		{"non-string context size", `{"search_context_size":{}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			adapter := NewDeepSeekAlphaAdapter(newDeepSeekAlphaMemoryReferences())
			var operation string
			var payload []byte
			response, err := adapter.Execute(context.Background(), DeepSeekAlphaScope{UserID: 1, APIKeyID: 2, GroupID: 3},
				[]byte(`{"id":"s","model":"deepseek-flash-cyber","settings":`+tc.settings+`,"commands":{"search_query":[{"q":"example"}]}}`),
				func(_ context.Context, calledOperation string, body []byte) ([]byte, error) {
					operation = calledOperation
					payload = body
					return []byte(`{"results":[]}`), nil
				})
			require.NoError(t, err)
			require.NotNil(t, response)
			require.Equal(t, "search", operation)
			require.JSONEq(t, `{"query":"example","count":10,"settings":`+tc.settings+`}`, string(payload))
		})
	}
}

func TestDeepSeekAlphaOutputLengthPreferences(t *testing.T) {
	for _, tc := range []struct {
		name, settings, responseLength string
		budget                         int
	}{
		{"default", `{}`, `null`, 24000},
		{"low context", `{"search_context_size":"low"}`, `null`, 12000},
		{"high context", `{"search_context_size":"high"}`, `null`, 48000},
		{"unknown context", `{"search_context_size":"future"}`, `null`, 24000},
		{"non-string context", `{"search_context_size":{}}`, `null`, 24000},
		{"short response", `{}`, `"short"`, 12000},
		{"medium overrides context", `{"search_context_size":"high"}`, `"medium"`, 24000},
		{"long response", `{}`, `"long"`, 48000},
		{"unknown response", `{}`, `"future"`, 24000},
		{"non-string response", `{}`, `{}`, 24000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var request deepSeekAlphaRequest
			require.NoError(t, json.Unmarshal([]byte(`{"settings":`+tc.settings+`,"commands":{"search_query":[{"q":"example"}],"response_length":`+tc.responseLength+`}}`), &request))
			_, budget, err := NewDeepSeekAlphaAdapter(newDeepSeekAlphaMemoryReferences()).prepare(context.Background(), DeepSeekAlphaScope{}, request)
			require.NoError(t, err)
			require.Equal(t, tc.budget, budget)
		})
	}
}

func TestDeepSeekAlphaRejectsWholeBatchBeforeCalling(t *testing.T) {
	cases := []string{
		`{"search_query":[{"q":"ok"}],"weather":[{}]}`,
		`{"search_query":[{"q":"ok"}],"click":[{"ref_id":"unknown"}]}`,
		`{"search_query":[{"q":"ok"}],"find":[{"ref_id":"https://example.com","pattern":""}]}`,
		`{"search_query":[{"q":42}]}`,
		`{"search_query":[null]}`,
		`{"open":[null]}`,
		`{"search_query":[` + strings.TrimSuffix(strings.Repeat(`{"q":"ok"},`, 17), ",") + `]}`,
	}
	for _, commands := range cases {
		t.Run(commands[:min(len(commands), 60)], func(t *testing.T) {
			adapter := NewDeepSeekAlphaAdapter(newDeepSeekAlphaMemoryReferences())
			_, err := adapter.Execute(context.Background(), DeepSeekAlphaScope{UserID: 1, APIKeyID: 2, GroupID: 3}, []byte(`{"id":"session","model":"deepseek-flash","commands":`+commands+`}`), func(context.Context, string, []byte) ([]byte, error) {
				t.Error("upstream must not run")
				return nil, nil
			})
			require.Error(t, err)
		})
	}
	for _, settings := range []string{`{"external_web_access":false}`, `{"external_web_access":"cached"}`, `{"external_web_access":"indexed"}`} {
		_, err := NewDeepSeekAlphaAdapter(newDeepSeekAlphaMemoryReferences()).Execute(context.Background(), DeepSeekAlphaScope{UserID: 1, APIKeyID: 2, GroupID: 3}, []byte(`{"id":"s","model":"deepseek-flash","settings":`+settings+`,"commands":{"search_query":[{"q":"q"}]}}`), func(context.Context, string, []byte) ([]byte, error) {
			t.Error("upstream must not run")
			return nil, nil
		})
		require.Error(t, err)
	}
}

func TestDeepSeekAlphaQueryFilters(t *testing.T) {
	days := uint64(7)
	query, err := deepSeekAlphaQueryText(deepSeekAlphaQuery{Query: "test", Domains: []string{"example.com", "other.example", "-bad.example"}, Recency: &days}, time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC))
	require.NoError(t, err)
	require.Equal(t, "test -site:bad.example (site:example.com OR site:other.example) after:2026-11-23", query)
	query, err = deepSeekAlphaQueryText(deepSeekAlphaQuery{Query: strings.Repeat("x", 256), Domains: []string{"example.com"}}, time.Now())
	require.NoError(t, err)
	require.Equal(t, strings.Repeat("x", 256)+" site:example.com", query)
	_, err = deepSeekAlphaQueryText(deepSeekAlphaQuery{Query: "test", Domains: []string{"example.com/x"}}, time.Now())
	require.Error(t, err)
}

func TestDeepSeekAlphaPreservesForwardedFields(t *testing.T) {
	for _, tc := range []struct {
		name, commands, operation, expected string
	}{
		{"search options", `{"search_query":[{"q":"example","count":0,"domains":["example.com"],"overlap":"command","future_command":{"mode":"new"}}]}`, "search", `{"query":"example site:example.com","count":0,"domains":["example.com"],"overlap":"command","future_command":{"mode":"new"}}`},
		{"null count", `{"search_query":[{"q":"","count":null}]}`, "search", `{"query":"","count":null,"overlap":"root"}`},
		{"common count", `{"search_query":[{"q":"example"}]}`, "search", `{"query":"example","count":20,"overlap":"root"}`},
		{"open options", `{"open":[{"ref_id":"https://example.com","lineno":4,"future_command":true}]}`, "fetch", `{"url":"https://example.com","count":20,"overlap":"root","future_command":true}`},
		{"find options", `{"find":[{"ref_id":"page-ref","pattern":"needle","future_command":true}]}`, "fetch", `{"url":"https://example.com/page","count":20,"overlap":"root","future_command":true}`},
		{"click options", `{"click":[{"ref_id":"page-ref","id":0,"future_command":true}]}`, "fetch", `{"url":"https://example.com/link","count":20,"overlap":"root","future_command":true}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newDeepSeekAlphaMemoryReferences()
			scope := DeepSeekAlphaScope{UserID: 1, APIKeyID: 2, GroupID: 3, SessionID: "s"}
			require.NoError(t, store.Put(context.Background(), scope, []DeepSeekAlphaReference{{ID: "page-ref", URL: "https://example.com/page", Links: []string{"https://example.com/link"}}}))
			const settings = `{"user_location":{"country":"US"},"allowed_callers":["shell"],"future_setting":null}`
			var calledOperation string
			var payload []byte
			_, err := NewDeepSeekAlphaAdapter(store).Execute(context.Background(), scope,
				[]byte(`{"id":"s","model":"deepseek-flash-cyber","max_output_tokens":100,"count":20,"overlap":"root","future_root":{"enabled":true},"settings":`+settings+`,"commands":`+tc.commands+`}`),
				func(_ context.Context, operation string, body []byte) ([]byte, error) {
					calledOperation = operation
					payload = body
					if operation == "search" {
						return []byte(`{"results":[]}`), nil
					}
					return []byte(`{"content":""}`), nil
				})
			require.NoError(t, err)
			require.Equal(t, tc.operation, calledOperation)
			require.JSONEq(t, strings.TrimSuffix(tc.expected, "}")+`,"future_root":{"enabled":true},"settings":`+settings+`}`, string(payload))
		})
	}
}

func TestDeepSeekAlphaConcurrencyPartialSuccessAndUniqueReferences(t *testing.T) {
	adapter := NewDeepSeekAlphaAdapter(newDeepSeekAlphaMemoryReferences())
	var active, peak, calls atomic.Int32
	response, err := adapter.Execute(context.Background(), DeepSeekAlphaScope{UserID: 1, APIKeyID: 2, GroupID: 3}, []byte(`{"id":"same","model":"deepseek-flash","commands":{"search_query":[`+strings.TrimSuffix(strings.Repeat(`{"q":"test"},`, 16), ",")+`]}}`), func(ctx context.Context, _ string, _ []byte) ([]byte, error) {
		current := active.Add(1)
		defer active.Add(-1)
		for previous := peak.Load(); current > previous; previous = peak.Load() {
			if peak.CompareAndSwap(previous, current) {
				break
			}
		}
		count := calls.Add(1)
		time.Sleep(5 * time.Millisecond)
		if count == 2 {
			return nil, errors.New("secret internal detail")
		}
		return []byte(`{"results":[{"title":"Title","url":"https://example.com","snippet":"text"}]}`), nil
	})
	require.NoError(t, err)
	require.EqualValues(t, 16, calls.Load())
	require.LessOrEqual(t, peak.Load(), int32(4))
	require.Greater(t, peak.Load(), int32(1))
	require.Len(t, response.Results, 15)
	require.Contains(t, response.Output, "Search operation failed")
	require.NotContains(t, response.Output, "secret")
	seen := make(map[string]bool)
	for _, result := range response.Results {
		require.False(t, seen[result.RefID])
		seen[result.RefID] = true
	}
}

func TestDeepSeekAlphaEmptyResponsesAndOutputBound(t *testing.T) {
	adapter := NewDeepSeekAlphaAdapter(newDeepSeekAlphaMemoryReferences())
	for _, data := range []string{`{"results":[]}`, `{"results":[{"url":"https://example.com","snippet":"` + strings.Repeat("汉", 1000) + `"}]}`} {
		response, err := adapter.Execute(context.Background(), DeepSeekAlphaScope{UserID: 1, APIKeyID: 2, GroupID: 3}, []byte(`{"id":"s","model":"deepseek-flash","max_output_tokens":100,"commands":{"search_query":[{"q":"q"}]}}`), func(context.Context, string, []byte) ([]byte, error) { return []byte(data), nil })
		require.NoError(t, err)
		require.LessOrEqual(t, len(response.Output), 400)
		encoded, err := json.Marshal(response)
		require.NoError(t, err)
		require.True(t, json.Valid(encoded))
	}
}

func TestDeepSeekAlphaNumberLinksBoundAndRelativeURL(t *testing.T) {
	reference := DeepSeekAlphaReference{}
	input := strings.Repeat("[next](../next) ", 300) + "[bad](javascript:alert)"
	output := deepSeekAlphaNumberLinks(input, "https://example.com/a/page", &reference)
	require.Len(t, reference.Links, 256)
	require.Equal(t, "https://example.com/next", reference.Links[0])
	require.Contains(t, output, "【255†next】")
	require.Contains(t, output, "[bad](javascript:alert)")
	require.Equal(t, input, deepSeekAlphaNumberLinks(input, "https://%", &DeepSeekAlphaReference{}))
}

func TestDeepSeekAlphaCanceledBeforeExecutionDoesNotCallUpstream(t *testing.T) {
	adapter := NewDeepSeekAlphaAdapter(newDeepSeekAlphaMemoryReferences())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	response, err := adapter.Execute(ctx, DeepSeekAlphaScope{UserID: 1, APIKeyID: 2, GroupID: 3}, []byte(`{"id":"s","model":"deepseek-flash","commands":{"search_query":[{"q":"q"}]}}`), func(context.Context, string, []byte) ([]byte, error) {
		t.Error("cancelled request reached upstream")
		return nil, nil
	})
	require.NoError(t, err)
	require.Contains(t, response.Output, "cancelled")
	require.Empty(t, response.Results)
}

type deepSeekAlphaFailingReferences struct{ err error }

func (r deepSeekAlphaFailingReferences) Get(context.Context, DeepSeekAlphaScope, string) (*DeepSeekAlphaReference, error) {
	return nil, r.err
}
func (r deepSeekAlphaFailingReferences) Put(context.Context, DeepSeekAlphaScope, []DeepSeekAlphaReference) error {
	return r.err
}

func TestDeepSeekAlphaStorageFailureClassification(t *testing.T) {
	cause := errors.New("internal Redis address")
	scope := DeepSeekAlphaScope{UserID: 1, APIKeyID: 2, GroupID: 3}
	adapter := NewDeepSeekAlphaAdapter(deepSeekAlphaFailingReferences{err: cause})
	_, err := adapter.Execute(context.Background(), scope, []byte(`{"id":"s","model":"deepseek-flash","commands":{"open":[{"ref_id":"turn1search0"}]}}`), func(context.Context, string, []byte) ([]byte, error) {
		t.Error("failed reference lookup must not reach upstream")
		return nil, nil
	})
	require.ErrorIs(t, err, ErrDeepSeekAlphaReferenceStorageUnavailable)
	require.ErrorIs(t, err, cause)
	require.NotErrorIs(t, err, ErrDeepSeekAlphaReferenceNotFound)
	_, err = NewDeepSeekAlphaAdapter(nil).Execute(context.Background(), scope, []byte(`{"id":"s","model":"deepseek-flash","commands":{"search_query":[{"q":"q"}]}}`), nil)
	require.ErrorIs(t, err, ErrDeepSeekAlphaReferenceStorageUnavailable)
}

func TestDeepSeekAlphaReferenceWriteFailurePreservesSuccessfulOutput(t *testing.T) {
	adapter := NewDeepSeekAlphaAdapter(deepSeekAlphaFailingReferences{err: errors.New("internal Redis address")})
	response, err := adapter.Execute(context.Background(), DeepSeekAlphaScope{UserID: 1, APIKeyID: 2, GroupID: 3}, []byte(`{"id":"s","model":"deepseek-flash","commands":{"search_query":[{"q":"q"}]}}`), func(context.Context, string, []byte) ([]byte, error) {
		return []byte(`{"results":[{"url":"https://example.com","title":"Title","snippet":"successful result"}]}`), nil
	})
	require.NoError(t, err)
	require.Contains(t, response.Output, "successful result")
	require.Contains(t, response.Output, "Reference storage unavailable")
	require.NotContains(t, response.Output, "internal Redis address")
	require.Len(t, response.Results, 1)
}
