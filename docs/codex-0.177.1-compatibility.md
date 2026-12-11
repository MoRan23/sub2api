# Codex 0.177.1 compatibility / 协议兼容说明

基线：Sub2API `a6c216d72`。来源：本地 `D:/Code/codex/codex`，Rust workspace 版本为 **0.177.1**；该目录没有 Git 历史。本说明记录当前源码核对结果，不推断各字段首次出现的版本。

## 响应裁剪与 WS 连接复用

HTTP 普通转发、HTTP 透传和统一 WS 握手保留客户端的 `x-codex-exclude`、`x-codex-exclude-stream-fields`。OpenAI Codex OAuth 类账号仅在实际 Responses 请求及 WS 握手中补缺省值：

- `x-codex-exclude: tools,usage.attribution`
- `x-codex-exclude-stream-fields: delta.sequence_number,reasoning.added.encrypted_content`

显式值（包括空值）优先，管理员请求头覆盖仍在最后执行。API Key 账号只透传显式值。旧 `/responses/compact` 不补默认值，走 `/responses` 的 v2 压缩适用。两个头控制响应形状，独立于指纹总开关；不改变安装、会话、线程或上游授权身份。

WS 兼容键记录两个最终请求头的存在状态和值，不同裁剪策略不会复用同一握手。裁剪中间事件中的 reasoning 密文不影响完成项的密文交付；流解析仍兼容没有 delta 序号的响应。

## HTTP 路由字段顺序

Codex 协议账号发往实际 ChatGPT HTTP Responses 端点的请求，在最终策略处理后、插件分发和压缩前，将已有顶层路由字段移至 `model → stream → service_tier` 顺序。其余字段保持相对顺序，所有值、嵌套对象、工具 schema 与历史内容保持原始字节。

已前置请求复用原字节；无需整包 JSON 解码或递归排序。重复路由键、无法安全识别的结构及已有 Content-Encoding 的正文保持原文。请求重放与 ContentLength 同步更新，每次重试再次经过相同边界。传输压缩仍只操作副本，计费继续使用最终未压缩语义正文。

本次不修改通用 JSON 编码器，不改变 API Key、DeepSeek reasoning 回放、Chat、旧 compact、token 计数或 WS 正文。

## 遥测字段

主回合和标题回合补 `codex_error_subreason: null`。本站没有对应客户端错误子类事实，不从 HTTP 403/429 推断子类。标题回合补 `explicit_client_interrupt_requested_at_ms: null`；现有单次采样模拟中，`between_sampling_overhead_ms` 为 0，阶段毫秒取整余数归入 `after_last_sampling_ms`，所有阶段之和等于总时长。

Guardian review 使用已有 `root_turn_id`，无值时为 null。模拟事件仍标记 `simulated`，不改变现有采集、发送开关、OTLP 0.31.0 或 analytics 传输，也不新增外部采集端点。

## 版本与目录

编译期客户端版本兜底和协议兼容标记更新至 **0.177.1**。管理员版本、自动同步版本和内置兜底的优先级不变；不会改写已保存账号身份或强制覆盖手动版本。

14 条目录中，12 条非 Daybreak 模型的主体字段及模板已核对。原始资源保持不变，继续保留两条本地 Daybreak 描述符和模板、GPT-6.2 Sol 音频声明、access programs、派生的 legacy base_instructions 及显式 null 兼容字段。实时上游完整元数据、未知字段、管理员覆盖与账号授权仍按既有规则投影。离线目录不作为账号能力证据。

本次不开放默认关闭的 connector 私有结果透传，不生成 attestation，不修改独立适配器。

本地测试与性能对比见 [验证记录](validation/codex-0.177.1.md)。
