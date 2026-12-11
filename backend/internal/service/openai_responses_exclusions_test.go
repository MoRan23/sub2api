package service

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestOpenAIResponsesExclusionBuilders(t *testing.T) {
	gin.SetMode(gin.TestMode)
	body := []byte(`{"model":"gpt-5.6-codex","stream":true,"input":[]}`)
	tests := []struct {
		name        string
		accountType string
		input       http.Header
		overrides   map[string]string
		want        http.Header
	}{
		{
			name: "oauth defaults", accountType: AccountTypeOAuth,
			want: http.Header{
				"X-Codex-Exclude":               {"tools,usage.attribution"},
				"X-Codex-Exclude-Stream-Fields": {"delta.sequence_number,reasoning.added.encrypted_content"},
			},
		},
		{
			name: "setup token defaults", accountType: AccountTypeSetupToken,
			want: http.Header{
				"X-Codex-Exclude":               {"tools,usage.attribution"},
				"X-Codex-Exclude-Stream-Fields": {"delta.sequence_number,reasoning.added.encrypted_content"},
			},
		},
		{
			name: "oauth retains attribution", accountType: AccountTypeOAuth,
			input: http.Header{
				"x-codex-exclude":               {"tools"},
				"x-codex-exclude-stream-fields": {"delta.sequence_number"},
			},
			want: http.Header{
				"X-Codex-Exclude":               {"tools"},
				"X-Codex-Exclude-Stream-Fields": {"delta.sequence_number"},
			},
		},
		{
			name: "oauth explicit empty", accountType: AccountTypeOAuth,
			input: http.Header{
				"X-Codex-Exclude":               {""},
				"X-Codex-Exclude-Stream-Fields": {""},
			},
			want: http.Header{
				"X-Codex-Exclude":               {""},
				"X-Codex-Exclude-Stream-Fields": {""},
			},
		},
		{name: "api key has no defaults", accountType: AccountTypeAPIKey, want: http.Header{}},
		{
			name: "api key explicit values", accountType: AccountTypeAPIKey,
			input: http.Header{
				"X-Codex-Exclude":               {"tools"},
				"X-Codex-Exclude-Stream-Fields": {""},
			},
			want: http.Header{
				"X-Codex-Exclude":               {"tools"},
				"X-Codex-Exclude-Stream-Fields": {""},
			},
		},
		{
			name: "api key administrator wins", accountType: AccountTypeAPIKey,
			input: http.Header{
				"X-Codex-Exclude":               {"tools,usage.attribution"},
				"X-Codex-Exclude-Stream-Fields": {"delta.sequence_number"},
			},
			overrides: map[string]string{
				openAICodexExcludeHeader:             "tools",
				openAICodexExcludeStreamFieldsHeader: "reasoning.added.encrypted_content",
			},
			want: http.Header{
				"X-Codex-Exclude":               {"tools"},
				"X-Codex-Exclude-Stream-Fields": {"reasoning.added.encrypted_content"},
			},
		},
	}
	builders := []struct {
		name  string
		build func(*OpenAIGatewayService, *gin.Context, *Account) (http.Header, error)
	}{
		{"http", func(svc *OpenAIGatewayService, c *gin.Context, account *Account) (http.Header, error) {
			req, err := svc.buildUpstreamRequest(context.Background(), c, account, body, "test-token", true, "", true)
			if err != nil {
				return nil, err
			}
			return req.Header, nil
		}},
		{"http passthrough", func(svc *OpenAIGatewayService, c *gin.Context, account *Account) (http.Header, error) {
			req, err := svc.buildUpstreamRequestOpenAIPassthrough(context.Background(), c, account, body, "test-token")
			if err != nil {
				return nil, err
			}
			return req.Header, nil
		}},
		{"ws", func(svc *OpenAIGatewayService, c *gin.Context, account *Account) (http.Header, error) {
			headers, _, err := svc.buildOpenAIWSHeadersWithBody(context.Background(), c, account, "test-token",
				OpenAIWSProtocolDecision{Transport: OpenAIUpstreamTransportResponsesWebsocketV2}, true,
				"", "", "", body, true, "gpt-5.6-codex", "")
			return headers, err
		}},
		{"ws passthrough", func(svc *OpenAIGatewayService, c *gin.Context, account *Account) (http.Header, error) {
			headers, _, err := svc.buildOpenAIWSHeadersWithBody(context.Background(), c, account, "test-token",
				OpenAIWSProtocolDecision{Transport: OpenAIUpstreamTransportResponsesWebsocketV2}, true,
				"", "", "", body, false, "gpt-5.6-codex", "")
			return headers, err
		}},
	}
	for _, tt := range tests {
		for _, builder := range builders {
			for _, master := range []string{"true", "false"} {
				t.Run(tt.name+"/"+builder.name+"/fingerprint="+master, func(t *testing.T) {
					account := &Account{
						ID: 910301, Platform: PlatformOpenAI, Type: tt.accountType,
						Credentials: map[string]any{"chatgpt_account_id": "test-account"},
					}
					if len(tt.overrides) > 0 {
						account.Credentials[credKeyHeaderOverrideEnabled] = true
						account.Credentials[credKeyHeaderOverrides] = tt.overrides
					}
					svc := &OpenAIGatewayService{
						accountRepo: newAuthorizedOpenAIOAuthTestRepo(account),
						settingService: NewSettingService(&dailyRotationSettingRepo{values: map[string]string{
							SettingKeyEnableOpenAICodexFingerprintNormalization: master,
						}}, nil),
					}
					c, _ := gin.CreateTestContext(httptest.NewRecorder())
					c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(body))
					c.Request.Header = tt.input.Clone()
					if c.Request.Header == nil {
						c.Request.Header = make(http.Header)
					}
					headers, err := builder.build(svc, c, account)
					require.NoError(t, err)
					for _, name := range []string{openAICodexExcludeHeader, openAICodexExcludeStreamFieldsHeader} {
						require.Equal(t, openAIWSResponseExclusionCompatibility(tt.want, name), openAIWSResponseExclusionCompatibility(headers, name), name)
					}
				})
			}
		}
	}
}

