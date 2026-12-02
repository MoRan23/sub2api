# QQ 通知与短期账号验证 / Validation

日期：2026-11-30。基线：`e65fe3ccc`。实现分支：`codex/qq-account-lifecycle`。

## 范围 / Scope

- OpenAI OAuth 非影子账号的短期标记、预期到期时间、管理端批量修改、后台旧快照保护。
- 管理员 QQ 配置页、版本化设置、OneBot HTTP 连接检查、群列表和显式测试消息入口。
- 持久生命周期事件、分群投递、租约与重试、删除及费用报告原子提交。
- OAuth 最新有效归因检测与可用性、影子授权隔离、持续缺号去重和恢复。

## 通过的检查 / Passed checks

工具链：WSL Ubuntu 24.04、Go 1.27.4、`GOEXPERIMENT=greenteagc,jsonv2`、`GOMAXPROCS=2`。集成测试使用本机 Docker 创建隔离 PostgreSQL 18.1 与 Redis 8.4，未使用生产数据库。

| 检查 | 结果与覆盖 |
| --- | --- |
| 短期设置 Go 单元测试 | 通过；字段校验、缺省关闭、关闭保留时间、部分更新、UTC、配置意图及序列化 |
| QQ service/client 单元与定向 race | 通过；HTTP fixture、Token 不回显、不跟随重定向、响应上限、取消、队列停止与唤醒、配置切换后使用已复查连接快照 |
| Handler、routes、middleware 定向单元测试 | 通过；QQ 配置响应脱敏、409 冲突、错误不回显凭据、审计正文省略及既有管理员权限回归 |
| QQ 仓储与短期配置隔离集成 race | 14 个 QQ 测试及 1 个账号配置子测试通过；实际启动 PostgreSQL/Redis，无跳过 |
| Wire 生成与后端构建 | 通过；生成代码已更新，Linux 服务端构建成功 |
| 账号表单前端回归 | 4 个文件、305 项测试通过 |
| QQ 管理页前端回归 | 9 项测试通过；初始加载不外发消息、Token 操作、连接检查、配置冲突保留输入、取消和代际保护 |
| 翻译键完整性、类型检查、定向 ESLint | 通过 |
| 前端生产构建 | 通过；保留现有 Browserslist 数据过期、混合导入及大 chunk 提示 |

隔离数据库覆盖的关键场景：

- 迁移重复执行保留已保存配置和待投递报告；配置 CAS 拒绝旧版本。
- 同一预期时间阶段去重、续期重新安排、预期到期不暂停调度、已存在的提前错误在启用后补报一次。
- 自动删除只处理受监控的到期且错误短期账号，恢复正常或关闭清理后保留账号。
- 删除自身影子账号，保留独立共享授权账号；报告分别汇总及合计费用，复用既有账号费用公式。
- 报告写入失败回滚删除；机器人离线只影响投递，不破坏已提交的删除和报告。
- 两个消费者竞争同一投递仅一个取得租约，旧租约不能确认新领取；管理员持锁续期时清理跳过该账号。
- 15 分钟边界、最新失败覆盖旧通过、陈旧结果晚完成不覆盖有效通过、API Key 排除、授权变更、影子只使用自身检测。
- 分组恢复取消旧缺号提醒，下一次缺号可再次通知；归因实际变更同事务入队。

## 复现命令 / Reproduction

在上述 Go 工具链下，从 `backend` 执行：

```bash
go test -p 1 -tags=unit ./internal/service -run 'ShortTerm|QQ' -count=1 -timeout=5m
go test -p 1 -tags=unit ./internal/handler/admin ./internal/server/routes ./internal/server/middleware -run 'QQ|Audit|AdminAuth|ScopedAdmin' -count=1 -timeout=5m
go test -race -p 1 -tags=integration ./internal/repository -run 'TestQQ|TestAccountRepoSuite/TestShortTermSettingsProtectAdminEditsAcrossSnapshotsAndBulk' -count=1 -timeout=10m
CGO_ENABLED=0 go build -buildvcs=false -p 1 -trimpath -o /tmp/sub2-qq-account-lifecycle ./cmd/server
```

