package service

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestCodex0173CanonicalMetadataProjection(t *testing.T) {
	t.Parallel()
	// Codex 0.173.0 responses_metadata.rs: CodexTurnMetadataPayload and TurnToolNamespaceInfo.
	const metadata = `{
		"installation_id":"client-installation",
		"session_id":"01989f44-7c00-7000-8000-000000000001",
		"thread_id":"01989f44-7c00-7000-8000-000000000002",
		"agent_name":"codex",
		"turn_id":"01989f44-7c00-7000-8000-000000000003",
		"window_id":"01989f44-7c00-7000-8000-000000000002:0",
		"window_number":0,
		"context_window_id":"01989f44-7c00-7000-8000-000000000007",
		"request_kind":"turn",
		"history_initialization":"warm_fork",
		"forked_from_thread_id":"01989f44-7c00-7000-8000-000000000006",
		"forked_from_ordinal_exclusive":0,
		"parent_thread_id":"01989f44-7c00-7000-8000-000000000001",
		"parent_turn_id":"01989f44-7c00-7000-8000-000000000004",
		"root_turn_id":"01989f44-7c00-7000-8000-000000000005",
		"thread_source":"subagent",
		"subagent_kind":"thread_spawn",
		"turn_trigger":"user",
		"sandbox":"workspace-write",
		"sandbox_mode":"workspace-write",
		"auto_review_enabled":false,
		"node_repl_auto_review_required":false,
		"node_repl_disabled":false,
		"history_ingest_requested":false,
		"analytics_enabled":false,
		"turn_started_at_unix_ms":0,
		"workspaces":{"/repo":{"associated_remote_urls":{"origin":"https://example.com/%s"},"latest_git_commit_hash":"abc","has_changes":false}},
		"tool_namespaces_info":{
			"shell":{"name":"shell","functions":{"run":{"name":"run","direct":false,"code_mode_name":null,"deferred":false,"source":{"kind":"harness"}}}},
			"docs":{"name":"docs","functions":{"lookup":{"name":"lookup","direct":true,"code_mode_name":"docs.lookup","deferred":true,"source":{"kind":"mcp","server_name":"docs"}}}}
		}
	}`
	for _, tc := range []struct {
		name       string
		remotePath string
		keepRemote bool
	}{
		{name: "normal", remotePath: "repo", keepRemote: true},
		{name: "oversized_remote", remotePath: strings.Repeat("r", codexTurnMetadataBudget)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			canonical := fmt.Sprintf(metadata, tc.remotePath)
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
			c.Request.Header.Set(openAIWSTurnMetadataHeader, `{"window_number":9,"forked_from_ordinal_exclusive":9,"analytics_enabled":true,"auto_review_enabled":true,"history_ingest_requested":true}`)
			profile := CaptureOpenAIOAuthIdentity(c, codexWireTestBody(t, canonical, nil), "").WireProfile
			require.NoError(t, profile.Validate())
			profile.ToolNamespacesInfoAllowed = true
			for _, includeToolInfo := range []bool{false, true} {
				projected, err := profile.MarshalNestedJSON(includeToolInfo)
				require.NoError(t, err)
				require.LessOrEqual(t, len(projected), codexTurnMetadataBudget)
				gjson.Parse(canonical).ForEach(func(key, value gjson.Result) bool {
					if key.Str == "tool_namespaces_info" || key.Str == "workspaces" {
						return true
					}
					require.Equal(t, value.Raw, gjson.Get(projected, key.Str).Raw, key.Str)
					return true
				})
				require.Equal(t, "false", gjson.Get(projected, "workspaces./repo.has_changes").Raw)
				require.Equal(t, "abc", gjson.Get(projected, "workspaces./repo.latest_git_commit_hash").Str)
				require.Equal(t, tc.keepRemote, gjson.Get(projected, "workspaces./repo.associated_remote_urls.origin").Exists())
				require.Equal(t, includeToolInfo, gjson.Get(projected, "tool_namespaces_info").Exists())
				if includeToolInfo {
					require.JSONEq(t, gjson.Get(canonical, "tool_namespaces_info").Raw, gjson.Get(projected, "tool_namespaces_info").Raw)
				}
			}
			require.Equal(t, tc.remotePath, strings.TrimPrefix(gjson.Get(string(profile.Workspaces), "/repo.associated_remote_urls.origin").Str, "https://example.com/"))
		})
	}
}
