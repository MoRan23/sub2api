# v0.2.28 Codex catalog integration

## Behavior retained and integration fix

OpenAI groups return through the local unified catalog builder before the upstream handler's ordinary selection loop. That early return bypassed the newly added local fallback helper when an explicitly permitted scheduler fallback exhausted every selected source.

The merged OpenAI handler now calls the existing `BuildLocalCodexModelsFallbackManifest` through `writeLocalCodexModelsFallback` only when the builder reports a retryable upstream failure and either pinned discovery is disabled or `FallbackToScheduler` is enabled. Successful manifests retain the local projection and full upstream metadata. Strict pinned discovery still returns its upstream error; an authoritative empty pinned catalog remains a successful empty catalog with its own ETag.

Unpinned discovery retains its existing OAuth-first, API Key/custom-catalog-second source order and public metadata path. The fallback guard runs after that builder and cannot replace a successful custom catalog. No source-loading or caching algorithm was changed.

The handler also resolves an omitted `client_version` once through `CodexCanonicalClientVersion()` before dispatching to the unified builder. This makes the new `format=codex` download route follow the current canonical version and include that effective version in source and projection cache keys. Explicit versions remain unchanged; internal API Key capability probes retain their existing fixed probe version.

## Specific upstream test adaptations

- The upstream empty-manifest fallback case used `performCodexModelsRequest`, which the local branch routes through explicitly configured pinned/scheduler discovery. Treating that source's successful empty result as a failure would violate the existing authoritative-membership contract. It is now covered by dedicated tests for strict pinned discovery, pinned discovery with scheduler fallback allowed, and a scheduler-selected source. All three assert empty 200, no switch to the second account, and conditional 304.
- Added a missing-endpoint fallback case alongside 5xx and malformed-JSON failures. These continue to require a usable local manifest.
- The local-list-priority, fallback-ETag and empty-local-list error fixtures explicitly enable scheduler fallback. This ensures they test the newly integrated error path instead of ordinary unpinned public-metadata synthesis.
- The existing last-upstream-error and account-switch-limit tests retain their original assertions. Their shared empty-local-list fixture now selects the same scheduler-fallback path as the local failover tests.
- Added a strict pinned 5xx regression requiring 502 and no local manifest. `TestGatewayRoutesAutomaticCodexCatalogTracksCanonicalIdentity` keeps its existing pinned-source-error 502 assertion unchanged.

## Validation status

Commands use WSL Ubuntu-24.04, Go 1.27.4, `GOEXPERIMENT=greenteagc,jsonv2`, `GOMAXPROCS=2`, and `-p 1`.

- Handler selection `TestCodexModels*` and `TestCompositeCodexModels*`: 32 top-level tests / 52 pass events including subtests, all passed (0.988 seconds on final run).
- `TestGatewayRoutesAutomaticCodexCatalogTracksCanonicalIdentity`: passed (0.538 seconds package duration), retaining complete metadata, explicit-version compatibility and strict-pinned 502 assertions.
- Service selection: 162 top-level tests ran; 160 passed and two existing assertions failed, with 276 passing events including subtests and no skips (1.568 seconds package duration). Both failures reproduced unchanged on baseline `908f72a6ac844a564b91e553e6ec28deef79b35a` (0.922 seconds package duration). The full service command exits 1; these failures are not counted as passes.

The two reproduced baseline failures are:

1. `TestConvertOpenAIModelListToCodexManifestLeavesUnsupportedBodiesUnchanged/empty_data_unchanged`: expects the standard empty `data` envelope unchanged, while the existing implementation returns `{"models":[]}` for an authoritative empty Codex catalog.
2. `TestNewConfiguredCodexModelDescriptorUsesProviderMetadataAndSafeFallback`: expects the old gpt-5.6-sol description `Older generation workhorse model.`, while the existing bundled catalog returns `Legacy model for coding and everyday work.`.

The existing assertions and their production behavior were left unchanged. The new authoritative-empty handler tests independently pass under the retained catalog contract.

The first service attempt stopped at shared compile errors (`syscall` import and removed `scopeCodexAccountIdentityValue` reference); their owners fixed these before the rerun. The first route run failed because the new format download used the fixed internal probe version instead of the changing canonical version. The handler version resolution fixed that integration mismatch, and the complete handler selection plus route test passed afterward. A read-only attempt to reproduce that route test on baseline `908f72a6a` reported no tests to run because the test is new; this was not counted as a baseline pass or failure.

Scripts and logs use `C:/Users/Admin/.fastctx/world/conversations/codex-bdf98084/scratch/`:

- `catalog-validation.sh`
- `catalog-handler-validation.sh`
- `catalog-test-names.txt`
- `catalog-service.log` (initial compilation failure)
- `catalog-service-rerun.log`
- `catalog-handler.log` (handler pass, initial route failure)
- `catalog-handler-rerun.log` (handler and route pass)
- `catalog-baseline-route.log` (test absent at baseline)
- `catalog-baseline-service.sh` and `catalog-baseline-service.log` (both existing service failures reproduced)

From `backend`, with the environment above:

```bash
patterns=$(rg '^func Test' internal/service/openai_codex_models*test.go \
  internal/service/openai_group_models_catalog*test.go \
  internal/service/openai_group_models_sources_test.go \
  | sed -E 's/.*func (Test[^ (]+).*/\1/' | paste -sd '|')
go test -p 1 -tags=unit ./internal/service -run "^($patterns)$" -count=1 -v -timeout=8m
go test -p 1 -tags=unit ./internal/handler -run '^(TestCodexModels|TestCompositeCodexModels)' -count=1 -v -timeout=8m
go test -p 1 -tags=unit ./internal/server/routes -run '^TestGatewayRoutesAutomaticCodexCatalogTracksCanonicalIdentity$' -count=1 -v -timeout=8m

# Run from the original HEAD 908f72a6a backend checkout for baseline reproduction.
go test -p 1 -tags=unit ./internal/service \
  -run '^(TestConvertOpenAIModelListToCodexManifestLeavesUnsupportedBodiesUnchanged|TestNewConfiguredCodexModelDescriptorUsesProviderMetadataAndSafeFallback)$' \
  -count=1 -v -timeout=8m
```
