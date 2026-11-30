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
