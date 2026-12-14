package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/tidwall/gjson"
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
	Fields          map[string]json.RawMessage `json:"-"`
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
	fields  map[string]json.RawMessage
	payload []byte
}

// decodeDeepSeekAlphaRequest borrows raw extensions from the request instead of
// decoding and copying the entire envelope twice. The view stays request-local.
func decodeDeepSeekAlphaRequest(body []byte) (deepSeekAlphaRequest, error) {
	var request deepSeekAlphaRequest
	if !json.Valid(body) {
		err := json.Unmarshal(body, &request)
		return request, err
	}
	fields, typedDecode, err := decodeDeepSeekAlphaFields(body, "id", "model", "commands", "settings", "max_output_tokens")
	request.Fields = fields
	if err != nil {
		return request, err
	}
	if typedDecode {
		err = json.Unmarshal(body, &request)
	}
	if !typedDecode {
		for key, raw := range fields {
			switch key {
			case "id":
				err = json.Unmarshal(raw, &request.ID)
			case "model":
				err = json.Unmarshal(raw, &request.Model)
			case "commands":
				request.Commands, _, err = decodeDeepSeekAlphaFields(raw)
			case "settings":
				request.Settings, _, err = decodeDeepSeekAlphaFields(raw)
			case "max_output_tokens":
				err = json.Unmarshal(raw, &request.MaxOutputTokens)
			}
			if err != nil {
				return request, err
			}
		}
	}
	if err != nil {
		return request, err
	}
	for _, key := range []string{"commands", "id", "model", "max_output_tokens"} {
		delete(fields, key)
	}
	return request, nil
}

// decodeDeepSeekAlphaFields accepts already validated JSON and borrows immutable,
// request-local values. Duplicate consumed fields and case-insensitive aliases
// need the typed decoder's ordered merging and null handling.
func decodeDeepSeekAlphaFields(body []byte, consumed ...string) (map[string]json.RawMessage, bool, error) {
	view := parseRawJSONView(body)
	if !view.IsObject() {
		var fields map[string]json.RawMessage
		err := json.Unmarshal(body, &fields)
		return fields, false, err
	}
	fields := make(map[string]json.RawMessage)
	var seen uint64
	var typedDecode bool
	view.ForEach(func(key, value gjson.Result) bool {
		fieldName := key.Str
		if strings.ContainsRune(key.Raw, '\\') {
			_ = json.Unmarshal([]byte(key.Raw), &fieldName)
		}
		start, end := value.Index, value.Index+len(value.Raw)
		fields[fieldName] = body[start:end:end]
		if typedDecode {
			return true
		}
		for index, name := range consumed {
			if !strings.EqualFold(fieldName, name) {
				continue
			}
			bit := uint64(1) << index
			if fieldName != name || seen&bit != 0 {
				typedDecode = true
				break
			}
			seen |= bit
			break
		}
		return true
	})
	return fields, typedDecode, nil
}

