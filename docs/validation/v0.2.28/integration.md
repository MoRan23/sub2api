# v0.2.28 合并联调

本地基线 `908f72a6ac844a564b91e553e6ec28deef79b35a`，上游 `aa5d53fe81509314f371d53e3b3aa6495ac88b00`（v0.2.28）。验证日期：2026-12-07。

## Handler 与路由

- 保留普通 HTTP 请求的惰性 retry preparation。Engine 接收未经 bootstrap/compact 规范化的输入，其他账号复用规范化结果；组合池逐 attempt 应用实际平台的策略和渠道映射。
- 通用网关和 OpenAI 网关均保留冻结用量快照，并把实际 attempt 的渠道与配额平台交给结算；不在重试中重放已交付输出的请求。
- HTTP/WS 同账号重试同时保留本地时间窗口和上游新错误范围，加入 Retry-After 诊断字段。WS 保留逐 turn 授权与模型权限复查；不恢复静默删除 `previous_response_id` 的旧行为。
- API contract 中只读内置 Codex 版本期望更新为当前单一版本源的 `0.173.0`。工具路由测试改为验证请求到达认证边界，不恢复已经撤回的上游参数预校验；原始参数转发及上游 400、不计费的 handler 测试仍完整执行。Prompt audit 覆盖清单补入已有审计调用的 `/tools/search` 和 `/tools/fetch`。
- Wire 从合并后的源文件重新生成成功，保留 BillingService、DeepSeek Alpha 引用缓存及本站服务注入。

## 独立补充验证

Windows amd64、Go 1.27.4、`GOEXPERIMENT=greenteagc,jsonv2`、`GOMAXPROCS=2`、`-p 1`：

```text
go test -tags=unit -p 1 -count=1 -timeout=10m ./internal/server/...
go test -tags=unit -p 1 -count=1 -timeout=10m ./internal/server ./internal/config
go test -tags=unit -p 1 -count=1 -timeout=10m ./internal/pkg/... ./internal/securityaudit/... ./internal/handler/admin/...
go generate ./cmd/server
```

最终 server、middleware、routes、config 均通过。pkg/apicompat 等其余支持包及 securityaudit 通过。Windows 的 sysutil 测试因当前账户没有创建符号链接权限而失败，同一源码在 WSL Ubuntu 24.04 运行全包通过（0.036s），保留原测试和实现。

使用最终 WSL service 测试二进制补充执行：

```text
service-merged.test -test.run 'Attribution|QQ|OpsError|Ops.*Business|Wallet|Idempotency|ApplyUsageBilling' -test.count=1 -test.timeout=8m -test.v
```

168 个顶层测试、313 个子用例通过。覆盖保护分组配置、归因流程、QQ 通知、错误分类、钱包和幂等逻辑。保护分组在数据库中的完成任务守卫另由 storage 集成测试覆盖。

## 原版本已存在的管理接口失败

在原工作树 `908f72a6a` 上用同一 Windows Go 环境和 `-count=1` 重新运行下列三个用例，均复现与合并树相同的失败：

| 测试 | 实际失败 |
| --- | --- |
| `TestGrokOAuthHandlerQueryQuotaProbesUpstream` | 异步配额探测的等待条件在 1s 内没有满足 |
| `TestUpdateSettingsResponseIncludesReadOnlyBuiltinCodexVersion` | 旧断言期望 `0.152.0`，实际当前版本为 `0.173.0` |
| `TestUserBalanceGiftSubtractIdempotencyAndScopedResponse` | 测试从普通管理员切换到受限 key 后重用幂等键，期望 200，实际 actor scope 不同返回 409 |

这些管理接口实现和测试相对本地 HEAD 未变，本次未为使测试全绿而改写。原始结果见 [baseline-admin-failures.log](raw/baseline-admin-failures.log)。其余既有 service/catalog 失败见各模块报告。

## 原始结果

- [业务规则回归](raw/business-unit.log)
- [支持包及管理接口完整输出](raw/supporting-packages.log)
- [server/config 最终结果](raw/server-config.log)
- [Linux sysutil 结果](raw/sysutil-linux.log)
- [Wire 生成结果](raw/wire.log)
