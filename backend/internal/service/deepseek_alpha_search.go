package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
)

const (
	DeepSeekAlphaReferenceTTL      = 30 * time.Minute
	DeepSeekAlphaMaxReferences     = 256
	DeepSeekAlphaMaxLinks          = 256
	DeepSeekAlphaMaxReferenceBytes = 64 * 1024
	deepSeekAlphaMaxOperations     = 16
)

var (
	ErrDeepSeekAlphaReferenceNotFound           = errors.New("search reference is expired or unavailable in this session; open the URL directly")
	ErrDeepSeekAlphaReferenceStorageUnavailable = errors.New("search reference storage is unavailable")
)

type DeepSeekAlphaScope struct {
	UserID    int64
	APIKeyID  int64
	GroupID   int64
	SessionID string
}

type DeepSeekAlphaReference struct {
	ID    string   `json:"id"`
	URL   string   `json:"url"`
	Title string   `json:"title"`
	Links []string `json:"links,omitempty"`
}

type DeepSeekAlphaReferenceStore interface {
	Get(context.Context, DeepSeekAlphaScope, string) (*DeepSeekAlphaReference, error)
	Put(context.Context, DeepSeekAlphaScope, []DeepSeekAlphaReference) error
}

type DeepSeekAlphaCall func(context.Context, string, []byte) ([]byte, error)

type DeepSeekAlphaTextResult struct {
	Type    string `json:"type"`
	RefID   string `json:"ref_id"`
	URL     string `json:"url"`
	Title   string `json:"title"`
	Snippet string `json:"snippet,omitempty"`
}

type DeepSeekAlphaResponse struct {
	Output  string                    `json:"output"`
	Results []DeepSeekAlphaTextResult `json:"results"`
}

type DeepSeekAlphaAdapter struct{ store DeepSeekAlphaReferenceStore }

func NewDeepSeekAlphaAdapter(store DeepSeekAlphaReferenceStore) *DeepSeekAlphaAdapter {
	return &DeepSeekAlphaAdapter{store: store}
}

type deepSeekAlphaRequest struct {
	ID              string                     `json:"id"`
	Model           string                     `json:"model"`
	Commands        map[string]json.RawMessage `json:"commands"`
	Settings        map[string]json.RawMessage `json:"settings"`
	MaxOutputTokens *uint64                    `json:"max_output_tokens"`
}

type deepSeekAlphaQuery struct {
	Query   string   `json:"q"`
	Recency *uint64  `json:"recency"`
	Domains []string `json:"domains"`
}

type deepSeekAlphaOperation struct {
	kind    string
	query   string
	url     string
	line    uint64
	pattern string
}

// Execute validates the entire batch, including references, before making any
// billable calls. The callback owns scheduling and settlement of each operation.
func (a *DeepSeekAlphaAdapter) Execute(ctx context.Context, scope DeepSeekAlphaScope, body []byte, call DeepSeekAlphaCall) (*DeepSeekAlphaResponse, error) {
	var request deepSeekAlphaRequest
	if err := json.Unmarshal(body, &request); err != nil {
		return nil, fmt.Errorf("invalid Alpha Search JSON: %w", err)
	}
	if scope.UserID <= 0 || scope.APIKeyID <= 0 || scope.GroupID <= 0 {
		return nil, errors.New("authenticated search scope is required")
	}
	if strings.TrimSpace(request.ID) == "" || len(request.ID) > 256 || strings.TrimSpace(request.Model) == "" {
		return nil, errors.New("Alpha Search requires model and a session id of at most 256 bytes")
	}
	scope.SessionID = request.ID
	if a.store == nil {
		return nil, ErrDeepSeekAlphaReferenceStorageUnavailable
	}
	operations, budget, err := a.prepare(ctx, scope, request)
	if err != nil {
		return nil, err
	}
	output := make([]DeepSeekAlphaResponse, len(operations))
	semaphore := make(chan struct{}, 4)
	var workers sync.WaitGroup
	for index, operation := range operations {
		workers.Add(1)
		go func() {
			defer workers.Done()
			select {
			case semaphore <- struct{}{}:
				defer func() { <-semaphore }()
			case <-ctx.Done():
				output[index].Output = "Search operation cancelled."
				return
			}
			if ctx.Err() != nil {
				output[index].Output = "Search operation cancelled."
				return
			}
			result, err := a.executeOperation(ctx, scope, operation, budget/len(operations), call)
			if err != nil {
				output[index].Output = "Search operation failed. Retry this operation separately."
				return
			}
			output[index] = result
		}()
	}
	workers.Wait()
	response := &DeepSeekAlphaResponse{Results: make([]DeepSeekAlphaTextResult, 0)}
	var text strings.Builder
	for index, result := range output {
		if index > 0 {
			text.WriteString("\n\n")
		}
		label := operations[index].url
		if operations[index].kind == "search" {
			label = operations[index].query
		}
		fmt.Fprintf(&text, "%s: %s\n", operations[index].kind, label)
		text.WriteString(result.Output)
		response.Results = append(response.Results, result.Results...)
	}
	response.Output = deepSeekAlphaTruncate(text.String(), budget)
	return response, nil
}

