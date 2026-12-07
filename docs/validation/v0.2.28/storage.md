# v0.2.28 storage validation / 存储验证

## 合并范围

- 基线：本地 `908f72a6a`，上游 `aa5d53fe8`，共同祖先 `4f41f253f`。
- 账号批量编辑先构造 Ollama `api_base_urls` 同步表达式，再套用本地 OAuth 凭证模式与 Codex 模型目录保护；保留 NULL-safe 身份变更判断。
- 调度缓存保留精简候选投影、不可变共享对象、版本失效、成对 full/metadata 写入与 LastUsed sidecar。新增 account mode、协议、协议基址、Ollama 白名单／用量和 Grok 用量快照；不恢复旧 fingerprint mode/seed。
- 普通与 TLS 上游传输均保留 host validator，再连接 gzip 包装和 Grok fallback。
- 用户列表保留双钱包余额排序、提示词审计限制，并合入按业务时区的当日／滚动 30 天用量排序及索引驱动的最近使用时间查询。
- 新增 `243_ollama_cloud_channel_monitor_provider.sql`，仅扩展两张渠道监控表的 provider CHECK。两个原有 `243_*` 文件名不变；迁移 242 删除的平台 CHECK 保持删除，历史 SQL 和校验和兼容规则不变。

## 环境与生成

- WSL Ubuntu-24.04，Go 1.27.4，`GOEXPERIMENT=greenteagc,jsonv2`，`GOMAXPROCS=2`，`-p 1`。
- 现有 integration harness 创建独立 `postgres:18.1-alpine3.23`、`redis:8.4-alpine` 容器；数据库与 Redis 地址仅取自测试容器，Redis 使用每测试命名空间。升级测试另建独立 PostgreSQL 容器。
- `CI=1` 且取消 `SUB2API_TEST_POSTGRES_IMAGE` 覆盖。Docker 地址为本机 `unix:///var/run/docker.sock`。
- Ent 使用现有 v0.14.5 与 Go 1.27.4 重新生成。工作区直接生成遇到 Windows 文件映射占用错误后，在会话 scratch 的模块副本成功生成，递归 diff 与工作区 Ent 完全相同。最终仅两个 provider schema 与三个生成文件变化，保留所有本地字段。

## 已完成验证

| 检查 | 结果 |
| --- | --- |
| `TestOllamaCloudMonitorProviderMigration` | PASS，0.040 秒；仅两项 provider CHECK、无 DML、无平台 CHECK 重建。 |
| 独立迁移集成测试 | 4 个顶层测试全部 PASS，13.821 秒，无跳过。 |
| fresh install / restart | 完整迁移通过，三条不同文件名的 243 记录共存，重复启动不改变 ledger。 |
| 当前本地状态升级 | 从除新迁移以外的全部现有 SQL 建库；仅增加一条 ledger，旧 checksum/applied_at、双钱包用户及监控／模板完整行保持不变。 |
| provider / replay | 两张表接受 `ollama_cloud`、拒绝 `typesafe`；直接执行新 SQL 两次及重复启动均通过，约束保持 validated。 |
| concurrent runner | 两实例通过现有 advisory-lock 测试，最终 schema 与 ledger 一致。 |
| 仓库主回归（unit + integration） | 214 个顶层测试、含子项 347 项全部 PASS，37.109 秒，无跳过。覆盖缓存投影／共享／失效／成对写、LastUsed、CAS、Ollama、凭证保护、gzip／代理／TLS、用户双钱包及提示词审计状态。 |
| AccountRepoSuite / UserRepoSuite 定向回归 | 两个 suite、含子项 22 项全部 PASS，11.727 秒，无跳过。覆盖旧快照身份保护、OAuth 模式切换、批量凭证合并、双钱包排序、最近使用时间，以及分页前计算的当日／30 天用量排序。 |
| 定向 race | 9 个顶层测试全部 PASS，9.453 秒，无 race 报告；覆盖四项 `TestMergeV027*`、Ollama 并发保存／删除、sticky CAS、共享候选读／删除、memo 并发读写及桶重开竞争。 |
| 最终 Linux embed build | PASS，退出码 0；`CGO_ENABLED=0`，使用已有 `backend/internal/web/dist`，包含最终 forwarding、Engine/composite handler 修正及随后 5 行 ownership 命中优化；优化后再次构建成功（`j-mu62oc`）。 |

