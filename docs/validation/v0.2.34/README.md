# 上游 v0.2.34 合并验证

将上游稳定版 `v0.2.34`（`73c6954c4`，与核对时的 `upstream/main` 一致）合入本站 `origin/dev`（`cb9a2ea49`）。共同基线为 `v0.2.33`（`efc24fdc0`）。上游新增 46 个提交，涉及 114 个文件，其中 64 个文件双方都改过。本次处理了 14 个文件的 23 处文本冲突。

## 合并后的行为

- **调度和错误码**：保留本站候选视图，合入图片能力和上游传输方式筛选。WS 找不到兼容账号时保留已有 HTTP 会话绑定。渠道明确禁止模型时返回 404，非限流原因的临时不可用不再误报 429。
- **对话协议**：Chat 转 Responses 时按账号类型处理 Lite 工具和并行参数，API Key 保留顶层工具，不注入 OAuth 专用的推理上下文。Messages 识别模型的 `[1m]` 后缀，转发测试按实际编码读取压缩请求体。保留本站已交付推理后不拼接第二个响应的行为。
- **账号测试与目录**：测试选择器保留已配置的图片模型和真实别名；透传筛选按允许的模型名处理，不改写目标。普通账号支持手动输入，多模态仍按模型列表和协议选择。生成的 Codex 目录缺少独立 `base_instructions` 时使用该模型的指令模板，保留 DeepSeek 专属工具和指令设置，按账号授权隔离元数据。
- **拒绝记录**：`invalid_prompt` 需有明确的安全策略措辞才归入安全拒绝。普通 OpenAI 安全拒绝仅留审计记录，历史误标记录也不进入封禁计数；保留本站 Cyber、Claude 策略。
- **运维**：支持按范围静默告警和显示邮件优先级，监控加载失败后可重试。用量导出沿用后台任务，离开页面中止创建请求时不显示失败提示。
- **数据库**：新增上游 `255_recreate_ops_alert_silences.sql`，沿用本站 `255_openai_oauth_shared_credentials.sql`。迁移按完整文件名记账。新装和已执行 319 的升级库均验证两个 255 共存、静默表和索引可用、重复运行后记录保留，未改写历史迁移。

## 本地验证

两版使用相同测试选项。Go 按包和顶层测试名计数，子测试失败另作对比。下表计入目录断言更新后的定向复测和本地 Redis 补测。

| 检查 | 合并前 | 合并后 |
| --- | --- | --- |
| Linux Go 全量单测 | 18,470 通过、22 失败、81 跳过 | 18,526 通过、相同 22 失败、81 跳过 |
| Windows Go 全量单测 | 18,451 通过、26 失败、82 跳过 | 18,507 通过、相同 26 失败、82 跳过 |
| PostgreSQL、Redis 集成专项 | 63 通过、2 个套件失败 | 65 通过、相同 2 个套件失败 |
| 前端 Vitest 全量 | 4,510 通过、8 失败 | 4,520 通过、相同 8 失败 |

- 上游新增或改名的 57 个单测均在两平台和 Linux `-race` 中通过，渠道限制用例随上游从 503 改为 404。Windows 专项 252 项、Linux 竞态专项 363 项均通过。
- 首轮全量运行在两平台各发现 3 条旧目录断言要求省略 `base_instructions`。改为校验本模型模板、DeepSeek 配置边界和未授权指令隔离，两个平台各复测 18 项，全通过。其他失败与基线一致，包括原生目录字段数量和 OpenCode Go、Command Code 的 Responses 测试二次映射。Windows 比 Linux 多出的既有失败为 3 个 `TestPgDumper` 用例和 `TestUsageExportDownloadLeaseCloseAndCancellation`。
- 上游 `TestOpsAlertSilences` 和本站 `TestMergeV0234AlertSilencesFreshUpgradeAndRestart` 通过。两版 `TestImageTerminalIsolation` 在提供本机 Redis 可执行文件后均通过。`TestAccountRepoSuite/TestSetSchedulable` 两版单独复跑均预期 1 次缓存发布、实际 0 次。`TestUsageLogRepoSuite` 的 `TestDashboardStatsWithRange_Fallback` 和 `TestDashboardStats_TodayTotalsAndPerformance` 两版均随套件失败，单独复跑通过。
- 前端 9 个相关测试文件共 139 项通过。全量既有失败分布在 `settings.authSourceDefaults.spec.ts`（3）、`AdminAccessKeysSettings.i18n.spec.ts`（4）、`UserPlatformQuotaModal.spec.ts`（1）。
- 前端类型检查、Lint、生产构建、Go 格式、依赖检查（Linux LF 源文件）、`go vet` 和内嵌资源测试通过。Linux 和 Windows amd64 内嵌构建均成功，分别在对应平台验证 `-version` 为 0.2.34，`-graceful-check` 返回 `sub2api-graceful-v1`。

