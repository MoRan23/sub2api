# 合并前后回归对照

测试在本站原 HEAD `903783330d8bd92d63cda27a650d9a18c7ce000d` 和完成冲突处理的 `v0.2.30` 工作树中运行。两次采用同一 Go 1.27.5、`GOEXPERIMENT=greenteagc,jsonv2`、Linux amd64 及相关包的 `unit` 测试范围。service 包按名称筛选了 6,643 项，涵盖请求转换、历史回放、模型目录、调度、计费和重试。

## 结果

| 包 | 合并前通过 / 失败 / 跳过 | 合并后通过 / 失败 / 跳过 | 原失败转为通过 |
| --- | ---: | ---: | ---: |
| `service` | 6455 / 114 / 1 | 6559 / 83 / 1 | 31 |
| `handler` | 853 / 1 / 0 | 871 / 1 / 0 | 0 |
| `管理端 handler` | 320 / 2 / 0 | 321 / 1 / 0 | 1 |
| `repository` | 498 / 1 / 0 | 499 / 1 / 0 | 0 |
| `server/routes` | 136 / 0 / 0 | 145 / 0 / 0 | 0 |
| `server/middleware` | 211 / 0 / 0 | 211 / 0 / 0 | 0 |
| `pkg/apicompat` | 608 / 0 / 0 | 612 / 0 / 0 | 0 |
| `config` | 122 / 0 / 0 | 124 / 0 / 0 | 0 |
| `securityaudit` | 286 / 1 / 2 | 286 / 1 / 2 | 0 |
| **合计** | **9489 / 119 / 3** | **9628 / 87 / 3** | **32** |

扩大回归集的失败从 119 项降到 87 项。合并后所有失败和跳过均可在合并前复现。service 子测试失败从 216 降为 186，未新增失败子用例。

一个旧 OpenAI API Key 探测测试拆为官方端点的标准请求和自定义端点的 Codex 探测头两项，两项均通过。两次跳过的都是外部 OpenAI API 对照测试和两个堆保留测试。

单独比对上游改动的 Go 测试文件。上游的 966 个顶层测试名中，953 项在本站运行通过。另 13 个为 v0.2.29 已有测试名，其中 service 12 个、handler 1 个，涉及指令模板、目录、请求身份和模型过滤，在本站合并前后均未使用这些名称。新增的 153 项全部运行通过。

## 合并后仍复现的既有失败

当前失败名如下。每一项均在本站原 HEAD 复现。

### service (83)

