# v0.2.31 合并前后回归对照

合并前：`7481b9602083126840b6c15d825f61e7b2314865`。上游：`eb78a3370021d777dba47b3c5774e8165c49eea3`。合并后以集成工作树的 Git 索引还原源码构建。测试在本地执行，未连接生产数据库。

## Go 单元测试

对两版执行相同的 `go test -tags=unit ./...`。以包路径和测试全名比对 JSON 中的终态，顶层计数不包含包汇总和子测试。下表单列有失败的包，其余包合计列出。

| 包 | 合并前通过 / 失败 / 跳过 | 合并后通过 / 失败 / 跳过 |
| --- | ---: | ---: |
| `internal/handler` | 1287 / 2 / 1 | 1306 / 1 / 1 |
| `internal/handler/admin` | 651 / 2 / 1 | 655 / 2 / 1 |
| `internal/model` | 0 / 1 / 0 | 0 / 1 / 0 |
| `internal/repository` | 994 / 1 / 27 | 996 / 1 / 27 |
| `internal/server` | 9 / 1 / 0 | 9 / 1 / 0 |
| `internal/server/routes` | 144 / 1 / 0 | 148 / 1 / 0 |
| `internal/service` | 12315 / 95 / 12 | 12449 / 95 / 12 |
| 其余包 | 2403 / 0 / 40 | 2448 / 0 / 40 |
| **全部** | **17,803 / 103 / 81** | **18,011 / 102 / 81** |

包含子测试时，失败从 317 项降至 316 项。没有新增失败或跳过。合并前失败、合并后通过的是 `internal/handler` 的 `TestOpenAIResponsesWebSocket_CurrentTurnReplayAfterContinuationIsNotRejected`。

以下 3 个旧名称在上游被替换，合并后的对应测试均通过：

| 合并前 | 合并后 |
| --- | --- |
| `TestAccountHandlerGetAvailableModels_TypeSafeOnlyReturnsJev` | `TestAccountHandlerGetAvailableModels_TypeSafe` |
| `TestForwardAsChatCompletions_ResponseFailed_NoRule_Still502` | `TestForwardAsChatCompletions_ResponseFailed_NoRule` |
| `TestNonStreamingSSEToJSON_NonRetryableFailedEventStillWritesProtocolError` | `TestNonStreamingSSEToJSON_NonRetryableFailedEventWritesDeterministicClientError` |

## 上游测试文件覆盖

对比 `v0.2.30..v0.2.31` 的 117 个 `backend/**/*_test.go` 文件，按包和顶层 `Test…` 函数名关联单测、集成及 embed 的运行结果。差异中识别出的 213 个新增测试名全部通过，其中 `TestImageTerminalIsolation` 使用 Redis，`TestMissingAssetsAreNotFoundAndUncached` 使用内嵌前端。以下统计与全量测试重叠。

| 包 | 新增通过 | 变更文件中同名通过 / 合计 |
| --- | ---: | ---: |
| `cmd/server` | 4 | 6 / 6 |
| `internal/config` | 3 | 107 / 107 |
| `internal/handler` | 18 | 71 / 72 |
| `internal/handler/admin` | 5 | 54 / 54 |
| `internal/pkg/anthropicfp` | 3 | 21 / 21 |
| `internal/pkg/antigravity` | 1 | 43 / 43 |
| `internal/pkg/apicompat` | 4 | 90 / 90 |
| `internal/pkg/openaivideo` | 2 | 20 / 20 |
| `internal/pkg/sysutil` | 4 | 7 / 7 |
| `internal/pkg/timezone` | 1 | 9 / 9 |
| `internal/pkg/typesafe` | 0 | 4 / 4 |
| `internal/pkg/websearch` | 9 | 9 / 9 |
| `internal/repository` | 3 | 34 / 34 |
| `internal/server` | 0 | 0 / 1 |
| `internal/server/drain` | 2 | 2 / 2 |
| `internal/server/graceful` | 11 | 11 / 11 |
| `internal/server/middleware` | 0 | 13 / 13 |
| `internal/server/routes` | 4 | 26 / 27 |
| `internal/service` | 137 | 900 / 904 |
| `internal/setup` | 1 | 24 / 24 |
| `internal/web` | 1 | 17 / 17 |
| **总计** | **213** | **1,468 / 1,475** |

其余 7 个旧测试名的对照如下。未找到同名用例的项目没有计入通过数。

