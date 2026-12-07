# v0.2.28 协议与 WebSocket 合并验证

基线 `908f72a6a`，上游 `aa5d53fe8`。本地验证使用 Windows amd64、Go 1.27.4、`GOEXPERIMENT=greenteagc,jsonv2`、`GOMAXPROCS=2`、`-p 1`、`-tags unit`、`-count=1`。

## 合并结果

- API compatibility 保留本地 reasoning 联合类型、未知字段和工具 call ID；合入 Gemini PDF、搜索注释、图片 detail/audio 字段及搜索工具别名。搜索工具路径映射以转换后的工具为准，保留 `web_search_preview`/`google_search` 的位置与 `user_location`，避免新工具支持与旧索引映射互相冲突。
- OpenCode 新扫描入口仍按账号类型启用，只保存克隆后的会话字符串，不把大请求正文留在 Gin context。HTTP 字段拒绝重试保留本地惰性初始化，WS 保留会话期独立状态及原有重试预算。
- 合入 WS 窗口切换时清空旧回放历史、父响应无法解析时明确报错、裸 `previous_response_not_found` 结束当前 turn。只有历史完整且尚未下发输出时可以恢复；保留本地时区中立回放、turn lineage、规范身份投影、已下发输出后不重放及 service tier 计费快照。
- 新 frame 只继承窗口标识，完整握手 turn metadata 仅用于首轮，防止后续独立 turn 继承旧 turn ID。窗口边界发生时同时清空旧 response ID、历史预算和时区回放账本。
- HTTP bridge 的裸客户端 `window_id` 可以触发回放边界，但不能绕过本地规范 transition signals 推进出站窗口；规范 client rollover、compact 完成和断线重连仍通过冻结的服务器窗口身份处理。
- Gemini 模型目录保留分页查询参数和实际账号代理；调度继续使用本地轻量 CandidateSet，并在最终 hydration 复核分组。Images 合入 image/images 输入和 markup，继续保留本地延后兼容校验策略；2.6 系列按上游新规则直调，其他系列仍按明确模型表路由。
- 传输故障保持本地不惩罚账号的行为；代理故障仍进入代理熔断。已删除的旧 fingerprint mode 及 seed helper 不恢复。

## 本地检查

- `go test -p 1 -tags unit ./internal/pkg/apicompat -count=1`：通过，0.524s。
- service 协议大组（WS、WebSocket、工具续接、Images、Gemini 模型目录、OpenCode、传输错误、字段重试/扫描去重）：运行 89.639s；除下列已确认基线失败与随后修复的两处合并测试契约外均通过。
- `TestCodexDirectImages*`、`TestOpenAIWSHTTPBridgeDelegatedSessionCompactionDoesNotReplayOldWindowHistory`、`TestOpenAIWSMergedContextWindowLifecycle` 重验通过，0.230s。图片测试纳入 2.6 未列出快照的新直调行为；bridge 测试校验旧历史清理与本地规范窗口并存。
- handler 的 `TestOpenAIResponsesWebSocket_WaitsForUserSlotOnEveryTurn` 与 `TestOpenAIResponsesWebSocket_CurrentTurnReplayAfterContinuationIsNotRejected` 定向通过，0.859s。上游新增 fixture 补齐本地逐 turn 授权需要的有效 key、user ID、状态和静态认证 repo；未放宽生产授权规则。
- handler 全包通过，71.589s。后续 Engine × 组合池联动修复的最终 handler 复验由该变更负责人执行。
- WS 窗口交叉用例已加入统一 service race 运行；结果与调度 race 一起记录在 `raw/scheduling-billing-race.txt`。

## 保留的基线失败

`TestFinalizeOpenAIOAuthWSWirePlanAPIKeyNoop`、`TestFinalizeOpenAIOAuthWSWirePlanTurnIdentityDisabledDoesNotClassifyMemory` 的三项子用例在原工作树 `908f72a6a` 已复现失败。其生产文件与旧断言没有为合并改写；具体基线结果见 [gateway.md](gateway.md)。本报告不将这些既有失败记为通过。
