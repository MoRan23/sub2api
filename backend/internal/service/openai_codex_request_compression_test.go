//go:build unit

package service

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"syscall"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/gin-gonic/gin"
	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func newCodexCompressionAccount(accountType string, extra map[string]any) *Account {
	return &Account{ID: 41, Platform: PlatformOpenAI, Type: accountType, Extra: extra}
}

func codexCompressionEnabledAccount() *Account {
	return newCodexCompressionAccount(AccountTypeOAuth, map[string]any{"codex_request_compression": true})
}

func newCodexUpstreamTestRequest(t *testing.T, target string, body []byte) *http.Request {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, target, bytes.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("content-type", "application/json")
	return req
}

func decodeZstd(t *testing.T, compressed []byte) []byte {
	t.Helper()
	decoder, err := zstd.NewReader(nil)
	require.NoError(t, err)
	defer decoder.Close()
	decoded, err := decoder.DecodeAll(compressed, nil)
	require.NoError(t, err)
	return decoded
}

func readRequestBody(t *testing.T, body io.Reader) []byte {
	t.Helper()
	data, err := io.ReadAll(body)
	require.NoError(t, err)
	return data
}

func codexCompressionTestBody() []byte {
	return []byte(`{"model":"gpt-5.4","input":[` +
		strings.Repeat(`{"type":"message","role":"user","content":[{"type":"input_text","text":"hello world"}]},`, 200) +
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"done"}]}],"stream":true}`)
}

func TestApplyCodexRequestCompressionCompressesCodexResponses(t *testing.T) {
	body := codexCompressionTestBody()
	req := newCodexUpstreamTestRequest(t, chatgptCodexURL, body)

	require.NoError(t, applyCodexRequestCompression(req, codexCompressionEnabledAccount()))

	require.Equal(t, "zstd", req.Header.Get("Content-Encoding"))
	require.Equal(t, "application/json", req.Header.Get("content-type"))
	wire := readRequestBody(t, req.Body)
	require.Less(t, len(wire), len(body)/4)
	require.Equal(t, int64(len(wire)), req.ContentLength)
	require.Equal(t, body, decodeZstd(t, wire))

	// Retries replay the compressed body, consistent with the header.
	replay, err := req.GetBody()
	require.NoError(t, err)
	require.Equal(t, wire, readRequestBody(t, replay))
}

func TestApplyCodexRequestCompressionEligibility(t *testing.T) {
	body := codexCompressionTestBody()
	tests := []struct {
		name           string
		account        *Account
		target         string
		prepare        func(req *http.Request)
		wantCompressed bool
	}{
		{name: "nil account", account: nil, target: chatgptCodexURL},
		{
			name:           "switch missing defaults on",
			account:        newCodexCompressionAccount(AccountTypeOAuth, nil),
			target:         chatgptCodexURL,
			wantCompressed: true,
		},
		{
			name:           "empty extra defaults on",
			account:        newCodexCompressionAccount(AccountTypeOAuth, map[string]any{}),
			target:         chatgptCodexURL,
			wantCompressed: true,
		},
		{
			name:           "setup token defaults on",
			account:        newCodexCompressionAccount(AccountTypeSetupToken, nil),
			target:         chatgptCodexURL,
			wantCompressed: true,
		},
		{
			name:    "switch off",
			account: newCodexCompressionAccount(AccountTypeOAuth, map[string]any{"codex_request_compression": false}),
			target:  chatgptCodexURL,
		},
		{
			name:    "non-boolean switch",
			account: newCodexCompressionAccount(AccountTypeOAuth, map[string]any{"codex_request_compression": "true"}),
			target:  chatgptCodexURL,
		},
		{
			name:    "API key account",
			account: newCodexCompressionAccount(AccountTypeAPIKey, map[string]any{"codex_request_compression": true}),
			target:  chatgptCodexURL,
		},
		{
			name:    "API key defaults off",
			account: newCodexCompressionAccount(AccountTypeAPIKey, nil),
			target:  chatgptCodexURL,
		},
		{
			name:    "other platform defaults off",
			account: &Account{Platform: PlatformAnthropic, Type: AccountTypeOAuth},
			target:  chatgptCodexURL,
		},
		{name: "compact sub-path", account: codexCompressionEnabledAccount(), target: chatgptCodexURL + "/compact"},
		{name: "platform API", account: codexCompressionEnabledAccount(), target: openaiPlatformAPIURL},
		{name: "custom base URL", account: codexCompressionEnabledAccount(), target: "https://relay.example.com/backend-api/codex/responses"},
		{
			name:    "already encoded",
			account: codexCompressionEnabledAccount(),
			target:  chatgptCodexURL,
			prepare: func(req *http.Request) { req.Header.Set("Content-Encoding", "gzip") },
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := newCodexUpstreamTestRequest(t, tt.target, body)
			wantEncoding := ""
			if tt.prepare != nil {
				tt.prepare(req)
				wantEncoding = req.Header.Get("Content-Encoding")
			}

			require.NoError(t, applyCodexRequestCompression(req, tt.account))

			if tt.wantCompressed {
				require.Equal(t, "zstd", req.Header.Get("Content-Encoding"))
				require.Equal(t, body, decodeZstd(t, readRequestBody(t, req.Body)))
				return
			}
			require.Equal(t, wantEncoding, req.Header.Get("Content-Encoding"))
			require.Equal(t, int64(len(body)), req.ContentLength)
			require.Equal(t, body, readRequestBody(t, req.Body))
		})
	}
}

func TestApplyCodexRequestCompressionSkipsEmptyBody(t *testing.T) {
	req := newCodexUpstreamTestRequest(t, chatgptCodexURL, nil)
	require.NoError(t, applyCodexRequestCompression(req, codexCompressionEnabledAccount()))
	require.Empty(t, req.Header.Get("Content-Encoding"))
}

func TestApplyCodexRequestCompressionSupportsSetupTokenAccounts(t *testing.T) {
	account := newCodexCompressionAccount(AccountTypeSetupToken, map[string]any{"codex_request_compression": true})
	require.True(t, account.IsCodexRequestCompressionEnabled())

	req := newCodexUpstreamTestRequest(t, chatgptCodexURL, codexCompressionTestBody())
	require.NoError(t, applyCodexRequestCompression(req, account))
	require.Equal(t, "zstd", req.Header.Get("Content-Encoding"))
}

// codexCompressionCaptureUpstream records the last request it receives.
type codexCompressionCaptureUpstream struct {
	request *http.Request
	header  http.Header
	body    []byte
	length  int64
}

func (u *codexCompressionCaptureUpstream) Do(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
	u.request = req
	u.header = req.Header.Clone()
	u.length = req.ContentLength
	body, err := io.ReadAll(req.Body)
	if err != nil {
		return nil, err
	}
	u.body = body
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(""))}, nil
}

func (u *codexCompressionCaptureUpstream) DoWithTLS(req *http.Request, proxyURL string, accountID int64, accountConcurrency int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return u.Do(req, proxyURL, accountID, accountConcurrency)
}

func TestDoOpenAIUpstreamSendsCompressedCodexPassthroughBodyByDefault(t *testing.T) {
	gin.SetMode(gin.TestMode)
	account := newCodexCompressionAccount(AccountTypeOAuth, nil)
	account.Credentials = map[string]any{"chatgpt_account_id": "account-compression"}
	body := codexCompressionTestBody()
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(body))

	upstream := &codexCompressionCaptureUpstream{}
	svc := &OpenAIGatewayService{httpUpstream: upstream}

	req, err := svc.buildUpstreamRequestOpenAIPassthrough(context.Background(), c, account, body, "oauth-token")
	require.NoError(t, err)
	// Finalization happens in the builder; compression happens on send.
	semanticBody := openAIUpstreamRequestBodySnapshot(req, body)
	require.Empty(t, req.Header.Get("Content-Encoding"))

	resp, err := svc.doOpenAIUpstream(req, "", account)
	require.NoError(t, err)
	_ = resp.Body.Close()

	require.Equal(t, "zstd", upstream.header.Get("Content-Encoding"))
	require.Equal(t, int64(len(upstream.body)), upstream.length)
	orderedBody := orderCodexResponsesRoutingFields(semanticBody)
	require.Equal(t, orderedBody, decodeZstd(t, upstream.body))
	require.Equal(t, orderedBody, openAIUpstreamRequestBodySnapshot(upstream.request, nil))
	require.Equal(t, semanticBody, openAIUpstreamRequestBodySnapshot(req, nil))
	require.Empty(t, req.Header.Get("Content-Encoding"))
}

func TestDoOpenAIUpstreamKeepsCodexBodyWhenAccountSwitchOff(t *testing.T) {
	account := newCodexCompressionAccount(AccountTypeOAuth, map[string]any{"codex_request_compression": false})
	body := codexCompressionTestBody()
	upstream := &codexCompressionCaptureUpstream{}
	svc := &OpenAIGatewayService{httpUpstream: upstream}

	resp, err := svc.doOpenAIUpstream(newCodexUpstreamTestRequest(t, chatgptCodexURL, body), "", account)
	require.NoError(t, err)
	_ = resp.Body.Close()

	require.Empty(t, upstream.header.Get("Content-Encoding"))
	require.Equal(t, orderCodexResponsesRoutingFields(body), upstream.body)
}

func TestDoOpenAIUpstreamRoutingOrderBeforeCompressionAndAfterRebuild(t *testing.T) {
	account := newCodexCompressionAccount(AccountTypeOAuth, nil)
	body := []byte(`{"input":[{"content":"<raw>"}],"service_tier":"ultrafast","stream":true,"model":"gpt-6.2-sol"}`)
	request := newCodexUpstreamTestRequest(t, chatgptCodexURL, body)
	upstream := &codexCompressionCaptureUpstream{}
	svc := &OpenAIGatewayService{httpUpstream: upstream}
	for range 2 {
		semanticBody := openAIUpstreamRequestBodySnapshot(request, nil)
		resp, err := svc.doOpenAIUpstream(request, "", account)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		wire := decodeZstd(t, upstream.body)
		require.True(t, bytes.HasPrefix(wire, []byte(`{"model":"gpt-6.2-sol","stream":true,"service_tier":"ultrafast",`)))
		require.Equal(t, wire, openAIUpstreamRequestBodySnapshot(upstream.request, nil))
		require.Equal(t, semanticBody, openAIUpstreamRequestBodySnapshot(request, nil))
		require.JSONEq(t, string(semanticBody), string(wire))
		require.Empty(t, request.Header.Get("Content-Encoding"), "compression must leave the semantic request unencoded")
		replay, err := upstream.request.GetBody()
		require.NoError(t, err)
		replayedWire := readRequestBody(t, replay)
		require.Equal(t, upstream.body, replayedWire)
		require.Equal(t, wire, decodeZstd(t, replayedWire))
		require.NoError(t, replay.Close())
		require.Equal(t, "ultrafast", gjson.GetBytes(wire, "service_tier").String())

		// Recovery can rebuild a map after an attempt; the next physical send
		// must restore routing order after that encoder has sorted its fields.
		rebuilt, err := marshalOpenAIUpstreamJSON(map[string]any{
			"model": "gpt-6.2-sol", "stream": true, "service_tier": "ultrafast",
			"input": []string{"recovered"},
		})
		require.NoError(t, err)
		setOpenAIRequestBodySnapshot(request, rebuilt)
	}
}

func TestOpenAIForwardResetRetryKeepsCompressedRoutingOrder(t *testing.T) {
	upstream := &openAIResetRetryUpstream{
		errors: []error{syscall.ECONNRESET, nil},
		responses: []*http.Response{
			nil,
			openAIResetRetryStreamResponse("rid-routing-retry", io.NopCloser(strings.NewReader(openAIResetRetryCompletedStream))),
		},
	}
	c, _, body, svc := newOpenAIResetRetryForward(t, upstream, nil)
	result, err := svc.Forward(c.Request.Context(), c, newOpenAIResetRetryAccount(), body)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Len(t, upstream.bodies, 2)
	for index, wire := range upstream.bodies {
		require.Equal(t, "zstd", upstream.requests[index].Header.Get("Content-Encoding"))
		decoded := decodeZstd(t, wire)
		require.True(t, bytes.HasPrefix(decoded, []byte(`{"model":"gpt-5.5","stream":true,`)))
		require.Equal(t, decoded, openAIUpstreamRequestBodySnapshot(upstream.requests[index], nil))
	}
	require.Equal(t, upstream.bodies[0], upstream.bodies[1])
}