func (a *DeepSeekAlphaAdapter) prepare(ctx context.Context, scope DeepSeekAlphaScope, request deepSeekAlphaRequest) ([]deepSeekAlphaOperation, int, error) {
	budget := 24000
	for key, value := range request.Settings {
		if string(value) == "null" {
			continue
		}
		switch key {
		case "external_web_access":
			if string(value) != "true" && string(value) != `"live"` {
				return nil, 0, errors.New("DeepSeek Alpha Search requires live web access; configure web_search = \"live\"")
			}
		case "allowed_callers":
			var callers []string
			if json.Unmarshal(value, &callers) != nil || !slices.Contains(callers, "direct") {
				return nil, 0, errors.New("settings.allowed_callers must be an array that allows direct calls")
			}
			for _, caller := range callers {
				switch caller {
				case "direct", "shell", "code_interpreter":
					continue
				default:
					return nil, 0, errors.New("invalid settings.allowed_callers value")
				}
			}
		case "search_context_size":
			var size string
			if json.Unmarshal(value, &size) != nil || (size != "low" && size != "medium" && size != "high") {
				return nil, 0, errors.New("invalid search_context_size")
			}
			if size == "low" {
				budget = 12000
			}
			if size == "high" {
				budget = 48000
			}
		default:
			return nil, 0, fmt.Errorf("DeepSeek Alpha Search does not support settings.%s", key)
		}
	}
	operationCount := 0
	for key, value := range request.Commands {
		if string(value) == "null" {
			continue
		}
		switch key {
		case "search_query", "open", "find", "click":
			var entries []json.RawMessage
			if json.Unmarshal(value, &entries) != nil {
				return nil, 0, fmt.Errorf("invalid %s command", key)
			}
			operationCount += len(entries)
			if operationCount > deepSeekAlphaMaxOperations {
				return nil, 0, errors.New("Alpha Search supports at most 16 operations")
			}
		case "response_length":
			var length string
			if json.Unmarshal(value, &length) != nil {
				return nil, 0, errors.New("invalid response_length")
			}
			switch length {
			case "short":
				budget = 12000
			case "medium":
				budget = 24000
			case "long":
				budget = 48000
			default:
				return nil, 0, errors.New("invalid response_length")
			}
		default:
			return nil, 0, fmt.Errorf("DeepSeek Alpha Search does not support command %s", key)
		}
	}
	if request.MaxOutputTokens != nil {
		if *request.MaxOutputTokens == 0 {
			return nil, 0, errors.New("max_output_tokens must be positive")
		}
		if *request.MaxOutputTokens < uint64(budget/4) {
			budget = int(*request.MaxOutputTokens) * 4
		}
	}
	operations := make([]deepSeekAlphaOperation, 0)
	var queries []deepSeekAlphaQuery
	if raw := request.Commands["search_query"]; len(raw) > 0 {
		if err := json.Unmarshal(raw, &queries); err != nil {
			return nil, 0, errors.New("invalid search_query")
		}
	}
	for _, query := range queries {
		text, err := deepSeekAlphaQueryText(query, time.Now().UTC())
		if err != nil {
			return nil, 0, err
		}
		operations = append(operations, deepSeekAlphaOperation{kind: "search", query: text})
	}
	for _, kind := range []string{"open", "find", "click"} {
		raw := request.Commands[kind]
		if len(raw) == 0 {
			continue
		}
		var entries []struct {
			RefID   string  `json:"ref_id"`
			Line    uint64  `json:"lineno"`
			ID      *uint64 `json:"id"`
			Pattern string  `json:"pattern"`
		}
		if json.Unmarshal(raw, &entries) != nil {
			return nil, 0, fmt.Errorf("invalid %s command", kind)
		}
		for _, entry := range entries {
			if kind == "find" && (entry.Pattern == "" || len(entry.Pattern) > 4096) {
				return nil, 0, errors.New("find requires a nonempty pattern of at most 4096 bytes")
			}
			if kind == "click" && entry.ID == nil {
				return nil, 0, errors.New("click requires a link id")
			}
			target := entry.RefID
			if kind == "click" || !strings.HasPrefix(target, "https://") && !strings.HasPrefix(target, "http://") {
				if len(target) > 128 {
					return nil, 0, ErrDeepSeekAlphaReferenceNotFound
				}
				ref, err := a.store.Get(ctx, scope, target)
				if errors.Is(err, ErrDeepSeekAlphaReferenceNotFound) {
					return nil, 0, err
				}
				if err != nil {
					return nil, 0, fmt.Errorf("%w: %w", ErrDeepSeekAlphaReferenceStorageUnavailable, err)
				}
				target = ref.URL
				if kind == "click" {
					if *entry.ID >= uint64(len(ref.Links)) {
						return nil, 0, errors.New("link id does not exist in this page")
					}
					target = ref.Links[*entry.ID]
				}
			}
			if err := validateDeepSeekAlphaURL(target); err != nil {
				return nil, 0, err
			}
			operations = append(operations, deepSeekAlphaOperation{kind: kind, url: target, line: entry.Line, pattern: entry.Pattern})
		}
	}
	if len(operations) == 0 || len(operations) > deepSeekAlphaMaxOperations {
		return nil, 0, errors.New("Alpha Search requires between 1 and 16 operations")
	}
	return operations, budget, nil
}

