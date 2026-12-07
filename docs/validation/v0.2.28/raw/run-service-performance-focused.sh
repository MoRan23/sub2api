#!/usr/bin/env bash
set -euo pipefail
export GOMAXPROCS=2 GOEXPERIMENT=greenteagc,jsonv2 GIN_MODE=release
scratch=/mnt/c/Users/Admin/.fastctx/world/conversations/codex-be056262/scratch
merged=/mnt/c/Users/Admin/.codex/worktrees/merge-upstream-v0-2-28/sub2api
baseline=/mnt/c/Users/Admin/.codex/worktrees/merge-upstream-v0-2-22/sub2api
raw="$merged/docs/validation/v0.2.28/raw"
run_suite() {
  local suite="$1" selector="$2" round="$3" revision
  local revisions=(baseline merged)
  if [[ "$round" == 2 ]]; then revisions=(merged baseline); fi
  for revision in "${revisions[@]}"; do
    local binary="$scratch/service-baseline.test" worktree="$baseline"
    if [[ "$revision" == merged ]]; then binary="$scratch/service-merged-optimized.test"; worktree="$merged"; fi
    (cd "$worktree/backend" && "$binary" -test.run='^$' -test.bench="$selector" -test.benchmem -test.benchtime=3s -test.count=1) > "$raw/performance-focused-$revision-$suite-r$round.txt" 2>&1
    echo "$suite round $round $revision completed"
  done
}
for round in 1 2 3; do
  {
    date -u
    ps -eo pid,comm,pcpu,pmem --sort=-pcpu | sed -n '1,12p'
  } > "$raw/performance-focused-load-r$round.txt"
  run_suite ownership '^BenchmarkCompositeOwnershipProductionHotPath$' "$round"
  for scenario in ordinary forced ordinary_all_busy forced_all_busy forced_preferred_busy; do
    run_suite "uf-$scenario" "^BenchmarkUltrafastSchedulingCachedCatalog$/^$scenario\$" "$round"
  done
  run_suite topk '^BenchmarkOpenAIAccountSchedulerSelectTopK$' "$round"
  run_suite tier-cache '^BenchmarkOpenAIServiceTierCachedLargeCatalog$' "$round"
  run_suite tier-body '^BenchmarkOpenAIServiceTierUnchangedBody$' "$round"
  run_suite ws-error '^BenchmarkOpenAIWSErrorEventFieldReuse$' "$round"
  run_suite legacy-ingress '^BenchmarkOpenAILargeNativeRequest$/^legacy_ingress$' "$round"
  run_suite identity-legacy '^BenchmarkDeepSeekResponsesIdentity$/^(thread_header|session_header)$/^(small|large_2MiB)$/^legacy$' "$round"
done
