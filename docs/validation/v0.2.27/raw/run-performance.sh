#!/usr/bin/env bash
set -euo pipefail
export PATH="/mnt/d/DevCache/go-mod/golang.org/toolchain@v0.0.1-go1.27.4.linux-amd64/bin:$PATH"
export GOEXPERIMENT=greenteagc,jsonv2 GOTOOLCHAIN=local GOMAXPROCS=2 GIN_MODE=release
workspace=${WORKSPACE:-/mnt/c/Users/Admin/.codex/worktrees/merge-upstream-v0-2-22/sub2api}
baseline_dir=${BASELINE_DIR:-/mnt/c/Users/Admin/.fastctx/world/conversations/codex-caed4347/scratch/merge027-baseline}
baseline_bins=${BASELINE_BIN_DIR:-/mnt/c/Users/Admin/.fastctx/world/conversations/codex-caed4347/scratch}
merged_bins=${MERGED_BIN_DIR:-/mnt/c/Users/Admin/.fastctx/world/conversations/codex-3d9e8a89/scratch}
output_dir=${OUTPUT_DIR:-"$workspace/docs/validation/v0.2.27/raw"}
mkdir -p "$output_dir"
{
  date -u
  go version
  go env GOEXPERIMENT GOTOOLCHAIN GOOS GOARCH GOCACHE GOMODCACHE
  uname -a
  lscpu
  printf 'Baseline=0699c4b69\nUpstream=4f41f253f\nGOMAXPROCS=%s\n' "$GOMAXPROCS"
  printf 'Baseline archive=%s\nMerged working tree=%s\n' "$baseline_dir" "$workspace"
  printf 'Baseline contains the identical scheduler_cache_write_benchmark_test.go fixture added for this comparison.\n'
} > "$output_dir/performance-environment.txt"
run_suite() {
  local round=$1 suite=$2 package=$3 selector=$4 duration=$5
  local revisions=(baseline merged)
  if (( round % 2 == 0 )); then revisions=(merged baseline); fi
  for revision in "${revisions[@]}"; do
    local source_dir="$workspace" binary="$merged_bins/merge-v027-$package.test"
    if [[ "$revision" == baseline ]]; then
      source_dir="$baseline_dir"
      binary="$baseline_bins/merge027-baseline-$package.test"
    fi
    printf 'Round %s: %s %s\n' "$round" "$revision" "$suite"
    (
      cd "$source_dir/backend"
      "$binary" -test.run='^$' -test.bench="$selector" -test.benchmem -test.benchtime="$duration" -test.count=1
    ) > "$output_dir/performance-$revision-$suite-r$round.txt" 2>&1
  done
}
for round in 1 2 3; do
  run_suite "$round" retry handler '^BenchmarkOpenAIResponsesRetryPreparation$/././after$' 300ms
  run_suite "$round" codex service '^BenchmarkCodexTransformRetryCPU$/./././sparse$' 300ms
  run_suite "$round" timezone service '^BenchmarkOpenAIRequestTimezoneRetryCPU$/././sources_only$' 300ms
  run_suite "$round" moderation service '^BenchmarkContentModerationInputCPU$/././shared$' 300ms
  run_suite "$round" audit securityaudit '^BenchmarkPromptAuditMemory$/./(1048576|8388608)$/keyword$|combination$|snapshot$' 300ms
  run_suite "$round" ws service '^(BenchmarkOpenAIWSPoolAcquire|BenchmarkOpenAIWSForwarderHotPath|BenchmarkOpenAIWSErrorEventFieldReuse|BenchmarkForwardingWSComparable)$' 300ms
  run_suite "$round" compact service '^BenchmarkCompactionTriggerLargeRequest$' 1x
  run_suite "$round" cache-write repository '^BenchmarkSchedulerCacheWriteChanges$' 300ms
  run_suite "$round" cache-read repository '^BenchmarkSchedulerCacheReadSharing$' 300ms
  run_suite "$round" cache-sharing repository '^BenchmarkSchedulerCacheSharingModes$/.*_warm$' 300ms
 done
