# Upstream v0.2.27 merge / 上游 v0.2.27 合并

## 基线与范围

- 本地基线：`0699c4b69ba8adfc00d144ba754409b8c09efbef`。
- 上次上游基线：`f53641e53c8da5efd959595c1eac696bdc0a3a57`；本次上游：`4f41f253f4422753ce7ba16f7ad7ab5d0bdf05e5`。
- 在 `codex/merge-upstream-v0-2-27` 使用普通 merge，保留双方历史。上游范围为 85 个提交、179 个文件，初始合并有 28 个文本冲突。
- `backend/cmd/server/VERSION` 为 `0.2.27`。相对本地基线，没有新增或修改数据库迁移、Ent schema。
- 保留现有 17 份未跟踪排查文件。验证使用本地测试、模拟上游和隔离环境，不部署、不修改生产配置，不请求真实模型或付费搜索，也不修改 Engine 项目。
- 普通合并提交：`c604d73634ba31a5e88bc73c85e23726cb51b7aa`，父提交为本地基线和本次上游提交。验证记录另行提交。

## 冲突决策与兼容

### 模型目录、Codex 配置与协议

保留本地 Codex 指纹、模板及真实账号目录的能力信息优先级。目录合并吸收上游隐藏自动模式配置和 ETag 行为；`keep_hidden_auto_modes` 默认关闭。保留 DeepSeek Cyber 的分组级模型 JSON 开关、现有授权边界、模型映射及 Daybreak 可见性规则。

使用 API Key 的 Codex 示例增加 `[sandbox_workspace_write]` 中的 `network_access = true`，继续使用本地模型目录和独立搜索配置。已废弃的 review model 配置和强制推理档位不重新加入；analytics 及三种 OTEL exporter 仍关闭。HTTP 与 WS 示例和完整文本断言同步更新。

协议合并保留本地独立上下文、客户端显式提示词、工具名还原、实际交付判定及单次结算。吸收上游 WS 历史与字符串输入兼容、Vertex 工具 Schema 清理、Anthropic thinking budget 边界，以及 Antigravity 会话中途 system reminder 的处理。

目录 ETag 按 Key、分组策略、客户端 OS／版本及来源账号授权版本隔离；200 和 304 均保留来源信息。HTTP SSE、WS ctx_pool、HTTP bridge 和 passthrough 在客户端写出边界使用相同转换。Chat Completions 的 X-Session-ID 开关默认关闭，仅用于 API Key；复用已有冻结身份或 Key 隔离的会话标量。

WS HTTP bridge 历史按连接 64 MiB、进程 512 MiB 预算控制，预留后再复制输入，保留中性历史的时区来源和已冻结日期；每轮完成后清理不再使用的投影。无法保留所需历史时返回明确的重连错误，不处罚账号。`misalignment` 安全详情在客户端副本上移除，原始上游事件仍用于分类及计费；Cyber 快速拒绝同样经过统一出口。

### 调度、错误与独立搜索

保留网络错误及精确 `cyber_policy` 拒绝不处罚账号的规则，不恢复网络错误短冷却。账号调度阈值缺省表示继承，显式 `100` 表示关闭自动停调度；创建表单只在会提交该配置的账号路径展示相关控件，关闭弹窗时重置状态。QQ 短期账号清理和长期账号行为保持现状。

保留 Alpha Search 中优先识别 DeepSeek／Composite 的分支。OpenAI API Key 的未分类 400 按上游规则切换账号，但已分类的 Cyber、上下文和请求错误保留原行为；相应 Alpha 拒绝原因不累计账号健康错误、不在同账号重试，并保留最终上游 400。DeepSeek 独立工具继续按物理调用的 CallID 结算，部分成功不重放整个批次。

提示词审计继续保留本地拦截、仅拦截不封号白名单、异步可靠队列及运维错误分类规则。内容审核的账号排除名单基于最终选中的真实账号，和提示词审计／Key 白名单分别生效。DeepSeek Search／Fetch／Alpha 在选中账号后、占用并发前完成延迟审核，Alpha 并行操作共享一次决策。停止队列和入队使用同一锁，退出时完成当前任务，不排空整个队列。

连接重置的恢复额度按整个请求共享，换号或多次 Forward 不会重新获得额度；归因和糖果测试不增加隐式重试。保留已发送判定，无法重放的正文不重试。调度缓存按块处理并仅写变化的完整／精简载荷，通过 SET GET 获取实际被替换记录的平台，防止并发写入后使用旧 MGET 信息失效错误的平台修订号。

### 定价与用量导出

