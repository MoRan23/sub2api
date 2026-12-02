# v0.2.27 catalog, context and session validation / 目录、上下文与会话验证

## 范围与环境

本地基线 `0699c4b69`，合入上游 `4f41f253f`。使用 WSL Ubuntu-24.04、Go 1.27.4、`GOEXPERIMENT=greenteagc,jsonv2`、`GOMAXPROCS=2`，包并行度 `-p 1`。全部为本地单元测试和模拟上游，不调用真实模型、付费搜索或生产服务。

本报告覆盖目录 ETag、目录授权与 hidden auto modes、Chat Completions 会话头、page context 和共享 codexcontext；另记录主任务委托复核的两个既有 WS finalizer 失败。WS 主回归及其他协议包验证见对应报告。

## 最终结果

| 检查 | 结果 |
| --- | --- |
| `internal/pkg/codexcontext` 全包 | 通过，包报告 0.007 s。 |
| service 定向目录／ETag／会话头测试 | 91 个顶层测试通过，包报告 0.392 s；显式排除下表两项已复现的 OAuth401 基线失败。 |
| handler `TestNormalizeCodex` | 37 个顶层测试通过，包报告 0.056 s。 |

目录覆盖客户端与授权源隔离、200／304 保留来源、元数据 ETag 转换、hidden auto 默认关闭及显式开启、目录原始字段与白名单。会话头覆盖默认关闭、仅 API Key 生效、复用已冻结身份及没有身份计划时的 Key 隔离。上下文覆盖 `browser_tabs`、`terminal_info`、未知独立 agent context、安全标签、真实 call_id 及异常输入边界。

首次执行暴露新增／上游测试与本地行为不一致：Chat Session 预期头未包含已有 residency 头；page-context 测试误将 Codex 0.173 已支持的命名独立输出判为无 call_id 错误。仅调整相关测试预期及异常 fixture，保留生产校验行为；无名称且缺少 call_id 的异常工具输出仍拒绝。修正后执行上述最终测试。

## 复现命令

在 `backend` 目录执行，以下是最终 run／skip 选择：

```bash
export PATH="/mnt/d/DevCache/go-mod/golang.org/toolchain@v0.0.1-go1.27.4.linux-amd64/bin:$PATH"
export GOTOOLCHAIN=local GOEXPERIMENT=greenteagc,jsonv2 GOMAXPROCS=2

go test -p 1 -tags unit -count=1 -v ./internal/pkg/codexcontext

go test -p 1 -tags unit -count=1 -v ./internal/service \
  -run 'Test(OpenAIGroupCatalog|Codex.*ETag|NormalizeCodexModelsETag|RewriteCodexResponseMetadata|RecordCodexModelsManifest|OpenAIChatSession|ForwardResponses_ChatFallbackSessionID|FetchCodexModelsManifest|MergeGroupConfiguredCodexModels|MergeCodexModelsManifestBodies|NormalizeCodexModelsManifestConfig)' \
  -skip 'TestFetchCodexModelsManifestOAuth401'

go test -p 1 -tags unit -count=1 -v ./internal/handler \
  -run 'TestNormalizeCodex'
```

## 基线失败对照

以下四个顶层测试在合并工作区失败，并用未修改 service 生产源码的 `0699c4b69` 基线测试二进制重跑复现。没有为消除这些既有失败而修改代码或断言，也不计入通过结果。

| 测试 | 基线复现结果 |
| --- | --- |
| `TestFetchCodexModelsManifestOAuth401OnlyCoolsSelectedAuthorization` | 冷却断言失败；旧 mock 未实现授权状态存储契约。 |
| `TestFetchCodexModelsManifestOAuth401TokenRevokedOnlyDisablesSelectedAuthorization` | 授权禁用错误文本为空；同一旧 mock 契约差异。 |
| `TestFinalizeOpenAIOAuthWSWirePlanAPIKeyNoop` | 第 462 行不变性断言失败。 |
| `TestFinalizeOpenAIOAuthWSWirePlanTurnIdentityDisabledDoesNotClassifyMemory` | `ordinary_turn`、`compaction_trigger`、`explicit_compaction` 因已有缺省 instructions 补入而失败；`prewarm` 通过。 |

基线复跑使用 Go 1.27.4 与同一 GOEXPERIMENT 构建的二进制：

```bash
baseline_binary=/mnt/c/Users/Admin/.fastctx/world/conversations/codex-caed4347/scratch/merge027-baseline-service.test
GOMAXPROCS=2 "$baseline_binary" -test.v \
  -test.run 'TestFetchCodexModelsManifestOAuth401'
GOMAXPROCS=2 "$baseline_binary" -test.v \
  -test.run 'TestFinalizeOpenAIOAuthWSWirePlan(APIKeyNoop|TurnIdentityDisabledDoesNotClassifyMemory)$'
```

## 日志

目录：`C:/Users/Admin/.fastctx/world/conversations/codex-3de80c96/scratch/`。

- `merge027-protocol-codexcontext.log`：共享上下文全包通过。
- `merge027-protocol-service.log`：首次目录／会话测试，包括 OAuth401 既有失败和已修正的会话头测试预期。
- `merge027-protocol-service-rerun.log`：91 项定向 service 测试最终通过。
- `merge027-protocol-handler-rerun.log`：page-context 旧预期失败。
- `merge027-protocol-handler-final.log`：37 项 handler 测试最终通过。
- `merge027-protocol-baseline-oauth401.log`：两项 OAuth401 基线失败复现。
- `merge027-protocol-ws-baseline.log`：两项 WS finalizer 基线失败复现。

## English summary

Validation used Go 1.27.4 on WSL with greenteagc/jsonv2, two Go processors, one package at a time, and test-cache reuse disabled. The shared codexcontext package passed, 91 selected catalog/ETag/session service tests passed, and 37 selected handler tests passed. Coverage includes client and authorization-source ETag isolation, 200/304 metadata preservation, hidden-auto opt-in, default-off API-key session headers, frozen identity reuse, browser/terminal context and unknown standalone agent-context handling.

New/upstream test expectations were aligned with the existing local residency header and Codex 0.173 named standalone-output contract. Production continuation validation was not weakened. The exact final commands and skip expression are above.

Four top-level failures were reproduced against baseline `0699c4b69`: two OAuth401 manifest tests and two WS identity-finalizer tests. They remain recorded as existing failures, not passes; only the two OAuth401 tests are excluded from the final catalog service run. No real model, paid search or production service was called.
