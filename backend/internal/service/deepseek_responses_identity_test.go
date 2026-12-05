package service

import (
	"bytes"
	"fmt"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/sjson"
)

var deepSeekResponsesIdentityAliasFixtures = []struct {
	header, path, source, namespace string
}{
	{"thread_id", "", "header.thread_id", "thread"},
	{"X-Thread-ID", "", "header.x-thread-id", "thread"},
	{"", "threadId", "body.threadId", "thread"},
	{"", "client_metadata.threadId", "body.client_metadata.threadId", "thread"},
	{"", "metadata.threadId", "body.metadata.threadId", "thread"},
	{"X-DeepSeek-Harness-Session-ID", "", "header.x-deepseek-harness-session-id", "session"},
	{"X-OpenCode-Session-ID", "", "header.x-opencode-session-id", "session"},
	{"conversation-id", "", "header.conversation-id", "session"},
	{"", "sessionId", "body.sessionId", "session"},
	{"", "client_metadata.sessionId", "body.client_metadata.sessionId", "session"},
	{"", "metadata.sessionId", "body.metadata.sessionId", "session"},
	{"", "conversationId", "body.conversationId", "session"},
	{"", "client_metadata.conversationId", "body.client_metadata.conversationId", "session"},
	{"", "metadata.conversationId", "body.metadata.conversationId", "session"},
	{"", "chat_id", "body.chat_id", "session"},
	{"", "client_metadata.chat_id", "body.client_metadata.chat_id", "session"},
	{"", "metadata.chat_id", "body.metadata.chat_id", "session"},
	{"", "chatId", "body.chatId", "session"},
	{"", "client_metadata.chatId", "body.client_metadata.chatId", "session"},
	{"", "metadata.chatId", "body.metadata.chatId", "session"},
	{"", "conversation", "body.conversation", "session"},
	{"", "conversation.id", "body.conversation.id", "session"},
}

