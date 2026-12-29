# DeepSeek 原生 Responses 兼容

[English](deepseek-responses.en.md)

在「账号管理」新建或编辑 OpenAI、DeepSeek 或多模态 API Key 账号时，可开启「DeepSeek 推理历史修复」。**默认关闭**，已有账号未设置时也关闭。通过管理 API 配置时，将账号的 `extra.deepseek_responses_history_repair` 设为布尔值 `true` 即可开启。

关闭后，网关不读写推理历史缓存，也不自动补回推理或重排历史。客户端主动提交的历史仍可转发。本轮 SSE 的正文和工具调用补发、纯推理未完成检测独立生效。

开启后，仅当实际发送给上游的是 HTTP Responses 且模型名以 `deepseek-` 开头时生效，包括 Messages 转 Responses。普通转发按映射后的模型名判断，透传按实际发送的名称判断。上游 Chat Completions、WebSocket、OAuth 和 `/responses/compact` 不适用。

## 开启后的请求与响应

- 保留完整 reasoning 对象，包括 `signature`、`encrypted_content` 和其他扩展字段；保留 DeepSeek 原始 item ID。
- 将 reasoning 内容中的 `text` 类型规范为 `reasoning_text`，将缺失或无效的 `summary` 规范为 `[]`。
- 匹配到工具调用后，将工具结果移到期间插入的 user/developer 消息前。对于已确认属于同一上游响应、连续且完整配对的并行工具批次，将调用放在结果之前，分别保持调用和结果原有顺序。不同响应、消息和 reasoning 边界不合并；重复或缺失配对不重排批次。
- 流式响应收集 reasoning 原文，在 item 或响应完成时补回缺失的原文。若上游已发送唯一 reasoning 项的 added 事件和原文分片，但省略该项的 done 事件及终态副本，按其原始输出位置补回终态并建立历史快照。上游已有非空原文优先；普通文本和工具参数增量照常转发。
- 支持 JSON、SSE，以及上游 SSE 转非流式返回。保留现有 usage、错误、终态和客户端断开处理。

只有已观察到的真实 reasoning 原文可以用于恢复后续历史。摘要不会替代原文，缺失时不会生成占位内容。`reasoning.effort: "none"` 不插入缺失的 reasoning。

## Redis 历史缓存

缓存复用网关 Redis，使用独立命名空间。作用域包含用户、API Key、原分组、原始线程或会话执行身份、实际模型和上游账号。每个独立会话或 agent 需要稳定、唯一的会话标识，按原始请求的以下顺序选择：

1. 现有 Codex 线程来源：`thread-id`、`x-codex-turn-metadata`、`x-codex-window-id` 请求头，以及 `client_metadata` 中的线程字段；随后检查正文 `thread_id`、`metadata.thread_id`。
2. 已支持的显式会话请求头，例如 `session-id`、`session_id`、`conversation_id`、`X-Session-Affinity`、`X-Session-Id`、`X-OpenCode-Session`、`X-Conversation-ID`。
3. `X-Claude-Code-Session-Id` 或 `metadata.user_id` 中已有支持的 Claude 会话格式。
4. 正文 `session_id`，依次检查顶层、`client_metadata`、`metadata`；随后以相同顺序检查 `conversation_id`。
5. `prompt_cache_key`，仅作最后兜底。

新增字段只接受非空字符串，不要求 UUID。普通用户、请求和消息 ID 不充当会话身份。字段位置只影响诊断来源，不参与缓存键；新增 session/conversation 字段复用 `session` 命名空间。身份选择只服务回放缓存，不修改请求头、正文身份、工具调用 ID 或既有出站身份规则，也不改变共享 OAuth/WebSocket 身份逻辑。

同类候选值冲突时按上述优先级选择并记录来源，不拒绝请求。旧来源仍胜出时原键不变；明确会话标识替代 `prompt_cache_key` 时使用新作用域，重新积累缓存，不双读或合并旧缓存。跨账号或跨权限范围不会复用历史；没有可靠身份时记录 `no_identity`，继续转发并只进行本次请求和响应修补。

每个工具引用保留 7 天，每个作用域最多 256 个引用。同一响应只保存一份完整 reasoning 快照，单份最多 64 KiB；只有单一 reasoning 项可明确对应工具批次时才保存恢复快照。缓存不保存工具参数、完整请求或凭据。

本次响应的 reasoning 累积上限为 2 MiB。单个 JSON 响应或 SSE 帧超过 2 MiB 时也直接透传，交由既有响应大小限制处理。超限时跳过相应恢复数据，不截断原文。缓存缺失、过期或不可用时继续正常转发；缓存失败不会把成功的上游响应改为错误。

缓存只为兼容后续历史，不改变鉴权、计费、账号选择或重试。无需新增数据库迁移或启动独立 adapter 服务。

上游返回缺少 `reasoning_text` 的 HTTP 400 时，日志记录会话作用域是否存在、缓存查询状态及命中数量，以及最终发送历史中的推理项和工具项数量，用于区分身份缺失、缓存未命中与历史内容缺失。诊断不记录正文、会话标识或工具调用 ID。

`deepseek.responses.replay_observed` 在响应结束或关闭时记录观察器终态、缓存保存结果、工具引用数和推理字节数。它与缺推理错误、缓存失败日志共享请求 ID、具体字段 `identity_source`、同类冲突来源 `identity_conflict_sources` 和匿名 `scope_fingerprint`。成功保存和缺推理错误还记录末尾至多 8 个 `tool_ref_fingerprints`，摘要包含作用域，相同调用在不同作用域下不能关联；没有作用域时不生成引用摘要。可对照前后请求的 `stored`、`hit` 和引用摘要，区分身份缺失、作用域变化与已有身份下的缓存未命中。读取错误或客户端提前关闭时不额外读取响应。
