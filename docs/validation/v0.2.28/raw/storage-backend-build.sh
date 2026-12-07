set -euo pipefail
cd /mnt/c/Users/Admin/.codex/worktrees/merge-upstream-v0-2-28/sub2api/backend
export CGO_ENABLED=0 GOTOOLCHAIN=go1.27.4 GOEXPERIMENT=greenteagc,jsonv2 GOMAXPROCS=2 GOTMPDIR=/mnt/c/Users/Admin/.fastctx/world/conversations/codex-dc3f94c0/scratch/go-tmp
go build -mod=readonly -p 1 -tags embed -o /mnt/c/Users/Admin/.fastctx/world/conversations/codex-dc3f94c0/scratch/sub2api-linux ./cmd/server
