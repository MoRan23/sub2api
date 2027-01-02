# 上游 v0.2.35 合并验证

本站基线为 `origin/dev`（`c96524008`），上游稳定版 `v0.2.35` 与核对时的 `upstream/main` 均指向 `ec1dc6514`。共同祖先是 `v0.2.34`（`73c6954c4`）。上游新增 37 个提交，涉及 80 个文件，双方都改过其中 37 个文件。手动解决了 5 个文件的 7 处冲突。

## 合并后的行为

- **账号分组**：新增、编辑、批量和影子账号绑定均检查平台兼容性。保留本站混合调度、媒体账号校验、安装标识归属和 OAuth 分组原子发布。前端按所选账号的平台过滤分组，覆盖 DeepSeek、多模态和组合分组。
- **Responses 透传**：只对显式空数组的适用终帧，用已完成的输出项回填，沿用本站工具名、命名空间、图片状态和参数修复。已有正文的终帧保持原样；只有推理摘要时，客户端收到可见摘要和失败事件，不暴露推理密文，仍记录上游用量。
- **Messages 和缓存**：保留 DeepSeek 推理历史与时区处理，合入强制网页搜索和 Grok 的工具选择限制，并发等错误使用 Messages 格式。OpenAI、Azure 的 API Key 按目标和模型保留缓存选项；OAuth 继续校验 TTL。
- **批量生图**：按张取模型、渠道和分组价格，保留提交时的临时图片倍率。专项用例中，两张预估 0.90，改价且临时倍率结束后，一成一败仍按原快照结算 0.45，重复结算只产生一笔扣款。
- **监控与管理**：新增 24 小时可用率及排序记忆，区分实测 0% 和无样本，保留原有 7、15、30 天统计。用户最近使用排序、兑换码全量导出和搜索通配符处理同步上游。
- **Gemini**：合入 Flash 3.6/3.7/3.8 常规价格、长流保活和无内容末帧的结束原因处理。本次未增改数据库迁移、依赖锁文件或 CI 工作流。

## 本地验证

合并前后采用相同测试选项。Go 按包名和顶层测试名统计，另按子测试名核对失败项。合并后数据是全量运行与最后定向复测按用例名合并去重的结果。

| 检查 | 合并前 | 合并后 |
| --- | --- | --- |
| Linux Go 单测 | 18,526 通过、22 失败、81 跳过 | 18,563 通过、相同 22 失败、81 跳过 |
| Windows Go 单测 | 18,507 通过、26 失败、82 跳过 | 18,544 通过、相同 26 失败、82 跳过 |
| PostgreSQL、Redis 集成专项 | 73 通过、2 个套件失败 | 76 通过、相同 2 个套件失败 |
| 前端 Vitest 全量 | 4,520 通过、8 失败 | 4,527 通过、相同 8 失败 |

- 首轮发现 `TestAdminService_CreateAccountOAuthPublishesGroupsAtomically` 缺少新校验需要的分组仓库，已补齐两个 OpenAI 分组的测试数据并保留原断言。Windows 专项 306 项、Linux 竞态专项 361 项通过。补充纯推理回填测试后，两平台各复测 66 项通过（Linux 开启竞态检测）。上游新增或重命名的 37 个 Go 测试均有通过记录。
- `TestAccountRepoSuite/TestSetSchedulable` 在两版单独执行均预期 1 次缓存发布、实际 0 次。`TestUsageLogRepoSuite` 的 `TestDashboardStatsWithRange_Fallback` 和 `TestDashboardStats_TodayTotalsAndPerformance` 在两版随套件失败，单独选取这两项均通过。
- 前端 11 个相关测试文件的 120 项全部通过。全量既有失败分布在 `settings.authSourceDefaults.spec.ts`（3）、`AdminAccessKeysSettings.i18n.spec.ts`（4）、`UserPlatformQuotaModal.spec.ts`（1）。
- 前端类型检查、Lint、生产构建、Go 格式、依赖检查（Linux LF 源文件）、`go vet` 及 17 项内嵌资源测试通过。Linux 和 Windows amd64 内嵌构建成功，分别在对应平台验证 `-version` 为 0.2.35，`-graceful-check` 返回 `sub2api-graceful-v1`。

## 复现命令

在 `frontend` 下执行：

```bash
pnpm install --frozen-lockfile
pnpm run typecheck
pnpm run lint:check
pnpm exec vitest run --maxWorkers=3 --minWorkers=1 ChannelStatus ChannelMonitorView GroupSelector.spec.ts BulkEditAccountModal.spec.ts MonitorCard.quota.spec.ts
pnpm exec vitest run --maxWorkers=3 --minWorkers=1
pnpm run build
```

在 `backend` 下执行（Go 1.27.5）。集成专项需要本地容器及 PATH 中的 `redis-server`；内嵌测试和构建需要先完成前端构建。

