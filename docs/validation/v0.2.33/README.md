# 上游 v0.2.33 合并验证

将上游稳定版 `v0.2.33`（`efc24fdc0`）合入本站 `origin/dev`（`3e491c25b`）。共同基线为 `v0.2.32`（`998890b2d`）。上游新增 191 个提交，涉及 328 个文件，其中 174 个文件双方都改过。处理了 64 个文件的 144 处文本冲突，以及 2 个修改与删除冲突。

## 合并后的行为

- **流式响应**：合入首个语义输出超时、读流失败切换和工具调用修复。仅有心跳时可切换，已向客户端交付推理后不再拼接另一个响应。只有推理而无可交付内容的结束事件仍返回失败，保留用量。HTTP 首次输出超时的切换上限由 `gateway.openai_first_output_timeout_max_switches` 控制，默认 1，范围 1–3。
- **账号调度**：保留本站网络错误不冷却账号、OAuth 过期刷新、多模态按模型处理 429 的策略。已有较长冷却时，后续较短的兜底时间不会提前解除限制。
- **协议与模型**：合入 GPT-6.3、音频输入、推理详情和续接处理。保留本站模型别名、DeepSeek 推理回放、多模态同协议转发，以及 OpenCode Go 账号测试与探测的会话标识。
- **拒绝记录**：普通 OpenAI 和图片安全拒绝只留审计记录，不计入自动封禁次数、不发通知。保留 Cyber、Claude 的白名单、计数与通知策略。
- **搜索**：`/alpha/search` 的独立用户并发限制默认关闭（`gateway.alpha_search.max_concurrent_per_user: 0`），开启后默认等待 15 秒。原有全局并发限制仍生效。
- **计费**：保留多模态后付费、文本与图片及视频独立并发和倍率、分组临时倍率。合入支付金额精度和充值舍入修复，沿用本站钱包退款余额检查和现有充值倍率模块。
- **迁移**：保留上游 `254_allow_8k_image_usage.sql` 和本站已有的 317，新增 `319_preserve_8k_and_multimodal_image_usage.sql` 统一最终约束。新装与已执行 317 的升级环境均兼容标准 8K 和多模态自定义图片尺寸，重启后约束仍生效。未改写历史迁移。

## 本地验证

Go 按包和顶层测试名计数，另按完整子测试名比较失败项。两种系统的全量单测均无新增失败或跳过；专项检查与全量测试有重叠，不累加。

| 检查 | 合并前 | 合并后 |
| --- | --- | --- |
| Linux Go 全量单测 | 18,083 通过、87 失败、81 跳过 | 18,375 通过、86 失败、81 跳过 |
| Windows Go 全量单测 | 18,067 通过、88 失败、82 跳过 | 18,359 通过、87 失败、82 跳过 |
| PostgreSQL、Redis 集成专项 | 62 通过、2 个套件失败 | 63 通过、相同 2 个套件失败 |
| 前端 Vitest 全量 | 4,472 通过、8 失败 | 4,503 通过、相同 8 项失败 |

- Linux 基线补齐测试依赖的文档和前端文件后，按补跑结果统计。两平台的 `TestMessagesEffortPolicyHTTP` 均通过，测试按请求实际编码解压后检查。Windows 比 Linux 多出的既有失败为 `TestUsageExportDownloadLeaseCloseAndCancellation`。
- Linux `-race` 专项按包和测试名去重，复测后 464 项全部通过，覆盖相对基线新增的 296 个单测。移除了并行测试辅助函数中对 Gin 全局模式的重复写入。上游新增或改名的 285 个测试中，283 个按原名通过，另外两个按本站的网络错误和普通安全拒绝策略调整断言及名称后通过。
- 新增 `TestMergeV0233ImageUsageFreshUpgradeAndRestart` 通过。两版集成测试均在 `TestAccountRepoSuite/TestSetSchedulable` 的缓存发布次数断言，以及 `TestUsageLogRepoSuite` 的 `TestDashboardStatsWithRange_Fallback`、`TestDashboardStats_TodayTotalsAndPerformance` 失败。两个仪表盘用例单独执行时两版均通过。
- 前端变更相关的 15 个测试文件共 429 项通过。全量两版均有 8 项失败，分布在 `settings.authSourceDefaults.spec.ts`（3）、`AdminAccessKeysSettings.i18n.spec.ts`（4）、`UserPlatformQuotaModal.spec.ts`（1）。
- 前端类型检查、Lint、生产构建、Go 格式与依赖检查、`go vet`、内嵌资源测试通过。Linux 和 Windows amd64 内嵌构建均成功，分别在对应平台检查版本为 0.2.33，交接检查返回 `sub2api-graceful-v1`。

## 复现命令

在 `frontend` 下运行（Node.js 24.11.1、pnpm 10.27.0）：

```bash
pnpm install --frozen-lockfile
pnpm run typecheck
pnpm run lint:check
pnpm exec vitest run --maxWorkers=3 --minWorkers=1
pnpm run build
```

在 `backend` 下运行（Go 1.27.5）。集成测试使用本地容器和 Redis，内嵌构建需先完成前端构建。下列 `-race` 命令列出主要回归场景。

```bash
export GOEXPERIMENT=greenteagc,jsonv2
go test -p 3 -tags=unit -count=1 -timeout=30m ./...
go test -race -p 2 -tags=unit -count=1 ./internal/handler ./internal/service -run '^Test(OpenAIChatStreamReadError|OpenAIMessagesStreamReadError|ResponsesReasoningOnly|UpstreamRefusals|CompatReadError|AlphaSearch|Multimodal|MessagesEffortPolicyHTTP)'
CI=true GOMAXPROCS=4 go test -p 2 -tags=integration -count=1 -timeout=20m ./internal/repository ./internal/middleware ./internal/server/routes -run 'Test(MigrationsRunner|MergeV0233|MergeV0231|MergeV0210HistoricalAudit|Multimodal|GroupRepoSuite|QuotaPreflight|AccountRepositorySetRateLimited|UsageBilling|UsageLogRepoSuite|ChannelReasoning|GroupReasoning|RateLimit|AuthRegisterRateLimit|RedisRateLimit|AccountRepoSuite|SchedulerCache|AsyncVideo|ImageTerminalIsolation|ImageTaskStore)'
go test -tags=integration -count=1 ./internal/repository -run '^TestUsageLogRepoSuite$/^TestDashboardStats'
go vet -p 3 -tags=unit ./...
go mod verify
go mod tidy -diff
go test -tags=embed -count=1 ./internal/web
CGO_ENABLED=0 GOARCH=amd64 GOOS=linux go build -p 2 -tags=embed -trimpath -o /tmp/sub2api-v0233 ./cmd/server
CGO_ENABLED=0 GOARCH=amd64 GOOS=windows go build -p 2 -tags=embed -trimpath -o /tmp/sub2api-v0233.exe ./cmd/server
```