func deepSeekAlphaQueryText(query deepSeekAlphaQuery, now time.Time) (string, error) {
	text := strings.TrimSpace(query.Query)
	if text == "" {
		return "", errors.New("search query must not be empty")
	}
	if len(query.Domains) > 16 {
		return "", errors.New("at most 16 query domains are supported")
	}
	sites := make([]string, 0, len(query.Domains))
	for _, domain := range query.Domains {
		domain = strings.ToLower(strings.TrimSpace(domain))
		negative := strings.HasPrefix(domain, "-")
		host := strings.TrimPrefix(domain, "-")
		parsed, err := url.Parse("https://" + host)
		if err != nil || parsed.Hostname() != host || parsed.User != nil || strings.ContainsAny(host, " \t\r\n/?:#()") || host == "" {
			return "", errors.New("query domains must be plain hostnames")
		}
		if negative {
			text += " -site:" + host
			continue
		}
		sites = append(sites, "site:"+host)
	}
	if len(sites) == 1 {
		text += " " + sites[0]
	}
	if len(sites) > 1 {
		text += " (" + strings.Join(sites, " OR ") + ")"
	}
	if query.Recency != nil {
		if *query.Recency > 36500 {
			return "", errors.New("recency must be at most 36500 days")
		}
		text += " after:" + now.AddDate(0, 0, -int(*query.Recency)).Format("2006-01-02")
	}
	if utf8.RuneCountInString(text) > 128 {
		return "", errors.New("search query including domain and recency filters exceeds 128 characters")
	}
	return text, nil
}

func validateDeepSeekAlphaURL(value string) error {
	parsed, err := url.Parse(value)
	if err != nil || len(value) > 8192 || parsed == nil || (parsed.Scheme != "https" && parsed.Scheme != "http") || parsed.Hostname() == "" || parsed.User != nil {
		return errors.New("Fetch requires an HTTP(S) URL without credentials, at most 8192 bytes")
	}
	return nil
}

func (a *DeepSeekAlphaAdapter) executeOperation(ctx context.Context, scope DeepSeekAlphaScope, operation deepSeekAlphaOperation, budget int, call DeepSeekAlphaCall) (DeepSeekAlphaResponse, error) {
	if operation.kind == "search" {
		payload, _ := json.Marshal(struct {
			Query string `json:"query"`
			Count int    `json:"count"`
		}{operation.query, 10})
		raw, err := call(ctx, "search", payload)
		if err != nil {
			return DeepSeekAlphaResponse{}, err
		}
		return a.searchResult(ctx, scope, raw, budget)
	}
	payload, _ := json.Marshal(struct {
		URL string `json:"url"`
	}{operation.url})
	raw, err := call(ctx, "fetch", payload)
	if err != nil {
		return DeepSeekAlphaResponse{}, err
	}
	var page struct {
		Title   string `json:"title"`
		Content string `json:"content"`
	}
	if err := json.Unmarshal(raw, &page); err != nil {
		return DeepSeekAlphaResponse{}, err
	}
	if strings.TrimSpace(page.Content) == "" {
		return DeepSeekAlphaResponse{Output: "No page content returned."}, nil
	}
	reference := DeepSeekAlphaReference{ID: newDeepSeekAlphaReferenceID("view"), URL: operation.url, Title: deepSeekAlphaTruncate(page.Title, 1024)}
	content := deepSeekAlphaNumberLinks(page.Content, operation.url, &reference)
	lines := strings.Split(content, "\n")
	start := min(operation.line, uint64(len(lines)))
	found := false
	if operation.kind == "find" {
		for index, line := range lines {
			if strings.Contains(line, operation.pattern) {
				start = uint64(max(0, index-3))
				found = true
				break
			}
		}
	}
	var output strings.Builder
	fmt.Fprintf(&output, "%s (%s)\n【%s】 Total lines: %d\n", reference.Title, reference.URL, reference.ID, len(lines))
	if operation.kind == "find" && !found {
		output.WriteString("Pattern not found.\n")
	}
	for index := int(start); index < len(lines) && index < int(start)+200 && output.Len() < budget; index++ {
		fmt.Fprintf(&output, "L%d: %s\n", index, deepSeekAlphaTruncate(lines[index], max(0, budget-output.Len())))
	}
	if err := a.store.Put(ctx, scope, []DeepSeekAlphaReference{reference}); err != nil {
		output.WriteString("\nReference storage unavailable; use the direct URL to open this page.")
	}
	return DeepSeekAlphaResponse{Output: output.String(), Results: []DeepSeekAlphaTextResult{{Type: "text_result", RefID: reference.ID, URL: reference.URL, Title: reference.Title}}}, nil
}