```bash
export GOEXPERIMENT=greenteagc,jsonv2 GOMAXPROCS=4
go test -p 3 -tags=unit -count=1 -timeout=30m ./...
go test -p 2 -tags=unit -count=1 -timeout=15m ./internal/service ./internal/pkg/apicompat ./internal/handler -run '^Test(OpenAIStreamingPassthrough|ResponsesReasoning|DeepSeekResponses|ConfiguredMinOutputTokens|IsAccountPlatformCompatibleWithGroup|AdminService_.*GroupPlatformCompatibility|OpenAI.*PromptCacheOptions|.*ForcedWebSearch|.*BatchImage|.*ChannelMonitor.*|.*WebSearchEmulation|.*Messages.*Error|.*Messages.*WebSearch|.*Gemini.*(Pricing|FinalFrame))'
go test -p 2 -race -tags=unit -count=1 -timeout=18m ./internal/handler/admin ./internal/handler ./internal/pkg/websearch ./internal/pkg/xai ./internal/repository ./internal/securityaudit ./internal/service -run '^Test(RedeemExportIncludesEveryPage|BatchRefreshTierCoversEveryPage|ListAllPages|IsClaudeDesktopProbe|MessagesConcurrency|OpenAIMessagesProfitVetoAfterPing|OpenAIMessagesMissingDependencies|OpenAISlotTimeoutProtocol|OpenAIMessagesSuccessfulStream|TruncateBody|ParseQuotaHeaders|SearchFiltersEscapeLikeWildcards|FilterUsersByAttributesEscapesLikeWildcards|BuildEventWhereEscapesLikeWildcards|IsAccountPlatformCompatibleWithGroup|AdminService_.*GroupPlatformCompatibility|.*BatchImage|BuiltinGeminiCacheStorage|CacheStoragePrice|ResolveAccountStatsCost_Gemini|BillingService_Gemini3|GeminiMessagesCompatServiceForwardNative|GeminiForwardInteractions_NonStream|CollectGeminiSSEObserved|GeminiNonStreamingFinalFrame|OpenAIStreamingPassthrough|Forward.*Anthropic.*ForcedWebSearch|OpenAIGatewayService_Forward_PromptCacheOptions|WebSearchEmulation|DeepSeekResponses|ResponsesReasoning|ConfiguredMinOutputTokens|.*TemporaryRate|.*ChannelMonitor|.*GroupBillingRates|OpenAICodexHTTP|OpenAIHTTPProtocol|OpenAI.*HTTPOptions)'
go test -p 2 -race -tags=unit -count=1 -timeout=12m ./internal/service -run '^Test(AdminService_CreateAccountOAuthPublishesGroupsAtomically|DuplicateAccount|AdminService_.*GroupPlatformCompatibility|IsAccountPlatformCompatibleWithGroup|AdminService_BulkUpdateAccounts|AdminService_CreateAccount_|AdminService_UpdateAccount_)|^Test(OpenAIStreamingPassthrough|ResponsesReasoningOnlyPartialUsage|DeepSeekNativeResponses|CodexHTTPOptions)'
CI=true go test -p 2 -tags=integration -count=1 -timeout=25m ./internal/repository ./internal/middleware ./internal/server/routes -run '^Test(MigrationsRunner|MergeV0234|OpsAlertSilences|Multimodal|GroupRepoSuite|QuotaPreflight|AccountRepositorySetRateLimited|UsageBilling|UsageLogRepoSuite|ChannelReasoning|GroupReasoning|RateLimit|AuthRegisterRateLimit|RedisRateLimit|AccountRepoSuite|SchedulerCache|AsyncVideo|ImageTerminalIsolation|ImageTaskStore|ChannelMonitorListAvailability24h|UserRepoSuite|BatchImage|SearchFiltersEscapeLikeWildcards|FilterUsersByAttributesEscapesLikeWildcards)'
CI=true go test -tags=integration -count=1 ./internal/repository -run '^TestUsageLogRepoSuite$/^TestDashboardStats(WithRange_Fallback|_TodayTotalsAndPerformance)$'
CI=true go test -tags=integration -count=1 ./internal/repository -run '^TestAccountRepoSuite$/^TestSetSchedulable$'
go vet -p 2 -tags=unit ./...
go mod verify
go mod tidy -diff
go test -tags=embed -count=1 ./internal/web
CGO_ENABLED=0 GOARCH=amd64 GOOS=linux go build -p 2 -tags=embed -trimpath -o /tmp/sub2api-v0235 ./cmd/server
CGO_ENABLED=0 GOARCH=amd64 GOOS=windows go build -p 2 -tags=embed -trimpath -o /tmp/sub2api-v0235.exe ./cmd/server
```
