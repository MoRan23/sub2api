# Fast / Ultrafast 验证记录 / Verification record

基线 / Baseline: `6ffb77fad`. 验证日期 / Date: 2026-11-13.

## 环境 / Environment

- Go 1.27.3, `GOEXPERIMENT=greenteagc,jsonv2`.
- Windows amd64：定向 unit、race、后端编译与前端检查。
- WSL Ubuntu 24.04：Ent 完整生成、账户测试、隔离 PostgreSQL 18.1 / Redis 8.4 集成测试。数据库由 Testcontainers 创建和清理。
- Node 24.11.1、pnpm 10.27；未升级依赖。
- 仅模拟上游；未调用真实模型、修改 Engine 或生产配置、部署服务。

## 结果 / Results

| 范围 / Area | 结果 / Result |
| --- | --- |
| 分组 service、管理 handler、DTO | 定向测试通过；默认值、互斥、部分更新及复制 |
| 账户 service、repository | 新增定向 unit 全部通过；布尔校验、管理员设置保护、批量设置、共享凭据业务配置 |
| 请求策略、目录与指纹 | 定向测试和 race 通过；HTTP/WS、能力隔离、304、降级、超时、Guardian、全局策略、正文复用 |
| 计费 | 40 个顶级测试 / 217 个含子例 PASS；race 18 个顶级测试 / 56 个含子例 PASS |
| 隔离数据库 | 6 项通过；账户及分组并发互斥、旧快照保护、鉴权投影、迁移幂等 |
| 账户创建／编辑／批量前端 | 3 个文件、275 项测试通过 |
| 分组及设置辅助函数 | 分组目录 10 项、复制 14 项、Composite 1 项、辅助函数 3 项通过 |
| 指纹前端 | 64 项测试通过 |
| 静态检查和构建 | 前端类型检查、定向 ESLint、生产构建和最终后端编译通过；`git diff --check` 通过 |

数据库用例：

- `TestAccountRepoSuite/TestAccountFastSettingsAdminIntentAndStaleWriters`
- `TestAccountRepoSuite/TestAccountFastSettingsPatchRechecksConcurrentForceChange`
- `TestAPIKeyRepoSuite/TestUltrafastAuthSelectPreservesTrustedGroupPolicy`
- `TestGroupRepoSuite/TestUltrafastDefaultsPartialAndStaleUpdate`
- `TestGroupUltrafastConcurrentForceUpdates`
- `TestMigrationsRunner_IsIdempotent_AndSchemaIsUpToDate`

## 可复现命令 / Reproduction

在 `backend/`，设置上述 GOEXPERIMENT 后执行：

```sh
go test ./internal/service -run 'TestForcedServiceTier|TestApplyOpenAIFastPolicyToBody|TestWSResponseCreate|TestFetchCodexModelsManifestAPIKey|TestOpenAIGuardian|TestFingerprintServiceTierPolicy|TestFingerprintObservation' -bench '^BenchmarkOpenAIServiceTier' -benchmem -benchtime=200ms -count=1

go test -race ./internal/service -run 'TestForcedServiceTier|TestApplyOpenAIFastPolicyToBody|TestWSResponseCreate|TestFingerprintServiceTierPolicy|TestModelsBackgroundRefreshRejectsReboundAuthorization|TestModelsCapabilitiesAreIsolatedByOSAndAuthorization|TestFetchCodexModelsManifestAPIKeyConcurrentRequestsShareRefresh|TestFetchCodexModelsManifestAPIKeySharedRefreshSurvivesCallerCancellation|TestFetchCodexModelsManifestAPIKeyCacheKeyIsolatesRequestIdentity|TestFetchOpenAIAccountModelsOAuthCacheUsesOSAndAuthorization' -count=1

go test -tags unit ./internal/service -run 'Test(OpenAIFreeServiceTierPolicy|OpenAIRecordUsageFreeAcceleration|CodexEngineFreeUltrafast|EffectiveOpenAIFreeServiceTiers|OpenAIGatewayServiceRecordUsage_FreeOpenAIFast|UsageRecordSnapshot|UsageBilling|CodexEngineFrozenPricingLongContext|OpenAI.*LongContext)' -count=1 -v

go test -tags integration ./internal/repository -run 'TestAccountRepoSuite/TestAccountFastSettings|TestAPIKeyRepoSuite/TestUltrafast|TestGroupRepoSuite/TestUltrafast|TestGroupUltrafastConcurrentForceUpdates|TestMigrationsRunner_IsIdempotent_AndSchemaIsUpToDate' -count=1 -v

go build ./cmd/server
```

