# Engine × Composite pool merge validation

The v0.2.28 merge introduced composite account pools alongside the local Codex Engine adapter. Independent handler review found two integration gaps, both fixed without changing the Engine adapter or receipt settlement workflow.

## Root causes and changes

1. Generic `GatewayHandler` Messages, Chat Completions and Responses can select an Engine account from a cross-family pool and delegate to the OpenAI service. Those new branches omitted the handler's billing input hook. The real Engine service therefore rejected authenticated requests with `engine billing context unavailable` before dispatch. Each delegated branch now supplies the existing billing input hook with the original billing group, billing-side channel mapping, original request body and frozen pricing time.
2. OpenAI handlers already supplied Engine billing input, but the hook read `QuotaPlatform` from the canonical request context. Composite pool attempts keep their selected platform only in a derived attempt context, so the hook captured an empty quota platform and receipt snapshots fell back to `composite`. The hook now takes an explicit context. HTTP attempts use their selected account context; WebSocket `BeforeEngineDispatch` uses `wsAttemptCtx` for every turn. Ordinary image/search calls retain their original request context. The canonical request remains an unresolved pool for subsequent scheduling.

Lazy Responses preparation, Engine request-body handling, original request hashing, per-turn WebSocket authorization and frozen pricing time are retained.

## Regression coverage

`backend/internal/handler/openai_codex_engine_composite_pool_test.go` executes actual handlers and the production Engine forwarding service, with the existing in-memory billing store and a captured test HTTP upstream.

- Six HTTP cases: Responses, Messages and Chat Completions through both the generic cross-family pool and the OpenAI-compatible pool. Each must make exactly one Engine request and persist its billing correlation before dispatch. Assertions check `quota_platform=openai`, the original billing group, public requested model, original request hash, a large unknown JSON integer, and preservation of the unresolved canonical pool context.
- One real loopback WebSocket connection sends two inference turns through the Engine HTTP bridge. Both turns must reach the upstream and create their own persisted snapshot with the actual OpenAI platform and original group/model. The canonical context remains a pool after the connection closes.
- Existing Engine billing fixture assertions remain in force: physical dispatch requires its own persisted correlation and matching account, API key, user and Engine instance.

## Commands and results

Executed in WSL Ubuntu-24.04 from `backend` in the merge worktree, with:

```bash
export GOTOOLCHAIN=go1.27.4
export GOEXPERIMENT=greenteagc,jsonv2
export GOMAXPROCS=2
export GOTMPDIR=/mnt/c/Users/Admin/.fastctx/world/conversations/codex-bdf98084/scratch/go-tmp

go test -p 1 -tags=unit ./internal/handler -run '^TestCodexEngineCompositePool' -count=1 -v
go test -p 1 -tags=unit ./internal/handler -count=1 -json
```

- Targeted Engine pool tests: PASS, 2 top-level tests and 6 HTTP subtests, package time 0.497s. The WebSocket test covers two real turns.
- Final handler package: PASS, 1,243 top-level tests and 1,648 subtests passed; 1 existing top-level test skipped (`TestDingTalkOAuthStart_Disabled`); no failures. Package time 71.248s.
- `git diff --check` for all changed production and test files: PASS.

Final logs are retained in the session scratch directory:

- `engine-pool-targeted.log`
- `engine-pool-handler-full.jsonl`
- Reproduction scripts: `engine-pool-validation.sh`, `engine-pool-handler-full.sh`

Production files were stable before the final handler run. No files were staged or committed by this workstream.
