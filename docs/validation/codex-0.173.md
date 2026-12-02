# Codex 0.173 adaptation validation / 适配验证

Date: 2026-12-02 (Asia/Shanghai). Baseline: `71c71b82334fb39705d9e96881a8145786a4ad2b`.
Source: local `D:/Code/codex/codex`, Rust workspace version 0.173.0; no Git history in this source archive.

## Scope and source checks / 范围与来源检查

- Four standalone 6.1/6.2 descriptors and 12 non-Daybreak entries compared field-by-field with `codex-rs/models-manager/models.json`.
- Both Daybreak entries compared as complete JSON objects with the baseline and retained unchanged.
- Documented local exceptions: legacy `base_instructions`, `available_access_programs`, existing nullable compatibility fields, and GPT-6.2 Sol audio modality. Main templates remain equal to their existing runtime sources.
- Full and compact catalogs each contain 14 unique slugs. Compact resources omit main instructions and the legacy duplicate while retaining capability fields, subprompts and explicit nulls.
- Live account catalogs remain preferred. The bundled catalog primarily affects fallback, incomplete third-party descriptors and synthesized catalogs; it does not overwrite complete live descriptors or grant account access.

## Results / 结果

| Check | Result |
| --- | --- |
| `internal/pkg/openai` tests | Pass |
| `internal/pkg/apicompat` full tests with race | Pass |
| Service targeted tests | Pass, 325 top-level tests / 890 including subtests; zero skips |
| Service targeted race | Pass, 79 top-level tests / 269 including subtests; zero skips |
| PostgreSQL 18.1 + Redis 8.4 metadata/catalog roundtrip | Pass; temporary testcontainers, existing migrations applied |
| Backend server build | Pass; Go 1.27.4, `greenteagc,jsonv2` |
| Telemetry API/page + locale tests | Pass, 27 tests |
| Codex exports + metadata display + config helper tests | Pass, 78 tests |
| Frontend production build | Pass; includes locale check and `vue-tsc -b` |
| Frontend changed-file ESLint, Go formatting, diff whitespace | Pass |
| Alternating three-round benchmarks | Pass; allocations unchanged, focused longer catalog rerun found no stable regression |

The first service run exposed loss of the local Sol audio extension during source synchronization. The three affected resources retain that extension again; existing audio routing tests were not weakened. A second failure, `TestCodexAliasFailoverMappingHonorsModelRouting`, reproduced on the unchanged baseline: it expected `medium`, although the baseline Astra default was already `low`. Only that stale expectation was corrected; routing and isolation assertions remain.

初轮音频回归已通过保留本地兼容字段修复。别名路由测试的旧档位断言在原始基线也失败，本轮只修正断言，未改变对应业务逻辑。

## Reproduction / 复现命令

Run backend commands in `backend/` under WSL, using Go 1.27.4:

```bash
export GOEXPERIMENT=greenteagc,jsonv2 GOTOOLCHAIN=local GOMAXPROCS=2
go test -p 1 ./internal/pkg/openai -count=1 -timeout=3m
go test -p 1 -race ./internal/pkg/apicompat -count=1 -timeout=5m
go test -tags=unit -p 1 ./internal/service \
  -run '^Test(BuildCodexCLIUserAgent|CodexCanonical|CodexVersionConstants|Codex017[0-3]|CodexTelemetry|CodexWireProfile|UserCatalog|BundledCodexModelDefaults|GPT6[12]|CodexCatalog|OpenAIGroupCatalog|FinalizeOpenAIOAuthResponsesRequest|OpenAIOAuthIdentityFork|BuildCodexModelsManifest|CompleteAPIKeyCodexManifest|Astra.*(Catalog|Capabilities)|CodexAlias)' \
  -count=1 -timeout=6m -v
go test -tags=unit -p 1 -race ./internal/service \
  -run '^Test(Codex017[123]|CodexTelemetry(Coverage.*|ClientOnly.*|DisableCancels.*|NativeHTTPPreserves.*)|FinalizeOpenAIOAuthResponsesRequest|OpenAIWSNative|OpenAIWSHTTPBridge|CodexCatalog|UserCatalog|BundledCodexModelDefaults|OpenAIOAuthIdentityFork)' \
  -count=1 -timeout=6m -v
CI=true go test -p 1 -tags=integration ./internal/repository \
  -run '^TestCodexWebSearchProviderMetadataPostgresRedisRoundTrip$' -count=1 -v -timeout=8m
CGO_ENABLED=0 go build -p 1 -trimpath -o "$scratch/sub2api-codex173" ./cmd/server
```

The actual non-race service run used a `go test -tags=unit -p 1 -c` binary with the same `-test.run`, `-test.count`, `-test.timeout` and `-test.v` options. The same binary is reused for benchmarks. No production DSN or live upstream credentials are supplied.

