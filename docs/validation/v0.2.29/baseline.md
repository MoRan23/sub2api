# 扩大回归集的基线对照

在相同 Go 工具链下对本站合并前的 `f1aee8f3e` 和合并结果执行相同的测试筛选。service 另包含本次上游改动及合并适配涉及的服务测试文件中的用例。统计按包和顶层测试名去重，多个子用例失败只计一次。初次因未提供测试数据库跳过的 6 项，在两版中均使用独立 PostgreSQL 17 容器补跑通过。

| 包 | 原通过 | 原失败 | 合并后通过 | 合并后失败 | 新增失败 |
| --- | ---: | ---: | ---: | ---: | ---: |
| service | 1276 | 62 | 1326 | 47 | 0 |
| handler | 478 | 5 | 481 | 4 | 0 |
| handler/admin | 261 | 2 | 265 | 2 | 0 |
| repository | 237 | 1 | 239 | 1 | 0 |
| 合计 | 2252 | 70 | 2311 | 54 | 0 |

单独比较失败子用例名称也没有新增。WebSocket 首帧续传用例在基线单次运行中有一个失败，重复运行时两种调度模式均能复现，详见[合并验证](README.md)。压缩请求的档位、回退模型及推理强度断言改为根据本次请求的 Content-Encoding 读取 JSON，重试仍检查各次独立的原始请求体。

## 主要筛选命令

以下命令在各版本的 `backend` 目录执行。测试库由临时容器提供，`SCOPED_ADMIN_TEST_DSN` 使用 lib/pq 的键值格式，`USAGE_EXPORT_TEST_DSN` 使用 PostgreSQL URL。对照时将命名筛选和受影响文件的测试结果合并统计。

```bash
export GOTOOLCHAIN=go1.27.5 GOEXPERIMENT=greenteagc,jsonv2 GOMAXPROCS=4 GIN_MODE=release
go test -mod=readonly -tags=unit -count=1 -timeout=15m -run 'Test.*(GPT63|GPT6[12]|Effort|OpenAIQuota|AutoReset|ServiceTier|OpenAITier|OpenAIRecordUsage|OpenAIGatewayService_RecordUsage|CodexModel|BundledCodex|UserCatalog|OpenAIModelAlias|OpenAICompat|CapacityShed|CRS.*OpenAI|OpenAIDefault|CodexCatalog|OpenAI.*Model|OpenAI.*Quota|OpenAI.*Passthrough|OpenAI.*Compact|OpenAI.*Billing|OpenAI.*ResponsesChat|Ultrafast|OpenAI.*Pricing|DeepSeekResponse|OpenAI.*WS.*(Ingress|Resume|Forwarder))' ./internal/service
go test -mod=readonly -tags=unit -count=1 -timeout=15m -run 'Test.*(OpenAI|Codex|Effort|Composite|DeepSeek|Tier|GPT6|Credit|AdminAccount)' ./internal/handler
go test -mod=readonly -tags=unit -count=1 -timeout=15m -run 'Test.*(OpenAI|Tier|Quota|Account|BulkUpdate|Codex|CRS|Effort|Model)' ./internal/handler/admin
go test -mod=readonly -tags=unit -count=1 -timeout=15m -run 'Test.*(OpenAI|Tier|Quota|Account.*(Cache|Repo|Snapshot|Schedul|Credit|Reset)|SchedulerCache|Sticky|Candidate|BulkUpdate)' ./internal/repository
```

## 两版均失败的测试

下面保留实际失败名称，涵盖旧版透传和身份断言、消息转换、模型目录、配置版本及配额查询。未修改这些用例的预期结果。

### service

