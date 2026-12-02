# v0.2.27 内容审核合并验证 / Moderation merge validation

日期 / Date: 2026-12-02

## 范围 / Scope

合入上游按账号排除、选号后审核、clean cache 与 singleflight，并保留本地用户白名单、仅记录邮件不处罚行为、提示词审计、关键词证据及配置快照。三条异步入口继续共用懒队列；生产关闭流程调用 `ContentModerationService.Stop`，停止与入队使用同一把锁。DeepSeek Search、Fetch 和 Alpha 的实际操作共用选号后审核状态，不因创建独立 Gin context 丢失待审任务。

Merged upstream account exclusions, selected-account moderation, clean cache and singleflight while preserving local allowlists, non-punitive audit/email behavior, prompt auditing, keyword evidence and configuration snapshots. All three asynchronous entry points retain the lazy queue. Production cleanup calls `ContentModerationService.Stop`, synchronized with queue admission. DeepSeek Search, Fetch and Alpha share the deferred moderation state across operation contexts.

## 环境 / Environment

- WSL Ubuntu-24.04, Linux amd64; `go version go1.27.4 linux/amd64`.
- Working directory: `backend/`.
- `GOMAXPROCS=2`, `GOEXPERIMENT=greenteagc,jsonv2`; every invocation uses `-p 1 -count=1`.
- Initial commands resolved Go 1.27.4 through automatic toolchain selection. The final queue race command used the explicit toolchain below with `GOTOOLCHAIN=local`; both used the same Go version.

```bash
export PATH=/mnt/d/DevCache/go-mod/golang.org/toolchain@v0.0.1-go1.27.4.linux-amd64/bin:$PATH
export GOTOOLCHAIN=local GOMAXPROCS=2 GOEXPERIMENT=greenteagc,jsonv2
```

## 命令与结果 / Commands and results

全部最终检查通过。测试数按最终源码中匹配命令筛选表达式的顶层 `Test...` 函数统计，不累计子用例，不代表整个仓库的测试总数。耗时为 Go 输出的包测试耗时，不含编译等待。

All final checks passed. Counts are matching top-level test functions in the final source, excluding subtests; they are not repository-wide totals. Durations are the package test durations reported by Go, excluding compilation waits.

| Check | Top-level tests | Final result | Duration |
| --- | ---: | --- | ---: |
| Content moderation unit | 94 | PASS | 1.989s |
| Selected-account, security-audit and DeepSeek handler unit | 18 | PASS | 0.054s |
| Securityaudit package unit | 275 | PASS | 1.999s |
| Production cleanup unit | 1 | PASS | 0.035s |
| Stop, workers, runtime snapshots, clean cache and allowlists race | 23 | PASS | 1.806s |
| Selected-account, DeepSeek and security-audit handler race | 9 | PASS | 1.169s |
| Queue growth, wakeup and cancellation race | 7 | PASS | 1.293s |

```bash
go test -p 1 -tags=unit ./internal/service -run '^TestContentModeration' -count=1 -timeout=5m
go test -p 1 -tags=unit ./internal/handler -run '^Test(AccountModerationGate|SecurityAudit|DeepSeek)' -count=1 -timeout=5m
go test -p 1 -tags=unit ./internal/securityaudit -count=1 -timeout=5m
go test -p 1 -tags=unit ./cmd/server -run '^TestProvideCleanup' -count=1 -timeout=3m

go test -p 1 -race -tags=unit ./internal/service -run '^TestContentModeration(Stop|WorkerConsumesConcurrentQueue|Runtime|_CleanCacheAndSingleflightOptimization|Check_Whitelist|AuditOnly)' -count=1 -timeout=8m
go test -p 1 -race -tags=unit ./internal/handler -run '^Test(AccountModerationGate|DeepSeekToolsSelectedAccountModeration|DeepSeekAlphaSharesDeferredModerationAcrossOperations|SecurityAudit)' -count=1 -timeout=8m
go test -p 1 -race -tags=unit ./internal/service -run '^TestContentModeration(Queue|Dequeue)' -count=1 -timeout=8m
```

## 发现与修复 / Findings and fixes

- 补回本地 residency redirect guard 依赖的 `openai` 导入；恢复请求构建函数所需 Gin context，保留服务端 EnforcementID。
- 上游测试 stub 补齐本地 `CheckKeyword` 接口，并返回显式放行结果，继续验证 Prompt Guard 阻塞优先级。
- 新协议兼容已保留未知独立 `agent` 上下文；更新旧的“忽略未知名称”测试，补合法未知名与非法标签名称的内存独立性和非用户意图回归。
- `wire_gen_test` 同步生产清理实参，包括 QQ、代充邮件和新增内容审核服务。

Restored the local redirect-guard import and Gin context needed for server-generated enforcement identities. Updated the upstream test stub for the local keyword-check interface. Aligned the previous unknown-context expectation with the approved protocol behavior, retaining ownership and user-intent boundary coverage. Synchronized cleanup test arguments with production wiring.

新增回归验证停止后不入队、不扩容、不中报队列满；并发停止与生产者串行化；选择性提取不丢关键词证据；DeepSeek 普通账号拦截后不转发、不计费，排除账号正常执行；Alpha 并发操作共用一次待审判定。

New regressions cover rejection of queue admission after stop, growth prevention and overload-counter semantics, concurrent admission/stop serialization, selective keyword evidence, DeepSeek exclusion/blocking before forwarding and billing, and one deferred moderation decision shared by concurrent Alpha operations.

## 原始日志 / Raw logs

Local scratch directory:
`C:/Users/Admin/.fastctx/world/conversations/codex-4a14f89d/scratch/`

| Log | Contents |
| --- | --- |
| `moderation-unit.log` | Service and cleanup passed; includes the initial handler compile failure for the missing stub method. |
| `moderation-handler-retry.log` | Intermediate failure caused by returning nil from the keyword stub; subsequently fixed. |
| `moderation-handler-final.log` | Handler passed; contains the subsequent securityaudit failure from the old unknown-context expectation. |
| `moderation-securityaudit-final.log` | Securityaudit package final pass after expectation and boundary-test updates. |
| `moderation-race.log` | Service and handler race passed; both exit codes are zero. |
| `moderation-queue-race.log` | Queue growth, wakeup and cancellation race passed. |

初始失败均已修复并通过对应复验。该记录不包含数据库集成、整仓构建或性能基准；这些由本次合并的其他验证记录覆盖。未调用真实付费模型、搜索或生产通知。

Initial failures were fixed and their affected checks rerun successfully. Database integration, repository-wide builds and performance benchmarks are recorded separately for this merge. No real paid model/search calls or production notifications were made by these tests.
