#!/usr/bin/env bash
set -euo pipefail
export PATH="/mnt/d/DevCache/go-mod/golang.org/toolchain@v0.0.1-go1.27.4.linux-amd64/bin:$PATH"
export GOEXPERIMENT=greenteagc,jsonv2 GOTOOLCHAIN=local GOMAXPROCS=2 GIN_MODE=release
workspace=/mnt/c/Users/Admin/.codex/worktrees/merge-upstream-v0-2-22/sub2api
baseline_dir=/mnt/c/Users/Admin/.fastctx/world/conversations/codex-caed4347/scratch/merge027-baseline
baseline_bins=/mnt/c/Users/Admin/.fastctx/world/conversations/codex-caed4347/scratch
merged_bins=/mnt/c/Users/Admin/.fastctx/world/conversations/codex-3d9e8a89/scratch
output_dir="$workspace/docs/validation/v0.2.27/raw"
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
    printf 'Final round %s: %s %s\n' "$round" "$revision" "$suite"
    (
      cd "$source_dir/backend"
      "$binary" -test.run='^$' -test.bench="$selector" -test.benchmem -test.benchtime="$duration" -test.count=1
    ) > "$output_dir/performance-final-$revision-$suite-r$round.txt" 2>&1
  done
}
for round in 1 2 3; do
  run_suite "$round" cache-write repository '^BenchmarkSchedulerCacheWriteChanges$' 1s
  run_suite "$round" retry handler '^BenchmarkOpenAIResponsesRetryPreparation$/8192KiB/./after$' 1s
  run_suite "$round" codex service '^BenchmarkCodexTransformRetryCPU$/././attempts_1$/sparse$' 1s
  run_suite "$round" moderation service '^BenchmarkContentModerationInputCPU$/8MiB/text/shared$' 1s
  run_suite "$round" ws-hot service '^(BenchmarkOpenAIWSForwarderHotPath|BenchmarkOpenAIWSErrorEventFieldReuse)$' 1s
  run_suite "$round" ws-buffer service '^BenchmarkForwardingWSComparable$/bytes=16777216$/escaped=true$/legacy=false$' 1s
 done
