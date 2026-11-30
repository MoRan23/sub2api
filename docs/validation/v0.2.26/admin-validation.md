# Admin, usage and repository merge validation

Executed on 2026-11-30 against the merged working tree in Ubuntu-24.04 WSL. Go 1.27.4, `GOEXPERIMENT=greenteagc,jsonv2`, `GOMAXPROCS=2`, `CI=1`; Go package builds use `-p 1`. All five commands below exited 0.

| Scope | Result | Log |
| --- | --- | --- |
| Usage DTO privacy and response-model projection | 12 top-level tests passed | [admin-dto-unit.log](raw/admin-dto-unit.log) |
| Usage export, account error statistics and channel exposure | 24 top-level tests passed | [admin-service-unit.log](raw/admin-service-unit.log) |
| User usage list/detail ownership, response-model visibility and Grok redaction | Passed | [admin-handler-unit.log](raw/admin-handler-unit.log) |
| Daily usage and request-type handler coverage | All 18 tests from `usage_handler_daily_test.go` and `usage_handler_request_type_test.go` passed | [admin-handler-usage-supplemental.log](raw/admin-handler-usage-supplemental.log) |
| Migration replay, Redis sticky CAS, error counts, username hydration, Grok fixed fees and channel cache | Passed | [admin-repository-integration.log](raw/admin-repository-integration.log) |

The repository harness created isolated PostgreSQL `18.1-alpine3.23` and Redis `8.4-alpine` containers using Docker 29.4.0. It applied all migrations before the selected tests. The explicit migration test reapplied them and checked the resulting schema. Sticky CAS covered missing keys, permitted replacement, same-account refresh, and preserving a third account with or without replacement candidates.

Commands were run through `MSYS_NO_PATHCONV=1 wsl.exe -d Ubuntu-24.04 -- bash -lc '…'`. The following are the exact Linux commands, without the Windows launcher.

```bash
cd /mnt/c/Users/Admin/.codex/worktrees/merge-upstream-v0-2-22/sub2api/backend
CI=1 GOMAXPROCS=2 GOEXPERIMENT=greenteagc,jsonv2 /mnt/d/DevCache/go-mod/golang.org/toolchain@v0.0.1-go1.27.4.linux-amd64/bin/go test -p 1 -tags=unit ./internal/handler/dto -run "TestUsageLog" -count=1 -v > ../docs/validation/v0.2.26/raw/admin-dto-unit.log 2>&1

CI=1 GOMAXPROCS=2 GOEXPERIMENT=greenteagc,jsonv2 /mnt/d/DevCache/go-mod/golang.org/toolchain@v0.0.1-go1.27.4.linux-amd64/bin/go test -p 1 -tags=integration ./internal/repository -run "^(TestMigrationsRunner_IsIdempotent_AndSchemaIsUpToDate|TestGatewayCacheSuite|TestUsageLogRepoSuite|TestGrokSafetyAccountCostAndSuccessStatistics|TestChannelCachePubSub|TestChannelCacheWriteTTLPricesRoundTrip)$/Test(CompareAndBindSessionAccountID|AccountUpstreamErrorCounts|UsageExportHydratesUsernameWithoutPrivateUserFields)" -count=1 -v > ../docs/validation/v0.2.26/raw/admin-repository-integration.log 2>&1

cd /mnt/c/Users/Admin/.codex/worktrees/merge-upstream-v0-2-22/sub2api/backend/internal/service
CI=1 GOMAXPROCS=2 GOEXPERIMENT=greenteagc,jsonv2 /tmp/sub2-merge026-current-service.test -test.run "^Test(UsageExport|Channel(IsResponseModelExposed|Service_ResponseModelExposedChannels)|GetTodayStats|GetAccountUsageStats)" -test.count=1 -test.v > ../../../docs/validation/v0.2.26/raw/admin-service-unit.log 2>&1

cd /mnt/c/Users/Admin/.codex/worktrees/merge-upstream-v0-2-22/sub2api/backend/internal/handler
CI=1 GOMAXPROCS=2 GOEXPERIMENT=greenteagc,jsonv2 /tmp/sub2-merge026-current-handler.test -test.run "^TestUserUsageResponseModelVisibilityAndOwnership$" -test.count=1 -test.v > ../../../docs/validation/v0.2.26/raw/admin-handler-unit.log 2>&1

CI=1 GOMAXPROCS=2 GOEXPERIMENT=greenteagc,jsonv2 /tmp/sub2-merge026-protocol-handler.test -test.run "^Test(GetMyAPIKeyDailyUsage(RejectsCrossUserAccess|RejectsInvalidDays|ReturnsEmptyData|AggregatesByDayForOwnedKey)|UserUsage(List(RequestTypePriority|InvalidRequestType|InvalidStream|NativeCompactionFilter|InvalidNativeCompactionFilter|AdvancedFilters|InvalidBillingMode|AllowsVideoBillingMode|KeepsUserBillingAndIPWithoutAdminCostFields)|StatsUsesScopedFilters|DashboardModels(OmitsAccountCost|RejectsAdminModelSources)|Snapshot(UsesScopedFilters|RejectsInvalidIncludeFlags)))$" -test.count=1 -test.v > ../../../docs/validation/v0.2.26/raw/admin-handler-usage-supplemental.log 2>&1
```

The service and handler executables reuse the shared current-tree `-tags=unit` test builds produced with the same Go version and experiment flags. This avoids concurrent compilation of the large packages. No baseline comparison was needed because these selected tests passed.

The supplemental handler command reused the final protocol test executable after its build completed; it did not trigger another build or repeat the earlier selectors.
