set -euo pipefail
cd /mnt/c/Users/Admin/.codex/worktrees/merge-upstream-v0-2-28/sub2api/backend
export GOTOOLCHAIN=go1.27.4 GOEXPERIMENT=greenteagc,jsonv2 GOMAXPROCS=2 CI=1 GOTMPDIR=/mnt/c/Users/Admin/.fastctx/world/conversations/codex-dc3f94c0/scratch/go-tmp
unset SUB2API_TEST_POSTGRES_IMAGE
go test -p 1 -race -tags unit,integration ./internal/repository -run '^(TestMergeV027.*|TestSchedulerCandidatePoolConcurrentReadersAndDeletion|TestSchedulerCacheSnapshotMemoConcurrentReadersAndWriters|TestSchedulerCacheConcurrentReopenReturnsSameToken|TestGatewayCacheCompareAndBindSessionAccountID|TestConcurrentOllamaCloudUsageSaveAndDeleteSerializeGroupState)$' -count=1 -timeout=20m -v 2>&1 | tee /mnt/c/Users/Admin/.fastctx/world/conversations/codex-dc3f94c0/scratch/storage-race.log
