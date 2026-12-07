set -euo pipefail
export GOTOOLCHAIN=go1.27.4 GOEXPERIMENT=greenteagc,jsonv2 GOMAXPROCS=2 GOTMPDIR=/mnt/c/Users/Admin/.fastctx/world/conversations/codex-dc3f94c0/scratch/go-tmp
variant=$1
worktree=merge-upstream-v0-2-22
if [ "$variant" = merged ]; then worktree=merge-upstream-v0-2-28; fi
cd "/mnt/c/Users/Admin/.codex/worktrees/$worktree/sub2api/backend"
go test -mod=readonly -p 1 -tags unit -c ./internal/repository -o "/mnt/c/Users/Admin/.fastctx/world/conversations/codex-dc3f94c0/scratch/repository-$variant.test"
