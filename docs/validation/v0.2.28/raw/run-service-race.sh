#!/usr/bin/env bash
set -euo pipefail
export PATH=/mnt/d/DevCache/go-mod/golang.org/toolchain@v0.0.1-go1.27.4.linux-amd64/bin:$PATH
export GOTOOLCHAIN=local GOMAXPROCS=2 GOEXPERIMENT=greenteagc,jsonv2 GIN_MODE=release
cd /mnt/c/Users/Admin/.codex/worktrees/merge-upstream-v0-2-28/sub2api/backend
go test -race -p 1 -tags=unit -count=1 -v ./internal/service -run '^Test(UltrafastScheduling|SimpleModeGroupIsolation|CandidateView|SharedCandidate|ModelCatalogStore|CompositeOwnershipUsesSharedProjectionAcrossModels|CompositeUsagePricingUsesAccountPlatformAndActualUltrafastTier|CompositePlatformQuotaPrecheckDoesNotCountRPM|OpenAIWSMergedContextWindowLifecycle|OpenAIWSHTTPBridgeDelegatedSessionCompactionDoesNotReplayOldWindowHistory)' > ../docs/validation/v0.2.28/raw/scheduling-billing-race.txt 2>&1
tail -5 ../docs/validation/v0.2.28/raw/scheduling-billing-race.txt