// Execute prepares the entire batch, including references, before making any
// billable calls. The callback owns scheduling and settlement of each operation.
func (a *DeepSeekAlphaAdapter) Execute(ctx context.Context, scope DeepSeekAlphaScope, body []byte, call DeepSeekAlphaCall) (*DeepSeekAlphaResponse, error) {
	request, err := decodeDeepSeekAlphaRequest(body)
	if err != nil {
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
	// Finish JSON encoding on the caller's stack before starting network workers.
	// Encoding nested raw extensions in each fresh goroutine repeatedly grows
	// their stacks and adds scheduler overhead to small batches.
	for index := range operations {
		fields := operations[index].fields
		for key, value := range request.Fields {
			if _, exists := fields[key]; !exists || key == "settings" {
				fields[key] = value
			}
		}
		if operations[index].kind == "search" {
			if _, exists := fields["count"]; !exists {
				fields["count"] = json.RawMessage("10")
			}
		}
		operations[index].payload, err = json.Marshal(fields)
		if err != nil {
			return nil, err
		}
		operations[index].fields = nil
	}
	output := make([]DeepSeekAlphaResponse, len(operations))
	if len(operations) == 1 {
		output[0].Output = "Search operation cancelled."
		if ctx.Err() == nil {
			output[0].Output = "Search operation failed. Retry this operation separately."
			result, err := a.executeOperation(ctx, scope, operations[0], budget, call)
			if err == nil {
				output[0] = result
			}
		}
	}
	if len(operations) > 1 {
		semaphore := make(chan struct{}, 4)
		var workers sync.WaitGroup
		for index := range operations {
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
				result, err := a.executeOperation(ctx, scope, operations[index], budget/len(operations), call)
				if err != nil {
					output[index].Output = "Search operation failed. Retry this operation separately."
					return
				}
				output[index] = result
			}()
		}
		workers.Wait()
	}
	response := &DeepSeekAlphaResponse{Results: make([]DeepSeekAlphaTextResult, 0)}
	var text strings.Builder
	textSize := 0
	for index, result := range output {
		label := operations[index].url
		if operations[index].kind == "search" {
			label = operations[index].query
		}
		textSize += len(operations[index].kind) + len(label) + len(result.Output) + 5
	}
	text.Grow(textSize)
	for index, result := range output {
		if index > 0 {
			text.WriteString("\n\n")
		}
		label := operations[index].url
		if operations[index].kind == "search" {
			label = operations[index].query
		}
		text.WriteString(operations[index].kind)
		text.WriteString(": ")
		text.WriteString(label)
		text.WriteByte('\n')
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
			switch string(value) {
			case "false", `"cached"`, `"indexed"`:
				return nil, 0, errors.New("DeepSeek Alpha Search requires live web access; configure web_search = \"live\"")
			}
		case "search_context_size":
			var size string
			if json.Unmarshal(value, &size) != nil {
				continue
			}
			if size == "low" {
				budget = 12000
			}
			if size == "high" {
				budget = 48000
			}
		}
	}
	operationCount := 0
	var commandEntries [4][]json.RawMessage
	for key, value := range request.Commands {
		if string(value) == "null" {
			continue
		}
		if key == "response_length" {
			var length string
			if json.Unmarshal(value, &length) != nil {
				continue
			}
			switch length {
			case "short":
				budget = 12000
			case "medium":
				budget = 24000
			case "long":
				budget = 48000
			}
			continue
		}
		var index int
		switch key {
		case "search_query":
			index = 0
		case "open":
			index = 1
		case "find":
			index = 2
		case "click":
			index = 3
		default:
			return nil, 0, fmt.Errorf("DeepSeek Alpha Search does not support command %s", key)
		}
		if json.Unmarshal(value, &commandEntries[index]) != nil {
			return nil, 0, fmt.Errorf("invalid %s command", key)
		}
		operationCount += len(commandEntries[index])
		if operationCount > deepSeekAlphaMaxOperations {
			return nil, 0, errors.New("Alpha Search supports at most 16 operations")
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
	operations := make([]deepSeekAlphaOperation, 0, operationCount)
	for _, raw := range commandEntries[0] {
		fields, typedDecode, err := decodeDeepSeekAlphaFields(raw, "q", "domains", "recency")
		if err != nil || fields == nil {
			return nil, 0, errors.New("invalid search_query")
		}
		var query deepSeekAlphaQuery
		if typedDecode {
			err = json.Unmarshal(raw, &query)
		}
		if !typedDecode {
			for key, value := range fields {
				switch key {
				case "q":
					err = json.Unmarshal(value, &query.Query)
				case "domains":
					err = json.Unmarshal(value, &query.Domains)
				case "recency":
					err = json.Unmarshal(value, &query.Recency)
				}
				if err != nil {
					return nil, 0, errors.New("invalid search_query")
				}
			}
		}
		if err != nil {
			return nil, 0, errors.New("invalid search_query")
		}
		text, err := deepSeekAlphaQueryText(query, time.Now().UTC())
		if err != nil {
			return nil, 0, err
		}
		fields["query"] = fields["q"]
		if typedDecode || text != query.Query || len(fields["query"]) == 0 || fields["query"][0] != '"' {
			fields["query"], _ = json.Marshal(text)
		}
		delete(fields, "q")
		operations = append(operations, deepSeekAlphaOperation{kind: "search", query: text, fields: fields})
	}
	for index, kind := range []string{"open", "find", "click"} {
		for _, raw := range commandEntries[index+1] {
			fields, typedDecode, err := decodeDeepSeekAlphaFields(raw, "ref_id", "lineno", "id", "pattern")
			if err != nil || fields == nil {
				return nil, 0, fmt.Errorf("invalid %s command", kind)
			}
			var entry struct {
				RefID   string  `json:"ref_id"`
				Line    uint64  `json:"lineno"`
				ID      *uint64 `json:"id"`
				Pattern string  `json:"pattern"`
			}

			if typedDecode {
				err = json.Unmarshal(raw, &entry)
			}
			if !typedDecode {
				for key, value := range fields {
					switch key {
					case "ref_id":
						err = json.Unmarshal(value, &entry.RefID)
					case "lineno":
						err = json.Unmarshal(value, &entry.Line)
					case "id":
						err = json.Unmarshal(value, &entry.ID)
					case "pattern":
						err = json.Unmarshal(value, &entry.Pattern)
					}
					if err != nil {
						return nil, 0, fmt.Errorf("invalid %s command", kind)
					}
				}
			}
			if err != nil {
				return nil, 0, fmt.Errorf("invalid %s command", kind)
			}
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
			fields["url"] = fields["ref_id"]
			if typedDecode || target != entry.RefID || len(fields["url"]) == 0 || fields["url"][0] != '"' {
				fields["url"], _ = json.Marshal(target)
			}
			delete(fields, "ref_id")
			delete(fields, "lineno")
			if kind == "find" {
				delete(fields, "pattern")
			}
			if kind == "click" {
				delete(fields, "id")
			}
			operations = append(operations, deepSeekAlphaOperation{kind: kind, url: target, line: entry.Line, pattern: entry.Pattern, fields: fields})
		}
	}
	if len(operations) == 0 || len(operations) > deepSeekAlphaMaxOperations {
		return nil, 0, errors.New("Alpha Search requires between 1 and 16 operations")
	}
	return operations, budget, nil
}

func deepSeekAlphaQueryText(query deepSeekAlphaQuery, now time.Time) (string, error) {
	text := strings.TrimSpace(query.Query)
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
		raw, err := call(ctx, "search", operation.payload)
		if err != nil {
			return DeepSeekAlphaResponse{}, err
		}
		return a.searchResult(ctx, scope, raw, budget)
	}
	raw, err := call(ctx, "fetch", operation.payload)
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
		// A delegated Alpha provider can return text without structured links.
		if text := gjson.GetBytes(raw, "output").Str; strings.TrimSpace(text) != "" {
			response.Output = deepSeekAlphaTruncate(text, budget)
			return response, nil
		}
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
	base, err := url.Parse(pageURL)
	if err != nil {
		return content
	}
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