From `frontend/`:

```bash
pnpm exec vitest run src/api/__tests__/admin.codexTelemetry.spec.ts src/views/admin/__tests__/CodexTelemetryObservations.spec.ts src/i18n/__tests__/localeKeyCompleteness.spec.ts
pnpm exec vitest run src/components/keys/__tests__/UseKeyModal.spec.ts src/utils/__tests__/ccswitchImport.spec.ts src/views/admin/__tests__/CodexOutboundMetadataDetails.spec.ts
pnpm exec vitest run src/utils/__tests__/codexCatalogConfig.spec.ts
NODE_OPTIONS=--max-old-space-size=6144 pnpm run build
pnpm exec eslint src/api/admin/codexTelemetry.ts src/api/__tests__/admin.codexTelemetry.spec.ts src/views/admin/__tests__/CodexTelemetryObservations.spec.ts src/i18n/locales/zh/admin/fingerprintObservation.ts src/i18n/locales/en/admin/fingerprintObservation.ts
```

Exports explicitly assert disabled analytics and all three OTEL exporters. The coverage additions report `awaiting_source`; no client-only events are fabricated.

## Performance / 性能

Export only tracked baseline backend files with `git archive 71c71b823 backend`, build baseline and current service test binaries with `-tags=unit`, then alternate baseline/current three times with other builds stopped:

```bash
GOMAXPROCS=1 taskset -c 2 "$scratch/codex173-baseline-service.test" -test.run='^$' -test.bench='^(BenchmarkCodex0169Compatibility|BenchmarkGroupCatalogRepresentationComparison)$' -test.benchmem -test.benchtime=500ms
GOMAXPROCS=1 taskset -c 2 "$scratch/codex173-current-service.test" -test.run='^$' -test.bench='^(BenchmarkCodex0169Compatibility|BenchmarkGroupCatalogRepresentationComparison)$' -test.benchmem -test.benchtime=500ms
```

Medians of three alternating baseline/current runs. Request normalization and fingerprint rows use 500 ms per sample. Catalog rows use the focused 3 s rerun, reversing version order in round 2.

| Benchmark | Baseline ns/op | Current ns/op | Change | B/op before → after | allocs/op before → after |
| --- | ---: | ---: | ---: | ---: | ---: |
| Codex0169Compatibility/normalize/65536 | 47,816 | 47,444 | -0.78% | 9,704 → 9,704 | 165 → 165 |
| Codex0169Compatibility/fingerprint/65536 | 49,377 | 48,385 | -2.01% | 8,328 → 8,328 | 156 → 156 |
| Codex0169Compatibility/normalize/1048576 | 483,942 | 419,325 | -13.35% | 9,704 → 9,704 | 165 → 165 |
| Codex0169Compatibility/fingerprint/1048576 | 443,283 | 416,678 | -6.00% | 8,328 → 8,328 | 156 → 156 |
| Codex0169Compatibility/normalize/8388608 | 3,346,862 | 3,065,328 | -8.41% | 9,737 → 9,734 | 165 → 165 |
| Codex0169Compatibility/fingerprint/8388608 | 3,230,321 | 3,101,434 | -3.99% | 8,328 → 8,328 | 156 → 156 |
| GroupCatalogRepresentationComparison/baseline_rebuild | 2,989,827 | 3,051,110 | +2.05% | 1,463,437 → 1,463,436 | 85 → 85 |
| GroupCatalogRepresentationComparison/cached_304 | 37,963 | 38,023 | +0.16% | 27,320 → 27,320 | 40 → 40 |

Initial 500 ms catalog samples fluctuated substantially: cached-304 median +25.23%, with baseline samples 63,527 / 36,060 / 35,455 ns and current samples 81,442 / 35,689 / 45,159 ns. The longer follow-up measured baseline 40,081 / 37,963 / 34,319 ns and current 38,023 / 38,598 / 34,067 ns (+0.16% median). Rebuild follow-up samples were baseline 3,251,140 / 2,980,856 / 2,989,827 ns and current 3,296,039 / 3,051,110 / 2,796,761 ns (+2.05% median). All allocation counts are unchanged. No stable slowdown was reproduced; timing reductions in unchanged request paths are treated as run variation, not a claimed optimization.

本轮未增加逐请求数据库查询或完整正文复制。目录仍按原有缓存策略工作；基准中的耗时改善不作为新增优化宣传。

## Boundaries / 验证边界

No full-repository suite or live browser acceptance run. No Engine modification, production change, deployment, real model request or paid search. Existing 17 untracked investigation artifacts are preserved. No migration or new database field is required.

Final commit, push result and the actual remote CI state are reported in the delivery message after publication; local passing checks are recorded separately from remote CI.