QQ worker 的独立 race 检查直接使用其真实实现和 HTTP fixture：

```bash
go test -race internal/service/qq_notification_types.go internal/service/qq_notification_client.go internal/service/qq_notification_service.go internal/service/qq_notification_worker.go internal/service/qq_notification_client_test.go internal/service/qq_notification_service_test.go -run TestQQ -count=1
```

从 `frontend` 执行：

```bash
pnpm exec vitest run src/components/account/__tests__/openaiShortTermSettings.spec.ts src/components/account/__tests__/CreateAccountModal.spec.ts src/components/account/__tests__/EditAccountModal.spec.ts src/components/account/__tests__/BulkEditAccountModal.spec.ts src/views/admin/__tests__/QQNotificationsView.spec.ts
pnpm run build
```

## 性能与交付边界 / Performance and delivery

普通成功请求未增加通知数据库查询或正文复制。账号错误事件只在持久状态实际变化时触发。生命周期每批最多 200 个账号；健康检查批量获取成员，按唯一账号查询最近 15 分钟有效记录。组成员预先按账号聚合，避免每个账号重复扫描完整成员集合。关闭通知时不领取投递任务，每 30 秒检查配置。

隔离 PostgreSQL 查询计划核对使用 20 个分组、1,000 个共享 OAuth 账号、20,000 条成员关系和 3,000 条近期检测记录。`EXPLAIN (ANALYZE, BUFFERS)` 返回 1,000 个账号结果；规划耗时 3.010 ms，执行耗时 20.079 ms。成员集合扫描和聚合各一次，归因索引查询执行 1,000 次，按唯一账号读取，没有按分组重复读取归因记录。这是本机合成数据的规模检查；临时诊断测试已移除。最终隔离集成 race 用时 8.268 s。

未执行全仓库测试、Docker 全镜像构建、真实模型调用或真实 QQ 群投递。未自动部署、修改生产配置、设置生产 Token 或选择发送群组。部署后需按[功能说明](../qq-notifications.md)配置并启用。

保留已有 17 份未跟踪排查文件。推送前远端 `origin/dev` 仍为基线，GitHub API 显示 CI、CLA Assistant、Release、Security Scan 工作流均启用；具体提交的运行状态在交付回复中单独说明。

English: focused unit and race tests, isolated PostgreSQL/Redis integration tests, frontend tests, type checking, targeted lint and both builds passed. The database tests exercise concurrent claims, administrator renewal, disabled cleanup, migration replay, deletion/report rollback, billing totals and authorization-aware availability. A local synthetic query-plan check with 20 groups, 1,000 shared accounts and 20,000 memberships executed in 20.079 ms, with one attribution lookup per unique account. Successful requests add no notification query or payload copies. Live QQ delivery, real model calls, a full Docker image build and full-repository suites were not run. No production deployment or configuration changes were performed.

## 2026-11-30：QQ群选择与空状态修复 / Group picker follow-up

基线 `115a1b853`。测试目标继续仅限已保存的启用路由；页面新增获取群数量、真正空列表提示和未配置路由的操作指引。路由使用可搜索的群选择器并保留手填群号，保存路由不再清空同一连接已加载的群名。

以下检查通过：

```bash
pnpm exec vitest run src/views/admin/__tests__/QQNotificationsView.spec.ts src/i18n/__tests__/localeKeyCompleteness.spec.ts
pnpm exec eslint src/views/admin/QQNotificationsView.vue src/views/admin/__tests__/QQNotificationsView.spec.ts src/i18n/locales/zh/qqNotifications.ts src/i18n/locales/en/qqNotifications.ts
NODE_OPTIONS=--max-old-space-size=6144 pnpm run build
```

