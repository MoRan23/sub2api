#!/usr/bin/env bash
set -euo pipefail
export PATH="/mnt/d/DevCache/go-mod/golang.org/toolchain@v0.0.1-go1.27.4.linux-amd64/bin:$PATH"
export GOEXPERIMENT=greenteagc,jsonv2 GOTOOLCHAIN=local GOMAXPROCS=2
export GIN_MODE=release
workspace=/mnt/c/Users/Admin/.codex/worktrees/merge-upstream-v0-2-22/sub2api
output_dir="$workspace/docs/validation/v0.2.26/raw"
baseline_dir=$(< /tmp/sub2-merge026-baseline-path)
cd "$workspace/backend"
{
  date -u
  go version
  go env GOEXPERIMENT GOTOOLCHAIN GOOS GOARCH
  uname -a
  lscpu
  printf 'Baseline revision=7db118a50\nMerged upstream=f53641e53\n'
  printf 'GOMAXPROCS=%s\nBaseline directory=%s\n' "$GOMAXPROCS" "$baseline_dir"
} > "$output_dir/performance-environment.txt"

run_suite() {
  local round=$1 suite=$2 package=$3 selector=$4 duration=$5
  for revision in baseline current; do
    local source_dir="$workspace"
    local binary="/tmp/sub2-merge026-$revision-$package.test"
    if [[ "$revision" == baseline ]]; then
      source_dir="$baseline_dir"
    fi
    if [[ "$revision" == current && "$package" != apicompat ]]; then
      binary="/tmp/sub2-merge026-protocol-$package.test"
    fi
    printf 'Round %s: %s %s\n' "$round" "$revision" "$suite"
    (
      cd "$source_dir/backend"
      "$binary" \
        -test.run='^$' -test.bench="$selector" -test.benchmem \
        -test.benchtime="$duration" -test.count=1
    ) > "$output_dir/performance-$revision-$suite-r$round.txt" 2>&1
  done
}

for round in 1 2 3; do
  run_suite "$round" retry handler '^BenchmarkOpenAIResponsesRetryPreparation$' 300ms
  run_suite "$round" service service '^(BenchmarkCodexTransformRetryCPU|BenchmarkOpenAIRequestTimezoneRetryCPU|BenchmarkContentModerationInputCPU|BenchmarkCodex0169Compatibility|BenchmarkCodex0172TraceProjection|BenchmarkOpenAIWSPoolAcquire|BenchmarkOpenAIWSForwarderHotPath|BenchmarkOpenAIWSErrorEventFieldReuse)$' 300ms
  run_suite "$round" apicompat apicompat '^(BenchmarkCodex0170ExistingChatBridge|BenchmarkCodex0172StandaloneBridge)$' 300ms
  run_suite "$round" compact service '^BenchmarkCompactionTriggerLargeRequest$' 1x
done
