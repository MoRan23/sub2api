# Codex 0.177.4 兼容验证

2026-12-14 在 Windows amd64 上用 Go 1.27.5 验证。对照版本为 Sub2API `3959c4d65` 和本地 Codex Rust 工作区 `0.177.4`。

## 输入框预测

参考 Codex 的 `codex-rs/app-server/tests/suite/v2/thread_sample_daybreak.rs` 和 `codex-rs/core/src/responses_metadata.rs`。当回合元数据中的 `thread_source` 或 `turn_trigger` 等于 `composer_predictions` 时，网关跳过 Daybreak 自动补全，观察记录显示 `composer_prediction`。仅在提示词中提及这个词不会触发。客户端显式值、系统总开关、预热和旧压缩接口仍按原规则处理。

HTTP 验证了请求头、正文、客户端显式值和重试正文。WebSocket 在 OAuth 和 API Key 账号上分别覆盖连接池、透传、HTTP 桥接，以及 UUIDv7 会话归一开关两种状态。12 种组合各连续发送 6 帧，检查首轮预测、普通回合、未识别模型、显式选择、再次预测和恢复普通回合。预测来源和父回合引用不带入普通回合。

## 目录与版本

内置兜底版本及协议兼容标记为 `0.177.4`。管理员指定版本和自动同步版本的优先级保持不变。GPT-6.2 Astra 的模型资源、合成目录默认值和离线完整目录采用相同的新描述。实时目录继续优先，保留本站 Daybreak 模板和 GPT-6.2 Sol 音频声明。

## 本地检查

- 服务层定向测试通过 323 项，含子用例共 1,355 项。其中 15 项另用 `-race` 复测通过。覆盖请求策略、回合切换、目录、压缩、重试、上下文窗口与缓存键。
- OpenAI、Codex 原生协议包测试通过。前端 85 项组件测试和 3 项国际化完整性测试通过，改动文件通过 ESLint，前端生产构建和 Linux amd64 内嵌构建通过。
- 同一筛选范围下，基线复现 23 项失败。修正后的测试根据每次请求的 `Content-Encoding` 解压再检查 JSON，保留原始字节供传输断言使用。记忆请求分类测试显式提供指令，避免触发缺省指令填充。生产压缩策略保持不变。

在 `backend` 目录可复跑核心检查。

```sh
go test -tags unit ./internal/service -run '^Test(BuildCodexCLIUserAgent|.*Daybreak|.*Codex.*Version|.*ResponsesExclusion|.*CodexResponsesRouting|.*GPT6[23].*(Astra|Catalog|Group)|.*GPT6_3|.*Codex.*Compression|.*CodexWire|CaptureOpenAIWSFrameIdentityTurnLifecycle|OpenAIWSCurrentTurnFailoverCarriesClonedFrameCapture|.*AstraPro|Forward_AstraOAuth|.*CodexModelDefaults|.*Codex.*Catalog|UserCatalog|.*Codex0170Catalog|.*DefaultCodexInstructions|.*Codex.*DefaultInstructions|.*Codex.*WirePlan|.*Codex.*PromptCache|.*WSHTTPBridge|.*WS.*(FrameIdentity|WireEnvironment|TurnIdentity|SessionIdentity|FrameCapture|ClientMetadata|MetadataProjection|TurnMetadata))' -count=1
go test -race -tags unit ./internal/service -run '^Test(DaybreakWSPhysicalSendUsesEachTurnInboundModel|DaybreakComposerPredictionFromTurnHeader|OpenAIDaybreakPolicySkippedPathsDoNotQueryCatalog|OAuthDaybreakHTTPFinalizer|APIKeyDaybreakHTTPFinalizer|OpenAIWSHTTPBridgeSessionIsolationAcrossSameSessionHash|OpenAIWSHTTPBridgeLaterTurn429|Codex0165WSFramePromptCache|OpenAICodexContextWindowBodyPathsWSHTTPBridge|CodexWireProfile0165|BuildCodexCLIUserAgent|GPT62AstraBundledDescriptions)' -count=1
go test -tags unit ./internal/pkg/openai ./internal/pkg/codexnative -count=1
```

## 大请求开销

同一进程内对比基线和本版的 `openAIDaybreakInputSkipReason`，普通请求带有非预测回合元数据。使用单核运行三次，每次至少 360 毫秒，取耗时中位数。计时仅覆盖此函数。

| 输入文本 | 基线 | 本版 | 每次堆分配字节数变化 |
| --- | ---: | ---: | ---: |
| 64 KiB | 103.64 µs | 69.58 µs | 73,728 → 0 |
| 1 MiB | 1.46 ms | 1.33 ms | 1,056,768 → 0 |
| 8 MiB | 12.22 ms | 9.94 ms | 8,396,800 → 0 |

同步只读检查复用网关已有的 `parseRawJSONView`，省去整包字符串复制。
