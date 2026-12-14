package webdelegate

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/url"
	"strings"
	"unicode/utf8"

	"github.com/tidwall/gjson"
)

const (
	Direct = "deepseek"
	Alpha  = "alpha"
	Hosted = "hosted"
)

type Query struct {
	Operation   string
	Value       string
	Allowed     []string
	Blocked     []string
	Location    json.RawMessage
	ContextSize string
	CacheOnly   bool
	MaxTokens   int
	standalone  *standaloneRequest
}

func BuildQuery(tool Tool, call Call) (Query, error) {
	field := "query"
	if tool.Operation == Fetch {
		field = "url"
	}
	return buildQuery(tool.Operation, gjson.ParseBytes(tool.Options), gjson.GetBytes(call.Args, field).Str)
}

func buildQuery(operation string, settings gjson.Result, value string) (Query, error) {
	access := settings.Get("external_web_access")
	q := Query{Operation: operation, Value: strings.TrimSpace(value),
		CacheOnly:   access.Type == gjson.False || access.Str == "cached" || access.Str == "indexed",
		ContextSize: settings.Get("search_context_size").Str,
		MaxTokens:   int(settings.Get("max_content_tokens").Int())}
	if q.Value == "" {
		return q, errors.New("empty web tool argument")
	}
	for _, key := range []string{"allowed_domains", "blocked_domains"} {
		domains := settings.Get("filters." + key)
		if !domains.Exists() {
			domains = settings.Get(key)
		}
		if !domains.Exists() || domains.Type == gjson.Null {
			continue
		}
		if !domains.IsArray() {
			return q, errors.New("invalid domain policy")
		}
		for _, item := range domains.Array() {
			name := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(item.Str), "."))
			if name == "" || strings.ContainsAny(name, " /\\?#:@*") {
				return q, errors.New("invalid domain policy")
			}
			if key == "allowed_domains" {
				q.Allowed = append(q.Allowed, name)
				continue
			}
			q.Blocked = append(q.Blocked, name)
		}
	}
	if q.Operation == Fetch && !q.acceptURL(q.Value) {
		return q, errors.New("URL outside allowed scope")
	}
	if location := settings.Get("user_location"); location.IsObject() {
		if nested := location.Get("approximate"); nested.IsObject() {
			location = nested
		}
		approx := map[string]string{"type": "approximate"}
		for _, field := range []string{"country", "city", "region", "timezone"} {
			if v := location.Get(field); v.Type == gjson.String {
				approx[field] = v.Str
			}
		}
		q.Location = encoded(approx)
	}
	return q, nil
}