func TestOpenAIResponsesExclusionLegacyCompact(t *testing.T) {
	gin.SetMode(gin.TestMode)
	account := &Account{ID: 910302, Platform: PlatformOpenAI, Type: AccountTypeOAuth,
		Credentials: map[string]any{"chatgpt_account_id": "test-account"}}
	svc := &OpenAIGatewayService{accountRepo: newAuthorizedOpenAIOAuthTestRepo(account)}
	body := []byte(`{"model":"gpt-5.6-codex","input":[]}`)
	for _, passthrough := range []bool{false, true} {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses/compact", bytes.NewReader(body))
		build := svc.buildUpstreamRequestOpenAIPassthrough
		if !passthrough {
			build = func(ctx context.Context, c *gin.Context, account *Account, body []byte, token string) (*http.Request, error) {
				return svc.buildUpstreamRequest(ctx, c, account, body, token, false, "", true)
			}
		}
		req, err := build(context.Background(), c, account, body, "test-token")
		require.NoError(t, err)
		require.Equal(t, "/backend-api/codex/responses/compact", req.URL.Path)
		for _, name := range []string{openAICodexExcludeHeader, openAICodexExcludeStreamFieldsHeader} {
			require.False(t, openAIWSResponseExclusionCompatibility(req.Header, name).present)
		}
	}
}

func BenchmarkOpenAIWSResponseExclusionCompatibility(b *testing.B) {
	for _, header := range []struct {
		name   string
		values http.Header
	}{
		{name: "absent"},
		{name: "empty", values: http.Header{openAICodexExcludeCanonicalHeader: {""}, openAICodexExcludeStreamFieldsCanonicalHeader: {""}}},
		{name: "defaults", values: http.Header{
			openAICodexExcludeCanonicalHeader:             {"tools,usage.attribution"},
			openAICodexExcludeStreamFieldsCanonicalHeader: {"delta.sequence_number,reasoning.added.encrypted_content"},
		}},
	} {
		b.Run(header.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				openAIWSResponseExclusionCompatibility(header.values, openAICodexExcludeHeader)
				openAIWSResponseExclusionCompatibility(header.values, openAICodexExcludeStreamFieldsHeader)
			}
		})
	}
}

func TestOpenAIWSResponseExclusionCompatibility(t *testing.T) {
	for _, name := range []string{openAICodexExcludeHeader, openAICodexExcludeStreamFieldsHeader} {
		t.Run(name, func(t *testing.T) {
			headers := make(http.Header)
			headers.Set(name, "tools")
			key := normalizeOpenAIWSHandshakeCompatibility(headers)
			conn := &openAIWSConn{handshakeCompatibility: key}
			require.True(t, conn.matchesHandshakeCompatibility(normalizeOpenAIWSHandshakeCompatibility(headers.Clone())))
			headers.Set(name, "tools,usage.attribution")
			require.False(t, conn.matchesHandshakeCompatibility(normalizeOpenAIWSHandshakeCompatibility(headers)))
			require.False(t, conn.matchesContinuationCompatibility(normalizeOpenAIWSHandshakeCompatibility(headers)))

			empty := make(http.Header)
			empty.Set(name, "")
			emptyKey := normalizeOpenAIWSHandshakeCompatibility(empty)
			absentKey := normalizeOpenAIWSHandshakeCompatibility(nil)
			require.NotEqual(t, emptyKey, absentKey)
			require.False(t, (&openAIWSConn{handshakeCompatibility: emptyKey}).matchesHandshakeCompatibility(absentKey))
			require.False(t, (&openAIWSConn{}).matchesHandshakeCompatibility(emptyKey))
			require.Equal(t, openAIWSResponseExclusionCompatibility(http.Header{name: {"b", "a"}}, name),
				openAIWSResponseExclusionCompatibility(http.Header{http.CanonicalHeaderKey(name): {"a", "b"}}, name))
		})
	}
}
