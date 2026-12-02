#!/usr/bin/env bash
# Baseline source preparation (Git Bash, from the existing checkout):
# mkdir -p C:/Users/Admin/.fastctx/world/conversations/codex-caed4347/scratch/merge027-baseline
# git archive 0699c4b69 backend | tar -xf - -C C:/Users/Admin/.fastctx/world/conversations/codex-caed4347/scratch/merge027-baseline
# Copy the exact scheduler_cache_write_benchmark_test.go from the merged checkout
# to the same repository package in the baseline archive. No production baseline
# source is changed. Run the following compilation commands inside Ubuntu-24.04.
set -euo pipefail
export PATH="/mnt/d/DevCache/go-mod/golang.org/toolchain@v0.0.1-go1.27.4.linux-amd64/bin:$PATH"
export GOEXPERIMENT=greenteagc,jsonv2 GOTOOLCHAIN=local GOMAXPROCS=2 CI=1
baseline=/mnt/c/Users/Admin/.fastctx/world/conversations/codex-caed4347/scratch/merge027-baseline
output=/mnt/c/Users/Admin/.fastctx/world/conversations/codex-caed4347/scratch
cd "$baseline/backend"
for package in service handler securityaudit repository; do
  go test -p 1 -tags=unit -c -o "$output/merge027-baseline-$package.test" "./internal/$package" > "$output/merge027-baseline-$package-build.log" 2>&1
done
# Merged binaries are compiled once by the main validation job with the same
# environment and -p 1 -tags=unit, into merge-v027-{package}.test. The benchmark
# runner reuses these exact binaries; it never recompiles while measuring.
