# Daybreak 系统、分组与账号开关

在**系统设置 → 网关**中设置 Daybreak 总开关，默认开启。在 **OpenAI／Composite 分组的创建或编辑页**允许对应的 Blue／Red 档位，再到**账号管理 → Daybreak**开启账号档位。普通 OpenAI API Key 可在创建或编辑账号时直接开启，无需读取上游模型目录或检查能力声明。OAuth 账号需先完成授权并保存，再在编辑页读取真实上游能力并开启。新账号默认关闭；分组与账号的 Red 均依赖 Blue，关闭 Blue 会一起关闭 Red。

**升级后已有分组的 Blue／Red 均为关闭，需要管理员手动开启才能恢复自动补充。**新建和复制分组也默认关闭。账号偏好保留，不会随总开关或分组开关关闭而清空。

| 条件 | 出站行为 |
| --- | --- |
| 系统关闭 | 不自动补充，并删除 OpenAI 账号出站请求的 `access_programs.cyber`，包括客户端显式值 |
| 系统开启，分组或账号未允许所需档位 | 不自动补充，保留客户端原有字段 |
| 系统、分组、普通 API Key 账号均允许 | 仅在客户端未指定 `access_programs.cyber` 时按模型规则自动补充 |
| 系统、分组、OAuth 账号均允许，且真实目录支持 | 仅在客户端未指定 `access_programs.cyber` 时按模型规则自动补充 |

自动补充适用于普通 OpenAI OAuth 和普通 API Key。Codex-Engine 继续同协议透传，不启用账号 Daybreak 自动补充；Setup Token、PAT 和 Agent Identity 也不提供账号 Blue／Red 开关。所有 OpenAI 账号仍受系统关闭的清除策略约束，其他平台不受影响。清除时不添加 `standard`，上游仍可能采用自身默认行为。

## 按模型填写请求

Daybreak 根据每次请求或 WS 帧最初传入的模型名确定所需档位和 `cyber` 值；实际发给上游的模型仍按现有映射执行。系统总开关需开启，请求所属分组与所选账号需同时开启所需档位。普通 API Key 直接按以下模型规则补充，不依赖上游模型目录中的 `available_access_programs.cyber`；OAuth 还需当前凭据的真实目录声明实际出站模型支持已选定的 `cyber` 值。档位和请求值不是同一个概念：

| 原始入站模型 | 分组与账号均需开启 | 自动补充值 |
| --- | --- | --- |
| GPT-5.5、5.6 Sol、6 Sol、6 Luna、`gpt-daybreak-blue-latest` | Blue | `daybreak_blue` |
| GPT-6 Astra、6.1 Sol | Blue + Red | `daybreak_blue` |
| GPT-5.5 Cyber、5.6 Cyber、6 Cyber（`gpt-6-cyber`）、`gpt-daybreak-red-latest` | Blue + Red | `daybreak_red` |

例如原始入站模型为 Astra 时，满足相应条件后发送 `"access_programs":{"cyber":"daybreak_blue"}`。原始入站 `gpt-6-cyber` 即使映射到其他上游模型，仍按 Blue＋Red 选择 `daybreak_red`；普通 API Key 直接补充，OAuth 则校验映射后的实际出站模型是否支持 `daybreak_red`。未知别名即使映射为 `gpt-6-cyber`，也不会触发自动补充。未知型号不会按名称前缀推断，也不会自动改成 Daybreak alias。