合入 Gemini 4 Argon、Carbon 及 Argon Cyber 的 regular 价格和 Priority 倍率，保留渠道自定义定价、显式零图片价格、本地 Fast／Ultrafast 及 DeepSeek 工具按次费用。Antigravity 模型价格列表只纳入其受支持映射中的 Gemini 模型，不扩展为所有 Gemini 模型。RT 导入保留既有额外参数和上游 Request-ID 请求头设置。

管理端继续使用后台异步 Excel 导出及取消流程。导出由 42 列扩为 44 列，筛选范围由 `AP` 扩为 `AR`；新增图片输入、图片输出费用，文本输入／输出、图片输入／输出、缓存读／写六项费用均以数值单元格写入。保留用户名、Grok 固定拒绝费和 DeepSeek 工具字段，账号费用继续使用原有固定费与倍率规则。测试直接检查生成 XLSX 的 XML 单元格和值。

### 前端与交付配置

合入 Key／使用记录的过期显示、请求代际保护及相关管理界面修正，保留已有异步导出、按需挂载和本地配置。创建账号表单中的调度阈值说明与实际继承行为一致。

四套主 Compose 配置加入 Antigravity 转发 Base URL 和回退冷却参数透传，保留开发代理配置。发布工具要求提交中的 VERSION 与发布 tag 一致；发布旧 tag 时的手动兼容选项保留显式启用方式。测试使用替身 Docker 命令，不发布镜像。

## 已执行验证

完整检查范围、命令、历史失败对照及日志见[验证总表](validation/v0.2.27/README.md)。

| 检查 | 结果与范围 |
| --- | --- |
| 前端针对性测试 | 10 个文件共 222 个不同测试最终通过。首轮 220 通过、2 个 UseKey 完整模板断言失败；补齐新增 sandbox 配置后，该文件 37/37 重跑通过，其他 9 文件的 185 项通过结果保留。 |
| 翻译键、类型检查、生产构建 | `pnpm run build` 成功，包含翻译键 3 项测试、单次 `vue-tsc -b` 和 Vite 构建；只有既有大 chunk 提示。 |
| 前端定向 lint | 相对本地基线发生变化的 `.vue`、`.ts` 文件执行 ESLint，退出码 0。 |
| 发布工具 Python 测试 | WSL Ubuntu-24.04、系统 Python3／PyYAML 6.0.1，12/12 通过。临时文件放在 scratch 下的隔离 tmpfs，结束后已卸载、删除。首次 NTFS 临时目录的执行权限断言返回 0777 而非 0755；同一测试在 tmpfs 通过。仓库固定依赖 PyYAML 6.0.3 未在本次本地检查中安装。 |
| 发布 shell 语法 | `bash -n .github/release-tools/release-images.sh` 通过。 |
| Compose 静态配置 | Docker Compose v5.1.2 对 base、local、dev、standalone 四套配置及 base + LM detector 覆盖配置执行 `config --quiet`，五组全部通过；使用独立测试环境变量文件，未输出展开配置、未启动服务。 |
| 版本与数据库范围 | VERSION 为 0.2.27；`git diff --name-only 0699c4b69 -- backend/migrations backend/ent/schema` 无输出。 |
| 后端与隔离集成 | 后端生产构建通过；协议、目录、审核、WS、队列与重试的定向单元和 race 已通过。隔离 PostgreSQL／Redis 18 个顶层测试及 14 子用例通过。四项既有失败在合并前基线复现并单列。见验证总表。 |
| 性能对比 | 三轮交替复测：缓存 0%／1%／100% 变化耗时约降低 45%／53%／22%，前两项账号载荷写量降低 100%／99%。全变分配开销由初版 +29.4% 降至 +4.3%，保留精简记录比较的必要成本。原始数据及其他热点见[性能报告](validation/v0.2.27/performance.md)。 |
| 远端 CI 与推送 | 推送目标为 `origin/dev`，使用普通快进推送。最终交付回复记录推送结果和查询时的实际远端 CI 状态，不以本地测试代替远端结果。 |

### 复现命令

前端针对性检查：

```bash
cd frontend
NODE_OPTIONS=--max-old-space-size=8192 pnpm exec vitest run \
  src/components/keys/__tests__/UseKeyModal.spec.ts \
  src/views/admin/__tests__/UsageView.spec.ts \
  src/views/admin/__tests__/GroupsView.codexManifest.spec.ts \
  src/views/admin/__tests__/GroupsView.duplicate.spec.ts \
  src/components/admin/group/__tests__/CodexManifestAccountsField.spec.ts \
  src/components/account/__tests__/CreateAccountModal.spec.ts \
  src/components/account/__tests__/EditAccountModal.schedulingThreshold.spec.ts \
  src/views/user/__tests__/KeysView.spec.ts \
  src/views/user/__tests__/UsageView.spec.ts \
  src/i18n/__tests__/localeKeyCompleteness.spec.ts
NODE_OPTIONS=--max-old-space-size=8192 pnpm run build
```