func TestDeepSeekResponsesIdentitySources(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cases := []struct {
		name, header, headerValue, body, source, value, namespace string
	}{
		{"thread header", "thread-id", " thread-1 ", `{}`, "header.thread-id", "thread-1", "thread"},
		{"turn header", openAIWSTurnMetadataHeader, `{"thread_id":" thread-1 "}`, `{}`, "header.x-codex-turn-metadata.thread_id", "thread-1", "thread"},
		{"window header", openAIWSWindowIDHeader, " thread-1 :window", `{}`, "header.x-codex-window-id", "thread-1", "thread"},
		{"client thread", "", "", `{"client_metadata":{"thread_id":" thread-1 "}}`, "body.client_metadata.thread_id", "thread-1", "thread"},
		{"client turn metadata", "", "", `{"client_metadata":{"x-codex-turn-metadata":"{\"thread_id\":\" thread-1 \"}"}}`, "body.client_metadata.x-codex-turn-metadata.thread_id", "thread-1", "thread"},
		{"body thread", "", "", `{"thread_id":" thread-1 "}`, "body.thread_id", "thread-1", "thread"},
		{"metadata thread", "", "", `{"metadata":{"thread_id":" thread-1 "}}`, "body.metadata.thread_id", "thread-1", "thread"},
		{"Claude header", claudeCodeSessionHeader, " session-1 ", `{}`, "header.x-claude-code-session-id", "session-1", "claude-session"},
		{"Claude legacy metadata", "", "", `{"metadata":{"user_id":"user_device_account__session_abc-123"}}`, "body.metadata.user_id.session_id", "abc-123", "claude-session"},
		{"Claude JSON metadata", "", "", `{"metadata":{"user_id":"{\"session_id\":\" session-1 \"}"}}`, "body.metadata.user_id.session_id", "session-1", "claude-session"},
		{"Claude object metadata", "", "", `{"metadata":{"user_id":{"session_id":" session-1 "}}}`, "body.metadata.user_id.session_id", "session-1", "claude-session"},
		{"body session", "", "", `{"session_id":" session-1 "}`, "body.session_id", "session-1", "session"},
		{"client session", "", "", `{"client_metadata":{"session_id":" session-1 "}}`, "body.client_metadata.session_id", "session-1", "session"},
		{"metadata session", "", "", `{"metadata":{"session_id":" session-1 "}}`, "body.metadata.session_id", "session-1", "session"},
		{"body conversation", "", "", `{"conversation_id":" session-1 "}`, "body.conversation_id", "session-1", "session"},
		{"client conversation", "", "", `{"client_metadata":{"conversation_id":" session-1 "}}`, "body.client_metadata.conversation_id", "session-1", "session"},
		{"metadata conversation", "", "", `{"metadata":{"conversation_id":" session-1 "}}`, "body.metadata.conversation_id", "session-1", "session"},
		{"prompt cache", "", "", `{"prompt_cache_key":" session-1 "}`, "body.prompt_cache_key", "session-1", "session"},
		{"arbitrary opaque ID", "", "", `{"session_id":" opaque:主会话/a "}`, "body.session_id", "opaque:主会话/a", "session"},
	}
	for _, field := range explicitOpenAIHeaderSessionNames {
		cases = append(cases, struct{ name, header, headerValue, body, source, value, namespace string }{
			"session header " + field, field, " session-1 ", `{}`, "header." + strings.ToLower(field), "session-1", "session",
		})
	}
	for _, alias := range deepSeekResponsesIdentityAliasFixtures {
		body := `{}`
		if alias.path != "" {
			var err error
			body, err = sjson.Set(body, alias.path, " stable-alias ")
			require.NoError(t, err)
		}
		cases = append(cases, struct{ name, header, headerValue, body, source, value, namespace string }{
			alias.source, alias.header, " stable-alias ", body, alias.source, "stable-alias", alias.namespace,
		})
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := newOpenAIWSExecutionScopeTestContext(nil)
			if tc.header != "" {
				c.Request.Header.Set(tc.header, tc.headerValue)
			}
			got := resolveDeepSeekResponsesIdentity(c, []byte(tc.body), 11)
			want, _ := deriveOpenAISessionHashes(openAIWSExecutionScopeSeed(11, tc.namespace, tc.value, ""))
			require.Equal(t, want, got.executionScope)
			require.Equal(t, tc.source, got.source)
			require.Empty(t, got.conflicts)
		})
	}
}

func TestDeepSeekResponsesIdentityPriority(t *testing.T) {
	gin.SetMode(gin.TestMode)
	candidates := []struct {
		header, path, raw, source string
	}{
		{"thread-id", "", "thread-header", "header.thread-id"},
		{openAIWSTurnMetadataHeader, "", `{"thread_id":"thread-turn"}`, "header.x-codex-turn-metadata.thread_id"},
		{openAIWSWindowIDHeader, "", "thread-window:window", "header.x-codex-window-id"},
		{"", "client_metadata.thread_id", `"thread-client"`, "body.client_metadata.thread_id"},
		{"", "client_metadata.x-codex-turn-metadata", `"{\"thread_id\":\"thread-embedded\"}"`, "body.client_metadata.x-codex-turn-metadata.thread_id"},
		{"", "thread_id", `"thread-body"`, "body.thread_id"},
		{"", "metadata.thread_id", `"thread-metadata"`, "body.metadata.thread_id"},
	}
	for _, field := range deepSeekResponsesIdentitySessionHeaders {
		candidates = append(candidates, struct{ header, path, raw, source string }{field.name, "", field.source, field.source})
	}
	candidates = append(candidates,
		struct{ header, path, raw, source string }{claudeCodeSessionHeader, "", "claude-header", "header.x-claude-code-session-id"},
		struct{ header, path, raw, source string }{"", "metadata.user_id", `"user_session_abc-123"`, "body.metadata.user_id.session_id"},
		struct{ header, path, raw, source string }{"", "session_id", `"session-body"`, "body.session_id"},
		struct{ header, path, raw, source string }{"", "client_metadata.session_id", `"session-client"`, "body.client_metadata.session_id"},
		struct{ header, path, raw, source string }{"", "metadata.session_id", `"session-metadata"`, "body.metadata.session_id"},
		struct{ header, path, raw, source string }{"", "conversation_id", `"conversation-body"`, "body.conversation_id"},
		struct{ header, path, raw, source string }{"", "client_metadata.conversation_id", `"conversation-client"`, "body.client_metadata.conversation_id"},
		struct{ header, path, raw, source string }{"", "metadata.conversation_id", `"conversation-metadata"`, "body.metadata.conversation_id"},
	)
	for _, alias := range deepSeekResponsesIdentityAliasFixtures {
		if alias.path == "conversation.id" {
			continue
		}
		raw := alias.source
		if alias.path != "" {
			raw = `"` + alias.source + `"`
		}
		candidates = append(candidates, struct{ header, path, raw, source string }{alias.header, alias.path, raw, alias.source})
	}
	candidates = append(candidates, struct{ header, path, raw, source string }{"", "prompt_cache_key", `"prompt-cache"`, "body.prompt_cache_key"})
	c := newOpenAIWSExecutionScopeTestContext(nil)
	body := `{}`
	for _, candidate := range candidates {
		if candidate.header != "" {
			c.Request.Header.Set(candidate.header, candidate.raw)
			continue
		}
		var err error
		body, err = sjson.SetRaw(body, candidate.path, candidate.raw)
		require.NoError(t, err)
	}
	for _, candidate := range candidates {
		got := resolveDeepSeekResponsesIdentity(c, []byte(body), 11)
		require.Equal(t, candidate.source, got.source)
		if candidate.header != "" {
			c.Request.Header.Del(candidate.header)
			continue
		}
		var err error
		body, err = sjson.Delete(body, candidate.path)
		require.NoError(t, err)
	}
	require.Equal(t, deepSeekResponsesIdentity{source: "none"}, resolveDeepSeekResponsesIdentity(c, []byte(body), 11))
}