11 项页面测试及 3 项翻译测试通过。新增回归使用真实 Select 组件，覆盖连接获取群、选择群、保存规则、测试目标出现，以及空列表和手填群号；原有取消、配置冲突、仅手动发送等回归保持通过。生产构建包含类型检查，保留现有 Browserslist、混合导入和大 chunk 提示。

仅修改前端和文档，未重复运行 Go／数据库套件；未发送真实 QQ 消息或修改生产配置，未部署。

English: all 14 focused UI/locale tests, targeted lint, type checking and the production build passed. The real Select component is exercised through group loading, route selection, saving, test-destination visibility, empty responses and manual IDs. No backend change or live message delivery was involved.

## 2026-12-01：检测中暂缓缺号提醒 / Defer shortages during attribution

基线 `1adbbc73b`，分支 `codex/qq-wait-for-attribution`。缺号判断增加 `checking` 状态：没有有效通过、但仍有可用且开启调度的 OAuth 账号处于 queued/running/retry_wait 时，等待结果；running 必须持有有效租约。等待状态纳入每 30 秒复查，普通失败、异常、取消等没有配置变更事件的终态也会重新判断。

已排队消息在发送前使用同一健康逻辑复查；检测中延后 30 秒，不增加发送失败次数。持续缺号在重新检测期间保留事件编号与去重代际，通过后取消旧消息。查询使用同一实时数据库快照读取已完成和活动任务，避免等待锁期间刚完成的通过结果被旧统计时间排除；取得锁后重新核对通知配置和路由。

验证沿用上述 Go 1.27.4 工具链、实验开关及隔离 PostgreSQL/Redis。以下检查全部通过，无跳过：

```bash
go test -p 1 -tags=integration ./internal/repository -run '^TestQQ' -count=1 -v
go test -race -p 1 -tags=integration ./internal/repository -run '^TestQQ(PendingHealth|Health|ConcurrentWorkers|DeliveryLease)' -count=1
go build -p 1 -o "$BUILD_OUTPUT" ./cmd/server
```

19 个 QQ 仓储顶层测试通过（10.498 秒）；定向 race 通过（11.934 秒）；Linux 后端编译通过。新回归覆盖旧通过超时后仍在检测、三种活动状态、五种完成状态、停调度/错误/删除/授权轮换/失效租约排除、影子隔离、发送前延期、持续缺号去重和刚完成通过取消消息。

活动任务读取复用已有账号唯一索引，每个唯一账号最多返回一条近期完成记录与一条活动记录；没有逐组重复扫描共享账号，也未新增迁移。前端未修改，未运行前端或全仓库套件；未调用真实模型、发送 QQ 消息、部署或修改生产配置。保留原有 17 份未跟踪排查文件。

English: all 19 QQ repository tests, targeted race tests and the backend build passed against isolated PostgreSQL/Redis. Eligible pending attribution jobs defer shortages; terminal results are periodically rechecked even without an account-change event. Delivery revalidates live health and configuration, defers the same outage without consuming a send attempt, and cancels on recovery. No migration, production change or live message/model call was involved.

## 2026-12-01：跳过检测保留有效通过 / Preserve the latest effective pass

基线 `70761c233`，分支 `codex/qq-preserve-last-pass`。此前 QQ 查询只读取最近 15 分钟的有效检测，连续跳过后旧通过被时间窗口排除。现在取消该时限，继续按完成时间及 ID 选择最新有效结果；跳过、取消、未完成和 stale 结果不覆盖有效结论。较新的不通过、执行失败或异常仍覆盖旧通过，当前授权及账号可用性检查保持不变。发送前复查使用同一查询，已排队的误报会取消。

历史清理为 OAuth 账号保留 215 分钟窗口之前最近一条非 stale 有效结果，避免 100 条以上跳过/取消记录把旧通过挤掉；同样保留有效失败，防止误回退到更早的通过。API Key 历史保留规则、现有租约保护及监控窗口保持不变，无新迁移或索引。

