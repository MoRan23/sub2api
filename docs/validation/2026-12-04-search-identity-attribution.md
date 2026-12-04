# Search passthrough, OAuth version and attribution groups

Baseline: `f1da75c41`. Verified on 2026-12-04 using Go 1.27.4 in WSL with `GOEXPERIMENT=greenteagc,jsonv2`.

## Results / 验证结果

| Check | Result |
| --- | --- |
| DeepSeek service, handler, account DTO and admin targeted unit tests | Passed. Alpha settings and extension fields reach the simulated upstream; direct Search/Fetch preserves the request bytes; upstream parameter failures do not bill. |
| Service, DTO and admin targeted race tests | Passed: 1.446s / 1.162s / 1.167s. Includes OAuth exchange, import, refresh, display projection, last-good version fallback and Alpha parallel operations. |
| DeepSeek handler targeted race tests | Passed: 1.232s. |
| Repository PostgreSQL/Redis integration tests | Passed: 9.060s, using the existing isolated Docker harness and migrations. |
| Linux backend build | Passed with `CGO_ENABLED=0`, `-trimpath`. Output was written outside the repository. |
| Formatting / whitespace | `gofmt` and `git diff --check` passed. |

The first handler run exposed two newly added test fixtures without the required Cyber model mapping. Adding the mapping made those tests reach the simulated upstream; the targeted rerun and subsequent handler race run passed. No production change was needed for that fixture issue.

分组回归覆盖异常、跳过、失败及取消后再次连续通过：成员相同则保留原绑定、创建时间、顺序、优先级和账号更新时间，不产生账号更新回调、调度 outbox 或 QQ 修改事件。真实增删分组仍更新并产生通知事件；管理员在检测期间修改分组的保护保持有效。

## Reproduction

Run from `backend/` with `GOEXPERIMENT=greenteagc,jsonv2`:

```sh
go test -race -tags unit ./internal/service ./internal/handler/dto ./internal/handler/admin -run 'Test(DeepSeekAlpha|DeepSeekToolResponseBillable|ForwardDeepSeekTool|OpenAIOAuthAuthIdentity|OpenAIOAuthAuthorization|OpenAIOAuthOSProfiles|BuildOpenAIOAuthOSProfiles|GetOpenAICodexClientVersion|GetOpenAICodexCanonicalUserAgent|CRSSyncOpenAI|AccountFromService|RegenerateInstallationID)' -count=1
go test -race -tags unit ./internal/handler -run 'TestDeepSeek(Tools|Alpha)' -count=1
go test -tags integration ./internal/repository -run '^(TestSameAttributionGroupIDs|TestQQAttributionChangesIgnoreGroupOrder|TestQQHealthAttributionPreservesUnchangedGroups|TestQQHealthAttributionHookChangesOnceAndIgnoresStale|TestAttributionActionsApplyAtomicTierAndPreserveStreak|TestAttributionActionsDoNotOverrideManualGroupsOrInvalidTargets)$' -count=1
CGO_ENABLED=0 go build -trimpath -o /path/to/scratch/sub2api ./cmd/server
```

## Performance follow-up

Measured the original implementation, fixed redundant work, and ran ten alternating before/after samples. Alpha single-query time fell from 45.720 µs in the first implementation to 3.716 µs; four-query time fell from 99.54 µs to 32.38 µs. Small group comparisons allocate no memory. [Full results, remaining differences against the older baseline, regression checks and reproduction sources](2026-12-04-search-identity-attribution-bench/README.md).

## Scope

No frontend files changed; frontend checks were not run. Remote CI is disabled by the owner and was not queried. No deployment, production setting change, live model/search call or external notification was performed. Existing untracked investigation files were preserved.