func TestDeepSeekResponsesIdentityNewFieldsRequireStrings(t *testing.T) {
	c := newOpenAIWSExecutionScopeTestContext(nil)
	paths := []string{
		"thread_id", "metadata.thread_id", "session_id", "client_metadata.session_id", "metadata.session_id",
		"conversation_id", "client_metadata.conversation_id", "metadata.conversation_id",
	}
	for _, alias := range deepSeekResponsesIdentityAliasFixtures {
		if alias.path != "" {
			paths = append(paths, alias.path)
		}
	}
	for _, path := range paths {
		for _, raw := range []string{`null`, `true`, `123`, `{}`, `[]`, `""`, `"  "`} {
			t.Run(path+"/"+raw, func(t *testing.T) {
				body, err := sjson.SetRaw(`{"prompt_cache_key":"fallback"}`, path, raw)
				require.NoError(t, err)
				got := resolveDeepSeekResponsesIdentity(c, []byte(body), 11)
				require.Equal(t, "body.prompt_cache_key", got.source)
				require.Empty(t, got.conflicts)
			})
		}
	}
	for _, body := range []string{
		`{}`, `{"input":"hello"}`, `{"metadata":{"user_id":"user-123"}}`,
		`{"id":"request-1","request_id":"request-2","previous_response_id":"resp-1","message_id":"msg-1","user":"user-1"}`,
		`{"metadata":{"id":"id-1","request_id":"request-1","user":"user-1"},"client_metadata":{"id":"id-2","user_id":"user-2"}}`,
		`{"metadata":[],"client_metadata":false,"session_id":null}`,
	} {
		require.Equal(t, deepSeekResponsesIdentity{source: "none"}, resolveDeepSeekResponsesIdentity(c, []byte(body), 11))
	}
}

