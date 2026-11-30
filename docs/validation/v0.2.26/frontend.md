# v0.2.26 前端合并验证

验证日期：2026-11-30。验证对象为本地 `7db118a50` 合入上游 `f53641e53` 后的工作区。

## 最终结果

| 检查 | 结果 | 记录 |
| --- | --- | --- |
| 定向 Vitest | 28 个不同测试文件、381 条不同用例全部通过；分两组执行，失败文件修复后定向复查 | [第一组](raw/frontend-targeted.log)、[账号复查](raw/frontend-account-recheck.log)、[第二组](raw/frontend-remaining.log)、[选择复查](raw/frontend-selection-recheck.log) |
| 所有变更前端 TS/Vue 的 ESLint | 56 个文件，退出码 0，无输出 | [执行结果](raw/frontend-eslint.log)、[文件清单](raw/frontend-eslint-files.txt) |
| 生产构建 | `check:i18n` 3 条通过，`vue-tsc -b` 通过，Vite 1230 个模块，18.40 秒完成，退出码 0 | [构建摘要](raw/frontend-build.log) |

381 条用例按文件去重统计；定向复查及构建内重复执行的 i18n 检查未重复计数。构建已经执行类型检查，本次没有另跑一遍 typecheck。

构建输出包含 Browserslist 数据年龄、静态/动态导入混用和大 chunk 提示。摘要日志保留检查结果及相关提示，省略构建资源清单、长导入者列表和常规测试警告堆栈。

## 整合与验证重点

- `UsageView` 保留后台导出任务，并增加用户名表格列；用户名导出字段在后端实现。`UsageTable` 同时保留本地 Grok 安全拒绝费用展示和上游 `response_model` 展示。
- `ProxiesView` 保留 `ProxyGeoDetails` 和完整地理快照传播，加入 `latency_checked_at`。新增 `ProxiesView.qualityGeo.spec.ts`，直接调用真实组件的单次/批量质量检测流程，验证时区、地理状态、原因、原地理检测时间、新延迟检测时间及 `0 ms` 均保留。
- `AccountsView` 保留首次打开才挂载的弹窗与自动刷新代际/AbortController 逻辑，合入打开代理选择弹窗及部分创建成功时刷新代理绑定数量的逻辑。验证响应乱序、最新请求失败后的较早成功结果、弹窗内部分创建以及自动刷新请求归属。
- `AccountStatsModal` 保留立即监听账号 ID 和取消旧请求的逻辑，增加上游错误次数；同时检查账号用量、精确百分比、浮层定位、渠道实际响应模型开关、图片安全拒绝标签、OAuth 验证码及中英文 key 一致性。

## 失败与修复记录

| 初次结果 | 原因与修复 | 复查 |
| --- | --- | --- |
| 第一组 15 文件、164 用例中，`AccountsView.lite.spec.ts` 的 4 条代理数量用例失败，接收到的 `props('proxies')` 为 `undefined` | 上游测试假定弹窗始终挂载；本地使用异步组件和懒挂载。测试改为先打开弹窗，并为 CreateAccountModal 替身明确声明 `show/proxies/groups`，保留生产代码的懒挂载行为 | 该文件 24 条全部通过；同时复查自动刷新竞态 4 条通过 |
| 第二组 13 文件、217 用例中，`AccountsView.selectAllResults.spec.ts` 的 1 条跨页选择用例失败，`accountIds` 为 `undefined` | AccountCandyTestModal 的通用异步组件替身未声明属性；改为明确声明 `show/accountIds` 的替身，继续验证后续筛选变化不改变已提交的跨页账号集合 | 该文件 5 条全部通过 |
| 自动刷新竞态用例通过，但打印 `getAllWithCount is not a function` | 本地测试 API 替身仍提供旧的 `getAll`；同步为实际使用的 `getAllWithCount` | 自动刷新竞态 4 条通过，相关错误消失 |

## 精确执行命令

以下命令的工作目录均为仓库的 `frontend`。Shell 为 Git Bash。原始临时输出位于该目录的 `.tmp-merge-frontend-*.log`；本文链接的是归档摘要。

第一组：

