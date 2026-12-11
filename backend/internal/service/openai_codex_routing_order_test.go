package service

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestCodexResponsesRoutingOrderPreservesRawFields(t *testing.T) {
	input := ` [ { "type": "message", "content": "<literal>\\n\u4e2d", "opaque":900719925474099312345 } ]`
	tools := `[ { "type":"function", "parameters": { "z":1e+03,"a":-0.0 }, "name":"f" } ]`
	body := []byte(" \n{\"unknown\":900719925474099312345,\"input\":" + input + `,"service_tier" : "ultrafast","tools":` + tools + `,"model" : "gpt-6.2-sol","stream":true,"unknown":2}` + "\n")
	want := []byte(`{"model" : "gpt-6.2-sol","stream":true,"service_tier" : "ultrafast","unknown":900719925474099312345,"input":` + input + `,"tools":` + tools + `,"unknown":2}`)

	ordered := orderCodexResponsesRoutingFields(body)
	require.Equal(t, want, ordered)
	require.True(t, gjson.ValidBytes(ordered))
	require.Equal(t, gjson.GetBytes(body, "input").Raw, gjson.GetBytes(ordered, "input").Raw)
	require.Equal(t, gjson.GetBytes(body, "tools").Raw, gjson.GetBytes(ordered, "tools").Raw)
	require.Equal(t, "ultrafast", gjson.GetBytes(ordered, "service_tier").String())
	require.Equal(t, "gpt-6.2-sol", gjson.GetBytes(ordered, "model").String())
	require.True(t, &ordered[0] == &orderCodexResponsesRoutingFields(ordered)[0])
}

