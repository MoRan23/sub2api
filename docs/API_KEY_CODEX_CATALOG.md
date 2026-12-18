# API Key Codex 模型目录

OpenAI 分组未启用固定目录来源时，优先使用可用的 OAuth 目录及缓存。没有可用 OAuth 目录时，自动合并分组内可路由的 API Key 账号目录。已有固定来源配置继续按原配置执行。

## 元数据与授权

- `models[]` 中的完整模型描述保留原始字段，包括 `base_instructions`、`model_messages`、上下文长度、推理档位、`null` 和未知扩展字段。
- 上游只返回标准 `data[]` 时保留其扩展元数据；缺失的能力信息继续使用现有目录补全规则。上游已经提供提示词时，不再用本地 `model_messages` 覆盖它。
- 同名模型优先使用公开模型自身的描述，缺失时才继承明确映射的目标。继承时保留公开名称。
- 多个来源提供同名原生描述时，按账号 `priority` 升序、账号 ID 升序选择基础描述。实际可路由账号的上下文窗口及最大窗口分别取最小值，输入模态和推理档位分别取交集。某个字段未知时，该账号不参与该字段的合并。若显式路由只指定一个账号，则采用该账号的能力。
- DeepSeek Flash 系列（含版本号、Fast、Cyber 等变体）按实际映射目标判断。可路由账号均未声明输入模态时，Codex 目录默认返回 `["text", "image"]`；明确的纯文本或空列表不自动补图。账号的图片输入配置继续优先。
- 图片和音频的 MIME 类型会归一为 `image` 和 `audio`。已声明支持推理但未列出固定档位时，保留推理能力，档位列表为空，默认行为由上游决定。上游明确指定的有效默认值优先于本地模板。
- 标记为 `embedding` 或 `decision` 的模型保留在普通模型列表和账号同步结果中，Codex 选择器与糖果测试会排除它们。
- 每个来源先按自身账号与分组的授权、路由规则投影，再参与合并。其他账号的授权不会使该来源被禁止的模型元数据进入结果。
- 客户端目录仍统一使用 `visibility: list`、`shell_type: unified_exec`，并保留已有音频能力判断和显式 Cyber 目录覆盖规则。

完整元数据保存在目录缓存中，账号 `Extra` 按字段保存已知能力。原生 HTTP Responses 转发至第三方 OpenAI API Key 账号时，保留客户端指定的 `minimal` 和 `none`，即使能力未知。仅在确认模型不支持推理时清理兼容占位 `none`。管理员配置的档位映射和上限继续优先。

## 缓存与刷新

API Key 发现阶段最多并发 4 个来源，使用有界超时；源刷新同样共享 4 个网络槽位。失败来源不阻止成功来源进入目录，后续轮次从轮换位置继续刷新。

聚合目录缓存有效期为 15 秒，最多 128 项、64 MiB；原始来源复用现有 60 秒新鲜缓存与 5 分钟旧缓存窗口。缓存按分组、授权投影、客户端版本、操作系统和目录修订隔离。热缓存及条件请求复用序列化结果，不重复解析长提示词或逐账号查询数据库。

管理端“同步上游支持的模型”会同时刷新 API Key 原始 Codex 目录并使聚合目录失效。原始目录刷新失败时保留有效旧缓存，并返回警告，不撤销已成功的模型同步。

## 分组申请

申请策略列表排除已软删除的分组。页面刷新后会移除失效选择并清理待上传附件状态；历史申请、邮件和协议附件仍可读取。

## English

For DeepSeek Flash targets, including versioned, Fast and Cyber variants, the Codex catalog defaults to `["text", "image"]` only when no routable account declares input modalities. Explicit text-only or empty lists do not gain image support unless the account administrator enables it.

OpenAI groups without pinned catalog sources prefer a usable OAuth catalog, including its valid cache. If none is available, the gateway merges all routable API Key catalogs in the group. Pinned-source behavior is unchanged.

Complete upstream model descriptors retain prompts, reasoning settings, context limits, null values, and extension fields. Native public descriptors take precedence over mapped targets. Sources are authorized individually. Account priority and ID select the base description. Routable accounts contribute the smallest declared context limits and the intersection of declared modalities and effort levels. Unknown fields are skipped independently. Routing exclusively to one account preserves its capabilities.

Image and audio MIME types map to Codex input types. Reasoning without fixed efforts leaves the list empty and the default up to the provider. Embedding and decision models remain in the standard list and account sync, and are omitted from Codex and Candy selectors. Native HTTP Responses to third-party OpenAI API keys preserve explicit `minimal` and `none` unless administrator policies apply or `none` is a compatibility placeholder for a known non-reasoning model.

The existing client projection rules still apply: list visibility, unified-exec shell, audio capability handling, and explicit Cyber overrides. Raw catalog metadata is cached separately from the account capability summary. It does not replace server defaults or explicit client instructions.

Discovery and network refresh each use four workers/slots with bounded timeouts. The aggregate cache is limited to 128 entries and 64 MiB with a 15-second TTL. Existing source-cache freshness and stale windows remain in effect. Warm requests reuse serialized representations without reparsing long prompts or reloading individual accounts. Manual upstream-model synchronization refreshes the raw catalog and invalidates aggregate results.

Deleted groups are excluded from application policies and stale UI selections. Historical applications, mail, and agreement attachments remain available.

## 验证 / Verification

- 使用实际 Silkcompute 目录逐字段比较 7 个授权模型，核对长提示词、Kimi 1,048,576 上下文、推理档位和 `null`。
- 覆盖多来源合并、冲突优先级、公开名称、授权隔离、OAuth 成功/失败回退、条件请求与缓存隔离。
- 覆盖刷新并发上限、取消、失败旧缓存、版本隔离、手动同步以及慢来源后的轮换刷新。
- 使用隔离 PostgreSQL / Redis 验证软删除后的策略过滤及历史记录、邮件和附件保留。
- 前端覆盖失效选择清理，并执行类型检查、定向 lint 和生产构建。

2026-12-05 本地验证：上述 Go 定向回归及 race 通过，前端 21 项测试、类型检查、定向 lint、前后端构建通过；隔离 PostgreSQL / Redis 集成测试通过。远端 CI 已关闭。

### 性能记录 / Performance

使用 Go 1.27.4、Windows/amd64、Ryzen 7 9700X，在同一台机器交错运行基线 `99605ab3c` 与当前版本各 5 轮。下表为中位数；四项分配次数均未增加。

| 场景 | 基线 ns/op | 当前 ns/op | 变化 | 当前 allocs/op |
| --- | ---: | ---: | ---: | ---: |
| 原目录重建 | 2,595,095 | 2,600,348 | +0.20% | 91 |
| 原目录缓存 304 | 30,896 | 31,134 | +0.77% | 40 |
| 7 个模型，各 20 KiB 提示词重建 | 1,490,300 | 1,501,447 | +0.75% | 425 |
| 2000 账号、7 个长提示词模型缓存 304 | 31,889 | 31,147 | -2.33% | 49 |

新增自动 API Key 入口的 7 来源热缓存，3 轮中位数为 12,219 ns/op、18,280 B/op、80 allocs/op；测试断言无新增 HTTP 请求或账号 `GetByID` 查询。首轮独立测量出现的整体耗时波动未在交错测量中复现。

复测命令（在 `backend` 目录运行）：

```sh
go test -tags=unit ./internal/service -run '^$' -bench 'BenchmarkGroupCatalogRepresentationComparison|BenchmarkOpenAIGroupModelsMetadata|BenchmarkOpenAIGroupAPIKeyCatalogHotEntry' -benchmem -count=5
```
