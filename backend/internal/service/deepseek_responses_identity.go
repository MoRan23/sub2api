package service

import (
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

type deepSeekResponsesIdentity struct {
	executionScope string
	source         string
	conflicts      []string
}

type deepSeekResponsesIdentityCandidate struct {
	source    string
	value     string
	namespace string
}

var deepSeekResponsesIdentitySessionHeaders = func() []struct{ name, source string } {
	headers := make([]struct{ name, source string }, 0, len(explicitOpenAIHeaderSessionNames))
	seen := make(map[string]struct{}, len(explicitOpenAIHeaderSessionNames))
	for _, name := range explicitOpenAIHeaderSessionNames {
		canonical := http.CanonicalHeaderKey(name)
		if _, exists := seen[canonical]; exists {
			continue
		}
		seen[canonical] = struct{}{}
		headers = append(headers, struct{ name, source string }{canonical, "header." + strings.ToLower(name)})
	}
	return headers
}()

func deepSeekResponsesIdentityString(value gjson.Result) string {
	if value.Type != gjson.String {
		return ""
	}
	return strings.TrimSpace(value.Str)
}

// resolveDeepSeekResponsesIdentity only selects replay identity. Explicit session
// signals precede prompt-cache affinity, without changing shared routing identity.
func resolveDeepSeekResponsesIdentity(c *gin.Context, originalBody []byte, apiKeyID int64) deepSeekResponsesIdentity {
	identity := deepSeekResponsesIdentity{source: "none"}
	var bodyThread, bodySession, bodyConversation, bodyPromptCacheKey, payloadType gjson.Result
	var bodyThreadCamel, bodySessionCamel, bodyConversationCamel, bodyChat, bodyChatCamel, responseConversation gjson.Result
	var clientMetadata, metadata, response gjson.Result
	var duplicateClientMetadata, duplicateMetadata bool
	walkValidJSONObject(originalBody, func(rawKey, rawValue []byte) bool {
		var field *gjson.Result
		switch parseRawJSONView(rawKey).Str {
		case "thread_id":
			field = &bodyThread
		case "session_id":
			field = &bodySession
		case "conversation_id":
			field = &bodyConversation
		case "threadId":
			field = &bodyThreadCamel
		case "sessionId":
			field = &bodySessionCamel
		case "conversationId":
			field = &bodyConversationCamel
		case "chat_id":
			field = &bodyChat
		case "chatId":
			field = &bodyChatCamel
		case "conversation":
			field = &responseConversation
		case "prompt_cache_key":
			field = &bodyPromptCacheKey
		case "client_metadata":
			duplicateClientMetadata = clientMetadata.Raw != ""
			field = &clientMetadata
		case "metadata":
			duplicateMetadata = metadata.Raw != ""
			field = &metadata
		case "type":
			field = &payloadType
		case "response":
			field = &response
		default:
			return true
		}
		// Match gjson.Get's first-member behavior, including a first null value.
		if field.Raw == "" {
			*field = parseRawJSONView(rawValue)
		}
		return true
	})
	clientField := func(name string) gjson.Result {
		if duplicateClientMetadata {
			return parseRawJSONView(originalBody).Get("client_metadata." + name)
		}
		return clientMetadata.Get(name)
	}
	metadataField := func(name string) gjson.Result {
		if duplicateMetadata {
			return parseRawJSONView(originalBody).Get("metadata." + name)
		}
		return metadata.Get(name)
	}
	promptCacheKey := strings.TrimSpace(bodyPromptCacheKey.String())
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(payloadType.String())), "response.") && response.IsObject() {
		promptCacheKey = strings.TrimSpace(response.Get("prompt_cache_key").String())
	}

	header := func(name string) string {
		if c == nil || c.Request == nil {
			return ""
		}
		return strings.TrimSpace(c.GetHeader(name))
	}
	windowThread, _, _ := strings.Cut(header(openAIWSWindowIDHeader), ":")
	clientTurnMetadata := clientField(openAIWSTurnMetadataHeader).String()
	threads := [...]deepSeekResponsesIdentityCandidate{
		{"header.thread-id", header(openAIWSThreadIDHeader), "thread"},
		{"header.x-codex-turn-metadata.thread_id", codexTurnMetadataThreadID(header(openAIWSTurnMetadataHeader)), "thread"},
		{"header.x-codex-window-id", strings.TrimSpace(windowThread), "thread"},
		{"body.client_metadata.thread_id", strings.TrimSpace(clientField("thread_id").String()), "thread"},
		{"body.client_metadata.x-codex-turn-metadata.thread_id", codexTurnMetadataThreadID(clientTurnMetadata), "thread"},
		{"body.thread_id", deepSeekResponsesIdentityString(bodyThread), "thread"},
		{"body.metadata.thread_id", deepSeekResponsesIdentityString(metadataField("thread_id")), "thread"},
	}

	var sessionCandidates [32]deepSeekResponsesIdentityCandidate
	sessions := sessionCandidates[:0]
	for _, field := range deepSeekResponsesIdentitySessionHeaders {
		sessions = append(sessions, deepSeekResponsesIdentityCandidate{field.source, header(field.name), "session"})
	}
	claudeSession := ""
	userID := strings.TrimSpace(metadataField("user_id").String())
	if matches := claudeCodeSessionSuffixPattern.FindStringSubmatch(userID); len(matches) >= 2 {
		claudeSession = matches[1]
	}
	if claudeSession == "" && strings.HasPrefix(userID, "{") {
		claudeSession = strings.TrimSpace(gjson.Get(userID, "session_id").String())
	}
	sessions = append(sessions,
		deepSeekResponsesIdentityCandidate{"header.x-claude-code-session-id", header(claudeCodeSessionHeader), "claude-session"},
		deepSeekResponsesIdentityCandidate{"body.metadata.user_id.session_id", claudeSession, "claude-session"},
		deepSeekResponsesIdentityCandidate{"body.session_id", deepSeekResponsesIdentityString(bodySession), "session"},
		deepSeekResponsesIdentityCandidate{"body.client_metadata.session_id", deepSeekResponsesIdentityString(clientField("session_id")), "session"},
		deepSeekResponsesIdentityCandidate{"body.metadata.session_id", deepSeekResponsesIdentityString(metadataField("session_id")), "session"},
		deepSeekResponsesIdentityCandidate{"body.conversation_id", deepSeekResponsesIdentityString(bodyConversation), "session"},
		deepSeekResponsesIdentityCandidate{"body.client_metadata.conversation_id", deepSeekResponsesIdentityString(clientField("conversation_id")), "session"},
		deepSeekResponsesIdentityCandidate{"body.metadata.conversation_id", deepSeekResponsesIdentityString(metadataField("conversation_id")), "session"},
	)

	threadAliases := [...]deepSeekResponsesIdentityCandidate{
		{"header.thread_id", header("Thread_id"), "thread"},
		{"header.x-thread-id", header("X-Thread-Id"), "thread"},
		{"body.threadId", deepSeekResponsesIdentityString(bodyThreadCamel), "thread"},
		{"body.client_metadata.threadId", deepSeekResponsesIdentityString(clientField("threadId")), "thread"},
		{"body.metadata.threadId", deepSeekResponsesIdentityString(metadataField("threadId")), "thread"},
	}
	conversationSource := "body.conversation"
	conversation := deepSeekResponsesIdentityString(responseConversation)
	if responseConversation.IsObject() {
		conversationSource += ".id"
		conversation = deepSeekResponsesIdentityString(responseConversation.Get("id"))
	}
	sessionAliases := [...]deepSeekResponsesIdentityCandidate{
		{"header.x-deepseek-harness-session-id", header("X-Deepseek-Harness-Session-Id"), "session"},
		{"header.x-opencode-session-id", header("X-Opencode-Session-Id"), "session"},
		{"header.conversation-id", header("Conversation-Id"), "session"},
		{"body.sessionId", deepSeekResponsesIdentityString(bodySessionCamel), "session"},
		{"body.client_metadata.sessionId", deepSeekResponsesIdentityString(clientField("sessionId")), "session"},
		{"body.metadata.sessionId", deepSeekResponsesIdentityString(metadataField("sessionId")), "session"},
		{"body.conversationId", deepSeekResponsesIdentityString(bodyConversationCamel), "session"},
		{"body.client_metadata.conversationId", deepSeekResponsesIdentityString(clientField("conversationId")), "session"},
		{"body.metadata.conversationId", deepSeekResponsesIdentityString(metadataField("conversationId")), "session"},
		{"body.chat_id", deepSeekResponsesIdentityString(bodyChat), "session"},
		{"body.client_metadata.chat_id", deepSeekResponsesIdentityString(clientField("chat_id")), "session"},
		{"body.metadata.chat_id", deepSeekResponsesIdentityString(metadataField("chat_id")), "session"},
		{"body.chatId", deepSeekResponsesIdentityString(bodyChatCamel), "session"},
		{"body.client_metadata.chatId", deepSeekResponsesIdentityString(clientField("chatId")), "session"},
		{"body.metadata.chatId", deepSeekResponsesIdentityString(metadataField("chatId")), "session"},
		{conversationSource, conversation, "session"},
	}

	// Preserve established winners and their cache keys when clients send aliases too.
	var selected deepSeekResponsesIdentityCandidate
	for _, candidates := range [...][]deepSeekResponsesIdentityCandidate{threads[:], sessions, threadAliases[:], sessionAliases[:]} {
		for _, candidate := range candidates {
			if selected.value == "" && candidate.value != "" {
				selected = candidate
			}
		}
	}
	for _, groups := range [...][2][]deepSeekResponsesIdentityCandidate{{threads[:], threadAliases[:]}, {sessions, sessionAliases[:]}} {
		firstValue := ""
		conflict := false
		for _, candidates := range groups {
			for _, candidate := range candidates {
				if candidate.value == "" {
					continue
				}
				if firstValue == "" {
					firstValue = candidate.value
				}
				if candidate.value != firstValue {
					conflict = true
				}
			}
		}
		if !conflict {
			continue
		}
		for _, candidates := range groups {
			for _, candidate := range candidates {
				if candidate.value != "" {
					identity.conflicts = append(identity.conflicts, candidate.source)
				}
			}
		}
	}
	if selected.value == "" && c != nil && promptCacheKey != "" {
		selected = deepSeekResponsesIdentityCandidate{"body.prompt_cache_key", promptCacheKey, "session"}
	}
	if selected.value == "" {
		return identity
	}

	laneBody := originalBody
	if strings.TrimSpace(clientTurnMetadata) == "" && strings.TrimSpace(clientField(openAISubagentHeader).String()) == "" {
		laneBody = nil
	}
	identity.executionScope, _ = deriveOpenAISessionHashes(openAIWSExecutionScopeSeed(
		apiKeyID, selected.namespace, selected.value, resolveOpenAIWSExecutionLane(c, laneBody),
	))
	identity.source = selected.source
	return identity
}
