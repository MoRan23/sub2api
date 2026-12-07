# v0.2.28 Gateway 合并验证

本地基线：`908f72a6a`。上游：`aa5d53fe8`（v0.2.28）。原工作树基线在 Windows amd64 验证，最终合并回归在 WSL Ubuntu 24.04 / Linux amd64 验证。均使用 Go 1.27.4、`GOEXPERIMENT=greenteagc,jsonv2`、`GOMAXPROCS=2`；编译使用 `-p 1`、`-tags unit`，测试使用 `-count=1` 或测试二进制的等价参数 `-test.count=1`。

## 合并处理

- 保留原始入站会话身份与本地 `EffectiveOpenAIReasoningEffortForBody`、请求 reasoning finalizer。新增的已扫描字段入口保留 uint64、未知 continuation 和 `configuration_update` 优先级。
- DeepSeek HTTP Responses 的专用 replay 仍先于普通 OpenAI reasoning 清理判定；命中适配器时跳过普通清理，并在改写正文后刷新 `requestView`。实际路径覆盖 OpenAI API Key 普通转发/透传，以及 DeepSeek API Key 原生 Responses；DeepSeek 平台的透传开关本身不启用 OpenAI 透传分支。
- Codex zstd 压缩在策略、身份投影和插件处理后，仅改变发送给 HTTP transport 的克隆请求。调用方保留最终未压缩正文，供 service tier 计费、诊断和重试读取；不从初始 `requestView.ServiceTier` 回推计费档位。压缩 reader 同时保留不可变语义快照，physical-send 遥测仍读取最终 JSON 的 model/effort/tier/turn；`Read` 与 `GetBody` 保持返回 zstd 字节。已完成 finalizer 的正文直接借用既有快照，避免压缩前再次复制大正文。
- 已有 `Content-Encoding`（包括非标准大小写的 header map key）跳过 zstd；压缩请求的 `GetBody` 返回与编码头一致的可重放内容。zstd 账号开关仍默认关闭。上游压缩集成测试按本地 finalizer 处理后的未压缩正文校验精确字节，同时验证发送后语义快照未变。
- 新无状态 conversation 校验保留 DeepSeek 原生 HTTP 历史适配器的非空 `conversation.id` 对象；服务端 conversation 字符串、空 ID 及未启用适配器的请求仍被拒绝。`store=false` 和清除 `previous_response_id` 的新规则保留。
- 保留上游 SSE 终态只有 reasoning 时的空响应检测，以及本地已经发送文本或工具输出后禁止重放的条件。保留 JSON 正文误标 `text/event-stream` 时的 usage 提取。

## 新增交叉回归

`backend/internal/service/openai_merge028_regression_test.go` 覆盖：

- zstd 克隆隔离、原请求正文不被关闭/消费、连续重试、编码后的 `GetBody`。
- zstd 开启后的遥测保留 model/effort/service tier/turn，且观察过程不消耗实际发送正文。
- 已编码 gzip/zstd 的 canonical/lowercase header 跳过压缩。
- 普通转发及透传路径中，缺省或 flex 入站档位经强制 Ultrafast 后，经历字段拒绝重试仍压缩正确且按 Ultrafast 返回计费字段。
- DeepSeek reasoning 增量、文本/工具输出、空终态组合不触发重放。
- DeepSeek 本地 conversation 身份保留，以及未启用适配器、服务端 conversation 字符串、空 ID 的拒绝规则。
- 新字段提取接口对最大 uint64、非法 effort、缺失 continuation 状态及 configuration update 的兼容。

## 原工作树基线检查

在原工作树 `merge-upstream-v0-2-22/sub2api` 的 `908f72a6a` 上运行，未修改其跟踪文件：

- `TestFinalizeOpenAIOAuthWSWirePlanAPIKeyNoop` 失败，断言位于 `openai_ws_identity_finalizer_test.go:462`。
- `TestFinalizeOpenAIOAuthWSWirePlanTurnIdentityDisabledDoesNotClassifyMemory` 的 ordinary turn、compaction trigger、explicit compaction 三个子用例均失败，断言位于同文件第 496 行，实际正文包含新增 instructions。
- 旧报告中的两个 OAuth401 用例已经更名。当前 `TestFetchCodexModelsManifestOAuth401CoolsAccountWithoutChangingAuthorization` 与 `TestFetchCodexModelsManifestOAuth401TokenRevokedMarksAccountErrorWithoutChangingAuthorization` 均通过（0.102s）。

因此旧报告中的四组失败不能直接继承；当前基线仅重现上述两组 WS finalizer 失败。

## 最终合并回归

2026-12-07 11:54:17 UTC 完成的共享 `service-merged.test` 包含本报告的最终生产代码与测试。以 `-test.count=1 -test.timeout=5m -test.v` 运行选定范围，**202 个顶层测试、609 个子用例全部通过**。范围包括：

- 新增跨功能回归、上游 zstd 测试和本地 HTTP telemetry snapshot 测试。
- DeepSeek 原生 HTTP Responses 的 JSON/SSE 完整 reasoning 生命周期、工具调用恢复、客户端 reasoning 保留、会话身份优先级及跨会话隔离。
- 无状态 conversation 拒绝与 DeepSeek `conversation.id` 身份保留。
- SSE 空终态、reasoning-only 终态、已输出内容后不重放、JSON/SSE Content-Type 兼容。
- Raw Chat Completions、Responses/Anthropic fallback、MiniMax M4、已扫描 request view 与空 data URI 快速判定。

日志：`C:/Users/Admin/.fastctx/world/conversations/codex-96f289c9/scratch/forward-tests-final.log`。基线日志：同目录 `baseline-four.log`、`baseline-oauth401.log`。本组文件的 `git diff --check` 通过。
