# v0.2.27 storage validation / 存储验证

## 环境与隔离

- 源码基线：本地 `0699c4b69`，合入上游 `4f41f253f` 的工作区。
- WSL Ubuntu-24.04，Go 1.27.4，`GOEXPERIMENT=greenteagc,jsonv2`，`GOMAXPROCS=2`，包并行度 `-p 1`。
- Docker daemon 为本机 `unix:///var/run/docker.sock`。
- 使用现有 `integration_harness_test.go`：通过 testcontainers 新建 `postgres:18.1-alpine3.23` 和 `redis:8.4-alpine`；PostgreSQL 使用测试库 `sub2api_test`，DSN 来自该新容器的映射端口；Redis 同样使用新容器，并为每个测试加独立命名空间。
- 显式取消 `SUB2API_TEST_POSTGRES_IMAGE` 覆盖。使用 `CI=1`，Docker 不可用时必须失败，不将跳过视为通过。
- 不读取生产数据库或 Redis 配置，不调用真实模型、收费搜索或 Engine 服务。没有业务代码、数据库迁移或 schema 修改。

## 验证范围

| 领域 | 检查 |
| --- | --- |
| Sticky session | 既有 CAS 分支测试；新增真实 Redis 两个请求同时从同一旧绑定切换，确保只有一个成功，晚到请求不能改写或延长新绑定，同一账号可刷新 TTL。 |
| 调度缓存 | 精简快照与完整账号分离、桶退休／重开 fencing、租约所有权和 TTL；新增不变 payload 保持原 TTL 与修订号，验证不会重写；新增 MGET 后另一写入者改变平台，验证 SET GET 识别实际被替换的平台并推进全局修订号。 |
| Codex 元数据 | PostgreSQL → 账号 → Redis 往返保持 `web_search_provider` 的缺失、null、已知及未来值，并保留公共目录的未知字段及模板内容。 |
| DeepSeek 工具账单 | 并发重复结算只生效一次、双钱包扣款、Key／账号／平台额度、usage 元数据、账单失败整体回滚、普通周期／有限总额／永久总额订阅。 |
| Grok 安全费用 | 并发幂等、失败回滚、零费用拒绝记录、固定费不重复乘账号倍率、成功数过滤及三类订阅扣费。 |
| 分组定价 | Search／Fetch 独立并发更新及旧快照普通编辑不覆盖新价格或 Cyber 目录开关。 |
| 迁移 | harness 新库完整迁移；通用迁移重放与双实例锁；迁移 310 和 312 重放保留已配置价格／开关。 |

新增边界测试集中在 `backend/internal/repository/merge_v027_storage_integration_test.go`；其余复用现有测试。

## 执行记录

首次编译失败：`openai_ws_forwarder_ingress.go:568` 对 `stripOpenAISafetyReviewDetailsForClient` 的返回值数量赋值不匹配。该轮没有进入测试或启动测试容器；由合并主任务修复后复跑。

最终结果：复跑退出码 0，18 个顶层测试全部通过，另有 14 个子用例通过；包报告耗时 7.450 秒，无跳过。真实 PostgreSQL 18.1 与 Redis 8.4 容器均正常创建；执行结束后本机运行容器清单与执行前一致，测试容器已回收。

首轮新补充的三项 Redis 边界测试均通过。DeepSeek 默认按次费用、用户倍率与账号倍率、Grok 固定费、双钱包、三类订阅、失败事务回滚、并发重复结算及分组并发修改保持原有语义。完整迁移及 310／312 定向重放通过，未新增迁移。

缓存性能修正改为先读 metadata、仅对 metadata 未变的账号读取完整 payload 后，追加了第四项真实 Redis 回归：请求 A 已读到旧 metadata，另一客户端 B 在 A 读 full 前同时更换两个 payload 和平台；最终必须成对写回 A 的 full／metadata，并通过 metadata SET GET 识别 B 的平台、推进全局修订号。修复前仅有前三项通过不能覆盖这一窗口；成对写修复后重新运行 `^TestMergeV027`，四项全部通过，退出码 0，包耗时 8.324 秒。前述账单及迁移测试不受该缓存内部变更影响，未重复执行。

## 复现命令

在 backend 目录执行。`GOTMPDIR` 指向会话 scratch 中的已有临时目录：

```bash
env -u SUB2API_TEST_POSTGRES_IMAGE \
  GOTOOLCHAIN=go1.27.4 GOEXPERIMENT=greenteagc,jsonv2 GOMAXPROCS=2 CI=1 \
  go test -p 1 -tags integration ./internal/repository \
  -run '^(TestSchedulerCache|TestGatewayCacheCompareAndBindSessionAccountID$|TestDeepSeekToolBilling(Transaction|Subscriptions)$|TestGrokSafety(BillingAtomicity|AccountCostAndSuccessStatistics|SubscriptionBilling)$|TestGroupDeepSeekToolPricesConcurrentUpdates$|TestCodexWebSearchProviderMetadataPostgresRedisRoundTrip$|TestMigrationsRunner_(ConcurrentInstancesSerializeOnSessionLock|IsIdempotent_AndSchemaIsUpToDate)$|TestMigration(310DeepSeekToolPricesReapply|312DeepSeekCyberCatalogOverrideReapply)$|TestMergeV027)' \
  -count=1 -timeout=20m -v
```

日志目录：`C:/Users/Admin/.fastctx/world/conversations/codex-0c437019/scratch/`。

- `merge-v027-storage-integration.log`：首次编译失败。
- `merge-v027-storage-integration-rerun.log`：修复后复跑。
- `merge-v027-storage-integration-rerun.exit`：复跑退出码。
- `merge-v027-storage-containers-before.log`、`merge-v027-storage-containers-after.log`：前后运行容器清单相同。
- `merge-v027-storage-metadata-first.log`：metadata-first 首次改动后三项定向测试通过，仅作为中间记录。
- `merge-v027-storage-paired-write.log`、`merge-v027-storage-paired-write.exit`：补充交错窗口及成对写修复后的四项最终回归，退出码 0。

## English summary

The selected repository integration tests use the existing harness to create dedicated PostgreSQL 18.1 and Redis 8.4 containers. Connection details come only from these containers; Redis keys are namespaced per test. The run uses Go 1.27.4, greenteagc/jsonv2, two Go processors and one package at a time. CI mode prevents a missing Docker daemon from becoming a silent successful skip.

Coverage includes real Redis sticky CAS contention and TTL preservation, scheduler metadata writes and concurrent platform replacement, Codex metadata round trips, DeepSeek and Grok atomic billing and subscriptions, concurrent group-price updates, and migration replay. After the merge owner corrected the initial compilation issue, all 18 top-level tests and 14 subtests passed without skips; the package reported 7.450 seconds and exit code 0. The before/after running-container inventories match, confirming test-container cleanup. No production service, paid upstream API or Engine endpoint is used.

After metadata-first cache reads were introduced, a fourth real Redis regression covered another writer changing both payloads and platform between the metadata and full reads. The final paired-write implementation passed all four targeted Redis tests in 8.324 seconds with exit code 0. Unaffected billing and migration tests were not rerun.
