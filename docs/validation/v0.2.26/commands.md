# Additional reproduction commands / 补充复现命令

Run from `backend/` in Linux unless otherwise stated. Protocol, moderation, admin, frontend and benchmark commands are recorded in their own reports in this directory.

```bash
export PATH=/mnt/d/DevCache/go-mod/golang.org/toolchain@v0.0.1-go1.27.4.linux-amd64/bin:$PATH
export GOEXPERIMENT=greenteagc,jsonv2 GOTOOLCHAIN=local GOMAXPROCS=2

go test -p 1 -tags=unit ./internal/config ./internal/pkg/antigravity -count=1 -timeout=5m
go test -p 1 -tags=unit ./internal/server -run '^TestAPIContracts$' -count=1 -timeout=5m

# Exact names from pricing_service, oauth_refresh_api, grok_free_quota_gate,
# ratelimit_cn_frequency_429 and composite_platform test files.
go test -p 1 -tags=unit ./internal/service \
  -run "$(cat ../docs/validation/v0.2.26/raw/root-service-test-pattern.txt)" \
  -count=1 -timeout=5m -v

CGO_ENABLED=0 go build -buildvcs=false -p 1 -trimpath \
  -o /tmp/sub2-merge026-server ./cmd/server
/tmp/sub2-merge026-server -version
```

`-buildvcs=false` is used only for this local cross-host build: the Windows Git worktree metadata has a Windows absolute path that Linux Git cannot resolve. Release builds keep the repository's existing build configuration.

## Baseline export / 基线导出

Windows Git exports the exact tracked baseline, including the backend resource fixtures. Extract it outside the working checkout, then compile the service, handler and apicompat test binaries with the same Go version and flags. The new upstream Compact benchmark fixture is copied into this exported baseline for an identical-input comparison; no baseline production code is modified. Tests comparing existing failures run with their package directory as the working directory.

```bash
git archive --format=tar -o /path/to/baseline.tar 7db118a50 backend
mkdir /path/to/baseline
tar -xf /path/to/baseline.tar -C /path/to/baseline
# Copy backend/internal/service/openai_compact_memory_test.go from the merge
# into the same location in this export for the shared Compact benchmark.
cd /path/to/baseline/backend
go test -p 1 -tags=unit -c -o /tmp/sub2-merge026-baseline-service.test ./internal/service
go test -p 1 -tags=unit -c -o /tmp/sub2-merge026-baseline-handler.test ./internal/handler
go test -p 1 -tags=unit -c -o /tmp/sub2-merge026-baseline-apicompat.test ./internal/pkg/apicompat
```

基线为 `7db118a50` 的已跟踪源码，导出目录位于工作树外。最初从 backend 根目录直接运行 service 测试二进制导致相对价格 fixture 路径错误；改用 `backend/internal/service` 后同一批测试通过，不涉及产品代码修复。