- `internal/handler/TestGatewayModels_CustomModelsListFiltersDefaultFallbackModels`：两版均无同名结果。
- `internal/server/TestAPIContracts`：两版均失败。
- `internal/server/routes/TestEveryGatewayPOSTRouteIsClassifiedForPromptAuditCoverage`：两版均失败。
- `internal/service/TestForwardAsAnthropic_ResponsesSupportedAccountStillUsesResponsesEndpoint`：两版均失败。
- `internal/service/TestForwardAsChatCompletions_OAuthDoesNotInjectDefaultInstructions`：两版均无同名结果。
- `internal/service/TestGrokResponseAuditConvertedAggregateKeepsNonGrokTerminalOnly`：两版均无同名结果。
- `internal/service/TestOpenAIUltrafastGateMatchesBilling`：两版均无同名结果。

## Go 两版均失败的顶层用例

括号内为失败子测试数量，子测试可包含父级分组；两版失败的子测试名逐一匹配。

### `internal/handler`（1）

- `TestOpenAIResponsesHandlerPreservesIdentityAcrossResponsesAndCompact`（3）

### `internal/handler/admin`（2）

- `TestGrokOAuthHandlerQueryQuotaProbesUpstream`
- `TestUserBalanceGiftSubtractIdempotencyAndScopedResponse`

### `internal/model`（1）

- `TestAllPlatformsIncludesEveryConcretePlatform`

### `internal/repository`（1）

- `TestOpenAIOAuthTokenExchangeAndRefreshUseBoundOSIdentity`（3）

### `internal/server`（1）

- `TestAPIContracts`（2）

### `internal/server/routes`（1）

- `TestEveryGatewayPOSTRouteIsClassifiedForPromptAuditCoverage`

### `internal/service`（95）

