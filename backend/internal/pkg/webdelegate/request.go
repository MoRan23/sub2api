// Package webdelegate adapts declared hosted web tools to ordinary functions.
// It has no access to credentials, the account scheduler or billing.
package webdelegate

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

type Protocol string

const (
	Responses Protocol = "responses"
	Messages  Protocol = "messages"
	Chat      Protocol = "chat"
	Search             = "search"
	Fetch              = "fetch"
)

type Tool struct {
	Operation  string
	Name       string
	ClientName string
	Options    json.RawMessage
	MaxUses    int
}

type Request struct {
	Protocol       Protocol
	Body           []byte
	Tools          map[string]Tool
	Forced         bool
	Disabled       bool
	OriginalTools  json.RawMessage
	OriginalChoice json.RawMessage
	Stream         bool
	IncludeUsage   bool
	allowed        map[string]bool
	allowedPath    string
}

func operation(typ string) string {
	switch typ {
	case "web_search", "deepseek_web_search", "web_search_preview":
		return Search
	case "web_fetch", "deepseek_read_url":
		return Fetch
	}
	for _, prefix := range []string{"web_search_", "web_fetch_"} {
		if !strings.HasPrefix(typ, prefix) {
			continue
		}
		version := strings.TrimPrefix(typ, prefix)
		if prefix == "web_search_" {
			version = strings.TrimPrefix(version, "preview_")
		}
		if len(version) == 8 || len(version) == 10 {
			if _, err := strconv.Atoi(strings.ReplaceAll(version, "_", "")); err == nil {
				return strings.TrimSuffix(strings.TrimPrefix(prefix, "web_"), "_")
			}
		}
	}
	return ""
}

func raw(v gjson.Result) json.RawMessage { return json.RawMessage(v.Raw) }

func rawArray(items []json.RawMessage) []byte {
	n := 2 + len(items)
	for _, item := range items {
		n += len(item)
	}
	buf := make([]byte, 0, n)
	buf = append(buf, '[')
	for i, item := range items {
		if i > 0 {
			buf = append(buf, ',')
		}
		buf = append(buf, item...)
	}
	return append(buf, ']')
}

func encoded[T interface{}](value T) json.RawMessage {
	data, err := json.Marshal(value)
	if err != nil {
		// Only internal wire structs and JSON slices from a validated frame.
		panic(err)
	}
	return data
}

func set(body []byte, path string, value []byte) []byte {
	updated, _ := sjson.SetRawBytes(body, path, value)
	return updated
}

func remove(body []byte, path string) []byte {
	updated, _ := sjson.DeleteBytes(body, path)
	return updated
}

// Prepare is called only for opted-in accounts, before any provider-specific
// conversion. User functions are identified by their type, never by name.
func Prepare(protocol Protocol, body []byte) *Request {
	if !bytes.Contains(body, []byte("web_")) && !bytes.Contains(body, []byte("read_url")) && !bytes.Contains(body, []byte(`\u`)) {
		return nil
	}
	fields := gjson.GetManyBytes(body, "tools", "web_search_options", "tool_choice", "stream", "stream_options.include_usage")
	tools, chatOptions, choice := fields[0], fields[1], fields[2]
	useOptions := protocol == Chat && chatOptions.IsObject()
	declared := useOptions
	tools.ForEach(func(_, t gjson.Result) bool {
		declared = declared || operation(t.Get("type").Str) != ""
		return !declared
	})
	if !declared {
		return nil
	}
	request := &Request{
		Protocol: protocol, Body: body, Tools: make(map[string]Tool),
		OriginalTools: raw(tools), OriginalChoice: raw(choice), Stream: fields[3].Bool(),
		IncludeUsage: fields[4].Bool(),
		Disabled:     choice.String() == "none" || choice.Get("type").String() == "none",
	}
	names := make(map[string]bool)
	tools.ForEach(func(_, t gjson.Result) bool {
		names[t.Get("name").String()] = true
		names[t.Get("function.name").String()] = true
		return true
	})
	var replacements []json.RawMessage
	others := 0
	forcedName := ""
	add := func(op string, t gjson.Result) {
		if request.Disabled {
			return
		}
		base := "sub2_web_" + op
		name := base
		for i := 2; names[name]; i++ {
			name = base + "_" + strconv.Itoa(i)
		}
		names[name] = true
		clientName := t.Get("name").String()
		if clientName == "" {
			clientName = "web_" + op
		}
		tool := Tool{Operation: op, Name: name, ClientName: clientName, Options: raw(t), MaxUses: int(t.Get("max_uses").Int())}
		request.Tools[name] = tool
		replacements = append(replacements, preserveCacheControl(t, tool.function(protocol)))
		kind := choice.Get("type").String()
		if operation(kind) == op || kind == "tool" && choice.Get("name").String() == clientName || operation(choice.Str) == op {
			forcedName = name
		}
	}
	tools.ForEach(func(_, t gjson.Result) bool {
		op := operation(t.Get("type").String())
		if op == "" {
			replacements = append(replacements, raw(t))
			others++
			return true
		}
		add(op, t)
		return true
	})
	if useOptions {
		request.Body = remove(request.Body, "web_search_options")
		add(Search, chatOptions)
	}
	if len(replacements) > 0 {
		request.Body = set(request.Body, "tools", rawArray(replacements))
	}
	if len(replacements) == 0 {
		request.Body = remove(remove(remove(request.Body, "tools"), "tool_choice"), "parallel_tool_calls")
	}
	request.Forced = forcedName != "" || others == 0 && (choice.Str == "required" || choice.Get("type").String() == "any")
	kind := choice.Get("type").Str
	switch {
	case forcedName != "":
		request.allowed = map[string]bool{forcedName: true}
		request.Body = set(request.Body, "tool_choice", namedChoice(protocol, forcedName))
	case kind == "allowed_tools":
		request.allowedPath = "tool_choice"
		if protocol == Chat && choice.Get("allowed_tools").IsObject() {
			request.allowedPath += ".allowed_tools"
			choice = choice.Get("allowed_tools")
		}
		request.rewriteAllowed(choice)
	case kind != "" && kind != "auto" && kind != "any" && kind != "required":
		request.allowed = map[string]bool{}
	}
	request.rewriteHistory()
	return request
}