- `TestApplyOpenAIInstallationIDForOutboundShadowUsesAuthorizedParentProfile`
- `TestApplyOpenAIOAuthIdentityPlanSafePairPreservesRecognizedClient`
- `TestCaptureOpenAIOAuthIdentityIgnoresClientContextWindowID`
- `TestCodex0165ResponsesShapeChatWireContract`
- `TestCodexTelemetryHTTPGatewayUsesActualWireWithFingerprintCollectionOff`
- `TestCompositeRouteRestoresPublicModelOnResponsesBridge`
- `TestFinalizeOpenAIOAuthWSWirePlanAPIKeyNoop`
- `TestForwardAsAnthropic_APIKeyMetadataSessionSurvivesChangingCacheControlAnchorAfterContinuationDisabled`
- `TestForwardAsAnthropic_AstraContinuationRestoresHistoryAndDisablesUnsupportedSession`
- `TestForwardAsAnthropic_AutoDerivesPromptCacheKeyWhenMessagesDispatchHasNoSessionID`
- `TestForwardAsAnthropic_CodexOAuthForcedHiddenToolKeepsFunctionTools`
- `TestForwardAsAnthropic_CodexOAuthModelWithoutSearchSupportKeepsFunctionToolSearch`
- `TestForwardAsAnthropic_CodexOAuthRevealedToolNameMatchesReplay`
- `TestForwardAsAnthropic_CodexOAuthToolChoiceControls`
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
- `TestGeminiForwardAsChatCompletions_NonStreamForwardsEffortWithoutThoughts`
- `TestMessagesEffortPolicyHTTP`
- `TestOpenAIAgentIdentityChatRecoveryKeepsAutoDerivedSessionIsolationStable`
- `TestOpenAIChatConversionPathsDailyRootsMatchObservedWire`
- `TestOpenAIChatConversionPathsResponsesShapePreservesInput`
- `TestOpenAIChatRolePathsPreserveAccountBoundaries`
- `TestOpenAICodexClientWindowPathsGapRollbackAndBranch`
- `TestOpenAICodexClientWindowPathsRestoreAfterIndependentCompacts`
- `TestOpenAICodexClientWindowPathsSameWSConnectionFrames`
- `TestOpenAICodexClientWindowPathsTokenBudgetRollover`
- `TestOpenAIFirstOutputStageOverflowIsAtomicAndCleanupRemovesSpool`
- `TestOpenAIGatewayServiceForwardImages_OAuthEditsMultipartUsesResponsesAPI`
- `TestOpenAIGatewayServiceForwardImages_OAuthEditsStreamingTransformsEvents`
- `TestOpenAIGatewayServiceForwardImages_OAuthPassesNAndReturnsAllImages`
- `TestOpenAIGatewayServiceForwardImages_OAuthUsesDecodedOutputDimensions`
- `TestOpenAIGatewayServiceForward_NormalizesResponsesLiteToolsForOAuth`
- `TestOpenAIGatewayServiceForward_PinsParallelToolCallsForToollessResponsesLite`
- `TestOpenAIGatewayServiceForward_UsesManifestResponsesLiteCapability`
- `TestOpenAIGatewayService_CompactAndFlattenStillStripExternalMessageNamespace`
- `TestOpenAIGatewayService_Forward_FailoverReparsesCachedBodyForNextAccount`
- `TestOpenAIGatewayService_OAuthAdditionalToolsDeclarationID`
- `TestOpenAIGatewayService_OAuthFlattenFlagRestoresLegacyBehavior`
- `TestOpenAIGatewayService_OAuthPreservesCodexExternalMessageNamespace`
- `TestOpenAIGatewayService_OAuthPreservesCodexNamespaceTools`
- `TestOpenAIGatewayService_SetupTokenLegacy_SanitizesAndTransforms`
- `TestOpenAIImagesLegacyFallbackKeepsComplexityAndOutputFormat`
- `TestOpenAIInstallationAPIKeyRemainsUnchanged`
- `TestOpenAIInstallationHTTPPassthroughPinsAllCarriers`
- `TestOpenAIInstallationNormalHTTPRewritesBodyAndHeaders`
- `TestOpenAIIntegrityGatewayFailoverRetainsBaselineAndFrozenSwitch`
- `TestOpenAIIntegrityGatewayObservesNativeAndCompatibilityEntrances`
- `TestOpenAIIntegrityGatewayPreservesVerbosityForNonNumericModelNames`
- `TestOpenAIIntegrityGatewayReportsEncryptedContentRecoveryPerPhysicalAttempt`
- `TestOpenAIMCPMetadataCleanupHTTPWire`
- `TestOpenAINativeHTTPGatewayKeepsFinalUAAndAccountLimits`
- `TestOpenAIOutboundIdentityCompatUsesExplicitTupleWithoutPromptKey`
- `TestOpenAIOutboundIdentityCompatUsesPreConversionTuple`
- `TestOpenAIOutboundIdentityPathsChatAndMessagesUseOneFinalPair`
- `TestOpenAIOutboundIdentityPathsDisabledCompatDoesNotObserveClientUUIDv7`
- `TestOpenAIOutboundIdentityPathsOAuthPassthroughObservesEachPhysicalSend`
- `TestOpenAIOutboundIdentityPathsResponsesAndCompactObserveFinalTransport`
- `TestOpenAIOutboundIdentityPathsSynchronousResponsesAndCompactShareRootWithFreshThreads`
- `TestOpenAIOutboundIdentityPlanReusedAcrossSameAccountTransportRetry`
- `TestOpenAIPassthroughFreezesTheActualWireModel`
- `TestOpenAIRequestBodyLimitFailover_HTTP413SwitchesAccountsBeforeWrite`
- `TestOpenAIRequestTimezoneChatObservationKeepsLocationAfterAdapter`
- `TestOpenAIRequestTimezoneHTTPWire`
- `TestOpenAIRequestTimezoneUnlabelledMetadataUsesActualEgress`
- `TestOpenAISetupTokenChatCompletionsUsesCodexTransform`
- `TestOpenAISetupTokenMessagesUsesCodexBridgeAndTurnState`
- `TestResetCreditConsumesEarliestExpiringCredit`
- `TestResetCreditLetsUpstreamChooseWhenEarliestCreditIsUnknown`

