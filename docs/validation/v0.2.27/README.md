# v0.2.27 merge validation / 合并验证

## Baseline and environment

- Local baseline: `0699c4b69ba8adfc00d144ba754409b8c09efbef`.
- Upstream: `4f41f253f4422753ce7ba16f7ad7ab5d0bdf05e5` (v0.2.27).
- WSL Ubuntu 24.04, Go 1.27.4, `GOEXPERIMENT=greenteagc,jsonv2`, `GOMAXPROCS=2`, `-p 1`.
- Tests use mock upstreams, local WebSocket/HTTP servers, and isolated PostgreSQL/Redis. No real model or paid search requests were made.

## Completed checks

| Area | Observed result |
| --- | --- |
| Frontend | 222 targeted tests passed after adapting two upstream example-template expectations; translation completeness, TypeScript, Vite production build and changed-file ESLint passed. Moderation UI additionally passed its 22 tests. |
| Protocol packages and backend build | 856 top-level tests / 1,546 pass events including subtests; six packages passed with no skips. Embedded production backend built successfully. See [protocol-packages.md](protocol-packages.md). |
| Catalog and context | 91 selected service tests, 37 handler tests, and the context package passed. Two existing OAuth401 tests were reproduced on the baseline and excluded from the final focused run. See [catalog.md](catalog.md). |
| Moderation | Service, selected-account gates, security-audit package and lifecycle tests passed; queue, stop/admission, worker, snapshot and concurrent Alpha operation race checks passed. See [moderation.md](moderation.md). |
| Storage | 18 top-level tests plus 14 subtests passed against new PostgreSQL 18.1 / Redis 8.4 containers, including CAS/TTL, unchanged-cache writes, concurrent platform replacement, billing, subscriptions and migrations. After the cache optimization, four real-Redis cases, including a platform replacement between metadata/full reads, passed again and the embedded backend was rebuilt. Containers were removed. See [storage.md](storage.md). |
| Service WS and related routes | Broad selection: 693 top-level tests ran; 690 initially passed. The new retained-history assertion was corrected and passed on rerun, giving 691 passing tests and two baseline failures. No skips. |
| WS focused rerun | Nine top-level tests passed, including raw Cyber error redaction and neutral-history ownership, frozen dates and trimming. |
| Handler WS / failover | 77 top-level tests passed, including the no-account-penalty history-limit boundary. |
| WS / retry race | 36 top-level tests passed, covering replay budget, retained timezone provenance, reset retry and Cyber early-return paths. |
| Deployment | Release Python tests: 12 passed on a scratch tmpfs; shell syntax and five Compose configuration checks passed. Filesystem-specific CRLF and Unix-mode differences are recorded in the protocol-package report. |
| Performance | Three alternating baseline/merged rounds, commands, raw results and interpretation are recorded in [performance.md](performance.md). |

## Baseline failures

Four existing test cases were reproduced using the `0699c4b69` baseline binary. They were not changed to disguise failures:

- `TestFetchCodexModelsManifestOAuth401OnlyCoolsSelectedAuthorization`.
- `TestFetchCodexModelsManifestOAuth401TokenRevokedOnlyDisablesSelectedAuthorization`.
- `TestFinalizeOpenAIOAuthWSWirePlanAPIKeyNoop`.
- `TestFinalizeOpenAIOAuthWSWirePlanTurnIdentityDisabledDoesNotClassifyMemory`.

The catalog report contains baseline reproduction details. The two WS tests retain old byte-identity expectations although baseline finalization already inserts default instructions. The OAuth tests use a legacy stub without the OS account-state interface.

## Root-owned reproduction commands

Run from `backend` with the environment above:

```bash
go test -p 1 -tags=unit ./internal/service \
  -run 'Test(.*WS.*|.*WebSocket.*|.*SafetyReview.*|UsageExport.*|.*AlphaSearch.*|.*Gemini.*Pricing.*|.*Antigravity.*Reminder.*)' \
  -count=1 -v -timeout=8m

go test -p 1 -tags=unit ./internal/service \
  -run 'Test(OpenAIWSTimezoneReplay|ProxyResponsesWebSocketFromClient_MarksCyberPolicyBeforeEarlyReturn)' \
  -count=1 -v

go test -p 1 -tags=unit ./internal/handler \
  -run 'Test(OpenAIResponsesWebSocket|ShouldReportOpenAIWSProxyAccountFailure|OpenAIWS.*|OpenAIAlpha.*)' \
  -count=1 -v

go test -p 1 -tags=unit -race ./internal/service \
  -run 'Test(ResponsesWSBridgeHistory|OpenAIWS.*History|OpenAIWSTimezoneReplay|OpenAI.*ResetRetry|OpenAI.*ConnectionReset|HandleOpenAIUpstreamTransportError|ProxyResponsesWebSocketFromClient_MarksCyberPolicyBeforeEarlyReturn)' \
  -count=1 -v
```

The broad service run used the equivalent precompiled `go test -c -tags=unit` binary and `-test.run/-test.v/-test.timeout` flags. The other commands ran through `go test`. Root logs are under `C:/Users/Admin/.fastctx/world/conversations/codex-3d9e8a89/scratch/`:

- `merge-v027-service-root-unit.log`
- `merge-v027-ws-rerun.log`
- `merge-v027-handler-ws-unit.log`
- `merge-v027-ws-retry-race.log`

## Scope and interpretation

本次验证覆盖受影响路径，并非全仓所有测试。四项合并前已存在的测试失败单独列出；没有把它们计为通过。使用既有前端依赖执行检查；没有本地构建 Docker 镜像或发布版本。生产环境、独立 Engine 项目及 17 份旧排查文件均保持原状。

The merge preserves local routing, identity, moderation, billing and delivery behavior while integrating upstream changes. All observed merge-specific failures were fixed and rerun. Historical failures remain visible. Push and remote CI status are recorded in the delivery report after querying the actual merged commit.