缓存性能比较完成：12 个既有子用例三轮交替运行；另对两项有明显波动的热读用例做三轮 3 秒精确复测。初轮与复测原始数据分别保留。

新增集成覆盖位于 `backend/internal/repository/migrations_merge_v0228_integration_test.go`；Ollama 批量协议基址／NULL 身份回归位于既有 Ollama 集成测试；Codex 目录保护测试增加非空 base URL，覆盖两个行为交叉。

## 缓存性能

基线从原工作树 `merge-upstream-v0-2-22/sub2api`（`908f72a6a`）编译；合并版本从本工作树编译，该轮服务代码完成后刷新合并二进制。两者均用 Go 1.27.4、greenteagc/jsonv2、`GOMAXPROCS=2`、`-p 1 -tags unit`。所有编译、测试停止后串行运行：第 1／3 轮 baseline → merged，第 2 轮 merged → baseline，每项 1 秒。以下均为三轮中位数，时间单位 ns/op。

`ReadSharing` 与 `SharingModes` 实际调用当前 `GetCandidateSnapshot`，返回 `service.CandidateSet`。缓存命中时经 `resolveSchedulerCandidates` 创建本次调用独占的候选 views，继续共享已发布的账号母本；100% 共享 warm 每次读 100 桶，共 200,000 account-views/op。因此本组覆盖 CandidateSet／shared candidate view 的分配与读取成本。随后服务层 ownership 命中优化不在这些仓库缓存基准的调用路径中。

| 用例（2,000 账号） | 基线时间 | 合并时间 | 变化 | 基线 B/op | 合并 B/op | 基线 allocs/op | 合并 allocs/op |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| read，1 group | 135,498 | 151,827 | +12.1% | 50,784 | 50,784 | 64 | 64 |
| read，10 groups | 137,122 | 143,795 | +4.9% | 50,784 | 50,784 | 64 | 64 |
| read，100 groups | 140,557 | 147,884 | +5.2% | 50,784 | 50,784 | 64 | 64 |
| 100 groups，0% 共享 warm | 4,717,728 | 5,165,599 | +9.5% | 211,426 | 211,426 | 6,404 | 6,404 |
| 100 groups，0% 共享 cold | 72,351,582 | 72,279,514 | -0.1% | 14,733,374 | 14,734,088 | 161,464 | 161,466 |
| 100 groups，50% 共享 warm | 10,505,167 | 11,336,001 | +7.9% | 2,621,037 | 2,621,033 | 6,404 | 6,404 |
| 100 groups，50% 共享 cold | 2,738,981,977 | 2,543,777,740 | -7.1% | 2,556,150,264 | 2,556,145,464 | 2,179,293 | 2,179,295 |
| 100 groups，100% 共享 warm | 14,092,207 | 15,546,585 | +10.3% | 5,078,636 | 5,078,638 | 6,404 | 6,404 |
| 100 groups，100% 共享 cold | 5,154,231,429 | 5,279,958,053 | +2.4% | 5,099,271,840 | 5,099,311,936 | 4,201,435 | 4,201,461 |
| write，0% 变化 | 84,293,915 | 86,344,284 | +2.4% | 53,564,904 | 53,565,243 | 114,692 | 114,693 |
| write，1% 变化 | 84,037,631 | 87,329,150 | +3.9% | 53,854,018 | 53,853,212 | 115,533 | 115,532 |
| write，100% 变化 | 134,540,742 | 128,231,106 | -4.7% | 82,725,622 | 82,723,121 | 194,489 | 194,488 |

共享扫描每个 op 读取 100 个桶；cold 每次新建进程内缓存，累计分配包括 miniredis。100 分组读侧 decoded retained heap 为 47,913,848 → 47,926,960 B（+0.027%）。三种写入场景的账号 SET/op 保持 0／40／4,000，写入载荷保持 0／213,906／21,413,358 B/op，MGET/op 保持 32／32／16。

初轮 read/1-group 与 100%-shared/warm 的时间中位数分别增加 12.1%／10.3%，但每轮方向不一致。检查确认 `GetCandidateSnapshot` 的缓存命中分支、账号共享池与 LastUsed 读取路径相对基线没有代码变化；本次新增投影字段位于编码阶段，未进入上述命中循环。随后只精确选择这两个子用例，每项 3 秒，再按相同顺序跑三轮，得到下表；未为时间波动修改生产代码。

