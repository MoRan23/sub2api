# Native DeepSeek Responses compatibility

[中文](deepseek-responses.md)

Enable **DeepSeek reasoning history repair** when creating or editing an OpenAI, DeepSeek, or multimodal API key account. It is **off by default**, including for existing accounts without a setting. To enable it through the admin API, set the account's `extra.deepseek_responses_history_repair` to the boolean `true`.

When off, the gateway skips reasoning history cache reads and writes, restoration, and history reordering. Clients can still send their own history. SSE delivery of terminal-only answers and tool calls and detection of reasoning-only incomplete responses remain active.

When enabled, repair applies only to HTTP Responses upstream requests with a model name starting with `deepseek-`, including Messages converted to Responses. Normal forwarding uses the mapped model name and passthrough uses the wire name. Upstream Chat Completions, WebSocket, OAuth and `/responses/compact` are excluded.

## Requests and responses when enabled

- Preserve complete reasoning objects, including `signature`, `encrypted_content`, extension fields and original DeepSeek item IDs.
- Normalize reasoning content of type `text` to `reasoning_text`, and missing or invalid `summary` to `[]`.
- Move matching tool results before intervening user/developer messages. Reorder contiguous, completely matched parallel tool batches only when their calls are known to belong to the same upstream response. Calls precede results, preserving the relative order within each set. Messages, reasoning and different response batches remain boundaries; duplicate or incomplete pairs are not regrouped.
- Accumulate streaming reasoning text and fill missing raw content when an item or response completes. If the upstream sends an added event and raw text fragments for a single reasoning item but omits its done event and terminal copy, restore the terminal item at its original output position and retain its history snapshot. Existing nonempty upstream content takes precedence. Ordinary text and tool argument deltas continue to stream immediately.
- Support JSON, SSE and upstream SSE aggregated into a nonstreaming response. Existing usage, errors, terminal events and disconnect handling are retained.

Only previously observed raw reasoning can restore missing history. Summaries do not substitute for raw reasoning, and no placeholder content is generated. `reasoning.effort: "none"` disables insertion of missing reasoning.

## Redis history cache

The cache uses the existing gateway Redis connection with a separate namespace. Its scope includes the user, API Key, original group, original thread/session execution identity, actual upstream model and upstream account. Each independent session or agent must supply a stable, unique identifier. Identity is selected from the original request in this order:

1. Existing Codex thread sources: `thread-id`, `x-codex-turn-metadata`, and `x-codex-window-id` headers, followed by thread fields in `client_metadata`; then body `thread_id` and `metadata.thread_id`.
2. Existing explicit session headers, including `session-id`, `session_id`, `conversation_id`, `X-Session-Affinity`, `X-Session-Id`, `X-OpenCode-Session`, and `X-Conversation-ID`.
3. `X-Claude-Code-Session-Id` or an already supported Claude session format in `metadata.user_id`.
4. Body `session_id` at the root, in `client_metadata`, then in `metadata`; followed by `conversation_id` in the same order.
5. `prompt_cache_key`, as the final fallback.

New fields accept nonempty strings without requiring UUIDs. Ordinary user, request, and message IDs are not session identities. Field location is diagnostic information only, not part of the cache key; new session/conversation fields use the existing `session` namespace. Selection serves only replay caching and does not rewrite headers, body identity, tool call IDs, existing outbound identity rules, or shared OAuth/WebSocket identity logic.

Conflicting candidates of the same class are resolved by this priority and their source names are logged without rejecting the request. Existing winners retain their cache keys. An explicit session identifier replacing `prompt_cache_key` starts a new scope, which accumulates its own cache without reading or merging the old scope. History is not reused across accounts or permission scopes. Requests without reliable identity retain `no_identity`, continue forwarding, and receive only current-request and current-response repair.

Each tool reference expires after seven days, with a maximum of 256 references per scope. A response stores one complete reasoning snapshot of at most 64 KiB. Recovery snapshots are saved only when a single reasoning item unambiguously corresponds to the tool batch. Tool arguments, complete requests and credentials are not cached.

Response-local reasoning accumulation is limited to 2 MiB. A single JSON response or SSE frame exceeding 2 MiB also passes through for the existing response-size limits to handle. Exceeding a limit skips the affected recovery data without truncation. Missing, expired or unavailable cache data does not prevent forwarding; cache failure does not turn a successful upstream response into an error.

The cache supports history compatibility without changing authentication, billing, account selection or retries. No database migration or standalone adapter server is required.

An upstream HTTP 400 reporting missing `reasoning_text` logs whether an execution scope exists, cache lookup status and hit counts, and reasoning/tool item counts in the final outgoing history. This distinguishes missing identity, cache misses and missing history content without logging text, session identifiers or tool call IDs.

`deepseek.responses.replay_observed` records the observer's terminal state, cache store result, tool-reference count and reasoning byte count when the response ends or closes. It shares request IDs, the exact `identity_source` field, `identity_conflict_sources`, and an anonymous `scope_fingerprint` with missing-reasoning and cache-failure logs. Successful stores and missing-reasoning errors also log at most the last eight `tool_ref_fingerprints`. These digests include the scope, so identical calls in different scopes cannot be correlated; no reference digests are generated without a scope. Compare `stored`, `hit`, and reference digests across requests to distinguish missing identity, changed scopes, and misses within an existing scope. Read failures and early client closure do not drain the response.
