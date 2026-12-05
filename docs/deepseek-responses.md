# DeepSeek 原生 Responses 兼容

[English](deepseek-responses.en.md)

OpenAI API Key 和 DeepSeek API Key 账号通过原生 HTTP Responses 转发时，Sub2API 会自动修补 DeepSeek 的推理历史。启用条件是实际发送给上游的模型名称以 `deepseek-` 开头，包括 `deepseek-flash-cyber`。普通转发按模型映射后的名称判断；透传按实际发送的名称判断，不再次映射。

这项兼容不需要新开关，也不按客户端名称或 User-Agent 筛选；Codex、Claude Code 和其他 Responses 客户端均适用。账号仍需配置原生 Responses 端点及相应协议；Chat Completions、Anthropic 转换、WebSocket、OAuth 和 `/responses/compact` 保持已有行为。模型目录覆盖开关与这项兼容独立。

## 请求与响应

- 保留完整 reasoning 对象，包括 `signature`、`encrypted_content` 和其他扩展字段；保留 DeepSeek 原始 item ID。
- 将 reasoning 内容中的 `text` 类型规范为 `reasoning_text`，将缺失或无效的 `summary` 规范为 `[]`。
- 匹配到工具调用后，将工具结果移到期间插入的 user/developer 消息前。对于已确认属于同一上游响应、连续且完整配对的并行工具批次，将调用放在结果之前，分别保持调用和结果原有顺序。不同响应、消息和 reasoning 边界不合并；重复或缺失配对不重排批次。
- 流式响应收集 reasoning 原文，在 item 或响应完成时补回缺失的原文。若上游已发送唯一 reasoning 项的 added 事件和原文分片，但省略该项的 done 事件及终态副本，按其原始输出位置补回终态并建立历史快照。上游已有非空原文优先；普通文本和工具参数增量照常转发。
- 支持 JSON、SSE，以及上游 SSE 转非流式返回。保留现有 usage、错误、终态和客户端断开处理。

只有已观察到的真实 reasoning 原文可以用于恢复后续历史。摘要不会替代原文，缺失时不会生成占位内容。`reasoning.effort: "none"` 不插入缺失的 reasoning。

## Redis 历史缓存

缓存复用网关 Redis，使用独立命名空间。作用域包含用户、API Key、原分组、原始线程或会话执行身份、实际模型和上游账号。优先使用已有 Codex 线程或通用会话标识；缺失时读取原始请求中的 `X-Claude-Code-Session-Id`，或 `metadata.user_id` 中的 Claude 会话标识。跨账号或跨权限范围不会复用历史；没有可靠会话身份时只进行本次请求和响应修补。

每个工具引用保留 7 天，每个作用域最多 256 个引用。同一响应只保存一份完整 reasoning 快照，单份最多 64 KiB；只有单一 reasoning 项可明确对应工具批次时才保存恢复快照。缓存不保存工具参数、完整请求或凭据。

本次响应的 reasoning 累积上限为 2 MiB。单个 JSON 响应或 SSE 帧超过 2 MiB 时也直接透传，交由既有响应大小限制处理。超限时跳过相应恢复数据，不截断原文。缓存缺失、过期或不可用时继续正常转发；缓存失败不会把成功的上游响应改为错误。

缓存只为兼容后续历史，不改变鉴权、计费、账号选择或重试。无需新增数据库迁移或启动独立 adapter 服务。

上游返回缺少 `reasoning_text` 的 HTTP 400 时，日志记录会话作用域是否存在、缓存查询状态及命中数量，以及最终发送历史中的推理项和工具项数量，用于区分身份缺失、缓存未命中与历史内容缺失。诊断不记录正文、会话标识或工具调用 ID。

`deepseek.responses.replay_observed` 在响应结束或关闭时记录观察器终态、缓存保存结果、工具引用数和推理字节数。它与缺推理错误、缓存失败日志共享请求 ID、身份来源标签和匿名 `scope_fingerprint`，可对照前后请求判断会话作用域是否改变，以及此前是否完成缓存写入；读取错误或客户端提前关闭时不额外读取响应。