- `TestAccountConfigurationExplicitIntentIsScopedAndCopied`
- `TestApplyOpenAIInstallationIDForOutboundShadowUsesAuthorizedParentProfile`
- `TestApplyOpenAIOAuthIdentityPlanSafePairPreservesRecognizedClient`
- `TestAttributionProbeSendsModelWithSpacesUnchanged`（1）
- `TestCandyOAuthAndSparkKeepRawCatalogIDWithoutLegacyNormalization`（2）
- `TestCaptureOpenAIOAuthIdentityIgnoresClientContextWindowID`
- `TestCodex0165ResponsesShapeChatWireContract`（1）
- `TestCodexTelemetryHTTPGatewayUsesActualWireWithFingerprintCollectionOff`（12）
- `TestCompositeRouteRestoresPublicModelOnResponsesBridge`（2）
- `TestFinalizeOpenAIOAuthWSWirePlanAPIKeyNoop`
- `TestForwardAsAnthropic_APIKeyMetadataSessionSurvivesChangingCacheControlAnchorAfterContinuationDisabled`
- `TestForwardAsAnthropic_AstraContinuationRestoresHistoryAndDisablesUnsupportedSession`（2）
- `TestForwardAsAnthropic_AutoDerivesPromptCacheKeyWhenMessagesDispatchHasNoSessionID`
- `TestForwardAsAnthropic_CodexOAuthForcedHiddenToolKeepsFunctionTools`（2）
- `TestForwardAsAnthropic_CodexOAuthModelWithoutSearchSupportKeepsFunctionToolSearch`
- `TestForwardAsAnthropic_CodexOAuthRevealedToolNameMatchesReplay`（3）
- `TestForwardAsAnthropic_CodexOAuthToolChoiceControls`（3）
- `TestForwardAsAnthropic_CodexOAuthUsesNativeToolSearch`
- `TestForwardAsAnthropic_DisabledThinkingOverridesMaxForResponses`
- `TestForwardAsAnthropic_ForcedCodexInstructionsTemplatePrependsRenderedInstructions`
- `TestForwardAsAnthropic_ForcedCodexInstructionsTemplateUsesCachedTemplateContent`
- `TestForwardAsAnthropic_InjectsPromptCacheKeyForAPIKeyMessagesDispatch`
- `TestForwardAsAnthropic_NormalizesRoutingAndEffortForGpt54XHigh`
- `TestForwardAsAnthropic_OAuthAddsClaudeCodeTodoGuardForCompatModel`
- `TestForwardAsAnthropic_OAuthCompatKeepsFullReplayForCacheGrowth`
- `TestForwardAsAnthropic_OAuthDigestFallbackReusesTurnStateWithoutExplicitKey`
- `TestForwardAsAnthropic_OAuthKeepsSystemAsDeveloperInput`
- `TestForwardAsAnthropic_OAuthMetadataSessionSurvivesChangingCacheControlAnchor`
- `TestForwardAsAnthropic_OAuthMetadataSessionSurvivesDigestPrefixRewrite`
- `TestForwardAsAnthropic_OAuthPreservesClaudeCodeToolCallID`
- `TestForwardAsAnthropic_ResponsesSupportedAccountStillUsesResponsesEndpoint`
- `TestForwardAsAnthropic_ReusesOAuthCodexTurnState`
- `TestForwardAsAnthropic_TrimsFullReplayOnlyForCodexCompatModels`
- `TestForwardAsAnthropic_UsesExactFableMessagesDispatchModel`
- `TestForwardAsChatCompletions_OAuthMissingInstructionsUsesDefault`
- `TestGPT55RetirementProjectionUsesPublicNames`（8）
- `TestGeminiForwardAsChatCompletions_NonStreamForwardsEffortWithoutThoughts`
- `TestGrokQuotaBillingStillRejectsUnavailableCredentialsDuringCooldown`（1）
- `TestLiveCreateUsesSharedAuthorizationAndRequestedOSIdentity`
- `TestMappedGPT55FreezesNonLiteAllHTTPPaths`（5）
- `TestMessagesEffortPolicyHTTP`（84）
- `TestModelRoutedAccountConnectionMapsModelExactlyOnce`（2）
- `TestNormalizePluginRPCErrorCancellationRetainsPhysicalSendBoundary`（1）
- `TestOAuthDailyThreadStabilityForwardObservesOneThreadAcrossHTTPRequests`
- `TestOpenAIAgentIdentityChatRecoveryKeepsAutoDerivedSessionIsolationStable`
- `TestOpenAIChatConversionPathsDailyRootsMatchObservedWire`（4）
- `TestOpenAIChatConversionPathsResponsesShapePreservesInput`
- `TestOpenAIChatRolePathsPreserveAccountBoundaries`（4）
- `TestOpenAICodexClientWindowPathsGapRollbackAndBranch`（1）
- `TestOpenAICodexClientWindowPathsRestoreAfterIndependentCompacts`（1）
- `TestOpenAICodexClientWindowPathsSameWSConnectionFrames`（1）
- `TestOpenAICodexClientWindowPathsTokenBudgetRollover`（1）
- `TestOpenAIGatewayServiceForwardImages_OAuthEditsMultipartUsesResponsesAPI`
- `TestOpenAIGatewayServiceForwardImages_OAuthEditsStreamingTransformsEvents`
- `TestOpenAIGatewayServiceForwardImages_OAuthPassesNAndReturnsAllImages`
- `TestOpenAIGatewayServiceForwardImages_OAuthUsesDecodedOutputDimensions`
- `TestOpenAIGatewayServiceForward_NormalizesResponsesLiteToolsForOAuth`（2）
- `TestOpenAIGatewayServiceForward_PinsParallelToolCallsForToollessResponsesLite`（6）
- `TestOpenAIGatewayServiceForward_UsesManifestResponsesLiteCapability`（2）
- `TestOpenAIGatewayService_CompactAndFlattenStillStripExternalMessageNamespace`（2）
- `TestOpenAIGatewayService_Forward_FailoverReparsesCachedBodyForNextAccount`（4）
- `TestOpenAIGatewayService_OAuthAdditionalToolsDeclarationID`（8）
- `TestOpenAIGatewayService_OAuthFlattenFlagRestoresLegacyBehavior`
- `TestOpenAIGatewayService_OAuthPreservesCodexExternalMessageNamespace`
- `TestOpenAIGatewayService_OAuthPreservesCodexNamespaceTools`
- `TestOpenAIGatewayService_SetupTokenLegacy_SanitizesAndTransforms`
- `TestOpenAIImagesLegacyFallbackKeepsComplexityAndOutputFormat`（3）
- `TestOpenAIInstallationAPIKeyRemainsUnchanged`
- `TestOpenAIInstallationHTTPPassthroughPinsAllCarriers`
- `TestOpenAIInstallationNormalHTTPRewritesBodyAndHeaders`
- `TestOpenAIIntegrityGatewayFailoverRetainsBaselineAndFrozenSwitch`
- `TestOpenAIIntegrityGatewayObservesNativeAndCompatibilityEntrances`（3）
- `TestOpenAIIntegrityGatewayPreservesVerbosityForNonNumericModelNames`（4）
- `TestOpenAIIntegrityGatewayReportsEncryptedContentRecoveryPerPhysicalAttempt`
- `TestOpenAIMCPMetadataCleanupHTTPWire`（2）
- `TestOpenAINativeHTTPGatewayKeepsFinalUAAndAccountLimits`（2）
- `TestOpenAIOutboundIdentityCompatUsesExplicitTupleWithoutPromptKey`（2）
- `TestOpenAIOutboundIdentityCompatUsesPreConversionTuple`（2）
- `TestOpenAIOutboundIdentityPathsChatAndMessagesUseOneFinalPair`（2）
- `TestOpenAIOutboundIdentityPathsDisabledCompatDoesNotObserveClientUUIDv7`
- `TestOpenAIOutboundIdentityPathsOAuthPassthroughObservesEachPhysicalSend`
- `TestOpenAIOutboundIdentityPathsResponsesAndCompactObserveFinalTransport`（1）
- `TestOpenAIOutboundIdentityPathsSynchronousResponsesAndCompactShareRootWithFreshThreads`（3）
- `TestOpenAIOutboundIdentityPlanReusedAcrossSameAccountTransportRetry`（4）
- `TestOpenAIPassthroughFreezesTheActualWireModel`
- `TestOpenAIRequestBodyLimitFailover_HTTP413SwitchesAccountsBeforeWrite`（1）
- `TestOpenAIRequestTimezoneChatObservationKeepsLocationAfterAdapter`
- `TestOpenAIRequestTimezoneHTTPWire`（3）
- `TestOpenAIRequestTimezoneUnlabelledMetadataUsesActualEgress`（4）
- `TestOpenAISetupTokenChatCompletionsUsesCodexTransform`
- `TestOpenAISetupTokenMessagesUsesCodexBridgeAndTurnState`
- `TestPersistWhitelistAuditLog_CreateBeforeEmailUsesSourceIDAndPatchesStatus`
- `TestResetCreditConsumesEarliestExpiringCredit`
- `TestResetCreditLetsUpstreamChooseWhenEarliestCreditIsUnknown`（5）
- `TestUsageProbeSkipsUnavailableSharedGrant`