func TestDeepSeekResponsesIdentityConflicts(t *testing.T) {
	cases := []struct {
		name, body string
		headers    map[string]string
		conflicts  []string
	}{
		{"thread and session may differ", `{"session_id":"root","prompt_cache_key":"cache"}`, map[string]string{"thread-id": "child"}, nil},
		{"same values agree", `{"thread_id":" thread ","metadata":{"thread_id":"thread"},"session_id":"session","conversation_id":" session "}`, map[string]string{"thread-id": "thread", "session-id": "session"}, nil},
		{"thread conflict", `{"thread_id":"other-private-thread","metadata":{"thread_id":"private-thread"}}`, map[string]string{"thread-id": "private-thread"}, []string{"header.thread-id", "body.thread_id", "body.metadata.thread_id"}},
		{"session conflict", `{"session_id":"private-session","metadata":{"session_id":"other-private-session"},"prompt_cache_key":"private-cache"}`, map[string]string{"session-id": "private-session"}, []string{"header.session-id", "body.session_id", "body.metadata.session_id"}},
		{"Claude and session conflict", `{"session_id":"other-private-session"}`, map[string]string{claudeCodeSessionHeader: "private-claude"}, []string{"header.x-claude-code-session-id", "body.session_id"}},
		{"lower class still diagnosed", `{"session_id":"a","metadata":{"session_id":"b"}}`, map[string]string{"thread-id": "thread"}, []string{"body.session_id", "body.metadata.session_id"}},
		{"header casing is one source", `{"session_id":"other"}`, map[string]string{"SESSION-ID": "session"}, []string{"header.session-id", "body.session_id"}},
		{"thread alias conflict", `{"threadId":"other-private-thread"}`, map[string]string{"thread-id": "private-thread"}, []string{"header.thread-id", "body.threadId"}},
		{"session alias conflict", `{"session_id":"private-session"}`, map[string]string{"X-DeepSeek-Harness-Session-ID": "other-private-session"}, []string{"body.session_id", "header.x-deepseek-harness-session-id"}},
		{"alias conflict", `{"conversation":{"id":"other-private-session"}}`, map[string]string{"X-OpenCode-Session-ID": "private-session"}, []string{"header.x-opencode-session-id", "body.conversation.id"}},
		{"aliases agree", `{"chatId":"private-session","conversation":{"id":" private-session "}}`, map[string]string{"X-DeepSeek-Harness-Session-ID": "private-session"}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := resolveDeepSeekResponsesIdentity(newOpenAIWSExecutionScopeTestContext(tc.headers), []byte(tc.body), 11)
			require.Equal(t, tc.conflicts, got.conflicts)
			for _, source := range got.conflicts {
				require.NotContains(t, source, "private")
			}
		})
	}
	seen := make(map[string]bool)
	for _, field := range deepSeekResponsesIdentitySessionHeaders {
		require.False(t, seen[field.name], "canonical header aliases must be deduplicated")
		seen[field.name] = true
	}
}