### handler (1)

- `TestOpenAIResponsesHandlerPreservesIdentityAcrossResponsesAndCompact`

### 管理端 handler (1)

- `TestGrokOAuthHandlerQueryQuotaProbesUpstream`

### repository (1)

- `TestOpenAIOAuthTokenExchangeAndRefreshUseBoundOSIdentity`

### securityaudit (1)

- `TestPromptEnforcementBoundedMailRetriesAndReferencedHistoryRetention`

## 复现范围

在两版 `backend` 下使用相同筛选。每个包单独执行并按顶层测试名汇总。使用本地隔离 PostgreSQL、Redis 和 FFmpeg。基线 service 的时区断言直接读取 zstd 正文后索引空数组，中断后的测试从清单中分批补跑。合并版先解压再校验字段，整批顺利执行至结束。管理端版本测试核对实际内置版本，保留对拒绝持久化只读字段的检查。

```bash
export GOTOOLCHAIN=go1.27.5 GOEXPERIMENT=greenteagc,jsonv2 GIN_MODE=release
export GOMAXPROCS=3 GOMEMLIMIT=4GiB
go test -p=2 -tags=unit -mod=readonly -vet=off -v -count=1 -timeout=15m -run '^Test.*(OpenAI|Codex|GPT6|Effort|QuotaAuto|AutoReset|ServiceTier|Ultrafast|UserCatalog|DeepSeek|WebTool|WebDelegate|Claude|Anthropic|BalanceNotify|BalanceTransition|UsageBilling|Gateway.*RecordUsage|Charge|Composite|VideoRead|NonStream|Disconnect|Failover|Pricing|Inflight|Zhipu|Kimi|Cline|Gemini|Antigravity|ForcedService|Credit|AccountTest|ChannelService|TempUnsched|Subscription.*Quota|AccountQuota|RateLimit|BulkUpdate|BillingDedu|CacheTTL|AdminAccount|Gateway.*Compact|SessionBinding|ResponseModel)' ./internal/service
go test -p=2 -tags=unit -mod=readonly -vet=off -v -count=1 -timeout=15m -run '^Test.*(Gateway|OpenAI|Claude|Anthropic|Gemini|Codex|Effort|Composite|DeepSeek|WebTool|Search|Delegate|Tier|Billing|GPT6|Credit|Account|Video|Disconnect|NonStream|Usage|Cache|Failover|Pool|Responses|OpsCapture|OpsError|Endpoint|CountTokens|Messages|ChatCompletion)' ./internal/handler
go test -p=2 -tags=unit -mod=readonly -vet=off -v -count=1 -timeout=15m -run '^Test.*(OpenAI|Tier|Quota|Account|BulkUpdate|Codex|CRS|Effort|Model|AdminKey|Usage|Channel)' ./internal/handler/admin
go test -p=2 -tags=unit -mod=readonly -vet=off -v -count=1 -timeout=15m -run '^Test.*(OpenAI|Tier|Quota|Account|SchedulerCache|SchedulerMetadata|Sticky|Candidate|BulkUpdate|Billing|Usage|Channel|Balance)' ./internal/repository
go test -p=2 -tags=unit -mod=readonly -vet=off -v -count=1 -timeout=15m ./internal/{server/routes,server/middleware,pkg/apicompat,config,securityaudit}
```
