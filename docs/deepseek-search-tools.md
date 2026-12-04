# DeepSeek Cyber 与搜索工具接入

[English](deepseek-search-tools.en.md)

## 模型目录开关

在分组编辑页开启 **DeepSeek Cyber 模型目录覆盖**，才会为该组的 `deepseek-flash-cyber` 返回自定义模型 JSON。字段为 `deepseek_cyber_catalog_override`，默认 `false`；关闭时保留原有目录逻辑。

先创建分组并绑定支持该模型的账号，再开启开关。服务端按组成员的现有模型支持及映射规则验证资格，支持 DeepSeek、OpenAI 兼容账号及 Composite；不以临时限流、账号健康或调度状态判断配置资格。真正返回目录时仍执行原有授权和可路由模型筛选，不凭开关新增模型权限。复制分组时连同成员关系复制此设置。

唯一资源是 [`deepseek_flash_cyber_catalog.json`](../backend/internal/service/deepseek_flash_cyber_catalog.json)，来自用户最终指定的 `b8658c64-5d71-499e-9995-e31e1d700124/已粘贴的文本.txt`。显示名称为 `Deepseek-Flash-Cyber`，其余能力字段、`null`、推理档位、上下文长度、`model_messages` 和 `base_instructions` 保留。资源在启动时校验并缓存。

公开模型优先使用自身目录信息；没有自身信息时才继承明确映射目标的能力，并保留公开名称。该开关仅控制客户端目录，不修改服务端缺省提示词，也不覆盖客户端显式提示词。

## 模型内置搜索

原生 Responses 的推理历史修补、工具顺序恢复和 Redis 隔离规则见 [DeepSeek 原生 Responses 兼容](deepseek-responses.md)。

客户端可以继续使用标准搜索声明，无需统一改名为 DeepSeek 工具。

| 客户端路径 | Sub2API 处理 |
| --- | --- |
| Responses，`deepseek-flash` 或 `deepseek-flash-cyber` | 将标准 `web_search` 转为 `deepseek_web_search`，补充 `deepseek_read_url`，与已有原生声明去重 |
| Responses，`deepseek-v4-pro` | 保留上游支持的标准 `web_search` |
| Anthropic Messages | 保留 `web_search_20250305`、`web_search_20260209` 及 `max_uses` 等参数 |
| 已有原生声明 | 保留 `deepseek_web_search`、`deepseek_read_url` |

Flash 原生工具与客户端 `custom`、`namespace`、`tool_search` 混用时，复用客户端工具适配器，同步处理历史、`tool_choice` 和工具名还原。`tool_choice: "none"` 保留；无法保持含义的强制工具选择返回参数错误。`external_web_access: false` 不会被改成联网，需明确使用 live。Flash 原生转换不能表达的 indexed、域名过滤、地理位置等选项会被拒绝；可使用下述独立 Alpha Search 的查询级过滤。