| 精确复测用例 | 基线第 1／2／3 轮 ns/op | 合并第 1／2／3 轮 ns/op | 基线 → 合并中位数 | 变化 |
| --- | --- | --- | --- | ---: |
| read，1 group | 151,541 / 138,940 / 151,579 | 136,575 / 161,310 / 140,286 | 151,541 → 140,286 | -7.4% |
| 100 groups，100% 共享 warm | 14,899,197 / 16,370,395 / 13,901,249 | 13,913,209 / 14,857,576 / 16,102,369 | 14,899,197 → 14,857,576 | -0.3% |

复测 read 保持 50,784 B/op、64 allocs/op；warm 保持约 5,078,636 B/op、6,404 allocs/op。初轮两个较大的时间增量在更长、隔离的样本中未持续出现。其余初轮数据保留为原始观察，未被复测覆盖。

- [初轮全部中位数](raw/storage-perf-medians.json)、[精确复测中位数](raw/storage-perf-focused-medians.json)
- [编译脚本](raw/storage-perf-build.sh)、[初轮脚本](raw/storage-perf-run.sh)、[精确复测脚本](raw/storage-perf-focused-run.sh)
- 原始输出：`raw/storage-perf-{baseline,merged}-r{1,2,3}.txt` 与 `raw/storage-perf-focused-{baseline,merged}-r{1,2,3}.txt`。复制入库时仅去除行末空白，测量值保持原样。

## 复现命令

在 backend 目录使用上述环境变量执行：

```bash
go test -p 1 ./migrations -run TestOllamaCloudMonitorProviderMigration -count=1 -v

CGO_ENABLED=0 GOTOOLCHAIN=go1.27.4 GOEXPERIMENT=greenteagc,jsonv2 GOMAXPROCS=2 \
  go build -mod=readonly -p 1 -tags embed \
  -o /mnt/c/Users/Admin/.fastctx/world/conversations/codex-dc3f94c0/scratch/sub2api-linux ./cmd/server

# 独立编译迁移 runner 与现有 harness，服务层尚在合并时也能执行。
go test -p 1 -tags integration \
  internal/repository/migrations_runner.go \
  internal/repository/integration_harness_test.go \
  internal/repository/migrations_merge_v028_integration_test.go \
  internal/repository/migrations_schema_integration_test.go \
  internal/repository/migrations_merge_v0228_integration_test.go \
  -run '^(TestMergeV0228|TestMigrationsRunner_(ConcurrentInstancesSerializeOnSessionLock|IsIdempotent_AndSchemaIsUpToDate))' \
  -count=1 -timeout=20m -v
```

日志与复现脚本：`C:/Users/Admin/.fastctx/world/conversations/codex-dc3f94c0/scratch/`，包含 `migrations-unit.sh`、`migrations-integration.sh`、`migrations-integration.log`、`storage-integration.sh`、`storage-integration.log`、`storage-suites.log`、`storage-race.sh`、`storage-race.log`。

## English summary

Storage conflict resolution preserves the local credential guards, compact immutable scheduler cache, paired metadata/full writes, LastUsed sidecar, dual-wallet ordering, and upstream host validation. Ollama protocol/usage projections and usage sorting are merged. Ent regeneration matches the final workspace exactly. The new migration extends only the two monitor provider checks; all three distinct 243 filenames coexist without changing historical SQL. The migration unit check and four isolated PostgreSQL/Redis migration integration tests passed, covering fresh install, current-state upgrade, replay, provider constraints, ledger/row preservation, and concurrent startup locks.

Repository unit/integration validation passed 214 top-level tests (347 including subtests), and the selected Account/User suites passed 22 entries including subtests. Nine targeted race tests passed, including all four existing v0.2.27 cache/CAS regressions. All runs used fresh test containers and reported no skips.

The final Linux backend build passed with CGO disabled, Go 1.27.4, greenteagc/jsonv2, and the embed tag, including a successful rebuild after the ownership-cache hit optimization. It uses the existing frontend bundle in `backend/internal/web/dist`; the executable is stored in the session scratch directory.

Twelve cache cases completed three alternating 1-second baseline/merged rounds without concurrent builds or tests. Allocations, account-write counts and payload bytes stayed essentially unchanged. Two initially slower warm-read cases were checked against the unchanged cache-hit code and repeated alone for three 3-second rounds: their median time changes were -7.4% and -0.3%, with unchanged allocation counts. Both initial and focused outputs are retained above.
