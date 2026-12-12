# 上游 v0.2.29 合并验证

2026-12-12 在独立工作树内将上游稳定版 `v0.2.29`（`b0d971761`）合入本站 `f1aee8f3e`。共同基线为 `v0.2.28`（`aa5d53fe8`）。上游新增 23 个提交，涉及 88 个文件。30 个文件发生文本冲突，涉及后端 20 个、前端 10 个。采用双亲合并，保留两边历史。版本号为 `0.2.29`，数据库迁移和前端依赖未变。

## 合并决策

- **GPT-6.3 Astra** 使用上游内置描述、价格及快照识别，保留本站完整目录、API Key 自定义目录、实时能力及 Daybreak 定制。OpenCode 示例采用模型描述中的默认上下文 272,000 和本站输出上限 128,000。目录仍保留最大上下文 872,000。示例不把客户端界面的 Persistent 作为普通档位发布。
- **推理强度** 保留数值类型、模型范围映射、续传和最新有效配置更新。映射后的 GPT-6.3 在 HTTP、WebSocket、兼容转换、Codex Engine 及组合池执行持久推理限制。按客户端模型匹配映射，按实际上游模型判断能力，重试不重复映射。其他模型在上限下仍要求为不透明值提供显式模型映射。
- **档位和计费** 自定义中转地址的 OpenAI API Key 账号可选择忽略上游返回的 default 降档，生效地址更换时清除旧选择。轻量调度缓存保留此选项。保持 OAuth 的原档位处理、免费 Fast／UF、实际账号成本和本站价格比较规则。模型冷却同时考虑转发名称。
- **额度重置** 5 小时和 7 天窗口可分开停用，保留独立自动暂停策略、周期与额度标记及条件写入。重置前重新检查配置，防止检查期间已经关闭的窗口继续触发。
- **WebSocket** 在成功终帧发给客户端前完成连接、推理状态和账号归属绑定。基线普通粘性模式 24 次中失败 19 次，加权模式 24 次中失败 17 次。合并后两种模式各复测 64 次，128 次全部通过。
- **构建** 对齐 Go 1.27.5 和 x/net v0.64.0，保留本站依赖和 Codex 0.177.1 请求兼容逻辑。工作流只同步 Go 版本断言。验证期间未启用远端 CI、部署服务或修改独立适配器。

## 本地检查

以下测试集有交集，数量不相加。后端数字按顶层测试名统计。

| 检查 | 结果 |
| --- | --- |
| v0.2.29 上游新增 Go 测试 | 全部 41 项通过，覆盖 service 33、handler 2、管理端 4、repository 1、OpenAI 协议 1 |
| 模型、额度重置、档位、重试及转发专项 | service 261 项通过，组合池和响应错误处理 handler 4 项通过 |
| OpenAI 及 API 协议转换 | 662 项通过 |
| PostgreSQL 和 Redis 集成 | 140 项通过，覆盖中转地址变更、额度条件写入、调度缓存等 |
| 并发检查 | `-race` 164 项通过，含调度、续传、推理强度及计费 |
| 前端 | Vitest 48 个文件 1,026 项通过，国际化完整性、改动文件 ESLint、类型检查和生产构建通过 |
| 后端 | `go mod tidy -diff` 无差异，`go mod verify` 通过，含前端资源的 Linux amd64 服务构建通过 |
| [扩大回归集](baseline.md) | 合并前 70 项失败，合并后 54 项失败，均在基线复现。未新增失败子用例 |
| [性能复测](benchmarks.md) | 37 个场景，每版交替 3 轮。已消除普通模型推理强度解析多出的 1 次分配 |

## 关键复测命令

前端从 `frontend` 目录执行。后端构建依赖已构建的前端资源。

```bash
pnpm install --frozen-lockfile
pnpm run test:run --minWorkers=1 --maxWorkers=3 src/components/account src/components/keys/__tests__/UseKeyModal.spec.ts src/composables/__tests__/useModelWhitelist.spec.ts src/i18n/__tests__/localeKeyCompleteness.spec.ts
pnpm run typecheck
pnpm run build
```