在 `frontend/` 执行相关 Vitest 文件、`pnpm run typecheck`、`pnpm run build`，并对变更的 Vue、TS 和测试文件运行 ESLint。

## 分配观测 / Allocation observations

最终实现本地单轮 microbenchmark，200ms/项：

| 场景 / Scenario | ns/op | B/op | allocs/op |
| --- | ---: | ---: | ---: |
| 不可变能力索引读取 / capability index lookup | 8.016 | 0 | 0 |
| 400 KiB 原始目录缓存命中 / cached catalog lookup | 521.6 | 392 | 6 |
| 2 MiB 请求已经使用目标档位 / unchanged body | 161.1 | 48 | 3 |

后两项同时断言不返回目录正文副本、未变化请求保持同一正文切片。以上是本机合成测试数据，未执行生产压测。

## 既有失败与检查边界 / Existing failures and scope

- `TestAccountConfigurationExplicitIntentIsScopedAndCopied` 的旧 UA 断言失败：期望 Ubuntu，实际保持 `old environment`。用 Go overlay 替换为 HEAD 原版 `account_configuration_intent.go` 后复现同一失败；本次未修改其测试、UA 逻辑或断言。新增账户测试单独重跑通过。
- Windows Ent 生成遇到文件映射占用后，恢复受影响生成文件，改用 WSL 完整生成成功；最终后端编译通过。
- 前端生产构建成功，仍输出 Browserslist 数据过旧、Node shell 调用弃用及既有大 chunk / 混合导入告警。
- 运行的是受影响范围测试，未执行全仓库测试。远端 Actions 未运行；本次无部署验证。

Existing UA assertion failure was reproduced against the original HEAD implementation and retained unchanged. Targeted new tests, race checks, isolated database tests, frontend checks and builds passed. Microbenchmarks are one local synthetic run; no production load test or deployment was performed.

## 强制 Ultrafast 回退 / Forced Ultrafast fallback (2026-11-15)

基线 / Baseline: `0a723eec5`.

- 账号或分组开启强制 Ultrafast 时，有效上游目录未声明最终映射模型支持 Ultrafast，则发送 `service_tier="priority"`。无需同时开启强制 Fast；两个强制开关继续互斥。
- 目录不可用、无效、过期或降级时仍保留客户端档位；不把查询失败作为不支持的证据。账号优先级、Guardian 和全局 Fast 策略继续生效。
- 指纹保留强制意图 `ultrafast`、能力结果 `unsupported` 及实际发送值 `priority`，不修改旧观测记录。回退后的费用按实际档位处理，对应免费开关为免费 Fast。
- 沿用现有能力缓存与定点修改；跨 HTTP 重试及 WS 回合按当前模型决策，原始正文不变。原本已经是 `priority` 的正文复用原切片，不增加模型请求或目录重复查询。

When account or group policy forces Ultrafast but a valid upstream catalog does not declare it for the final mapped model, the request now uses `priority`. Force Fast need not be enabled, and the force switches remain mutually exclusive. Unavailable, invalid, expired or degraded catalogs retain the client tier. Account precedence, Guardian and global Fast policy remain authoritative. Fingerprint records retain the Ultrafast intent, unsupported capability and actual priority tier; historical records are unchanged. Billing follows the effective tier, including the Free Fast option. Existing capability caching and immutable request ownership are reused.

验证范围 / Verification scope:

- OAuth 原生 Responses 的真实出站正文及结果档位。
- 普通 API Key、Engine、账号／分组优先级、历史冲突配置。
- HTTP／WS 不同初始档位、映射模型与后续回合、原文不变及缓存只查询一次。
- 目录不可用保留原值、全局过滤／拦截、Guardian、有效免费档位。
- 共用开关的中英文提示、互斥行为及 i18n 消息编译。

全部请求使用本地模拟上游，无数据库字段或持久化逻辑变更；本次不运行数据库迁移测试，不修改生产配置或部署。前端只修改两条翻译，验证相关消息编译、完整性、交互辅助测试及定向 ESLint。

All upstream requests are simulated locally. No schema or persistence behavior changed, so migration tests are outside this patch. Only the two translated hints change in the frontend; related message-compilation, integrity, toggle-helper tests and targeted ESLint cover them. No production configuration or deployment is involved.

结果 / Results：请求策略定向单测通过（5.355s），请求／WS／指纹／Guardian 竞态测试通过（9.410s），免费档位计费回归通过（5.802s），后端 `go build ./...` 通过。前端 3 个文件共 9 项测试及两份 locale 的定向 ESLint 通过。未运行远端 CI。

Targeted policy tests, request/WS/fingerprint/Guardian race tests, free-tier billing regression tests and the backend build passed. All nine tests across the three frontend files and targeted locale ESLint passed. Remote CI was not run.

```sh
# backend; Go 1.27.3
export GOEXPERIMENT=greenteagc,jsonv2
go test ./internal/service -run 'Test(ForcedServiceTier|FingerprintServiceTierPolicy|OpenAIGatewayService_.*Fast|OpenAIFast)' -count=1
go test -race ./internal/service -run 'Test(ForcedServiceTier|FingerprintServiceTierPolicy|ApplyOpenAIFastPolicyToBody|WSResponseCreate|OpenAIGuardian)' -count=1
go test -tags=unit ./internal/service -run 'Test(OpenAIFreeServiceTierPolicy|OpenAIRecordUsageFreeAcceleration|CodexEngineFreeUltrafast|EffectiveOpenAIFreeServiceTiers)' -count=1
go build ./...
```

```sh
# frontend
pnpm exec vitest run src/components/account/__tests__/openaiServiceTierSettings.spec.ts src/i18n/__tests__/openaiFastPolicyLocales.spec.ts src/i18n/__tests__/localeKeyCompleteness.spec.ts
pnpm exec eslint src/i18n/locales/zh/admin/overview.ts src/i18n/locales/en/admin/overview.ts
```

## 缓存能力与账号档位查看 / Cached capabilities and account tier viewer (2026-12-04)

基线 / Baseline: `ea62301eb`. Go 1.27.4，`GOEXPERIMENT=greenteagc,jsonv2`，WSL。

- 取消强制档位额外的 60 秒观察时间限制。stale 缓存立即提供原有能力，后台刷新成功后采用新能力；304 保留能力，502 失败继续使用仍在缓存中的能力。共享目录原有 5 分钟淘汰期限不变。
- 账号页新增只读模型档位弹窗及 `/api/v1/admin/accounts/:id/model-service-tiers`。验证真实原始目录与本地补齐正文分离、空声明、重复模型交集、无效与降级目录拒绝、错误脱敏及受限管理 Key 的权限和账号范围。
- 后端三个包的定向单测通过：service 2.219s、admin handler 0.050s、adminaccess 0.008s。缓存定向 race 通过（3.173s），`go build ./...` 通过。
- 前端 13 项相关测试、翻译键完整性、`vue-tsc -b`、生产构建和变更文件定向 ESLint 通过。构建仍有已有 Browserslist 数据及 chunk 大小提示。
- 未改数据库结构；仅使用模拟上游，未部署、未调用真实模型、未运行远端 CI。

Forced tiers now reuse stale cached declarations while refreshing in the background. Account tiers are read from the raw upstream catalog through a scoped, read-only endpoint. Targeted backend tests and race checks, backend compilation, 13 frontend tests, locale checks, type checking, production build and targeted lint passed. The existing five-minute shared-cache eviction policy is unchanged. No production calls or deployment were performed.

