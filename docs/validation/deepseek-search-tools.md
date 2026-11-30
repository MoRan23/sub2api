# DeepSeek 搜索接入验证记录 / Validation record

日期：2026-12-01（Asia/Shanghai）。开发基线：`2275a47d9`；分支：`codex/deepseek-search-tools`。

范围包括 Cyber 完整模型目录、默认关闭的分组目录覆盖开关、Flash/Cyber 原生搜索适配、独立 Search/Fetch、Codex Alpha Search、独立按次计费及管理/使用记录界面。接入说明见[中文](../deepseek-search-tools.md)和[English](../deepseek-search-tools.en.md)。

## 验证环境与结果

- 后端：WSL Ubuntu-24.04，Go 1.27.4，`GOEXPERIMENT=greenteagc,jsonv2`。
- 数据库：testcontainers 隔离 PostgreSQL 18.1、Redis 8.4；`CI=true`，环境不可用时直接失败，不静默跳过。
- 前端：项目现有 pnpm 依赖，生产构建使用 `NODE_OPTIONS=--max-old-space-size=8192`。
- 转发使用本地 HTTP 测试服务和既有测试替身，没有调用真实模型或付费搜索。

| 范围 | 结果与覆盖 |
| --- | --- |
| 模型目录 | 通过；完整 JSON、null、提示词保留；DeepSeek/OpenAI/Composite；映射优先级；默认关闭、开启、关闭恢复和 ETag 隔离 |
| 模型内置工具 | 通过；Flash/Cyber 转换、Pro 和 Messages 标准声明保留、工具去重及 namespace 适配、原生历史/签名、流式/非流式、不可表达参数提前拒绝；内置工具不计独立调用费 |
| 独立接口 | 通过；无 model、Base URL 的 /v1 处理、API Key/代理、完整响应判定、空结果、错误 JSON、读取中断、体积限制、网络/Cyber 不处罚 |
| Handler | 通过；原始响应字段保留、分组权限、默认价和倍率、Alpha 部分成功不重放、完成响应后断连仍记账、RPM 一次计数、固定费用预留、原 OpenAI Alpha 分支 |
| Alpha 与引用 | 通过；四类操作、16 项/4 并发、输入统一预校验、取消边界、四维隔离、30 分钟 TTL、256 引用/链接上限；真实 Redis Lua 并发测试通过，正文不进入缓存 |
| 计费 | 通过；默认/自定义/零价、零倍率、账号倍率一次、Simple 模式、冻结价格和快照、无 Token 定价依赖、成功调用单独记账 |
| PostgreSQL | 通过；并发重复结算、扣款及 usage 同事务、外键失败整体回滚、双钱包、Key/账号/平台额度、周期/有限/永久订阅、Grok 原子计费回归 |
| 分组配置 | 通过；单价和开关存取、并发部分更新、旧快照保护、鉴权精简读取、迁移 310/312 重放、启用资格及复制 |
| 异步与 race | 通过；Alpha/引用缓存、物理调用、固定费用预留、有限/永久总额度并发、准入额度批次快照脱离原请求并复制、强制记账队列与 Grok 回归 |
| 导出 | 通过；共享用量页和用户页展示、CSV/XLSX 独立工具元数据；原 XLSX 38 列保持顺序，末尾追加 4 列 |
| 编译与前端 | Linux 后端编译通过；前端相关测试、16 项分组表单、3 项翻译键完整性、类型检查、生产构建及定向 ESLint 通过 |

## 关键复现命令

以下 Go 命令在 `backend/` 下执行，使用上述工具链与 `CI=true`。全部为本地测试，未读取生产数据库。