后端从 `backend` 目录执行。集成测试使用本地 Docker 临时环境。

```bash
export GOTOOLCHAIN=go1.27.5 GOEXPERIMENT=greenteagc,jsonv2 GOMAXPROCS=4 GIN_MODE=release
go mod tidy -diff
go mod verify
go test -mod=readonly -tags=unit -count=1 ./internal/pkg/openai ./internal/pkg/apicompat
go test -mod=readonly -tags=unit -count=1 -run '^(TestForcedServiceTier|TestOpenAIGatewayForward.*Compact|TestOpenAIGatewayService_Forward_(NormalizesCompactionTrigger|NonCompactRequest|CompactOnlyModel)|TestOpenAIGatewayService_OAuth.*GroupForce|TestOpenAIGatewayService_OAuthRetriesExactRejectedStatus|TestOpenAIResponsesRejectedField|TestForwardAsAnthropic_PreservesMaxForFinalGPT56ResponsesModel|TestOpenAIAutoReset|TestOpenAIQuotaAutoReset|TestOpenAI.*[Tt]ierBilling|TestGPT63|TestOpenAIEffort|TestUserCatalog0173ResourcesStayConsistent|TestCyberResponsesEffortMatchesPayloadAndUsage|TestDaybreakForwardPreservesMaxInPayloadAndUsage|TestOpenAIGatewayServiceForwardOAuthRemoteCompactV2PreservesResponsesWire|TestOpenAIGatewayServiceForwardOAuthDerivesEffortFromSuffixModel|TestCodexEngine)' ./internal/service
go test -mod=readonly -tags=unit -count=64 -run '^TestOpenAIResponsesWebSocket_FirstFrame(StickyHitContinuesWithPreviousResponseID|ContinuationPinsBoundAccountInStickyWeightedMode)$' ./internal/handler
CI=1 go test -mod=readonly -p 2 -tags=unit,integration ./internal/repository -timeout=20m -count=1 -run '^(TestOpenAITierSettingFollowsRelayAddress|TestQuotaPreflightCAS|TestSchedulerCache|TestSchedulerCandidatePool|TestSchedulerMetadata|TestFilterScheduler|TestBuildSchedulerMetadata|TestGatewayCacheCompareAndBindSessionAccountID|TestUpdateCredentials|TestBulkUpdateAndCredentialUpdate|TestCompareAndUpdateOpenAIAutoReset|TestOpenAIOAuthAccountState|TestCodexWebSearchProviderMetadataPostgresRedisRoundTrip|TestBulkUpdateOpenAITier|TestBulkUpdateOpenAI.*Tier)'
go test -race -mod=readonly -tags=unit -p 2 -count=1 -timeout 20m -run '^(TestApplyCompositePoolReasoningEffortPolicyForSelectedAccount|TestOpenAIResponsesWebSocket_FirstFrame(StickyHitContinuesWithPreviousResponseID|ContinuationPinsBoundAccountInStickyWeightedMode)|TestOpenAIResponseEffort|TestOpenAIEffort|TestGPT63|TestResolveOpenAIServiceTierBilling|TestOpenAIAutoReset|TestOpenAIQuotaAutoReset|TestOpenAICapacityShedModelRule_NextSelection|TestGatewayCacheCompareAndBindSessionAccountID|TestSchedulerCache|TestBuildSchedulerMetadataAccount|TestSchedulerCandidatePool|TestFilterScheduler|TestAccountServiceTier|TestCompareAndUpdateOpenAI.*AutoReset|TestOpenAIGatewayService_ProxyResponsesWebSocketFromClient_TurnRetryForcesFreshConn)' ./internal/service ./internal/repository ./internal/handler
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -mod=readonly -p 3 -tags embed -trimpath -o /dev/null ./cmd/server
```