- `TestConvertOpenAIModelListToCodexManifestLeavesUnsupportedBodiesUnchanged`
- `TestForwardAsAnthropic_APIKeyMetadataSessionSurvivesChangingCacheControlAnchorAfterContinuationDisabled`
- `TestForwardAsAnthropic_AstraContinuationRestoresHistoryAndDisablesUnsupportedSession`
- `TestForwardAsAnthropic_AutoDerivesPromptCacheKeyWhenMessagesDispatchHasNoSessionID`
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
- `TestForwardAsAnthropic_ReusesOAuthCodexTurnState`
- `TestForwardAsAnthropic_TrimsFullReplayOnlyForCodexCompatModels`
- `TestForwardAsAnthropic_UsesExactFableMessagesDispatchModel`
- `TestGeminiForwardAsChatCompletions_NonStreamForwardsEffortWithoutThoughts`
- `TestMessagesEffortPolicyHTTP`
- `TestNewConfiguredCodexModelDescriptorUsesProviderMetadataAndSafeFallback`
- `TestOpenAICodexClientWindowPathsRestoreAfterIndependentCompacts`
- `TestOpenAIGatewayService_CompactAndFlattenStillStripExternalMessageNamespace`
- `TestOpenAIGatewayService_Forward_MissingInstructionsUsesMappedModelTemplate`
- `TestOpenAIGatewayService_OAuthPassthrough_CodexBlankInstructionsForwardedAsIs`
- `TestOpenAIGatewayService_OAuthPassthrough_CodexMissingInstructionsGetsDefault`
- `TestOpenAIGatewayService_OAuthPassthrough_DisabledUsesLegacyTransform`
- `TestOpenAIGatewayService_OAuthPassthrough_FinalizedBlankInstructionsEchoRestored`
- `TestOpenAIGatewayService_OAuthPassthrough_FinalizedCodexInstructionsEchoRestored`
- `TestOpenAIGatewayService_OAuthPassthrough_FlattenEnabledNamespaceRequestAndStreamResponse`
- `TestOpenAIGatewayService_OAuthPassthrough_LocalResponsesCompactionCommitsAfterDeliveredCompleted`
- `TestOpenAIGatewayService_OAuthPassthrough_NonCodexUAFallbackToCodexUA`
- `TestOpenAIGatewayService_OAuthPassthrough_PreservesNamespaceRequest`
- `TestOpenAIGatewayService_OAuthPassthrough_SanitizesNativeToolItemIDs`
- `TestOpenAIGatewayService_OAuthPassthrough_StreamFalseReturnsJSON`
- `TestOpenAIGatewayService_OAuthPassthrough_StreamKeepsToolNameAndBodyNormalized`
- `TestOpenAIGatewayService_OAuthPassthrough_StreamTrueStillStreams`
- `TestOpenAIGatewayService_ResponsesUnknownModelDoesNotFallbackToGPT54`
- `TestOpenAIInstallationHTTPPassthroughPinsAllCarriers`
- `TestOpenAIIntegrityGatewayPreservesVerbosityForNonNumericModelNames`
- `TestOpenAIOutboundIdentityPathsOAuthPassthroughObservesEachPhysicalSend`
- `TestOpenAIOutboundIdentityPathsResponsesAndCompactObserveFinalTransport`
- `TestOpenAIOutboundIdentityPathsSynchronousResponsesAndCompactShareRootWithFreshThreads`
- `TestOpenAIPassthroughFreezesTheActualWireModel`
- `TestOpenAIWSHTTPBridgeDelegatedSessionCompactionDoesNotReplayOldWindowHistory`
- `TestOpenAIWSHTTPBridgeLocalCompactionRetryKeepsWindowAndCommitsOnce`

### handler

- `TestCodexEngineMixedPoolKeepsOriginalPageContextWire`
- `TestOpenAIGatewayHandlerResponses_AstraProBoth403NoDowngrade`
- `TestOpenAIGatewayHandlerResponses_AstraProFirst403SecondSucceeds`
- `TestOpenAIResponsesHandlerPreservesIdentityAcrossResponsesAndCompact`

### handler/admin

- `TestGrokOAuthHandlerQueryQuotaProbesUpstream`
- `TestUpdateSettingsResponseIncludesReadOnlyBuiltinCodexVersion`

### repository

- `TestOpenAIOAuthTokenExchangeAndRefreshUseBoundOSIdentity`