## PostgreSQL、Redis 与并发

- 两版都运行账号、分组、用量、后付费、限流、调度及渠道集成测试。原版 54 项通过、1 项失败；合并后 55 项通过、1 项失败。唯一失败均为 `TestAccountRepoSuite/TestSetSchedulable`：数据库字段已更新，但 `account_repo_integration_test.go:817` 预期立即发布 1 次缓存，实际为 0 次。仓库层在外层事务未提交时推迟发布。
- 新增 `TestMergeV0231ImagePricingUpgradeAndRestart`。在空库应用全部迁移；另起容器应用不含新 253 的本站迁移，写入 4K 单价 3.125 和文本、图片、视频倍率 0.1、0.3、0.4。升级只新增一条迁移登记，旧登记及原有价格和倍率不变。8K 初始为空，写入 1.23456789 后再次执行迁移保持原值。以上数字仅为测试样例。
- 另跑 Redis 生图任务存储与多工作进程终态隔离，3 项全部通过。内嵌前端资源检查 17 项全部通过。
- 两轮 `-race` 分别通过 223 和 61 项。按包及顶层测试名去重后共 257 项：`cmd/server` 7 项、`internal/handler` 28 项、`internal/pkg/multimodal` 3 项、`internal/server/drain` 2 项、`internal/server/graceful` 11 项、`internal/service` 206 项。

## 前端 Vitest

原版 478 个文件，4,414 项通过、10 项失败；合并后 483 个文件，4,446 项通过、9 项失败。以上游改动的 19 个测试文件单独运行，原版存在的 14 个文件为 605 项通过、1 项失败，合并后 19 个文件共 637 项全部通过。以下按文件及完整测试名列出全量测试中两版失败的并集。

### `src/api/__tests__/settings.authSourceDefaults.spec.ts`

- 两版失败：`admin settings auth source defaults helpers builds auth source defaults state from flat settings fields`
- 两版失败：`normalizePlatformQuotasMap 无参数时返回平台清单中的全部平台全 null`
- 两版失败：`sanitizePlatformQuotasMap 缺失平台填充为全 null`

### `src/components/account/__tests__/CreateAccountModal.spec.ts`

- 合并后通过：`CreateAccountModal OpenAI long-context billing groups the aggregators on their own row below the CN providers`

### `src/components/admin/settings/__tests__/AdminAccessKeysSettings.i18n.spec.ts`

