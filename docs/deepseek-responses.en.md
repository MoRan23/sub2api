# Native DeepSeek Responses compatibility

[中文](deepseek-responses.md)

Sub2API automatically repairs DeepSeek reasoning history when OpenAI API Key or DeepSeek API Key accounts forward native HTTP Responses requests. The actual upstream model must start with `deepseek-`, including `deepseek-flash-cyber`. Normal forwarding uses the mapped model; passthrough uses the wire model without mapping it again.

No additional switch is required, and client names or User-Agent values do not control eligibility. Codex, Claude Code and other Responses clients are supported. The account must still use a native Responses endpoint and protocol. Chat Completions and Anthropic bridges, WebSocket, OAuth and `/responses/compact` retain their existing behavior. The model catalog override is independent of this compatibility layer.

## Requests and responses

- Preserve complete reasoning objects, including `signature`, `encrypted_content`, extension fields and original DeepSeek item IDs.
- Normalize reasoning content of type `text` to `reasoning_text`, and missing or invalid `summary` to `[]`.
- Move matching tool results before intervening user/developer messages. Reorder contiguous, completely matched parallel tool batches only when their calls are known to belong to the same upstream response. Calls precede results, preserving the relative order within each set. Messages, reasoning and different response batches remain boundaries; duplicate or incomplete pairs are not regrouped.
- Accumulate streaming reasoning text and fill missing raw content when an item or response completes. If the upstream sends an added event and raw text fragments for a single reasoning item but omits its done event and terminal copy, restore the terminal item at its original output position and retain its history snapshot. Existing nonempty upstream content takes precedence. Ordinary text and tool argument deltas continue to stream immediately.
- Support JSON, SSE and upstream SSE aggregated into a nonstreaming response. Existing usage, errors, terminal events and disconnect handling are retained.

Only previously observed raw reasoning can restore missing history. Summaries do not substitute for raw reasoning, and no placeholder content is generated. `reasoning.effort: "none"` disables insertion of missing reasoning.

## Redis history cache

The cache uses the existing gateway Redis connection with a separate namespace. Its scope includes the user, API Key, original group, original thread/session execution identity, actual upstream model and upstream account. Existing Codex thread or generic session identifiers take precedence. When absent, the original request's `X-Claude-Code-Session-Id` or Claude session identifier in `metadata.user_id` is used. History is not reused across accounts or permission scopes. Requests without a reliable session identity receive only current-request and current-response repair.

Each tool reference expires after seven days, with a maximum of 256 references per scope. A response stores one complete reasoning snapshot of at most 64 KiB. Recovery snapshots are saved only when a single reasoning item unambiguously corresponds to the tool batch. Tool arguments, complete requests and credentials are not cached.

Response-local reasoning accumulation is limited to 2 MiB. A single JSON response or SSE frame exceeding 2 MiB also passes through for the existing response-size limits to handle. Exceeding a limit skips the affected recovery data without truncation. Missing, expired or unavailable cache data does not prevent forwarding; cache failure does not turn a successful upstream response into an error.

The cache supports history compatibility without changing authentication, billing, account selection or retries. No database migration or standalone adapter server is required.

An upstream HTTP 400 reporting missing `reasoning_text` logs whether an execution scope exists, cache lookup status and hit counts, and reasoning/tool item counts in the final outgoing history. This distinguishes missing identity, cache misses and missing history content without logging text, session identifiers or tool call IDs.

`deepseek.responses.replay_observed` records the observer's terminal state, cache store result, tool-reference count and reasoning byte count when the response ends or closes. It shares request IDs, an identity-source label and an anonymous `scope_fingerprint` with missing-reasoning and cache-failure logs, allowing requests to be correlated to distinguish changed scopes from missing cache writes. Read failures and early client closure do not drain the response.