相关说明见 [官方档位说明](https://help.openai.com/en/articles/20001258-openai-daybreak-trusted-access-for-cyber-overview)及 [Responses 参数文档](https://developers.openai.com/api/docs/guides/daybreak)。OAuth 的可用性以账号真实上游目录为准；普通 API Key 根据管理员配置发送字段，由其上游处理。

HTTP Responses、WS `response.create`，以及 Chat／Messages 转换后的 Responses 使用相同规则。独立压缩、计数和 WS 预热不会自动添加；正常 Responses 中的 `compaction_trigger` 不影响补充。系统开启时，客户端显式值（包括 `null` 或其他无效值）交由上游验证。

分组来自当前请求的可信授权信息，Composite 使用父分组配置，不从账号绑定的多个分组中挑选。没有明确请求分组时（例如管理员直接测试账号）不自动补充。

系统关闭的清除策略也覆盖独立压缩、计数、图片、搜索、Engine 直转、账号诊断和 WS 预热等入口。只删除请求级 `access_programs.cyber`，保留同对象中的其他字段；删除后为空则保留 `{}`。历史、工具参数、JSON Schema 及用户内容里的同名字段不变。multipart 图片只清理非文件的 `access_programs` JSON 表单字段，图片内容和其他参数保持不变。

## 能力与配置

- 管理员接口：`GET /api/v1/admin/accounts/:id/daybreak-capabilities`，返回检查时间、可启用档位、支持模型和原因。
- 系统设置通过现有管理员设置接口保存 `openai_daybreak_enabled`，缺失时默认 `true`。省略或传入 `null` 不覆盖原值。
- 分组通过现有分组接口保存 `openai_daybreak_blue_enabled`、`openai_daybreak_red_enabled`；新增迁移为已有分组写入 `false` 默认值。部分更新省略字段时保留原值，切换到其他平台时清零。
- 账号偏好保存在 `extra.openai_daybreak_blue_enabled`、`extra.openai_daybreak_red_enabled`，默认均为 `false`。
- OAuth 以真实模型目录为能力依据，静态目录、分组名及导入文件不能作为能力证明。查询失败或没有能力证据时禁止开启，始终允许关闭。
- OAuth 能力沿用账号目录缓存及单飞刷新，按凭据所有者、授权槽位和授权代际隔离。普通令牌刷新保留开关；重新授权后的请求重新检查能力。
- 普通 API Key 不进行 Daybreak 能力查询，可与上游地址、密钥或请求头覆盖等修改一起保存开关。上游目录只返回模型 ID 或省略能力字段时，仍按账号和分组开关执行已知模型规则。切换到 Codex-Engine 后停止账号自动补充。
- 共享 OAuth 凭据账号各自保存开关，能力来自实际凭据账号；不会互相继承开关。
- OAuth 辅助目录读取失败时，本次推理保持原请求，不因该失败改变账号健康状态。系统关闭、分组／账号未允许或客户端已经指定时不额外查询目录。
- 导出保留开关偏好。导入普通 API Key 时保留显式开关配置，缺失时默认关闭，并按 Red 依赖 Blue 的规则归一化。新导入 OAuth 账号默认关闭；导入内容要求开启时返回警告，需完成授权后在编辑页重新验证。更新已有账号且未修改开关时保留原偏好。

自动添加只发生在实际推理发送前，原始重试正文和预热正文保持未注入状态。重试或换号时仍用本次原始入站模型确定档位和值，再按新账号开关判断；OAuth 另按新账号映射后的实际出站模型检查能力。WS 后续轮按各自入站帧判断，不沿用上一轮模型。

归因与鹈鹕测试沿用专用诊断规则：普通 OAuth 和普通 API Key 按任务冻结的账号偏好及所选探针模型补充，独立于系统及分组开关；探针不经过业务模型映射。普通 API Key 直接补充，OAuth 仍需实际出站模型的真实能力支持。Engine 不获得此例外。详见[归因检测](model-attribution.md#daybreak-测试条件)。

系统设置在本进程保存成功后立即生效，其他实例最长约 60 秒刷新。读取失败时暂用最近有效值并短期重试，首次没有有效值时默认开启。每次物理请求或 WS 帧发送重新取值，不冻结到整条连接。HTTP 使用当前鉴权分组快照；长连接 WS 在需要自动补充的新一轮按可信分组 ID 读取配置，分组失效或读取失败时跳过补充，不阻断原请求。

## Codex 模型菜单

OpenAI 分组目录中，管理员通过账号精确模型映射（包括同名白名单）或分组精确白名单选定且可路由的 `gpt-daybreak-blue-latest`，会以 `visibility: list` 返回给 Codex，使其出现在模型菜单中。只通过上游目录发现或通配规则匹配到的隐藏模型保留原有可见性。这里沿用现有模型权限与路由过滤，Daybreak 档位开关仍用于控制请求字段的自动补充。

映射别名没有独立上游描述、需要借用 Blue 描述时也应用此规则；例如 `gpt-5.6-sol → gpt-daybreak-blue-latest` 已有上游原生 Sol 描述时，仍完整保留 Sol 自身描述及可见性。上游原始目录不会被改写。

For OpenAI group catalogs, an explicitly selected and routable Daybreak Blue model is listed in the Codex picker. Exact account mappings and group allowlists qualify; wildcard matches alone retain upstream visibility. Aliases that reuse a Blue descriptor follow the same rule, while native public-model descriptors keep their own fields and visibility. Daybreak switches continue to control request-field injection.

## 指纹观测

开启指纹观测后，展开具体请求的详情，可查看 **Daybreak 出站字段**：实际出站的 `access_programs.cyber`、字段来源及本次原因，包括系统关闭并已移除、系统关闭但无需移除、分组未允许、没有有效分组、账号开关关闭、Red 未开启、目录获取失败或能力不足。摘要也会显示字段值和来源。

观测覆盖 HTTP 请求及 WS 每个实际发送的推理帧；重试、换号和后续轮分别记录，不沿用上一轮结论。它证明发送了什么，不代表上游已接受或启用 Daybreak。WS 握手没有正文；旧记录显示未采集，不能回填历史注入情况。没有补充决策的传输路径只显示实际字段并标记来源未采集。

此项沿用指纹观测的内存保留、关闭清理和分页快照机制，不保存完整正文、模型回答或凭据。无效的对象／数组值只记录类型，标量值最多记录 128 个字符，且不会截断实际发送的请求。