修改前运行新增的旧通过/连续跳过及发送前复查测试，均复现误判；修改后使用 Go 1.27.4、`GOEXPERIMENT=greenteagc,jsonv2`、`GOMAXPROCS=2` 和 `CI=true`，在隔离 PostgreSQL 18.1/Redis 8.4 上执行：

```bash
go test -race -p 1 -tags=integration ./internal/repository -run '^(TestQQ.*|TestAttributionLocalPruneAndMaintenanceProtectLeases|TestChannelMonitorV2OverviewAttributionPruningPreservesHistoryIntegration)$' -count=1 -v
go build -p 1 -o "$BUILD_OUTPUT" ./cmd/server
```

全部通过，无跳过；仓储测试用时 11.632 秒，Linux 后端编译通过。回归覆盖超过 15 分钟的通过、连续跳过/取消、新失败覆盖、恢复与再次缺号、发送前取消误报、历史清理后的通过/失败、stale 排除、租约保护及监控历史保留。独立只读复核未发现问题。

每个唯一账号仍使用现有索引读取最新有效记录，普通请求未增加查询或正文复制。未修改前端，未运行前端或全仓库套件，未调用真实模型、发送 QQ 消息、部署或修改生产配置。原有 17 份未跟踪排查文件保留。

English: the 15-minute QQ pass expiry was removed. Skipped/cancelled jobs preserve the latest effective verdict, while newer failures and current authorization/availability checks still apply. OAuth history pruning retains one older non-stale effective result. The focused repository race suite, including retention regressions, and the backend build passed against isolated PostgreSQL/Redis. No production change or live message/model call was made.

## 2026-12-02：异常保留有效判定与过期时间精度

基线 `b6ef923bf`，分支 `codex/qq-preserve-effective-verdict`。本次修正上一节中“执行失败、异常覆盖旧通过”的规则：缺号检查及 OAuth 历史保留只认 `passed/mismatch`，异常、执行失败、跳过、取消不覆盖最近有效结论。真实不通过仍覆盖旧通过；当前账号错误、关闭调度和授权变化仍排除账号。发送前复核采用相同判断，取消已排队的误报。API Key 的历史保留规则保持不变。

短期账号过期时间组件改为分钟步长，复用本地时间格式化与解析方法。既有时间仅缩短显示，不因打开表单或关闭短期开关被改写；用户修改时间后秒和毫秒归零。

只新增回归测试时，原实现明确复现异常覆盖通过、历史清理丢失通过及发送前误报三类问题。修复后使用 Go 1.27.4、`GOEXPERIMENT=greenteagc,jsonv2`、`GOTOOLCHAIN=local`、`GOMAXPROCS=2`、`CI=1`，在隔离 PostgreSQL/Redis 执行：

```bash
go test -p 1 -tags=integration ./internal/repository -run '^TestQQ(Health|PendingHealth)|^TestChannelMonitorV2OverviewAttributionPruningPreservesHistoryIntegration$' -count=1 -v
```

12 个顶层测试及 20 个子用例全部通过，无跳过，用时 8.837 秒。工具链曾出现一次 `internal/saferio` 瞬时读取失败，确认文件存在后以原命令复跑通过，未修改工具链。

前端执行：

```bash
pnpm exec vitest run src/components/account/__tests__/openaiShortTermSettings.spec.ts src/components/account/__tests__/EditAccountModal.spec.ts src/components/account/__tests__/CreateAccountModal.spec.ts -t 'short-term|short term|expiry'
pnpm exec eslint src/components/account/OpenAIShortTermSettings.vue src/components/account/__tests__/openaiShortTermSettings.spec.ts
NODE_OPTIONS=--max-old-space-size=8192 pnpm run typecheck
```