- 两版失败：`管理员密钥英文体验 切换语言清除待确认文字和本次扩权，必须使用当前语言重新确认`
- 两版失败：`管理员密钥英文体验 各自后端目录的每个权限都有准确的中英文标签与分类`
- 两版失败：`管理员密钥英文体验 英文环境翻译页面及后端权限目录，未知权限不泄漏中文标签或分类`
- 两版失败：`管理员密钥英文体验 语言切换保留已有全权权限并翻译列表摘要`

### `src/components/admin/user/__tests__/UserPlatformQuotaModal.spec.ts`

- 两版失败：`UserPlatformQuotaModal 空数据渲染全平台（对齐后端 AllowedQuotaPlatforms）行`

### `src/views/user/__tests__/ChannelStatusV2View.overview.spec.ts`

- 两版失败：`V2 view selection defaults to group cards, loads details only on selection, and uses one layout`

## 复现方式

两版从 Git 内容还原 LF 源文件，使用 WSL2 Linux amd64、Go 1.27.5，前端在 Windows 上使用 Node 24.11.1、pnpm 10.27.0 和锁定依赖。以下命令从对应版本的 `backend` 目录执行。集成测试依赖本地 Docker 的 PostgreSQL 和 Redis，图片终态测试还需 PATH 上的 `redis-server`。先生成前端静态资源再执行 embed 检查。各命令独立执行，含已知失败的套件退出码为非零。

```bash
export GOEXPERIMENT=greenteagc,jsonv2 GOMAXPROCS=7
go test -p 3 -tags=unit -json -count=1 -timeout=30m ./... > unit.jsonl
go vet -p 2 -tags unit ./...
go mod verify
go mod tidy -diff
go test -tags embed -count=1 ./internal/web
GOMAXPROCS=4 go test -p 2 -tags=unit -race -count=1 -json -timeout=25m ./cmd/server ./internal/service ./internal/handler ./internal/server/graceful ./internal/server/drain ./internal/pkg/multimodal -run 'Test(RequestDrain|ShutdownServer|ProvideCleanup|Multimodal|ChannelModelFilter|GatewayModelsChannelDefaultAndRetrieve|Usage(BillingGroup|Record)Snapshot|ResponsesHeaderPromptCacheKey|ResolveBillingServiceTier|GracefulSupervisor|GatewayHandler_RecordClaudeSafeguard|.*IndependentImageTokenRate|.*VideoReadBridge|.*Sticky.*Rollback|.*AsyncVideoBilling|.*(GeminiInteraction|ClaudeSafeguard)|Drain|Coordinator|.*Media|.*Postpaid|.*Lease)'
GOMAXPROCS=3 go test -p 2 -tags=unit -race -count=1 -json ./internal/service ./internal/handler ./internal/server/drain -run '^Test(ChannelModelFilter|OpenAIGroupCatalog|OpenAIGroupAPIKeyCatalog|OpenAIGroupModelsCatalog|GatewayModelsChannel|GatewayModelsCompositeChannel|HealthReportsDrainingAndBootID|TrackWebSocketSessions|UsageBillingGroupSnapshot|UsageRecordSnapshot|RecordUsageIndependentImageTokenRate|ImageTokenRate|GeminiV1BetaInteractions|.*(AsyncVideo|VideoBilling|VideoUsage)|MultimodalCatalogSubmissionAndRecovery)'
CI=true GOMAXPROCS=4 go test -p 2 -tags=integration -json -count=1 -timeout=20m ./internal/repository ./internal/middleware ./internal/server/routes -run 'Test(MergeV0231|Multimodal|GroupRepoSuite|QuotaPreflight|AccountRepositorySetRateLimited|UsageBilling|ChannelReasoning|GroupReasoning|RateLimit|AuthRegisterRateLimit|RedisRateLimit|AccountRepoSuite|SchedulerCache|AsyncVideo)'
CI=true GOMAXPROCS=3 go test -p 2 -tags=integration -json -count=1 -timeout=15m ./internal/repository -run '^TestImage(TerminalIsolation|TaskStore.*)$'
```

前端从仓库根目录执行：

```bash
git diff --name-only v0.2.30 v0.2.31 -- frontend | rg '\.(test|spec)\.' | sed 's|^frontend/||' > frontend-tests.txt
cd frontend
pnpm install --frozen-lockfile
pnpm run typecheck
pnpm run lint:check
pnpm exec vitest run --maxWorkers=4 --minWorkers=1 $(cat ../frontend-tests.txt)
pnpm exec vitest run --maxWorkers=3 --minWorkers=1 --reporter=json --outputFile=../all-tests.json
pnpm run build
```