```bash
export GOEXPERIMENT=greenteagc,jsonv2
export GOTOOLCHAIN=local
export CI=true

go test -p 1 -tags unit \
  ./internal/service ./internal/repository ./internal/handler ./internal/handler/dto \
  ./internal/server ./internal/server/routes ./internal/server/middleware \
  -run 'Test.*(DeepSeek|Deepseek|AlphaSearch|ReserveFixedCharge|UsageExportXLSX|UsageExportRowPreserves|UsageExportPrecision|APIContracts|UsageBillingGroupSnapshot|APIKeyAuthSnapshot|OpenAIGroupCatalog|UserCatalogCyber|BuildCodexModelsManifestForGroup|GroupModelAllowlist|Composite)' \
  -count=1 -timeout 10m

go test -race -p 1 -tags unit ./internal/service ./internal/handler \
  -run 'TestReserveFixedCharge|TestDeepSeekToolBilling|TestDeepSeekToolQueue|TestGrokSafetyFrozen' \
  -count=1 -timeout 10m

go test -race ./internal/service ./internal/repository -run TestDeepSeekAlpha -count=1

go test -race ./internal/service \
  -run 'TestValidateDeepSeekToolRequest|TestDeepSeekToolResponseBillable|TestForwardDeepSeekTool' -count=1

go test -p 1 -tags integration ./internal/repository \
  -run 'TestDeepSeekToolBilling|TestGrokSafetyBillingAtomicity|TestDeepSeekAlphaReferenceCacheRealRedis|TestGroupDeepSeekToolPricesConcurrentUpdates|TestMigration310DeepSeekToolPricesReapply|TestMigration312DeepSeekCyberCatalogOverrideReapply|TestAPIKeyRepoSuite/TestDeepSeekToolPricesAuthSelect' \
  -count=1 -timeout 15m

CGO_ENABLED=0 go build -p 1 -o /path/to/scratch/sub2api-deepseek-linux ./cmd/server
```

前端在 `frontend/` 执行 `NODE_OPTIONS=--max-old-space-size=8192 pnpm run build`；该脚本包含翻译键检查和 `vue-tsc -b`，不再重复类型检查。相关测试文件为 `GroupsView.openaiForcedTier.spec.ts`、`UsageTable.spec.ts` 和 `UsageView.spec.ts`，定向 ESLint 覆盖本次修改的 Vue、类型及翻译文件。

## 性能检查

- Cyber 资源在进程启动时校验及解析，目录热路径不解析长提示词；开关加入组目录缓存键，切换后不复用旧表示。
- 新的组成员资格查询仅用于管理员详情与启用校验，不加入普通模型请求或目录热路径。
- 1 MiB 无搜索请求的 `BenchmarkDeepSeekWebToolsNoSearch`：约 `257320 ns/op`、`0 B/op`、`0 allocs/op`。这是本次单项测量，不是跨机器对比。
- Alpha 有界并发和 Redis 原子容量限制已实测；异步账单只保留必要费用、账号和额度批次快照，不保留查询、网页正文或原请求 context。

## 观察与未执行项

- 前端构建仍有 browsers 数据过期、既有模块同时静态/动态导入及一个约 543 kB 产物超过 500 kB 的提示；构建成功。
- Windows 上一次额外扩大的导出测试选择命中未修改的 `usage_export_download_test.go:65` 文件关闭断言。该项未在旧基线复跑；本次修改的目录与 XLSX 定向测试通过，Linux 统一回归也通过。
- 没有部署、修改生产配置、调用真实模型/付费搜索或修改 Engine。17 份原有未跟踪排查文件保留。
- 未跑全仓库所有测试及完整 Docker 镜像构建；已运行本次受影响范围、隔离数据库/Redis、race、后端编译和前端生产构建。远端 CI 状态以推送后的最终交付说明为准。

## English summary

Targeted Go tests, protocol and handler regressions, race checks, isolated PostgreSQL/Redis tests, Linux backend compilation, frontend tests, locale completeness, type checking, production build and targeted lint passed. The group catalog override defaults off and has explicit eligibility, persistence, cache and toggle coverage. Tool billing is atomic per successful physical call, uses frozen effective pricing, and retains admission quota-lot snapshots across asynchronous settlement. Successful completed responses remain billable after client cancellation.

No production deployment, production configuration changes, real model/paid search calls, or Engine edits were performed. Existing untracked diagnostics were preserved. Full repository suites and a complete Docker image build were not run; the Windows download-lease assertion observed during an extra broad export test was not rechecked against the old baseline. Remote CI is reported separately after push.
