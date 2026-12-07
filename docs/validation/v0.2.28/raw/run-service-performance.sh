#!/usr/bin/env bash
set -euo pipefail
export GOMAXPROCS=2 GOEXPERIMENT=greenteagc,jsonv2 GIN_MODE=release
root=/mnt/c/Users/Admin/.codex/worktrees/merge-upstream-v0-2-28/sub2api
baseline=/mnt/c/Users/Admin/.codex/worktrees/merge-upstream-v0-2-22/sub2api
binaries=/mnt/c/Users/Admin/.fastctx/world/conversations/codex-be056262/scratch
out="$root/docs/validation/v0.2.28/raw"
mkdir -p "$out"
run_suite() {
  local round=$1 suite=$2 selector=$3 duration=$4
  local revisions=(baseline merged)
  if (( round % 2 == 0 )); then revisions=(merged baseline); fi
  for revision in "${revisions[@]}"; do
    local source=$root
    if [[ "$revision" == baseline ]]; then source=$baseline; fi
    (
      cd "$source/backend"
      "$binaries/service-$revision.test" -test.run='^$' -test.bench="$selector" -test.benchmem -test.benchtime="$duration" -test.count=1
    ) > "$out/performance-service-$revision-$suite-r$round.txt" 2>&1
    printf '%s round %s %s completed\n' "$suite" "$round" "$revision"
  done
}
for round in 1 2 3; do
  run_suite "$round" deepseek '^(BenchmarkDeepSeekResponsesIdentity|BenchmarkDeepSeekResponsesHistoryUnchanged|BenchmarkDeepSeekResponsesHistoryReplay256Calls|BenchmarkDeepSeekResponsesSSETextPassThrough|BenchmarkDeepSeekResponsesSSEToolDelta|BenchmarkDeepSeekResponsesSSEReasoning|BenchmarkDeepSeekResponsesNonDeepSeekCompatibility)$' 1s
  run_suite "$round" scheduling '^(BenchmarkUltrafastSchedulingCachedCatalog|BenchmarkCompositeOwnershipProductionHotPath|BenchmarkOpenAIAccountSchedulerSelectTopK)$' 1s
  run_suite "$round" large-body '^(BenchmarkOpenAILargeNativeRequest|BenchmarkOpenAIServiceTierCachedLargeCatalog|BenchmarkOpenAIServiceTierUnchangedBody)$' 1s
  run_suite "$round" ws-hot '^(BenchmarkOpenAIWSForwarderHotPath|BenchmarkOpenAIWSErrorEventFieldReuse)$' 1s
  run_suite "$round" ws-buffer '^BenchmarkForwardingWSComparable$/bytes=16777216$/escaped=true$/legacy=false$' 1s
done