func TestCodexResponsesRoutingOrderOptionalAndEscapedFields(t *testing.T) {
	for _, tc := range []struct{ name, body, want string }{
		{"no tier", `{"input":[],"stream":true,"model":"m"}`, `{"model":"m","stream":true,"input":[]}`},
		{"only model", `{"input":[],"model":"m"}`, `{"model":"m","input":[]}`},
		{"no model", `{"input":[],"service_tier":"priority","stream":false}`, `{"stream":false,"service_tier":"priority","input":[]}`},
		{"escaped key", `{"input":[],"\u006dodel":"m","stream":true}`, `{"\u006dodel":"m","stream":true,"input":[]}`},
		{"explicit null", `{"input":[],"service_tier":null,"stream":null,"model":"m"}`, `{"model":"m","stream":null,"service_tier":null,"input":[]}`},
		{"four untouched spans", `{"first":1 , "next":2,"stream":true,"input":[],"model":"m","tools":[],"service_tier":"ultrafast","last":0 , "end":1}`, `{"model":"m","stream":true,"service_tier":"ultrafast","first":1 , "next":2,"input":[],"tools":[],"last":0 , "end":1}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, string(orderCodexResponsesRoutingFields([]byte(tc.body))))
		})
	}
}

func TestCodexResponsesRoutingOrderLeavesUnsafeAndOrderedBodiesUnchanged(t *testing.T) {
	for _, body := range []string{
		`{"model":"m","stream":true,"service_tier":"ultrafast","input":[]}`,
		" \n{ \"model\" : \"m\", \"stream\" : true, \"input\": [] }\n",
		`{"input":[],"tools":[]}`,
		`{"input":[],"model":"one","model":"two"}`,
		`{"model":"m","stream":true,"service_tier":"ultrafast","input":[],"model":"later"}`,
		`{"model":"m","stream":true,"service_tier":"ultrafast","input":[],"\u006dodel":"later"}`,
		`{"input":[],"model":"one","\u006dodel":"two"}`,
		`{"input":[],"stream":false,"stream":true,"model":"m"}`,
		`{"input":[],"service_tier":"priority","model":"m","service_tier":"ultrafast"}`,
		`{"input":[],"model":"m",}`,
		`{"input":[],"model":"m"} {"other":1}`,
		`{"input":"\x00","model":"m"}`,
		`{"input":NaN,"model":"m"}`,
		`[]`, `null`, ``,
	} {
		t.Run(body, func(t *testing.T) {
			original := []byte(body)
			ordered := orderCodexResponsesRoutingFields(original)
			require.Equal(t, original, ordered)
			if len(original) > 0 {
				require.True(t, &original[0] == &ordered[0], "no-op must retain the original buffer")
			}
		})
	}
}

func TestPrepareCodexResponsesRoutingOrderScope(t *testing.T) {
	body := []byte(`{"input":[],"stream":true,"model":"deepseek-flash-cyber"}`)
	oauth := &Account{Platform: PlatformOpenAI, Type: AccountTypeOAuth}
	for _, tc := range []struct {
		name, target, method, encoding string
		account                        *Account
		wantOrdered                    bool
	}{
		{name: "OAuth", target: chatgptCodexURL, account: oauth, wantOrdered: true},
		{name: "setup token", target: chatgptCodexURL, account: &Account{Platform: PlatformOpenAI, Type: AccountTypeSetupToken}, wantOrdered: true},
		{name: "OpenAI API key", target: chatgptCodexURL, account: &Account{Platform: PlatformOpenAI, Type: AccountTypeAPIKey}},
		{name: "DeepSeek API key", target: "https://api.deepseek.com/v1/responses", account: &Account{Platform: PlatformDeepseek, Type: AccountTypeAPIKey}},
		{name: "other platform", target: chatgptCodexURL, account: &Account{Platform: PlatformAnthropic, Type: AccountTypeOAuth}},
		{name: "nil account", target: chatgptCodexURL},
		{name: "custom upstream", target: "https://relay.example/backend-api/codex/responses", account: oauth},
		{name: "platform upstream", target: openaiPlatformAPIURL, account: oauth},
		{name: "compact", target: chatgptCodexURL + "/compact", account: oauth},
		{name: "input tokens", target: chatgptCodexURL + "/input_tokens", account: oauth},
		{name: "cancel", target: chatgptCodexURL + "/resp_1/cancel", account: oauth},
		{name: "GET", target: chatgptCodexURL, method: http.MethodGet, account: oauth},
		{name: "gzip", target: chatgptCodexURL, encoding: "gzip", account: oauth},
		{name: "zstd", target: chatgptCodexURL, encoding: "zstd", account: oauth},
	} {
		t.Run(tc.name, func(t *testing.T) {
			method := tc.method
			if method == "" {
				method = http.MethodPost
			}
			request, err := http.NewRequest(method, tc.target, bytes.NewReader(body))
			require.NoError(t, err)
			if tc.encoding != "" {
				request.Header["content-encoding"] = []string{tc.encoding}
			}
			require.NoError(t, prepareCodexResponsesRoutingOrder(request, tc.account))
			wire, err := io.ReadAll(request.Body)
			require.NoError(t, err)
			if tc.wantOrdered {
				require.Equal(t, `{"model":"deepseek-flash-cyber","stream":true,"input":[]}`, string(wire))
				return
			}
			require.Equal(t, body, wire)
		})
	}
}

func TestPrepareCodexResponsesRoutingOrderSnapshotAndReplay(t *testing.T) {
	body := []byte(`{"input":[{"content":"opaque"}],"service_tier":"ultrafast","stream":true,"model":"gpt-6.2-sol"}`)
	request, err := http.NewRequest(http.MethodPost, chatgptCodexURL, bytes.NewReader(body))
	require.NoError(t, err)
	request.Header["content-length"] = []string{"1"}
	account := &Account{Platform: PlatformOpenAI, Type: AccountTypeOAuth}
	require.NoError(t, prepareCodexResponsesRoutingOrder(request, account))

	wire, err := io.ReadAll(request.Body)
	require.NoError(t, err)
	require.Equal(t, int64(len(wire)), request.ContentLength)
	require.Empty(t, request.Header.Values("Content-Length"))
	require.NotContains(t, request.Header, "content-length")
	require.Equal(t, wire, openAIUpstreamRequestBodySnapshot(request, nil))
	for range 2 {
		replay, err := request.GetBody()
		require.NoError(t, err)
		actual, err := io.ReadAll(replay)
		require.NoError(t, err)
		require.NoError(t, replay.Close())
		require.Equal(t, wire, actual)
	}
	// A repeated physical send sees the same private snapshot without rewriting it.
	snapshot := openAIUpstreamRequestBodySnapshot(request, nil)
	require.NoError(t, prepareCodexResponsesRoutingOrder(request, account))
	require.True(t, &snapshot[0] == &openAIUpstreamRequestBodySnapshot(request, nil)[0])
	body[0] = '['
	require.Equal(t, wire, openAIUpstreamRequestBodySnapshot(request, nil))
}

func TestPrepareCodexResponsesRoutingOrderSnapshotError(t *testing.T) {
	request, err := http.NewRequestWithContext(context.Background(), http.MethodPost, chatgptCodexURL, strings.NewReader(`{"input":[],"model":"m"}`))
	require.NoError(t, err)
	want := errors.New("snapshot unavailable")
	request.GetBody = func() (io.ReadCloser, error) { return nil, want }
	require.ErrorIs(t, prepareCodexResponsesRoutingOrder(request, &Account{Platform: PlatformOpenAI, Type: AccountTypeOAuth}), want)
}
