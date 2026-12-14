package webdelegate

import (
	"encoding/json"
	"strings"

	"github.com/tidwall/gjson"
)

type standaloneRequest struct {
	mode       string
	body       []byte
	nativeOnly bool
}

func (q Query) IsNative(mode string) bool {
	return q.standalone != nil && q.standalone.mode == mode
}

// Preserve provider-specific options verbatim on a DeepSeek-to-DeepSeek call.
// Only cross-provider conversions need a recognizable query or URL.
func StandaloneDeepSeek(operation string, body []byte) Query {
	options := gjson.GetBytes(body, "settings")
	q, err := BuildQuery(Tool{Operation: operation, Options: json.RawMessage(options.Raw)}, Call{Args: body})
	q.standalone = &standaloneRequest{mode: Direct, body: body, nativeOnly: err != nil}
	return q
}

// Codex sends recent conversation items in input alongside commands. Delegate
// only the search, with an isolated ID stable across open/find/click requests.
func StandaloneAlpha(body []byte, id string) Query {
	fields := gjson.GetManyBytes(body, "commands", "settings", "max_output_tokens", "model")
	commands, settings := fields[0], fields[1]
	var input json.RawMessage
	value := commands.Raw
	if !commands.IsObject() {
		query := gjson.GetBytes(body, "input")
		input = json.RawMessage(query.Raw)
		value = query.Str
	}
	payload := encoded(struct {
		ID       string          `json:"id"`
		Model    string          `json:"model"`
		Commands json.RawMessage `json:"commands,omitempty"`
		Settings json.RawMessage `json:"settings,omitempty"`
		Max      json.RawMessage `json:"max_output_tokens,omitempty"`
		Input    json.RawMessage `json:"input,omitempty"`
	}{id, fields[3].Str, json.RawMessage(commands.Raw), json.RawMessage(settings.Raw), json.RawMessage(fields[2].Raw), input})
	operation := Search
	if commands.Get("open.#").Int() == 1 && !commands.Get("search_query.0").Exists() && !commands.Get("find.0").Exists() && !commands.Get("click.0").Exists() {
		operation = Fetch
		value = commands.Get("open.0.ref_id").Str
	}
	q, err := buildQuery(operation, settings, value)
	if maxOutput := fields[2]; maxOutput.Type == gjson.Number && maxOutput.Int() > 0 {
		q.MaxTokens = int(maxOutput.Int())
	}
	q.standalone = &standaloneRequest{mode: Alpha, body: payload, nativeOnly: err != nil}
	return q
}

// StandaloneResponse keeps opaque provider extensions and reference IDs when
// both protocols match. Converted responses use the original client contract.
func (q Query) StandaloneResponse(result Result) []byte {
	if result.Native != nil {
		return result.Native
	}
	if q.IsNative(Alpha) {
		output := result.Text
		if output == "" {
			var text strings.Builder
			for _, src := range result.Sources {
				text.WriteString(src.Title + " (" + src.URL + ")\n" + src.Snippet + "\n")
			}
			output = text.String()
		}
		return encoded(struct {
			Output  string   `json:"output"`
			Results []Source `json:"results,omitempty"`
		}{output, result.Sources})
	}
	if q.Operation == Fetch {
		title := ""
		for _, src := range result.Sources {
			if src.URL == q.Value {
				title = src.Title
				break
			}
		}
		return encoded(map[string]string{"url": q.Value, "title": title, "content": result.Text})
	}
	if result.Sources == nil {
		result.Sources = []Source{}
	}
	return encoded(struct {
		Results []Source `json:"results"`
		Output  string   `json:"output,omitempty"`
	}{result.Sources, result.Text})
}