```sh
# backend
export GOEXPERIMENT=greenteagc,jsonv2
go test -tags unit ./internal/service ./internal/handler/admin ./internal/pkg/adminaccess -run '^(TestForcedServiceTier.*|TestFetchCodexModelsManifestAPIKey(SharedRefreshSurvivesCallerCancellation|ConcurrentRequestsShareRefresh|ServesStaleWhileRefreshing|RevalidatesStaleETag)|TestFetchCodexModelsManifestOAuth(StaleServesOldValueAndRefreshesInBackground|OverdueSynchronousRefreshAndFailure)|TestOpenAIFreeServiceTierPolicyIndependentFlags|TestOpenAIRecordUsageFreeAccelerationUsesBusinessAccount|TestParseAccountModelServiceTiers|TestAccountModelServiceTiersUsesRawCachedCatalog|TestAccountHandlerModelServiceTiers|TestScopedAdminModelServiceTiersChecksAccountScope|TestModelServiceTiersRequiresAccountReadGrant)$' -count=1
go test -race -tags unit ./internal/service -run '^(TestForcedServiceTierGroupRevalidatesStaleCatalog|TestForcedServiceTierHotCacheSharesIndexWithoutBody|TestForcedServiceTierColdQueriesShareRefreshAndBoundWait|TestAccountModelServiceTiersUsesRawCachedCatalog)$' -count=1
go build ./...

# frontend
pnpm exec vitest run src/components/admin/account/__tests__/AccountModelServiceTiersModal.spec.ts src/views/admin/__tests__/AccountsView.dailyFixedRoots.spec.ts
pnpm run build
```

## 强制 UF 优先选号 / Prefer UF-capable accounts (2026-12-04)

基线 / Baseline: `24d4aa1f8`。Go 1.27.4，Linux/amd64 (WSL)，AMD Ryzen 7 9700X，`GOEXPERIMENT=greenteagc,jsonv2`。

### 行为 / Behavior

- 高级、旧批量、旧优先级调度共用优先池：缓存明确支持最终模型 UF 的账号优先于普通账号及普通粘性绑定；账号强制 Fast、资格检查及不可迁移续链保持原规则。
- UF 满载后先尝试其余 UF；高级调度复用现有有界 overflow 探测，旧优先级最多尝试 64 个候选。完整负载扫描后不逐账号重扫整个池。普通池可用则回退，双方满载则返回 UF 等待计划。
- 容量回退保留原 UF 会话绑定，包含 WS handler 后续绑定路径。候选列表在两次选择间共享，最终健康、权限及数据库复核保持原逻辑。
- 能力快照共享真实目录索引；无请求正文或目录正文复制。凭据、OS、授权、端点、代理和请求头隔离。冷目录后台补齐限 4 并发、2 秒超时、30 秒退避；辅助目录错误不处罚账号。

Advanced and legacy scheduling prefer confirmed UF-capable accounts before ordinary sticky affinity, with capacity fallback and UF queue preference. Nonmovable response chains and Guardian affinity retain ownership. Cold catalog discovery is bounded and detached from request latency. Account eligibility and final checks remain authoritative.

### 验证 / Validation

- 调度、快照、档位策略、目录并发及原有调度回归：162 项顶层测试、312 项含子测试通过（2.520s）；相关 race 通过（3.711s），`go build ./...` 通过。包含真实 OAuth 目录到调度快照的本地 HTTP 集成、普通与 UF 粘性、映射、满载回退、原 UF 绑定保留、整池扫描次数及旧优先级 64 次探测上限。
- 前端仅两条提示文案变更：相关 Vitest 三个文件共 9 项及定向 ESLint 通过。
- 两个既有失败：`TestFetchCodexModelsManifestOAuth401OnlyCoolsSelectedAuthorization`、`TestFetchCodexModelsManifestOAuth401TokenRevokedOnlyDisablesSelectedAuthorization`，均提示 OAuth 状态仓库未配置；用 Go overlay 恢复三个被改动的生产文件并移除新增实现后，在基线 `24d4aa1f8` 复现相同断言失败。未修改这些用例，单列后其余回归通过。
- 未改数据库或生产配置，未调用真实模型、未部署；不运行全仓库测试。远端 CI 已由用户关闭，未启用或触发。