// Check the caller's selection again before a model-proposed call can spend
// the user's budget, even if an upstream ignored tool_choice.
func (r *Request) Allows(name string) bool {
	_, declared := r.Tools[name]
	return declared && (r.allowed == nil || r.allowed[name])
}

func (r *Request) rewriteAllowed(choice gjson.Result) {
	r.allowed = make(map[string]bool)
	var allowed []json.RawMessage
	other := false
	choice.Get("tools").ForEach(func(_, t gjson.Result) bool {
		op := operation(t.Get("type").String())
		if op == "" {
			other = true
			allowed = append(allowed, raw(t))
			return true
		}
		// Declaration order is stable even with multiple search policies.
		gjson.GetBytes(r.Body, "tools").ForEach(func(_, decl gjson.Result) bool {
			name := decl.Get("name").String()
			if r.Protocol == Chat {
				name = decl.Get("function.name").String()
			}
			if tool, ok := r.Tools[name]; ok && tool.Operation == op {
				r.allowed[name] = true
				allowed = append(allowed, namedChoice(r.Protocol, name))
			}
			return true
		})
		return true
	})
	r.Forced = !other && choice.Get("mode").String() == "required"
	r.Body = set(r.Body, r.allowedPath+".tools", rawArray(allowed))
}

func namedChoice(p Protocol, name string) json.RawMessage {
	if p == Messages {
		return encoded(map[string]string{"type": "tool", "name": name})
	}
	if p == Chat {
		return json.RawMessage(fmt.Sprintf(`{"type":"function","function":{"name":%q}}`, name))
	}
	return encoded(map[string]string{"type": "function", "name": name})
}

// A cache breakpoint belongs to its position in the prompt. Keep it there
// even when a hosted declaration or a previous result changes wire shape.
func preserveCacheControl(original gjson.Result, replacement json.RawMessage) json.RawMessage {
	if control := original.Get("cache_control"); control.Exists() {
		return set(replacement, "cache_control", raw(control))
	}
	return replacement
}

func (t Tool) function(p Protocol) json.RawMessage {
	arg, desc := "query", "Search the web for the given query and return results with sources."
	if t.Operation == Fetch {
		arg, desc = "url", "Read the contents of the specified web page URL."
	}
	schema := fmt.Sprintf(`{"type":"object","properties":{"%s":{"type":"string"}},"required":["%s"],"additionalProperties":false}`, arg, arg)
	if p == Messages {
		return json.RawMessage(fmt.Sprintf(`{"name":%q,"description":%q,"input_schema":%s}`, t.Name, desc, schema))
	}
	if p == Chat {
		return json.RawMessage(fmt.Sprintf(`{"type":"function","function":{"name":%q,"description":%q,"parameters":%s}}`, t.Name, desc, schema))
	}
	return json.RawMessage(fmt.Sprintf(`{"type":"function","name":%q,"description":%q,"parameters":%s}`, t.Name, desc, schema))
}