发布工具在支持 Unix 文件权限的临时文件系统中验证；`TMPDIR` 指向已有的隔离 scratch 目录：

```bash
PYTHONDONTWRITEBYTECODE=1 python3 -m unittest discover -v \
  -s .github/release-tools -p 'test_release_matrix.py'
bash -n .github/release-tools/release-images.sh
```

Compose 使用仅含测试值的环境变量文件，依次替换 `COMPOSE_FILE` 为四个主配置；LM detector 需与主配置一起读取：

```bash
docker compose --env-file "$FIXTURE_ENV" \
  --project-name sub2api-merge027-validation -f "$COMPOSE_FILE" config --quiet
docker compose --env-file "$FIXTURE_ENV" \
  --project-name sub2api-merge027-validation \
  -f deploy/docker-compose.yml -f deploy/docker-compose.lm-detector.yml config --quiet
```

测试值需提供 `POSTGRES_PASSWORD`、`DATABASE_HOST`、`DATABASE_PASSWORD`、`REDIS_HOST`。本次在清空继承环境变量后执行，未读取生产环境文件。

### 本地日志

前端测试及构建日志目录：`C:/Users/Admin/.fastctx/world/conversations/codex-3d9e8a89/scratch/`：

- `merge-v027-frontend-targeted.log`：首次针对性测试及两处模板断言。
- `merge-v027-frontend-usekey.log`：修正后的 UseKey 37 项重跑。
- `merge-v027-frontend-build.log`：翻译、类型检查及生产构建。

定向 lint 与交付工具日志目录：`C:/Users/Admin/.fastctx/world/conversations/codex-0c437019/scratch/`：

- `merge-v027-frontend-lint.log`。
- `merge-v027-release-tools.log`：NTFS 权限差异的首次记录。
- `merge-v027-release-tools-native.log`：tmpfs 下 12 项全部通过。
- `merge-v027-release-images-syntax.log`。
- `merge-v027-compose-static.log`：五组配置静态验证结果。

## English release notes

This normal merge integrates upstream v0.2.27 (`4f41f253f`) into the local `0699c4b69` baseline and preserves both histories. The upstream range contains 85 commits and 179 files. VERSION is 0.2.27; the merge introduces no migration or Ent schema changes. Existing investigation files, production settings and the separate Engine project remain outside the change.

Catalog and protocol conflict resolution retains local Codex identity, account-derived model metadata, authorization boundaries, Daybreak visibility and the opt-in DeepSeek Cyber descriptor. Upstream hidden-auto-mode and ETag support are integrated with those rules. Codex usage examples enable workspace sandbox networking while retaining disabled analytics and OTEL exporters. Obsolete review-model settings are not reintroduced.

Network failures and exact Cyber policy refusals retain the local no-account-penalty rules. Alpha Search preserves the DeepSeek and Composite branch before the OpenAI route; classified request errors retain their handling, while eligible API Key 400 failures can select another account without duplicate same-account attempts. DeepSeek tool billing remains per physical call, preserving partial successes.

The admin usage page retains asynchronous server-side export and cancellation. XLSX output now contains 44 columns through AR, with numeric text, image and cache cost components. Username, Grok fixed fees, DeepSeek tool metadata and existing account-rate calculations remain intact. Gemini regular pricing, supported Antigravity model mappings, request parameters, scheduling threshold inheritance and release-version validation are combined with local behavior.

Measured frontend validation covers 222 distinct targeted tests after rerunning the corrected usage-template assertions, translation-key completeness, TypeScript checking, a production build and lint on changed Vue/TypeScript files. The release-tool suite passed all 12 tests on a Unix-permission tmpfs; its initial NTFS executable-mode mismatch is recorded separately. Shell syntax and all five Compose configuration combinations passed. Compose validation used fixture-only environment values, did not print expanded settings and did not start services.

Backend compilation, affected protocol-package tests, catalog/context tests, moderation and selected-account gates, WS delivery/replay tests and targeted race checks passed. Isolated PostgreSQL/Redis validation passed 18 top-level tests plus 14 subtests. Four existing test failures were reproduced on the pre-merge baseline and remain documented separately. See the linked validation reports for exact commands and the alternating performance comparison. Remote CI is reported only after querying the pushed revision.