### 性能 / Performance

同一套 8 账号 fixture，基线与修改后交替运行三轮，每项 500 ms，`GOMAXPROCS=2`，下表为中位数。基线二进制使用 HEAD 的三个原始生产文件，新增生产文件用空 package overlay 移除；两版共用相同基准测试。仅模拟目录和并发服务，不含网络耗时。

| 场景 | 基线 ns/op | 修改后 ns/op | 基线 B/op / allocs | 修改后 B/op / allocs |
| --- | ---: | ---: | ---: | ---: |
| 普通分组，可用 | 15721 | 16148 | 14879 / 72 | 14879 / 72 |
| 强制 UF，有空位 | 15507 | 14078 | 14880 / 72 | 13992 / 50 |
| 普通分组，全忙 | 17343 | 16828 | 17272 / 95 | 17272 / 95 |
| 强制 UF，全忙 | 17126 | 29472 | 17272 / 95 | 22832 / 197 |
| 强制 UF，UF 忙、普通可用 | 15884 | 28345 | 14880 / 72 | 22208 / 184 |

普通分组无新增分配。满载 fixture 故意让负载快照显示空闲、实际抢槽失败，覆盖过时负载；新规则必须先检查 UF 池，而旧规则直接选普通账号，因此这两行增加实际容量检查，不能视为同等选号行为的提速对比。测试另外断言批量路径只执行 UF 初始负载查询、原有 fresh retry、普通池查询各一次，避免平方级重复扫描。

单账号热能力查询三轮中位数 269.2 ns/op，100 账号轮转 316.7 ns/op，均 0 B/op、0 allocs/op（短 API Key fixture）。三轮数据仅用于本地回归观测，不作统计显著性结论。

Ordinary requests retain the same allocation counts. Busy forced-UF requests perform additional capacity checks because selection semantics changed; the regression test prevents repeated full-pool scans. Cached capability lookups allocate no heap memory in the short-key fixture. These are local synthetic measurements, not production load tests.

```sh
# backend
export GOEXPERIMENT=greenteagc,jsonv2
go test ./internal/service -run '^Test(UltrafastScheduling|ServiceTierSnapshot|ForcedServiceTier|OpenAIAccountScheduler|OpenAIScheduler|OpenAIGatewayService_(SelectAccount|OpenAIAdvancedScheduler)|FetchCodexModelsManifest|Models.*Authorization)' -skip '^TestFetchCodexModelsManifestOAuth401(OnlyCoolsSelectedAuthorization|TokenRevokedOnlyDisablesSelectedAuthorization)$' -count=1
go test -race ./internal/service -run '^Test(UltrafastScheduling|ServiceTierSnapshot|ForcedServiceTier|FetchCodexModelsManifestAPIKeyConcurrentRequestsShareRefresh|FetchCodexModelsManifestAPIKeySharedRefreshSurvivesCallerCancellation|ModelsCapabilitiesAreIsolatedByOSAndAuthorization|ModelsBackgroundRefreshRejectsReboundAuthorization)' -count=1
go build ./...
GOMAXPROCS=2 go test ./internal/service -run '^$' -bench 'Benchmark(UltrafastSchedulingCachedCatalog|CachedOpenAIUltrafastCapability)$' -benchmem -benchtime=500ms -count=3

# frontend
pnpm exec vitest run src/components/account/__tests__/openaiServiceTierSettings.spec.ts src/i18n/__tests__/openaiFastPolicyLocales.spec.ts src/i18n/__tests__/localeKeyCompleteness.spec.ts
pnpm exec eslint src/i18n/locales/zh/admin/overview.ts src/i18n/locales/en/admin/overview.ts
```