## 复现命令

在 `frontend` 下运行（Node.js 24.11.1、pnpm 10.27.0）：

```bash
pnpm install --frozen-lockfile
pnpm run typecheck
pnpm run lint:check
pnpm exec vitest run --maxWorkers=3 --minWorkers=1 AccountTestModal.spec.ts UsageView.spec.ts UsageExportTasks.spec.ts UsageTable.spec.ts components/common/__tests__/Select.spec.ts emailSeverity.spec.ts
pnpm exec vitest run --maxWorkers=3 --minWorkers=1
pnpm run build
```

在 `backend` 下运行（Go 1.27.5）。集成专项使用本地容器，`TestImageTerminalIsolation` 需要 `redis-server` 在 PATH 中。内嵌构建需先完成前端构建。以下列出竞态专项中的主要场景：

```bash
export GOEXPERIMENT=greenteagc,jsonv2 GOMAXPROCS=4
go test -p 3 -tags=unit -count=1 -timeout=30m ./...
go test -count=1 -tags=unit -timeout=10m ./internal/service -run '^Test(DeepSeekCyber.*|DeepSeekCodexProfile.*|AutomaticGroupCatalogMetadataIsAuthorizedAndNativeFirst|BuildCodexModelsManifestIncludesBaseInstructions|NewConfiguredCodexModelDescriptorUsesProviderMetadataAndSafeFallback|CompleteAPIKeyCodexModelsManifestForClient.*)$'
go test -p 2 -race -count=1 -tags=unit -timeout=18m ./internal/service ./internal/handler ./internal/handler/admin ./internal/repository ./internal/pkg/apicompat ./internal/pkg/antigravity -run '^Test(FetchOpenAIAccountModels|AccountHandlerGetAvailableModels|OpenAIGatewayServiceForwardAsChatCompletions|OpenAISelectAccount|OpenAIWSIngressDial|OpenAI.*Transport|ResponsesLite|OpenAIMessagesStrips|Multimodal|DeepSeekResponses|OpsAlertEvaluator|UpstreamRefusals|DetectOpenAIUpstreamSafetyRefusal|MessagesEffortPolicyHTTP)'
CI=true GOMAXPROCS=4 go test -p 2 -tags=integration -count=1 -timeout=20m ./internal/repository ./internal/middleware ./internal/server/routes -run 'Test(MigrationsRunner|MergeV0234|MergeV0233|MergeV0231|MergeV0210HistoricalAudit|OpsAlertSilences|Multimodal|GroupRepoSuite|QuotaPreflight|AccountRepositorySetRateLimited|UsageBilling|UsageLogRepoSuite|ChannelReasoning|GroupReasoning|RateLimit|AuthRegisterRateLimit|RedisRateLimit|AccountRepoSuite|SchedulerCache|AsyncVideo|ImageTerminalIsolation|ImageTaskStore)'
go test -tags=integration -count=1 ./internal/repository -run '^TestImageTerminalIsolation$|^TestUsageLogRepoSuite$/^TestDashboardStats'
CI=true go test -p 2 -tags=integration -count=1 -timeout=5m ./internal/repository -run '^TestAccountRepoSuite$/^TestSetSchedulable$'
go vet -p 3 -tags=unit ./...
go mod verify
go mod tidy -diff
go test -tags=embed -count=1 ./internal/web
CGO_ENABLED=0 GOARCH=amd64 GOOS=linux go build -p 2 -tags=embed -trimpath -o /tmp/sub2api-v0234 ./cmd/server
CGO_ENABLED=0 GOARCH=amd64 GOOS=windows go build -p 2 -tags=embed -trimpath -o /tmp/sub2api-v0234.exe ./cmd/server
```
