# v0.2.27 protocol packages and backend build

## 范围与环境

根据本次相对本地 `0699c4b69` 的变更选择五个底层包，以及修改过 Wire 的服务入口包；不扩展到本轮无变更的 `internal/pkg/openai`。本报告不重复 service、handler、repository 的独立验证。

WSL Ubuntu-24.04，Go 1.27.4，`GOEXPERIMENT=greenteagc,jsonv2`，`GOMAXPROCS=2`，包并行度 `-p 1`。测试使用现有本地单元测试，不调用真实模型或收费 API。编译输出位于会话 scratch，没有启动该二进制或部署服务。

## 结果

全量 unit 测试退出码 0，六个包全部通过：

| 包 | 顶层测试 | 包含子测试的通过事件 | 包报告耗时 |
| --- | ---: | ---: | ---: |
| `internal/pkg/apicompat` | 603 | 1019 | 1.697 s |
| `internal/pkg/antigravity` | 178 | 379 | 0.754 s |
| `internal/pkg/codexcontext` | 3 | 13 | 0.066 s |
| `internal/pkg/typesafe` | 6 | 69 | 0.269 s |
| `internal/pkg/websearch` | 62 | 62 | 0.160 s |
| `cmd/server` | 4 | 4 | 0.327 s |
| 合计 | 856 | 1546 | — |

没有失败、跳过或缓存复用；命令显式设置 `-count=1`。通过事件来自 `go test -json`，父测试和子测试分别计数，因此不将 1546 误报为不同顶层测试。

后端编译退出码 0，`CGO_ENABLED=0`、`-tags embed`、`-trimpath` 及 release 版本参数全部生效；构建日志无错误输出。产物为 scratch 中的 `sub2api-merge-v027`，未执行或部署。随后调度缓存采用 metadata-first 读取并修复交错写入时的 full／metadata 成对更新后，再次执行相同编译命令，最终退出码仍为 0，日志无错误输出；四项真实 Redis 定向复验见 [存储报告](storage.md)。

## 复现

在 backend 目录执行，`GOTMPDIR` 和输出文件使用会话 scratch：

```bash
export GOTOOLCHAIN=go1.27.4 GOEXPERIMENT=greenteagc,jsonv2 GOMAXPROCS=2
go test -p 1 -tags unit \
  ./internal/pkg/apicompat ./internal/pkg/antigravity \
  ./internal/pkg/codexcontext ./internal/pkg/typesafe \
  ./internal/pkg/websearch ./cmd/server \
  -count=1 -timeout=15m -json

CGO_ENABLED=0 go build -p 1 -tags embed -trimpath \
  -ldflags='-s -w -X main.Version=0.2.27 -X main.BuildType=release' \
  -o "$SCRATCH/sub2api-merge-v027" ./cmd/server
```

嵌入资源来自本次通过生产构建的前端 `internal/web/dist`。这是 Linux amd64 后端及前端嵌入构建，不是 Docker 镜像构建或发布。

日志和构建文件位于 `C:/Users/Admin/.fastctx/world/conversations/codex-0c437019/scratch/`：

- `merge-v027-protocol-packages-unit.jsonl`
- `merge-v027-protocol-packages-unit.exit`
- `merge-v027-backend-build.log`
- `merge-v027-backend-build.exit`
- `merge-v027-backend-build-paired-write.log`、`merge-v027-backend-build-paired-write.exit`：缓存最终成对写修复后的构建结果。
- `sub2api-merge-v027`

## 部署脚本检查与 Windows 行尾

WSL 直接读取 Windows 工作区时，两项 shell 检查最初报告失败：

- `docker-compose-gateway-env-test.sh` 报 `GATEWAY_MAX_BODY_SIZE` fallback 不匹配。`deploy/.env.example` 为 CRLF，awk 取出的值包含末尾 `\r`；本次 Compose 文件为 LF，精确整行匹配因此失败。
- `docker-runtime-resources-test.sh` 报 GoReleaser 缺少资源复制行。实际上 `Dockerfile.goreleaser:47` 包含 `COPY --chown=sub2api:sub2api backend/resources /app/resources`，与 `0699c4b69` 完全相同；该文件为 CRLF，`grep -Fqx` 的整行匹配同样受末尾 `\r` 影响。发布上下文也保留 `backend/resources`，没有丢失实际复制。

将两个脚本及其读取的最小文件集合复制到 scratch，仅在副本内将 CRLF 规范为 LF 后复跑：当前合并版本两项均通过，`git show 0699c4b69` 生成的基线副本两项也均通过，四次检查退出码全部为 0。这是工作区混合行尾的测试环境差异，没有修改仓库行尾、测试逻辑或 Dockerfile。

日志：`C:/Users/Admin/.fastctx/world/conversations/codex-0c437019/scratch/merge-v027-deployment-shell-lf.log`。规范化副本位于同目录的 `merge-v027-shell-lf-current/` 和 `merge-v027-shell-lf-baseline/`，只用于静态检查，未执行构建或部署。

## English summary

All unit tests passed in the five directly changed protocol/support packages and the changed server entrypoint: 856 top-level tests, or 1546 passing events when subtests are included. No test failed or skipped, and the run disabled test-cache reuse. Tests used Go 1.27.4 with greenteagc/jsonv2, two Go processors and one package at a time.

The backend build passed with exit code 0 and no error output. The same build passed again after the final metadata-first scheduler cache and paired-payload write fixes. It uses the validated frontend output, CGO disabled, the embed tag and release version 0.2.27. It writes a Linux amd64 executable to the isolated scratch directory without starting or deploying it.

The deployment Gateway-environment and runtime-resource shell checks also pass for both the merged version and the original baseline when their input files use LF in isolated scratch copies. Initial working-tree failures came from exact-line comparisons against CRLF files, not a missing fallback value or resource COPY. Repository files and line endings were left unchanged.