func (q Query) acceptURL(rawURL string) bool {
	u, err := url.Parse(rawURL)
	if err != nil || u.Hostname() == "" || u.User != nil || u.Scheme != "https" && u.Scheme != "http" {
		return false
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	matches := func(domains []string) bool {
		for _, domain := range domains {
			if host == domain || strings.HasSuffix(host, "."+domain) {
				return true
			}
		}
		return false
	}
	return (len(q.Allowed) == 0 || matches(q.Allowed)) && !matches(q.Blocked)
}

func (q Query) Supports(mode string) bool {
	if q.IsNative(mode) {
		return true
	}
	// The Alpha adapter resolves opaque open/find/click references in the
	// caller's own session before constructing an actual DeepSeek fetch.
	if q.IsNative(Alpha) && mode == Direct {
		return !q.CacheOnly
	}
	if q.standalone != nil && q.standalone.nativeOnly {
		return false
	}
	if q.CacheOnly && (mode != Hosted || q.Operation == Fetch) {
		return false
	}
	// Domain exclusions cannot be expressed in these providers' search
	// requests. Never broaden an explicit policy to obtain a result.
	if mode == Alpha && len(q.Blocked) > 0 && q.Operation == Search {
		return false
	}
	if mode == Hosted && len(q.Blocked) > 0 {
		return false
	}
	return true
}

func (q Query) Payload(mode, model, id string) []byte {
	if q.IsNative(mode) {
		if mode == Alpha && model != "" {
			return set(q.standalone.body, "model", encoded(model))
		}
		return q.standalone.body
	}
	options := make(map[string]json.RawMessage)
	if len(q.Location) > 0 {
		options["user_location"] = q.Location
	}
	if q.ContextSize != "" {
		options["search_context_size"] = encoded(q.ContextSize)
	}
	if mode == Direct {
		if q.Operation == Fetch {
			return encoded(map[string]string{"url": q.Value})
		}
		query := q.Value
		if len(q.Allowed) > 0 {
			query += " site:" + strings.Join(q.Allowed, " OR site:")
		}
		for _, d := range q.Blocked {
			query += " -site:" + d
		}
		return encoded(struct {
			Query    string                     `json:"query"`
			Settings map[string]json.RawMessage `json:"settings,omitempty"`
		}{query, options})
	}
	if mode == Alpha {
		commands := []byte(`{"search_query":[{}]}`)
		commands = set(commands, "search_query.0.q", encoded(q.Value))
		if len(q.Allowed) > 0 {
			commands = set(commands, "search_query.0.domains", encoded(q.Allowed))
		}
		if q.Operation == Fetch {
			commands = set([]byte(`{"open":[{}]}`), "open.0.ref_id", encoded(q.Value))
		}
		return encoded(struct {
			ID       string                     `json:"id"`
			Model    string                     `json:"model"`
			Commands json.RawMessage            `json:"commands"`
			Settings map[string]json.RawMessage `json:"settings,omitempty"`
		}{id, model, commands, options})
	}
	options["type"] = encoded("web_search")
	if len(q.Allowed) > 0 {
		options["filters"] = encoded(map[string][]string{"allowed_domains": q.Allowed})
	}
	if q.CacheOnly {
		options["external_web_access"] = json.RawMessage("false")
	}
	instruction := "Search the web for this query. Return concise factual findings with direct source URLs."
	maxOutput := 0
	if q.IsNative(Alpha) {
		instruction = "Execute the supplied web search commands. Respect each query's domains and recency. Return concise findings with direct source URLs."
		maxOutput = q.MaxTokens
	}
	if q.Operation == Fetch {
		instruction = "Open only the exact URL provided. Return the page content with its source. Do not substitute search results."
	}
	return encoded(struct {
		Model        string                       `json:"model"`
		Stream       bool                         `json:"stream"`
		Store        bool                         `json:"store"`
		Instructions string                       `json:"instructions"`
		Input        []map[string]string          `json:"input"`
		Tools        []map[string]json.RawMessage `json:"tools"`
		ToolChoice   map[string]string            `json:"tool_choice"`
		Include      []string                     `json:"include"`
		MaxOutput    int                          `json:"max_output_tokens,omitempty"`
	}{model, true, false, instruction, []map[string]string{{"role": "user", "content": q.Value}}, []map[string]json.RawMessage{options}, map[string]string{"type": "web_search"}, []string{"web_search_call.action.sources"}, maxOutput})
}

func textLimit(v string, maxBytes int) string {
	if len(v) <= maxBytes {
		return v
	}
	for maxBytes > 0 && !utf8.RuneStart(v[maxBytes]) {
		maxBytes--
	}
	return v[:maxBytes]
}

func (q Query) limit() int {
	if q.MaxTokens > 0 && q.MaxTokens < 8192 {
		return q.MaxTokens * 4
	}
	switch q.ContextSize {
	case "low":
		return 12000
	case "medium":
		return 24000
	case "high":
		return 48000
	}
	return 32768
}

func (q Query) addSource(result *Result, item gjson.Result) {
	if len(result.Sources) >= 12 {
		return
	}
	link := item.Get("url").String()
	if !q.acceptURL(link) {
		return
	}
	for _, src := range result.Sources {
		if src.URL == link {
			return
		}
	}
	snippet := item.Get("snippet").String()
	if snippet == "" {
		snippet = item.Get("summary").String()
	}
	if snippet == "" {
		snippet = item.Get("content").String()
	}
	result.Sources = append(result.Sources, Source{URL: link, Title: textLimit(item.Get("title").String(), 384), Snippet: textLimit(snippet, 1536)})
}

func (q Query) DirectResult(data []byte) (Result, error) {
	root := gjson.ParseBytes(data)
	var result Result
	if !gjson.ValidBytes(data) || !root.IsObject() || root.Get("error").IsObject() {
		return result, errors.New("invalid tool response")
	}
	root.Get("results").ForEach(func(_, item gjson.Result) bool { q.addSource(&result, item); return true })
	if value := root.Get("output"); value.Type == gjson.String {
		result.Text = textLimit(value.Str, q.limit())
	}
	if q.Operation == Fetch {
		if link := root.Get("url").Str; link != "" && !q.acceptURL(link) {
			return Result{}, errors.New("fetch outside allowed scope")
		}
		if v := root.Get("content"); v.Type == gjson.String {
			result.Text = textLimit(v.Str, q.limit())
		}
		if strings.TrimSpace(result.Text) == "" {
			return Result{}, errors.New("missing page content")
		}
		if len(result.Sources) == 0 {
			result.Sources = []Source{{URL: q.Value, Title: textLimit(root.Get("title").Str, 384)}}
		}
	}
	if q.Operation == Search && len(q.Allowed)+len(q.Blocked) > 0 {
		// Do not include unfiltered summaries when only specific sites are allowed.
		result.Text = ""
	}
	if !root.Get("results").IsArray() && result.Text == "" {
		return Result{}, errors.New("unrecognized web tool response")
	}
	return result, nil
}

// HostedResult counts completed search actions by their own ID. Deltas, repeat
// terminal items, page opens and in-page finds never add search units.
func (q Query) HostedResult(data []byte) (Result, int, error) {
	seen := make(map[string]bool)
	opened, complete := false, false
	var result Result
	var deltas strings.Builder
	var output strings.Builder
	addItem := func(item gjson.Result) {
		switch item.Get("type").String() {
		case "web_search_call":
			if status := item.Get("status").Str; status != "" && status != "completed" {
				return
			}
			action := item.Get("action")
			if action.Get("type").Str == Search && item.Get("id").Str != "" {
				seen[item.Get("id").Str] = true
			}
			if action.Get("type").Str == "open_page" && action.Get("url").Str == q.Value {
				opened = true
				q.addSource(&result, action)
			}
			action.Get("sources").ForEach(func(_, src gjson.Result) bool { q.addSource(&result, src); return true })
		case "message":
			item.Get("content").ForEach(func(_, part gjson.Result) bool {
				if part.Get("type").Str == "output_text" {
					if output.Len() < q.limit() {
						output.WriteString(part.Get("text").String())
					}
					part.Get("annotations").ForEach(func(_, annotation gjson.Result) bool { q.addSource(&result, annotation); return true })
				}
				return true
			})
		}
	}
	finish := func(response gjson.Result) {
		if status := response.Get("status").Str; status != "" && status != "completed" {
			response.Get("output").ForEach(func(_, item gjson.Result) bool {
				if item.Get("type").Str == "web_search_call" && item.Get("status").Str == "completed" {
					addItem(item)
				}
				return true
			})
			return
		}
		complete = response.IsObject()
		response.Get("output").ForEach(func(_, item gjson.Result) bool { addItem(item); return true })
	}
	if gjson.ValidBytes(data) {
		finish(gjson.ParseBytes(data))
	}
	if !complete {
		for line := range bytes.Lines(data) {
			payload, ok := bytes.CutPrefix(line, []byte("data:"))
			if !ok {
				continue
			}
			event := gjson.ParseBytes(bytes.TrimSpace(payload))
			switch event.Get("type").Str {
			case "response.output_text.delta":
				if deltas.Len() < q.limit() {
					deltas.WriteString(event.Get("delta").String())
				}
			case "response.output_item.done":
				if item := event.Get("item"); item.Get("type").Str == "web_search_call" {
					addItem(item)
				}
			case "response.completed", "response.done":
				finish(event.Get("response"))
			case "response.failed", "response.incomplete":
				finish(event.Get("response"))
				complete = false
			}
		}
	}
	if !complete {
		return Result{}, len(seen), errors.New("incomplete hosted response")
	}
	result.Text = textLimit(output.String(), q.limit())
	if result.Text == "" {
		result.Text = textLimit(deltas.String(), q.limit())
	}
	if q.Operation == Fetch && (!opened || result.Text == "") {
		return Result{}, len(seen), errors.New("provider did not open the requested page")
	}
	if q.Operation == Search && (len(seen) == 0 || result.Text == "" && len(result.Sources) == 0) {
		return Result{}, len(seen), errors.New("provider did not return search results")
	}
	if len(q.Allowed) > 0 && len(result.Sources) == 0 {
		return Result{}, len(seen), errors.New("missing in-scope sources")
	}
	return result, len(seen), nil
}
