package webdelegate

import (
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestWebToolProviderPayloadScope(t *testing.T) {
	options := json.RawMessage(`{"name":"web_search","filters":{"allowed_domains":["EXAMPLE.ORG"]},"user_location":{"approximate":{"country":"JP","private":"not sent"}},"search_context_size":"medium","metadata":{"secret":"not sent"}}`)
	call := Call{Name: "sub2_web_search", ID: "private-id", Args: json.RawMessage(`{"query":"latest","extra":"not sent"}`)}
	q, err := BuildQuery(Tool{Operation: Search, Options: options}, call)
	require.NoError(t, err)
	for _, mode := range []string{Direct, Alpha, Hosted} {
		require.True(t, q.Supports(mode))
		body := q.Payload(mode, "model", "new-child-id")
		require.NotContains(t, string(body), "private-id")
		require.NotContains(t, string(body), "not sent")
		require.NotContains(t, string(body), "sub2_web")
		switch mode {
		case Direct:
			require.JSONEq(t, `{"query":"latest site:example.org","settings":{"search_context_size":"medium","user_location":{"type":"approximate","country":"JP"}}}`, string(body))
		case Alpha:
			require.Equal(t, "latest", gjson.GetBytes(body, "commands.search_query.0.q").Str)
			require.Equal(t, "example.org", gjson.GetBytes(body, "commands.search_query.0.domains.0").Str)
			require.Equal(t, "new-child-id", gjson.GetBytes(body, "id").Str)
		case Hosted:
			require.Equal(t, "web_search", gjson.GetBytes(body, "tool_choice.type").Str)
			require.Equal(t, "example.org", gjson.GetBytes(body, "tools.0.filters.allowed_domains.0").Str)
		}
	}
	result, err := q.DirectResult([]byte(`{"results":[{"url":"https://www.example.org/","title":"one"},{"url":"https://www.example.org/"},{"url":"https://notexample.org"}],"output":"unfiltered"}`))
	require.NoError(t, err)
	require.Empty(t, result.Text)
	require.Equal(t, []Source{{URL: "https://www.example.org/", Title: "one"}}, result.Sources)

	q, err = BuildQuery(Tool{Operation: Search, Options: json.RawMessage(`{"external_web_access":false}`)}, call)
	require.NoError(t, err)
	require.False(t, q.Supports(Direct))
	require.False(t, q.Supports(Alpha))
	require.True(t, q.Supports(Hosted))
	require.Equal(t, gjson.False, gjson.GetBytes(q.Payload(Hosted, "m", "unused"), "tools.0.external_web_access").Type)
	q = Query{Operation: Search, Blocked: []string{"example.org"}}
	require.True(t, q.Supports(Direct))
	require.False(t, q.Supports(Alpha))
	require.False(t, q.Supports(Hosted))
}

func TestWebToolFetchRequiresPageAndEnforcesScope(t *testing.T) {
	tool := Tool{Operation: Fetch, Options: json.RawMessage(`{"allowed_domains":["example.org"],"blocked_domains":["bad.example.org"],"max_content_tokens":2}`)}
	for _, link := range []string{"https://bad.example.org", "https://notexample.org", "local", "file:///example.org", "https://u@example.org/page"} {
		_, err := BuildQuery(tool, Call{Args: encoded(map[string]string{"url": link})})
		require.Error(t, err)
	}
	q, err := BuildQuery(tool, Call{Args: json.RawMessage(`{"url":"https://example.org/page"}`)})
	require.NoError(t, err)
	require.JSONEq(t, `{"url":"https://example.org/page"}`, string(q.Payload(Direct, "", "")))
	require.Equal(t, q.Value, gjson.GetBytes(q.Payload(Alpha, "m", "id"), "commands.open.0.ref_id").Str)
	for _, body := range []string{`{"content":"no","url":"https://bad.example.org"}`, `{"results":[{"url":"https://example.org/page"}]}`, `{"output":""}`} {
		_, err = q.DirectResult([]byte(body))
		require.Error(t, err)
	}
	res, err := q.DirectResult([]byte(`{"content":"完整的页面"}`))
	require.NoError(t, err)
	require.True(t, utf8.ValidString(res.Text))
	require.Equal(t, "完整", res.Text)
	_, _, err = q.HostedResult([]byte(`{"output":[{"type":"message","content":[{"type":"output_text","text":"claim"}]}]}`))
	require.Error(t, err)
	res, calls, err := q.HostedResult([]byte(`{"output":[{"type":"web_search_call","id":"w","status":"completed","action":{"type":"open_page","url":"https://example.org/page"}},{"type":"message","content":[{"type":"output_text","text":"page"}]}]}`))
	require.NoError(t, err)
	require.Equal(t, "page", res.Text)
	require.Zero(t, calls)
}

func TestWebToolHostedDeduplicatesCompletedSearchActions(t *testing.T) {
	q := Query{Operation: Search, Value: "news"}
	action := `{"id":"w1","type":"web_search_call","status":"completed","action":{"type":"search","sources":[{"url":"https://example.org"}]}}`
	body := `{"status":"completed","output":[` + action + `,{"type":"web_search_call","status":"failed","id":"w2","action":{"type":"search"}},{"type":"web_search_call","status":"completed","id":"w3","action":{"type":"find_in_page"}},{"type":"message","content":[{"type":"output_text","text":"found","annotations":[{"url":"https://example.org"}]}]}]}`
	events := `data: {"type":"response.output_item.done","item":` + action + `}` + "\r\n\r\n" + `data: {"type":"response.output_text.delta","delta":"found"}` + "\n\n"
	for _, wire := range []string{body, events + `data: {"type":"response.completed","response":` + body + "}\n\n"} {
		res, calls, err := q.HostedResult([]byte(wire))
		require.NoError(t, err)
		require.Equal(t, 1, calls)
		require.Equal(t, "found", res.Text)
		require.Len(t, res.Sources, 1)
	}
	_, calls, err := q.HostedResult([]byte(events))
	require.Error(t, err)
	require.Equal(t, 1, calls)
	partial := `{"status":"incomplete","output":[` + action + `,{"id":"w2","type":"web_search_call","status":"in_progress","action":{"type":"search"}}]}`
	for _, wire := range []string{partial, events + `data: {"type":"response.incomplete","response":` + partial + "}\n\n"} {
		_, calls, err = q.HostedResult([]byte(wire))
		require.Error(t, err)
		require.Equal(t, 1, calls)
	}
	_, calls, err = q.HostedResult([]byte(strings.ReplaceAll(body, `"status":"completed"`, `"status":"failed"`)))
	require.Error(t, err)
	require.Zero(t, calls)
}

func TestWebToolRestrictionsSurviveContinuation(t *testing.T) {
	for _, tc := range []struct {
		p          Protocol
		body, path string
	}{
		{Responses, `{"input":"a","tools":[{"type":"function","name":"other"},{"type":"web_search"},{"type":"web_fetch"}],"tool_choice":{"type":"allowed_tools","mode":"required","tools":[{"type":"web_search"}]}}`, "tool_choice"},
		{Chat, `{"messages":[],"tools":[{"type":"function","function":{"name":"other"}},{"type":"web_search"},{"type":"web_fetch"}],"tool_choice":{"type":"allowed_tools","allowed_tools":{"mode":"required","tools":[{"type":"web_search"}]}}}`, "tool_choice.allowed_tools"},
	} {
		r := Prepare(tc.p, []byte(tc.body))
		require.True(t, r.Forced)
		require.True(t, r.Allows("sub2_web_search"))
		require.False(t, r.Allows("sub2_web_fetch"))
		r.Continue(&Turn{}, nil, false)
		require.False(t, r.Forced)
		require.Equal(t, "auto", gjson.GetBytes(r.Body, tc.path+".mode").Str)
		require.False(t, r.Allows("sub2_web_fetch"))
		r.Continue(&Turn{}, nil, true)
		require.Equal(t, "none", gjson.GetBytes(r.Body, "tool_choice").Str)
		require.NotContains(t, string(r.Body), "sub2_web")
		require.Contains(t, string(r.Body), "other")
	}
	r := Prepare(Responses, []byte(`{"tools":[{"type":"web_search"},{"type":"function","name":"external"}],"tool_choice":{"type":"function","name":"external"}}`))
	require.False(t, r.Allows("sub2_web_search"))
}