func TestDeepSeekResponsesIdentityPreservesExistingScopes(t *testing.T) {
	cases := []struct {
		name    string
		headers map[string]string
		body    string
	}{
		{"thread", map[string]string{"thread-id": "thread"}, `{}`},
		{"turn", map[string]string{openAIWSTurnMetadataHeader: `{"thread_id":"thread","request_kind":"memory"}`}, `{}`},
		{"window", map[string]string{openAIWSWindowIDHeader: "thread:window"}, `{}`},
		{"client thread", nil, `{"client_metadata":{"thread_id":"thread"}}`},
		{"client turn", nil, `{"client_metadata":{"x-codex-turn-metadata":"{\"thread_id\":\"thread\"}"}}`},
		{"session", map[string]string{"session-id": "session"}, `{}`},
		{"prompt", nil, `{"prompt_cache_key":"cache"}`},
		{"wrapped prompt", nil, `{"type":"response.create","prompt_cache_key":"ignored","response":{"prompt_cache_key":"cache"}}`},
		{"unrelated response property", nil, `{"prompt_cache_key":"cache","response":{"prompt_cache_key":"ignored"}}`},
		{"Claude header", map[string]string{claudeCodeSessionHeader: "session"}, `{}`},
		{"Claude metadata", nil, `{"metadata":{"user_id":"user_session_abc-123"}}`},
		{"legacy client thread coercion", nil, `{"client_metadata":{"thread_id":123}}`},
		{"duplicate client metadata", nil, `{"client_metadata":{"thread_id":"first"},"client_metadata":{"thread_id":"second"}}`},
		{"duplicate prompt cache", nil, `{"prompt_cache_key":"first","prompt_cache_key":"second"}`},
		{"duplicate null client metadata", nil, `{"client_metadata":null,"client_metadata":{"thread_id":"second"},"prompt_cache_key":"cache"}`},
		{"duplicate empty client metadata", nil, `{"client_metadata":{},"client_metadata":{"thread_id":"second","x-codex-turn-metadata":"{\"request_kind\":\"memory\"}"}}`},
		{"duplicate Claude metadata", nil, `{"metadata":{"user_id":"user_session_abc-123"},"metadata":{"user_id":"user_session_def-456"}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(tc.body)
			c := newOpenAIWSExecutionScopeTestContext(tc.headers)
			want, _ := resolveOpenAIWSExecutionScope(c, body, 11)
			if want == "" {
				want, _ = deriveOpenAISessionHashes(openAIWSExecutionScopeSeed(11, "claude-session", extractClaudeCodeSessionID(c, body), resolveOpenAIWSExecutionLane(c, body)))
			}
			got := resolveDeepSeekResponsesIdentity(c, body, 11)
			require.Equal(t, want, got.executionScope)
		})
	}
}

func TestDeepSeekResponsesIdentityPositionMigrationAndIsolation(t *testing.T) {
	c := newOpenAIWSExecutionScopeTestContext(nil)
	for _, paths := range [][]string{
		{"thread_id", "client_metadata.thread_id", "metadata.thread_id"},
		{"session_id", "client_metadata.session_id", "metadata.session_id", "conversation_id", "client_metadata.conversation_id", "metadata.conversation_id"},
	} {
		first := ""
		for _, path := range paths {
			body, err := sjson.Set(`{}`, path, "stable-id")
			require.NoError(t, err)
			got := resolveDeepSeekResponsesIdentity(c, []byte(body), 11)
			if first == "" {
				first = got.executionScope
			}
			require.Equal(t, first, got.executionScope)
			require.NotEqual(t, first, resolveDeepSeekResponsesIdentity(c, []byte(body), 12).executionScope)
		}
	}
	thread := resolveDeepSeekResponsesIdentity(c, []byte(`{"thread_id":"stable-id"}`), 11)
	session := resolveDeepSeekResponsesIdentity(c, []byte(`{"session_id":"stable-id"}`), 11)
	claude := resolveDeepSeekResponsesIdentity(c, []byte(`{"metadata":{"user_id":"{\"session_id\":\"stable-id\"}"}}`), 11)
	require.NotEqual(t, thread.executionScope, session.executionScope)
	require.NotEqual(t, claude.executionScope, session.executionScope)
	require.NotEqual(t, session.executionScope, resolveDeepSeekResponsesIdentity(c, []byte(`{"session_id":"other-id"}`), 11).executionScope)
}

func TestDeepSeekResponsesIdentityAliasMigrationAndIsolation(t *testing.T) {
	for _, alias := range deepSeekResponsesIdentityAliasFixtures {
		t.Run(alias.source, func(t *testing.T) {
			c := newOpenAIWSExecutionScopeTestContext(nil)
			body := []byte(`{"prompt_cache_key":"shared-cache"}`)
			if alias.header != "" {
				c.Request.Header.Set(alias.header, "stable-id")
			}
			if alias.path != "" {
				var err error
				body, err = sjson.SetBytes(body, alias.path, "stable-id")
				require.NoError(t, err)
			}
			identity := resolveDeepSeekResponsesIdentity(c, body, 11)
			want, _ := deriveOpenAISessionHashes(openAIWSExecutionScopeSeed(11, alias.namespace, "stable-id", ""))
			require.Equal(t, want, identity.executionScope)
			require.Equal(t, alias.source, identity.source)
			require.NotEqual(t, want, resolveDeepSeekResponsesIdentity(c, body, 12).executionScope)
			c.Request.Header.Set(openAISubagentHeader, "guardian")
			require.NotEqual(t, want, resolveDeepSeekResponsesIdentity(c, body, 11).executionScope)
			c.Request.Header.Del(openAISubagentHeader)
			if alias.header != "" {
				c.Request.Header.Set(alias.header, "other-id")
			}
			if alias.path != "" {
				var err error
				body, err = sjson.SetBytes(body, alias.path, "other-id")
				require.NoError(t, err)
			}
			require.NotEqual(t, want, resolveDeepSeekResponsesIdentity(c, body, 11).executionScope)
		})
	}
}

func TestDeepSeekResponsesIdentityExecutionLanesAndRequestUnchanged(t *testing.T) {
	cases := []struct {
		name, body, lane string
		headers          map[string]string
	}{
		{"main", `{"session_id":"session"}`, "", nil},
		{"memory header", `{"session_id":"session"}`, "kind=memory", map[string]string{openAIWSTurnMetadataHeader: `{"request_kind":"memory"}`}},
		{"memory body", `{"session_id":"session","client_metadata":{"x-codex-turn-metadata":"{\"request_kind\":\"memory\"}"}}`, "kind=memory", nil},
		{"subagent header", `{"session_id":"session"}`, "subagent=guardian", map[string]string{openAISubagentHeader: "Guardian"}},
		{"subagent body", `{"session_id":"session","client_metadata":{"x-openai-subagent":"guardian"}}`, "subagent=guardian", nil},
		{"header metadata precedence", `{"session_id":"session","client_metadata":{"x-codex-turn-metadata":"{\"request_kind\":\"memory\"}"}}`, "", map[string]string{openAIWSTurnMetadataHeader: `{"request_kind":"turn"}`}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(tc.body)
			before := bytes.Clone(body)
			c := newOpenAIWSExecutionScopeTestContext(tc.headers)
			headers := c.Request.Header.Clone()
			got := resolveDeepSeekResponsesIdentity(c, body, 11)
			want, _ := deriveOpenAISessionHashes(openAIWSExecutionScopeSeed(11, "session", "session", tc.lane))
			require.Equal(t, want, got.executionScope)
			require.Equal(t, before, body)
			require.Equal(t, headers, c.Request.Header)
		})
	}
}

func BenchmarkDeepSeekResponsesIdentity(b *testing.B) {
	gin.SetMode(gin.TestMode)
	cases := []struct {
		name    string
		headers map[string]string
		fields  string
	}{
		{"thread_header", map[string]string{"thread-id": "thread-1"}, ``},
		{"session_header", map[string]string{"session-id": "session-1"}, ``},
		{"prompt_cache", nil, `,"prompt_cache_key":"cache-1"`},
		{"claude_metadata", nil, `,"metadata":{"user_id":"user_session_abc-123"}`},
		{"body_session", nil, `,"session_id":"session-1"`},
		{"client_metadata_session", nil, `,"client_metadata":{"session_id":"session-1"}`},
	}
	inputs := []struct{ name, raw string }{
		{"small", strings.Repeat("x", 32)},
		{"large_2MiB", strings.Repeat("x", 2*1024*1024)},
		{"large_escaped_2MiB", strings.Repeat(`x\n`, 2*1024*1024/3)},
	}
	for _, tc := range cases {
		for _, input := range inputs {
			body := []byte(`{"input":"` + input.raw + `"` + tc.fields + `}`)
			c := newOpenAIWSExecutionScopeTestContext(tc.headers)
			b.Run(fmt.Sprintf("%s/%s/legacy", tc.name, input.name), func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					scope, _ := resolveOpenAIWSExecutionScope(c, body, 11)
					if scope == "" {
						if session := extractClaudeCodeSessionID(c, body); session != "" {
							scope, _ = deriveOpenAISessionHashes(openAIWSExecutionScopeSeed(11, "claude-session", session, resolveOpenAIWSExecutionLane(c, body)))
						}
					}
					if tc.name != "body_session" && tc.name != "client_metadata_session" && scope == "" {
						b.Fatal("legacy fixture lost identity")
					}
				}
			})
			b.Run(fmt.Sprintf("%s/%s/expanded", tc.name, input.name), func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					if resolveDeepSeekResponsesIdentity(c, body, 11).executionScope == "" {
						b.Fatal("fixture lost identity")
					}
				}
			})
		}
	}
}