11 项定向测试、lint、类型检查通过；224 项无关测试由名称筛选排除。覆盖本地时区分钟显示、已有值不被重写、修改后保存、清空及创建/编辑账号行为。独立只读复核确认 failed/abnormal 代表执行失败或无法形成判定，缺号事件没有绕过健康查询的独立生成路径。

本次为两处 SQL 判定及时间输入修改，未重复执行全仓库、race 或生产构建；未发送真实 QQ 消息、调用模型或部署。原有 17 份未跟踪排查文件保留。

English: QQ health and OAuth retention now use only passed/mismatch as effective verdicts. Inconclusive probes preserve the previous verdict, while real account availability and authorization checks still apply. Pending false alerts are cancelled by the same delivery recheck. Expiry inputs display and edit local minutes without rewriting untouched timestamps. Isolated database tests (12 top-level cases plus 20 subcases), 11 focused frontend tests, lint and type checking passed. No deployment or live messages were performed.

## 2026-12-02：账号限流触发缺号检查

基线 `84e522206`，分支 `codex/qq-rate-limit-alerts`。原查询虽排除限流账号，但限流写入只更新调度系统，健康分组没有 QQ 检查触发。新增迁移 `314_qq_rate_limit_health.sql`，在 OAuth 账号级限流、临时停调、过载跨越可用性边界时，与账号更新同事务写入内部 `account_availability_changed` 事件。该事件只触发分组健康复查，不直接群发。重复延长同一限制窗口不新增事件；自然到期恢复沿用已有 shortage/checking 周期复查。

母账号临时停调独立检测边界并覆盖影子账号所属组，母账号普通额度限流不影响影子独立额度。保存启用配置、更新监控路由及首次应用迁移时，对已有相关限制的监控组补查；没有对健康组增加周期全量扫描。触发器读配置持有共享行锁，与配置更新协调，避免“限流事务未提交、启用补查已完成”导致漏报。现有账号错误、调度规则、最近有效判定及发送前复查保持原行为。

先用新测试复现两号全部限流仍保持 healthy，再复现并发启用配置与未提交限流事务导致漏报。修复后使用 Go 1.27.4、`GOEXPERIMENT=greenteagc,jsonv2`、`GOTOOLCHAIN=local`、`GOMAXPROCS=2`、`CI=1`，在隔离 PostgreSQL/Redis 执行：

```bash
go test -p 1 -tags=integration ./internal/repository -run '^TestQQ' -count=1 -v
CGO_ENABLED=1 go test -race -p 1 -tags=integration ./internal/repository -run '^TestQQ(RateLimit|Concurrent|PendingHealthDelivery)' -count=1 -v
```

- 全 QQ：30 个顶层测试及 33 个子用例通过，无跳过，用时 12.074 秒。
- 定向 race：14 个顶层测试及 15 个子用例通过，无竞态报告，用时 9.546 秒。
- 覆盖部分/全部限流、重复写入与延长、自然恢复与再次缺号、发送前解除限制取消投递、通知/路由关闭、API Key/删除账号排除、事务回滚、启用与新路由补查、迁移重复执行保留配置及待发报告、母子账号和并发启用事务。
- 独立复核确认配置共享行锁与现有 QQ advisory lock 没有反向等待环；复用现有父账号、账号分组索引。未新增普通请求查询或正文保存。

未修改前端，未重复前端或全仓库测试；未调用真实模型、发送 QQ 消息或部署。新迁移随后端启动自动执行，旧迁移未修改；原有 17 份未跟踪排查文件保留。

English: account-wide restriction transitions now enqueue durable internal health checks, including parent temporary holds affecting shadow groups. Repeated extensions do not accumulate events. Configuration changes and migration bootstrap cover existing restrictions, and a shared settings-row lock closes the concurrent-enable race. All 30 top-level QQ tests plus 33 subcases, and 14 focused race tests plus 15 subcases passed against isolated PostgreSQL/Redis. No frontend changes, live delivery or deployment were performed.
