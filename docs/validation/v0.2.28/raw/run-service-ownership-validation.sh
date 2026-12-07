#!/usr/bin/env bash
set -euo pipefail
export PATH=/mnt/d/DevCache/go-mod/golang.org/toolchain@v0.0.1-go1.27.4.linux-amd64/bin:$PATH
export GOTOOLCHAIN=local GOMAXPROCS=2 GOEXPERIMENT=greenteagc,jsonv2 GIN_MODE=release
cd /mnt/c/Users/Admin/.codex/worktrees/merge-upstream-v0-2-28/sub2api/backend
scratch=/mnt/c/Users/Admin/.fastctx/world/conversations/codex-be056262/scratch
raw=../docs/validation/v0.2.28/raw
selector='^Test(ResolveCompositeModelOwnership|CompositePool|CompositeOwnership|ModelCatalogStore|UltrafastScheduling|SimpleModeGroupIsolation)'
date -u

go test -p 1 -tags=unit -c -o "$scratch/service-merged-optimized.test" ./internal/service
"$scratch/service-merged-optimized.test" -test.run="$selector" -test.count=1 -test.v > "$raw/ownership-optimized-unit.txt" 2>&1
tail -2 "$raw/ownership-optimized-unit.txt"
go test -race -p 1 -tags=unit -count=1 -v ./internal/service -run "$selector" > "$raw/ownership-optimized-race.txt" 2>&1
tail -2 "$raw/ownership-optimized-race.txt"
date -u
