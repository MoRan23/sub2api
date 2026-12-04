# Codex 0.173.0 compatibility / 协议兼容说明

Baseline: Sub2API `71c71b823`. Source: the local `D:/Code/codex/codex` archive, with Rust workspace version **0.173.0**. The archive has no Git history; differences below describe gaps against the existing integration, not the release in which each field first appeared.

## 中文

### 身份与传输

内置 Codex UA / `version` 兜底及指纹兼容版本统一为 **0.173.0**。管理员手填、自动同步及内置版本的优先级不变。现有 installation、session、thread、turn、window、父子线程、Guardian、sandbox、analytics 及工具命名空间 metadata 已覆盖此源码的请求结构。

账号授权隔离、请求级标量缓存、独立 `prompt_cache_key`、重试冻结身份、metadata 预算，以及 HTTP / WS 的合法 W3C 追踪投影保持原规则。此更新不增加请求头重写层或逐请求正文解析。

账号页的三系统 UA 和重新生成 installation 的响应按当前生效版本展示，不再直接显示存储的旧版本；投影不改写账号的系统环境、安装 ID 或会话根。OAuth 换码、导入和刷新也在流程开始时统一版本，请求头与传输身份使用同一快照。版本设置读取失败时保留最近有效值并短暂缓存后重试，冷启动无有效值时才使用内置兜底；手动指定旧版本或成功清空配置仍按设置生效。

源码中的 `x-oai-attestation` 依赖外部 AttestationProvider，属于有来源、与账号及线程绑定的声明。本轮不生成该字段，也不直接跨账号转发客户端提供的值。

### 模型目录与提示词

完整离线目录和精简默认目录均为 14 条：12 条非 Daybreak 模型同步自 0.173.0，Daybreak Blue / Red 保留原有本地条目及专用模板。因此资源是“0.173 官方目录＋本地 Daybreak 定制”，并非未经修改的官方文件。目录加载不再额外追加两个 6.2 条目。

四份 6.1 / 6.2 独立描述符同步相应官方字段，并保留现有本地兼容扩展。部分官方源条目省略 `base_instructions`，但 Codex 的实际目录序列化会从 `model_messages.instructions_template` 生成该旧客户端字段；本项目继续提供一致的兼容输出，不增加逐请求模板解析。

- GPT-6.1 Sol 离线资源的上下文长度由 272,000 同步为 500,000。缺字段补齐路径原本已采用 500,000；上游显式小窗口、管理员覆盖及智能 Compact 使用的最终有效窗口规则保持不变。
- GPT-6.2 Sol 更新 `model_messages.multi_agent`，包含工具说明和消息到达通道从 `commentary` 改为 `analysis`。
- GPT-6.2 Astra 同步 `confirmation_policies.browser_use` 与 `computer_use`。
- GPT-6.2 Sol 的 `input_modalities` 保留本站既有 `audio` 扩展，避免同步官方 text/image 快照时丢失已支持的音频路径；真实上游显式能力和账号权限继续决定最终声明。
- 6.1 / 6.2 的主模板及 GPT-6 Astra / Sol / Luna 的主模板已与来源一致；同步子提示词不会替换客户端显式指令。

实时上游、管理员覆盖、公开模型自身描述、严格别名、明确模型映射及分组授权保持原有优先级。DeepSeek Cyber 分组开关及 Daybreak 显示规则保持不变。离线目录不是账号能力证据，不会据此开放 Cyber、音频、Ultrafast 或 Lite；既有协议投影仍决定最终声明。

完整目录保留未知字段、嵌套内容及显式 null。精简目录省略主模板；主模板仍由现有模型选择函数提供，其中 GPT-6.1 Sol / GPT-6.2 在包初始化时从对应 JSON 解析一次。Terra 独立 JSON 为参考资源，实际默认描述符来自目录，服务端主模板显式复用内容相同的 Astra 模板。

### 遥测覆盖与示例

OTLP exporter 仍为 **0.31.0**，analytics / metrics 传输及 v4 聚合快照不变。覆盖列表新增两组等待客户端数据的指标：

- `codex.multi_agent.spawned`、`codex.multi_agent.turn.lifecycle`、`codex.multi_agent.stop_accepted`。
- `codex.thread.tools.namespaces_total`、`codex.thread.tools.fragment_bytes`、`codex.tools.incremental_updates`、`codex.tools.spec_description_bytes`。

这些指标依赖真实子代理生命周期、工具目录渲染与增量更新事实，状态为 `awaiting_source`；不把 Responses 工具数量或网关重试转成上述指标。覆盖接口仅增加列表条目，不改变响应结构，不新增日志采集端点、数据库字段或配置开关。

所有 Codex 示例继续关闭 `[analytics].enabled` 和 OTEL 的 `exporter`、`metrics_exporter`、`trace_exporter`。已有客户端配置不会被自动修改。

## English

The built-in client identity and compatibility fallback is **0.173.0**, preserving manual/synchronized version precedence and existing authorization-scoped session, cache-key and tracing behavior. Canonical request metadata is already supported. Optional external attestation is not generated or forwarded across accounts.

Account OS-profile displays and installation-regeneration responses project the effective version without rewriting stored environments, installation IDs or session roots. OAuth exchange, import and refresh freeze the same version for request headers and transport identity. A settings-read failure retains the last good version with a short retry TTL; the built-in fallback applies when no cached value exists. Successful manual downgrades and cleared settings remain authoritative.

Both catalog resources contain 14 unique models: 12 non-Daybreak entries synchronized from the local 0.173 source and the two retained local Daybreak entries. Four standalone 6.1/6.2 descriptors are updated with existing compatibility extensions retained. GPT-6.1 Sol offline context becomes 500,000, while explicit upstream/admin context remains authoritative. GPT-6.2 Sol multi-agent instructions and GPT-6.2 Astra confirmation policies are refreshed. Main templates already matching the source remain unchanged. Legacy `base_instructions` stays consistent with the canonical template without per-request parsing.

Live metadata, administrator overrides, local aliases, visibility, DeepSeek Cyber opt-in and account capability policy remain authoritative. The existing GPT-6.2 Sol audio modality is retained as a documented local extension rather than removed by the official text/image snapshot. Account authorization and explicit live capabilities still control the final projection.

Two coverage families describe client-only multi-agent lifecycle and tool-rendering metrics as `awaiting_source`. No synthetic events or new ingestion endpoint are introduced. OTLP 0.31.0, current transports and v4 snapshots remain unchanged. Generated examples still disable analytics and all three OTEL exporters.

Verification uses local fixtures and isolated databases only. No Engine edit, production configuration change, live model/search request or deployment is included. See [validation](validation/codex-0.173.md).
