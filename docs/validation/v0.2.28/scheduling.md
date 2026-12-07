# v0.2.28 scheduling and billing merge

Baseline: `908f72a6ac844a564b91e553e6ec28deef79b35a`. Upstream: `aa5d53fe81509314f371d53e3b3aa6495ac88b00`.

## Merge decisions

- Composite account pools retain immutable `CandidateSet` views and copy-on-write account updates. The generic and OpenAI gateways merge only eligible platform buckets, remove duplicates, honor per-attempt denied platforms, and preserve claim-tier checks.
- OpenAI UF preference operates within those eligible candidates. Busy UF accounts can spill over to another platform while preserving the durable sticky binding. Nonmovable previous-response ownership remains authoritative. The upstream shared `attemptPreviousResponseLayer` invokes the local owner-validation and binding-preservation logic.
- `simple_mode.group_isolation` filters both candidate-cache hits and database fallback results, including snapshots published before isolation was enabled. Final hydration repeats membership validation and releases an acquired slot on failure.
- Composite ownership now needs native and wildcard claims as well as exact mappings. Results use the existing bounded, revision-fenced `ModelCatalogStore`; production resolves new models against the shared configuration projection. Returned candidate-platform slices are copied. The obsolete exact-only production resolver was removed; historical benchmark builders remain in a test-only file.
- Inflight reservations retain CandidateSet snapshots, propagate resolved routing context, and estimate the maximum eligible cross-platform cost. Async usage restores the actual quota/account platform before channel pricing.
- The new post-selection user-platform quota precheck remains a pure eligibility check and does not count RPM again. Local atomic usage receipts, Engine deduplication, dual-wallet/total-quota subscription handling, fixed fees, free Fast/UF policy, and frozen DeepSeek tool billing remain intact.

## Focused regression coverage

- `TestUltrafastSchedulingCompositePoolEligibilityAndBusyFallback`: advanced, legacy batch, and legacy priority scheduling; UF preference, busy fallback, and denied platform.
- `TestSimpleModeGroupIsolationCandidateCacheAndFallback`: candidate-cache isolation without mutating master views, plus database fallback filtering.
- `TestCompositeOwnershipUsesSharedProjectionAcrossModels`: multiple model lookups use one projection read and cannot mutate cached candidate-platform slices.
- `TestCompositeUsagePricingUsesAccountPlatformAndActualUltrafastTier`: background composite settlement, platform-scoped channel prices, actual UF tier, and free UF.
- `TestCompositePlatformQuotaPrecheckDoesNotCountRPM`: repeated denied quota checks leave both RPM counters unchanged.

## Environment and validation

WSL Ubuntu-24.04, Go 1.27.4, `GOEXPERIMENT=greenteagc,jsonv2`, `GOMAXPROCS=2`, build parallelism `-p 1`, `-tags=unit`.

Baseline service test binary compiled successfully. Only the new production ownership benchmark was copied temporarily into the baseline worktree; the file was removed after compilation. Existing baseline files were untouched.

The shared service test binary for the full focused matrix was built at 2026-12-07 11:54:17 UTC, including the compression telemetry fix. The matrix passed **629 top-level tests**, including all five new regressions. Two upstream fixtures now invalidate through `InvalidateAvailableModelsCache` when changing configuration, matching the retained bounded-cache implementation.

Unit selector:

```text
^Test.*(UltrafastScheduling|SimpleModeGroupIsolation|Composite|Inflight|UsagePricingContext|RecordUsage|FixedFee|DeepSeekTool|GrokSafety.*Billing|CodexEngine.*Billing|UserPlatformQuota|ServiceTier|FreeOpenAI|TotalQuota|GetModelPricing|ChannelPricing|ApplyChannelOverrides|MatchGroupModelPricing|OllamaTagged)
```

Evidence: [unit results](raw/scheduling-billing-unit.txt), [new regression detail](raw/scheduling-new-regressions.txt). The counts exclude subtests and refer to this selection, not the entire repository.

The focused race selection passed **30 top-level tests in 2.033s**, including candidate copy-on-write, bounded catalog publication, UF/composite selection, isolation, billing intersections, and the two merged WS context-window tests. No race was reported. Evidence: [race results](raw/scheduling-billing-race.txt), [exact race command](raw/run-service-race.sh).

After the measured ownership cache-hit optimization, the affected ownership, composite pool, cache, UF, and isolation selection passed **49 top-level tests** in both normal and race builds; the race run took **1.632s**. Evidence: [optimized unit results](raw/ownership-optimized-unit.txt), [optimized race results](raw/ownership-optimized-race.txt), [build and validation command](raw/run-service-ownership-validation.sh).

## Performance measurements

The original comparison used three alternating baseline/merged rounds, `-benchtime=1s -benchmem`, on an AMD Ryzen 7 9700X host exposed as 12 logical CPUs to WSL. All merge-team builds and tests were stopped during measurement. The full 65-case table is [initial medians](raw/performance-service-initial-medians.md); the [exact command](raw/run-service-performance.sh) and all `performance-service-{baseline,merged}-*-r{1,2,3}.txt` files preserve individual rounds.

