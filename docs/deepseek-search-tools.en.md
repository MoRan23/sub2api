# DeepSeek Cyber and search tools

[中文](deepseek-search-tools.md)

## Model catalog opt-in

Enable **DeepSeek Cyber model catalog override** in a group’s editor to return the custom JSON for that group’s `deepseek-flash-cyber`. The `deepseek_cyber_catalog_override` field defaults to `false`; disabled groups keep the existing catalog behavior.

Create the group and bind an account supporting the model before enabling it. Eligibility uses group membership and existing model support/mapping rules for DeepSeek, OpenAI-compatible accounts and Composite groups. Temporary rate limits, account health and scheduling status do not determine configuration eligibility. Catalog responses still apply the existing authorization and routable-model filters. Duplicating a group copies this setting together with its account membership.

The sole resource is [`deepseek_flash_cyber_catalog.json`](../backend/internal/service/deepseek_flash_cyber_catalog.json), taken from the user’s final attachment `b8658c64-5d71-499e-9995-e31e1d700124/已粘贴的文本.txt`. Its display name is `Deepseek-Flash-Cyber`. Capability fields, `null` values, reasoning levels, context limits, `model_messages` and `base_instructions` are retained. The resource is validated and cached at startup.

A public model’s own catalog entry takes precedence. An explicit mapping target supplies capabilities only when the public model has no entry, while retaining the public model name. This changes the client catalog only: server-side default prompts and explicit client instructions remain unchanged.

## Built-in model search

For raw reasoning history repair, tool ordering and Redis isolation, see [Native DeepSeek Responses compatibility](deepseek-responses.en.md).

Clients can keep their standard search declarations.

| Client path | Sub2API behavior |
| --- | --- |
| Responses with `deepseek-flash` or `deepseek-flash-cyber` | Convert standard `web_search` to `deepseek_web_search`, add `deepseek_read_url`, and deduplicate native declarations |
| Responses with `deepseek-v4-pro` | Retain standard `web_search` supported by the upstream |
| Anthropic Messages | Retain `web_search_20250305`, `web_search_20260209` and parameters such as `max_uses` |
| Existing native tools | Retain `deepseek_web_search` and `deepseek_read_url` |

Flash native tools can use the existing client-tool adapter alongside `custom`, `namespace` and `tool_search`, including history, `tool_choice` and restored tool names. `tool_choice: "none"` remains disabled. Forced choices that cannot preserve their meaning return a parameter error. Explicit `external_web_access: false` is rejected instead of silently enabling internet access. Unsupported Flash options such as indexed search, domain filters and geolocation are rejected; query-level filtering is available through standalone Alpha Search below.