搜索结果、引用、签名和后续历史按原协议保留，支持流式与非流式。携带搜索工具或搜索历史时，不能无损表示的跨协议转换在请求上游前拒绝，应配置匹配的上游协议。[DeepSeek Responses 兼容说明](https://api-docs.deepseek.com/zh-cn/guides/responses_api/)与 [Messages 定义](https://api-docs.deepseek.com/zh-cn/api/create-message/)提供上游协议详情。

**模型内置搜索及读取网页只计模型 Token 费用，不叠加独立 Search／Fetch 按次费用。**

## 独立 Search／Fetch

使用绑定 DeepSeek 分组或允许 DeepSeek 的 Composite 分组的 Sub2API Key，调用：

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

两接口均不要求 `model`。Sub2API 明确选择 DeepSeek 目标平台，并保留原分组授权、订阅、倍率和记账归属。上游账号须为支持该能力的 DeepSeek API Key 账号；沿用现有代理和 Base URL 校验，Base URL 带或不带 `/v1` 均可。

请求与成功响应采用官方原始 JSON，无额外 `code/data` 包装：Search 返回含 `results` 数组的对象，Fetch 返回含 `title`、`content` 的对象，其余上游字段保留。[Search API](https://api-docs.deepseek.com/zh-cn/api/search/)和 [Fetch API](https://api-docs.deepseek.com/zh-cn/api/fetch/)是字段定义来源。

- Search／Fetch 请求正文原文透传，包括新增字段；参数格式、取值和长度由上游校验，上游错误状态与正文原样返回。
- Fetch 的目标 URL 作为参数交给 DeepSeek，Sub2API 不直接抓取网页。
- 沿用 Key、用户、订阅、分组权限、请求限制、并发和额度校验。参数错误不重试；网络、限流和服务故障执行现有有界重试。成功空结果直接返回。

## Codex Alpha Search

现有 `POST /v1/alpha/search` 的 DeepSeek 分支将命令转为上述独立接口；OpenAI 分支保持原实现。请求包含 `model`、会话 `id` 和 `commands`：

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

Alpha 命令转换为 DeepSeek Search／Fetch 请求时，完整保留原始 `settings` 对象，包括 `user_location`、`allowed_callers` 和新增字段，由上游决定是否接受。根级扩展字段和各操作的附加字段也继续透传；同名选项以操作字段优先，`settings` 始终使用根级原对象。仅移除本地已消费的会话、模型、输出预算、命令容器及行号／查找文本／链接编号，必要字段转换为 `query` 或 `url`。`count` 仅缺省时补 10，显式 `0` 或 `null` 保留。已知的 `search_context_size` 和 `commands.response_length` 控制输出长度，未知值使用默认长度。显式 `external_web_access: false`、`cached` 或 `indexed` 仍会提示改用 live，不擅自联网。

| 命令 | 实际操作 |
| --- | --- |
| 每条 `search_query` | 一次 Search，未指定 `count` 时使用 10 |
| `open` URL 或历史引用 | Fetch，生成带行号的正文片段 |
| `find` | Fetch 后查找 `pattern`；未找到文本仍是成功 Fetch |
| `click` | 解析历史页面的链接编号，再 Fetch |

返回 `output` 文本和 `results`，包含唯一引用、标题、URL、摘要；页面输出含行号和编号链接。批次在执行前统一校验命令和引用，最多 16 项操作、4 项并发，同时受现有用户和账号并发限制。部分失败保留成功结果，不重放整个批次。

查询级 `domains` 转为 `site:`／`-site:`，多个包含域名以 `OR` 组合；`recency` 转为 UTC 日期 `after:`。查询不截断、不在平台限制上游查询长度，输入 URL 的上游参数规则也交给 DeepSeek 处理。转换所需的命令结构、域名表达式、日期范围和引用仍会校验；图片、截图、天气、金融等尚未接入的命令明确拒绝。

Redis 引用按用户、Key、分组和会话 `id` 隔离，保留 30 分钟，每会话最多 256 个引用、每页最多 256 个编号链接，原子控制数量。只缓存 URL、标题及链接映射，不缓存正文；`open/find/click` 每次实际调用 Fetch。过期或跨范围引用报错，可改用原始 URL。

将以下配置合并到 Codex `config.toml`；域名和认证环境变量按实际环境设置：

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

`supports_standalone_web_search` 位于 provider 配置；`web_search` 位于顶层。analytics 与 OTEL 日志、指标、追踪导出均显式关闭，与现有[示例配置约定](codex-example-telemetry.md)一致。

## 独立工具价格与账单

DeepSeek 和 Composite 分组可分别设置 `deepseek_search_price_per_1k`、`deepseek_fetch_price_per_1k`，单位均为 **USD／1,000 次成功操作**。

- 空值默认 **$5／1,000 次**，不做人民币换算；显式 `0` 免费。
- 管理 API 负数清空单价；更新省略字段保留原值。价格最多八位小数，拒绝非有限值。
- 单价与用户当次实际分组倍率在请求开始时冻结。用户专属倍率按现有优先级覆盖分组倍率，不重复相乘，不叠加 Token 峰谷倍率。

```text
基础费用 = 成功次数 × 对应单价 ÷ 1000
用户费用 = 基础费用 × 用户实际分组倍率
账号统计费用 = 基础费用 × 账号倍率
```

默认单价和 `0.5×` 用户倍率下，一次成功 Search 或 Fetch 扣 **$0.0025**；零倍率不扣费。

只对完整、有效的 HTTP 200 响应收费：Search 的 `results` 非空计一次，不按结果条数收费；Fetch 的 `content` 非空计一次。错误、超时、截断或无效 JSON、空结果不收费。已读取完整成功结果后客户端断开仍结算，不为计费新增后台排空。

每次成功的物理调用分别记录实际账号，并使用独立服务端 CallID 幂等结算；客户端 Request-ID 不合并不同调用。Alpha 后续操作失败不撤销此前成功账单。扣款、额度、幂等记录和使用记录在同一事务完成；沿用双钱包、有限／永久订阅、Key 与账号额度以及 Simple 模式的现有规则。

使用记录的 `deepseek_tool_usage` 对外包含 `operation`（`search`／`fetch`）、`count`、`price_per_1k`、`rate_multiplier`；CallID 仅内部使用。`total_cost` 是基础费用，`actual_cost` 是用户费用，账号统计按账号倍率计算。页面和导出显示工具类型、次数、单价及倍率，金额汇总仍使用原有费用字段，不重复累计。账单元数据不保存查询正文、网页内容或凭据。