The production ownership benchmark calls `resolveCompositeModelOwnership` directly with 2,000 accounts and 16 mappings each. It verifies that warmed lookups perform only one shared projection read. The initial median regressed from 188.2 to 231.4 ns/op, with 56 to 104 B/op and 3 to 4 allocations. The cache-hit path now constructs its key without formatted interface boxing and checks `ModelCatalogStore.Get` before constructing the miss loader. `Get` still checks TTL and updates the bounded LRU; misses retain `Load` publication fencing and shared-flight behavior. Returned pool slices remain copied.

Initial elapsed-time variation also affected unchanged TopK and legacy parsing benchmark paths. After the initial run, unrelated Chrome CPU rendering and a search process were observed consuming substantial CPU on the shared WSL host. They were left running. Longer paired measurements are used to resolve the affected comparisons; allocation counts and every round's absolute timings remain in the evidence.

The UF cases add 32 B/op for one selection result, or 64 B/op when a preferred wait result and a fallback result are both built. The upstream `AccountSelectionResult.EffectiveGroup` pointer and `SelectionCtx` interface add 24 bytes to the struct: its amd64 layout grows from 48 to 72 bytes, moving heap allocations from the 48-byte to the 80-byte size class. These fields carry the effective group and context after ClaudeCodeOnly fallback. Allocation counts remain identical; this does not add candidate account copies or I/O.

CandidateSet cache performance is covered by the repository [storage report](storage.md): `GetCandidateSnapshot` returns request-owned candidate views over shared immutable masters, measured with 2,000 accounts across 1/10/100 groups and 100 buckets at 0/50/100% sharing. The service UF benchmark additionally exercises those scheduling semantics with cached capability catalogs.

### Final paired results

The focused rerun covered 20 cases with `-benchtime=3s`, three rounds, reversing baseline/merged order in round two. It included the entire scheduling suite, both service-tier paths, WS error field reuse, legacy ingress, and four legacy identity cases. Each case or small related group ran baseline and merged consecutively. The final Linux embed build had already passed, and no merge-team builds/tests ran during these measurements. [Exact focused command](raw/run-service-performance-focused.sh); per-round process observations are `raw/performance-focused-load-r{1,2,3}.txt`.

The [final 65-case table](raw/performance-service-final-medians.md) uses the longer samples for these 20 cases and retains the original three samples for the other 45. The table identifies each sample duration. These are medians of three observations on a shared host, rather than statistical significance estimates.

| Focused path | Baseline median | Merged median | Change |
| --- | ---: | ---: | ---: |
| Production ownership | 124.6 ns | 88.3 ns | -29.1% |
| UF ordinary | 17.850 µs | 17.101 µs | -4.2% |
| UF forced | 14.923 µs | 14.518 µs | -2.7% |
| Ordinary all busy | 16.556 µs | 17.864 µs | +7.9% |
| UF all busy | 30.442 µs | 30.815 µs | +1.2% |
| UF preferred busy | 29.239 µs | 29.162 µs | -0.3% |
| Cached tier catalog | 421.9 ns | 415.2 ns | -1.6% |
| Unchanged tier body | 101.5 ns | 105.4 ns | +3.8% |
| Legacy ingress | 34.874 ms | 34.905 ms | +0.1% |
| WS error field reuse | 637.5 ns | 644.3 ns | +1.1% |

The ordinary-all-busy paired timings were 17,778→17,864, 16,556→16,416, and 16,555→17,902 ns/op. Its +7.9% median reflects the third-round increase rather than a consistent increase in all three pairs. The forced busy/fallback pairs also changed direction between rounds. The fixed 32/64-byte selection-result cost described above remained, with no increase in allocation count.

Production ownership now uses **40 B/op and 2 allocs/op**, versus baseline **56 B/op and 3 allocs/op**; every warmed run retained the one-projection-read assertion. UF allocation counts remain identical in all five cases. TopK at 256 candidates measured -0.3% for full sort and -10.8% for heap selection; the initial roughly +22% timing did not persist. Legacy identity reruns measured -4.1% to -7.9%, with identical allocation counts. The reviewed TopK, legacy identity, cached tier, unchanged-body and legacy-ingress hot implementations and fixtures are unchanged from the baseline; no additional scans, copies or I/O were introduced into these benchmark paths.

The retained broad samples cover DeepSeek text/tool/reasoning SSE and replay, large request transforms, and 16 MiB escaped WS buffers. DeepSeek non-provider compatibility drops from 3 to 2 allocations; SSE and replay allocation counts remain equal. All initial and focused per-round raw files are retained, including the pre-optimization ownership regression. Production source was frozen after the five-line cache-hit change; the affected unit/race checks and final Linux embed build passed afterward.