Search results, citations, signatures and subsequent history remain in their original protocol for streaming and non-streaming requests. Requests containing search tools or history are rejected before forwarding when a protocol conversion would lose information; configure matching client and upstream protocols. See the upstream [Responses compatibility guide](https://api-docs.deepseek.com/guides/responses_api/) and [Messages API](https://api-docs.deepseek.com/api/create-message/).

**Built-in model search and page reading incur model Token charges only, without standalone Search/Fetch per-operation fees.**

## Standalone Search and Fetch

Use a Sub2API Key bound to a DeepSeek group or a Composite group allowing DeepSeek:

```http
POST /v1/tools/search
Authorization: Bearer <SUB2_API_KEY>
Content-Type: application/json

{"query":"DeepSeek API","count":10,"need_content":false}
```

```http
POST /v1/tools/fetch
Authorization: Bearer <SUB2_API_KEY>
Content-Type: application/json

{"url":"https://api-docs.deepseek.com/"}
```

Neither endpoint requires `model`. Sub2API targets DeepSeek while retaining the original group for authorization, subscriptions, rates and billing. The upstream must be a capable DeepSeek API Key account. Existing proxy and Base URL validation apply; Base URLs with or without `/v1` work.

Requests and successful responses use the official raw JSON shapes, without a `code/data` envelope. Search returns an object containing `results`; Fetch returns an object containing `title` and `content`. Other upstream fields remain intact. Field definitions are in the official [Search API](https://api-docs.deepseek.com/api/search/) and [Fetch API](https://api-docs.deepseek.com/api/fetch/).

- Search/Fetch request bodies pass through unchanged, including new fields. The upstream validates parameter formats, values and lengths; its error status and body are returned unchanged.
- Fetch target URLs are parameters sent to DeepSeek; Sub2API does not fetch the target directly.
- Existing Key, user, subscription, group, request-limit, concurrency and quota checks apply. Parameter errors are not retried. Network failures, rate limits and server errors use bounded retries. Successful empty responses return immediately.

## Codex Alpha Search

The DeepSeek branch of `POST /v1/alpha/search` translates commands to the standalone endpoints. The existing OpenAI implementation is retained. Requests contain `model`, a session `id`, and `commands`:

```json
{
  "model": "deepseek-flash-cyber",
  "id": "client-session-id",
  "settings": {"external_web_access": true, "allowed_callers": ["direct"]},
  "commands": {
    "search_query": [{"q": "DeepSeek API", "domains": ["api-docs.deepseek.com"]}],
    "response_length": "short"
  }
}
```

Alpha commands are translated into DeepSeek Search/Fetch requests while preserving the complete original `settings` object, including `user_location`, `allowed_callers` and new fields, for the upstream to accept or reject. Root extensions and additional command fields are also forwarded. Command fields take precedence over common options, while `settings` always retains the original root object. Only locally consumed session, model, output-budget, command-container, line-number, find-pattern and click-index fields are removed; required fields become `query` or `url`. `count` defaults to 10 only when absent; explicit `0` and `null` are preserved. Known `search_context_size` and `commands.response_length` values control output length; unknown values use the default. Explicit `external_web_access: false`, `cached` or `indexed` still require switching to live instead of silently enabling internet access.

| Command | Execution |
| --- | --- |
| Each `search_query` | One Search, using `count: 10` only when absent |
| `open` URL or historical reference | Fetch and render a numbered text excerpt |
| `find` | Fetch and locate `pattern`; no match still counts as a successful Fetch |
| `click` | Resolve a historical page’s numbered link, then Fetch |

Responses contain `output` and `results`, with unique references, titles, URLs and snippets. Page text includes line numbers and numbered links. The complete batch, including references, is validated before execution. Each batch permits up to 16 operations and 4 concurrent operations, also subject to user and account concurrency limits. Partial failure retains successful results and never replays the entire batch.

Query-level `domains` become `site:`/`-site:` expressions; multiple included domains use `OR`. `recency` becomes a UTC `after:` date. Queries are not truncated or checked against provider length limits, and input URL parameter rules are left to DeepSeek. Command structure, domain expressions, date ranges and references required by the conversion remain validated. Unimplemented commands such as images, screenshots, weather and finance return an explicit error.

Redis references are isolated by user, Key, group and session `id`. They expire after 30 minutes, with atomic limits of 256 references per session and 256 numbered links per page. Only URLs, titles and link mappings are cached, not page bodies. Every `open/find/click` performs Fetch again. Expired or out-of-scope references return an error; a direct URL can be used instead.

Merge the following into Codex `config.toml`, adjusting the domain and authentication environment variable:

```toml
model_provider = "sub2"
model = "deepseek-flash-cyber"
web_search = "live"

[model_providers.sub2]
name = "Sub2API"
base_url = "https://your-sub2.example/v1"
wire_api = "responses"
env_key = "SUB2_API_KEY"
requires_openai_auth = false
supports_standalone_web_search = true

[features]
standalone_web_search = true

[analytics]
enabled = false

[otel]
exporter = "none"
metrics_exporter = "none"
trace_exporter = "none"
```

`supports_standalone_web_search` belongs to the provider; `web_search` is top-level. Analytics and all three OTEL exporters—logs, metrics and traces—are explicitly disabled, matching the existing [example configuration policy](codex-example-telemetry.md).

## Standalone pricing and usage records

DeepSeek and Composite groups can configure `deepseek_search_price_per_1k` and `deepseek_fetch_price_per_1k` separately, in **USD per 1,000 successful operations**.

- An unset price defaults to **$5 per 1,000**, with no currency conversion. Explicit `0` is free.
- A negative management API value clears the price. Omitted update fields retain their value. Prices have up to eight decimal places; non-finite values are rejected.
- Prices and the effective user/group multiplier are frozen at request start. Existing user-specific rate precedence applies; multipliers are not applied twice. Token peak/off-peak multipliers do not apply.

```text
Base cost = successful operations × operation price / 1000
User cost = base cost × effective user/group multiplier
Account statistics cost = base cost × account multiplier
```

At the default price and a `0.5×` user multiplier, one successful Search or Fetch costs **$0.0025**. A zero multiplier is free.

Only complete, valid HTTP 200 responses are billable. Nonempty Search `results` count once, regardless of result count. Nonempty Fetch `content` counts once. Errors, timeouts, truncated/invalid JSON and empty results are free. A completed success is settled even if the client then disconnects; no extra background draining is introduced for billing.

Each successful physical call records its actual account and receives an independent server-generated CallID for idempotent settlement. Client Request-ID values do not merge separate calls. Later Alpha failures do not reverse earlier successful operations. Debit, quota updates, idempotency evidence and usage insertion are atomic. Existing dual-wallet, finite/permanent subscription, Key/account quota and Simple-mode rules apply.

Public `deepseek_tool_usage` metadata contains `operation` (`search`/`fetch`), `count`, `price_per_1k` and `rate_multiplier`. CallID remains internal. `total_cost` is the base cost and `actual_cost` is the user cost; account statistics apply the account multiplier. Usage views and exports show operation, count, unit price and multiplier. Existing cost fields drive totals without double counting. Billing metadata does not store query text, page content or credentials.
