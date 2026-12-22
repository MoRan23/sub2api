# 上游 v0.2.32 合并验证

将上游稳定版 `v0.2.32`（`998890b2d`）合入本站 `origin/dev`（`95ac4bd4c`）。共同基线为 `v0.2.31`（`eb78a3370`）。上游新增 33 个提交，涉及 105 个文件，其中 57 个文件双方都改过。手动处理 5 个文件的 7 处冲突。没有新增数据库迁移。

## 合并后的行为

- **Claude 与图片输入**：合入 Opus / Sonnet 5.6 的模型目录、推理签名、采样校验和 Bedrock 适配。Responses 转 Anthropic 时，用户消息及配对的工具结果支持 HTTP(S) 图片引用。保留本站独立工具输出只接受内嵌图片的限制。MiniMax 官方路由按已支持型号补充图片能力，保留本站按可路由账号合并能力和 DeepSeek Flash / Eco 图片输入规则。
- **计费**：更新 Kimi、GLM、MiniMax 等模型兜底价，保留渠道自定义价格和 Fast、Ultrafast 倍率。Opus 5.6 的 1,000 个输入 Token 在默认 Fast 下费用为 0.008；渠道输入价为每百万 3、Fast 倍率为 1.25 时为 0.00375。以上为测试数据，未修改线上价卡。
- **网关**：每次透传尝试按实际发出的模型记录上游模型，保留客户端原始模型、响应观测和流式中断归因。清理顶层占位工具时保留合法工具、`tool_choice: "none"` 和 DeepSeek 推理历史。Codex OAuth 移除 `max_tool_calls`，API Key 路径在上游明确拒绝该字段时再移除重试。
- **本站定制**：多模态文本继续按入站协议转发，保留分模型限流、后付费、独立并发与倍率、用量明细、委托搜索和缓存逻辑。
- **管理端**：连接探测要求可见的文本输出；用量快速分页在总数是下界时显示“至少”；避免迟到的用户资料响应覆盖余额和新会话。组合分组无可用账号时可按[组合分组说明](../../COMPOSITE_GROUPS.md)配置错误响应。

## 本地验证

按包路径及完整测试名比对，Go 表格按顶层用例计数。各专项有重叠。全量比较后只追加了两个回归用例和本报告。

| 检查 | 合并前 | 合并后 |
| --- | --- | --- |
| Go 全量单测 | 18,011 通过、102 失败、81 跳过 | 18,048 通过、101 失败、81 跳过 |
| PostgreSQL、Redis 集成 | 58 通过、2 个套件失败 | 58 通过、相同 2 个套件失败 |
| 前端 Vitest 全量 | 4,446 通过、9 失败 | 4,464 通过、相同 9 项失败 |

- 按 Go 子测试名对照，无新增失败或跳过。上游变更文件中的 1,091 个测试名有 1,077 个通过，14 个在本站两版均无同名结果。37 个新增测试名全部通过。原 Opus 5.5 签名往返测试已扩展为 Claude 多型号测试。
- 连接测试样本补齐可见文本。透传测试按实际编码解压请求体后断言，修复既有失败 `TestOpenAIPassthroughFreezesTheActualWireModel`。其余 Go 失败和前端失败见[上版基线](../v0.2.31/baseline.md)。
- 集成测试两版均在 `TestAccountRepoSuite/TestSetSchedulable` 的缓存发布次数断言，以及 `TestUsageLogRepoSuite` 的 `TestDashboardStatsWithRange_Fallback`、`TestDashboardStats_TodayTotalsAndPerformance` 失败。两个仪表盘用例单独执行时两版都通过。
- 追加的 DeepSeek 历史保留和 Opus 5.6 渠道倍率两个用例单独通过。两轮 `-race` 去重后 115 项全部通过，包含这两个用例和上游新增的 37 项。
- 前端变更涉及的 6 个测试文件共 135 项全部通过。类型检查、Lint、生产构建、17 项内嵌资源测试、Go 格式和依赖检查、`go vet` 均通过。Linux 和 Windows amd64 内嵌构建成功；Linux 版本号为 0.2.32，交接检查返回 `sub2api-graceful-v1`。

## 复现命令

在 `frontend` 目录运行（Node.js 24.11.1、pnpm 10.27.0）：

```bash
pnpm install --frozen-lockfile
pnpm run typecheck
pnpm run lint:check
pnpm exec vitest run --maxWorkers=3 --minWorkers=1
pnpm run build
```

在 `backend` 目录运行（Go 1.27.5、Linux），集成测试使用本地容器和 Redis。内嵌构建需先完成前端构建。

```bash
export GOEXPERIMENT=greenteagc,jsonv2
go test -p 3 -tags=unit -count=1 -timeout=30m ./...
go test -race -tags=unit -count=1 ./internal/service -run '^TestMergeV0232'
CI=true GOMAXPROCS=4 go test -p 2 -tags=integration -count=1 -timeout=20m ./internal/repository ./internal/middleware ./internal/server/routes -run 'Test(MergeV0231|Multimodal|GroupRepoSuite|QuotaPreflight|AccountRepositorySetRateLimited|UsageBilling|UsageLogRepoSuite|ChannelReasoning|GroupReasoning|RateLimit|AuthRegisterRateLimit|RedisRateLimit|AccountRepoSuite|SchedulerCache|AsyncVideo|ImageTerminalIsolation|ImageTaskStore)'
go test -tags=integration -count=1 ./internal/repository -run '^TestUsageLogRepoSuite$/^TestDashboardStats'
go vet -tags=unit ./...
go mod verify
go mod tidy -diff
go test -tags=embed -count=1 ./internal/web
CGO_ENABLED=0 GOARCH=amd64 GOOS=linux go build -tags=embed -trimpath -o /tmp/sub2api-v0232 ./cmd/server
CGO_ENABLED=0 GOARCH=amd64 GOOS=windows go build -tags=embed -trimpath -o /tmp/sub2api-v0232.exe ./cmd/server
```