```bash
pnpm exec vitest run \
  src/views/admin/__tests__/AccountsView.lite.spec.ts \
  src/views/admin/__tests__/AccountsView.autoRefreshRace.spec.ts \
  src/views/admin/__tests__/AccountsView.sparkShadow.spec.ts \
  src/views/admin/__tests__/ProxiesView.qualityGeo.spec.ts \
  src/views/admin/__tests__/ProxiesView.shadowsocks.spec.ts \
  src/utils/__tests__/proxyGeo.spec.ts \
  src/views/admin/__tests__/UsageView.spec.ts \
  src/components/admin/usage/__tests__/UsageTable.spec.ts \
  src/components/admin/account/__tests__/AccountStatsModal.spec.ts \
  src/views/admin/__tests__/ChannelsView.exposeResponseModel.spec.ts \
  src/views/admin/__tests__/RiskControlView.spec.ts \
  src/components/auth/__tests__/PendingOAuthCreateAccountForm.spec.ts \
  src/components/common/__tests__/ProxySelector.accountCount.spec.ts \
  src/components/common/__tests__/HelpTooltip.spec.ts \
  src/i18n/__tests__/localeKeyCompleteness.spec.ts \
  > .tmp-merge-frontend-targeted.log 2>&1
```

修复账号弹窗替身后的复查：

```bash
pnpm exec vitest run \
  src/views/admin/__tests__/AccountsView.lite.spec.ts \
  src/views/admin/__tests__/AccountsView.autoRefreshRace.spec.ts \
  > .tmp-merge-frontend-account-recheck.log 2>&1
```

第二组：

```bash
pnpm exec vitest run \
  src/components/account/__tests__/AccountTodayStatsCell.spec.ts \
  src/components/account/__tests__/AccountUsageCell.spec.ts \
  src/components/account/__tests__/UsageProgressBar.spec.ts \
  src/components/admin/usage/__tests__/UsageStatsCards.spec.ts \
  src/composables/__tests__/useModelWhitelist.spec.ts \
  src/utils/__tests__/accountUsageRefresh.spec.ts \
  src/views/admin/__tests__/AccountsView.bulkEdit.spec.ts \
  src/views/admin/__tests__/AccountsView.priorityColumn.spec.ts \
  src/views/admin/__tests__/AccountsView.schedulerScore.spec.ts \
  src/views/admin/__tests__/AccountsView.selectAllResults.spec.ts \
  src/views/admin/__tests__/AccountsView.usageWindowsHint.spec.ts \
  src/views/admin/ops/components/__tests__/OpsErrorDetailModal.spec.ts \
  src/views/auth/__tests__/MCPOAuthAuthorizeView.spec.ts \
  > .tmp-merge-frontend-remaining.log 2>&1
```

修复跨页选择替身后的复查及测试文件 lint：

```bash
pnpm exec vitest run src/views/admin/__tests__/AccountsView.selectAllResults.spec.ts \
  > .tmp-merge-frontend-selection-recheck.log 2>&1 && \
pnpm exec eslint \
  src/views/admin/__tests__/AccountsView.lite.spec.ts \
  src/views/admin/__tests__/AccountsView.autoRefreshRace.spec.ts \
  src/views/admin/__tests__/AccountsView.selectAllResults.spec.ts \
  > .tmp-merge-frontend-lint-recheck.log 2>&1
```

完整变更范围的最终 ESLint，包含自动合并文件和新增测试。执行时 `HEAD` 仍为合并前本地提交 `7db118a50`；合并提交后重放应将命令中的 `HEAD` 改为该基线：

```bash
mapfile -t lint_files < <({ git diff HEAD --name-only --relative -- 'src/**/*.ts' 'src/**/*.vue'; git ls-files --others --exclude-standard -- 'src/**/*.ts' 'src/**/*.vue'; } | sort -u)
pnpm exec eslint "${lint_files[@]}" > .tmp-merge-frontend-all-changed-lint.log 2>&1
```

生产构建（主任务执行）：

```bash
NODE_OPTIONS=--max-old-space-size=4096 pnpm run build
```

`package.json` 中该命令依次执行 `pnpm run check:i18n && vue-tsc -b && vite build`。原始构建记录为 FastCtx job `j-b1j9jd`，最终完整范围 lint 为 `j-hmin7d`，均退出 0。