func (a *DeepSeekAlphaAdapter) searchResult(ctx context.Context, scope DeepSeekAlphaScope, raw []byte, budget int) (DeepSeekAlphaResponse, error) {
	var search struct {
		Results []struct {
			Title   string `json:"title"`
			URL     string `json:"url"`
			Snippet string `json:"snippet"`
			Summary string `json:"summary"`
		} `json:"results"`
	}
	if err := json.Unmarshal(raw, &search); err != nil {
		return DeepSeekAlphaResponse{}, err
	}
	response := DeepSeekAlphaResponse{Results: make([]DeepSeekAlphaTextResult, 0, min(10, len(search.Results)))}
	references := make([]DeepSeekAlphaReference, 0, cap(response.Results))
	var output strings.Builder
	for _, result := range search.Results[:min(10, len(search.Results))] {
		if validateDeepSeekAlphaURL(result.URL) != nil {
			continue
		}
		ref := DeepSeekAlphaReference{ID: newDeepSeekAlphaReferenceID("search"), URL: result.URL, Title: deepSeekAlphaTruncate(result.Title, 1024)}
		snippet := result.Snippet
		if snippet == "" {
			snippet = result.Summary
		}
		snippet = deepSeekAlphaTruncate(snippet, min(2048, budget/max(1, len(search.Results))))
		references = append(references, ref)
		response.Results = append(response.Results, DeepSeekAlphaTextResult{Type: "text_result", RefID: ref.ID, URL: ref.URL, Title: ref.Title, Snippet: snippet})
		fmt.Fprintf(&output, "%s (%s)\n【%s】 %s\n\n", ref.Title, ref.URL, ref.ID, snippet)
	}
	if len(references) == 0 {
		response.Output = "No search results returned."
		return response, nil
	}
	if err := a.store.Put(ctx, scope, references); err != nil {
		output.WriteString("Reference storage unavailable; open the direct result URLs.")
	}
	response.Output = output.String()
	return response, nil
}

func newDeepSeekAlphaReferenceID(kind string) string {
	return "turn" + strings.ReplaceAll(uuid.NewString(), "-", "") + kind + "0"
}

var deepSeekAlphaMarkdownLink = regexp.MustCompile(`\[([^\]\n]{0,1000})\]\(([^\s)]+)(?:\s+"[^"]*")?\)`)

func deepSeekAlphaNumberLinks(content, pageURL string, reference *DeepSeekAlphaReference) string {
	base, _ := url.Parse(pageURL)
	encodedBase, _ := json.Marshal(reference)
	bytes := len(encodedBase)
	return deepSeekAlphaMarkdownLink.ReplaceAllStringFunc(content, func(link string) string {
		if len(reference.Links) >= DeepSeekAlphaMaxLinks {
			return link
		}
		match := deepSeekAlphaMarkdownLink.FindStringSubmatch(link)
		target, err := url.Parse(match[2])
		if err != nil {
			return link
		}
		resolved := base.ResolveReference(target).String()
		encodedLink, _ := json.Marshal(resolved)
		if validateDeepSeekAlphaURL(resolved) != nil || bytes+len(encodedLink)+1 > DeepSeekAlphaMaxReferenceBytes-1024 {
			return link
		}
		index := len(reference.Links)
		reference.Links = append(reference.Links, resolved)
		bytes += len(encodedLink) + 1
		return fmt.Sprintf("【%d†%s】", index, match[1])
	})
}

func deepSeekAlphaTruncate(value string, limit int) string {
	if len(value) <= limit {
		return value
	}
	limit = max(0, limit)
	for limit > 0 && !utf8.RuneStart(value[limit]) {
		limit--
	}
	return value[:limit]
}
