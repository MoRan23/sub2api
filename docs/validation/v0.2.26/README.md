# v0.2.26 merge validation / 合并验证

## Baseline and environment / 基线与环境

- Local baseline: `7db118a50d2d051d17c0b6947ef2f0d1df2a480a`.
- Upstream target: `f53641e53c8da5efd959595c1eac696bdc0a3a57`; common base `0f6671457132425d1b84f3d80536b53e02942424`.
- Branch: `codex/merge-upstream-v0-2-26`; normal merge preserving both histories.
- Verified merge commit: `077656d7e799f4cba0370607fed7862e193ded8d`, whose parents are the local baseline and the upstream target above. The following validation-record commit changes documentation only.
- Linux Go 1.27.4, Ubuntu-24.04 WSL, `GOEXPERIMENT=greenteagc,jsonv2`, `GOMAXPROCS=2`, `-p 1`.
- Node 24.11.1, pnpm 10.27.0, unchanged dependency lockfile. Frontend build uses `NODE_OPTIONS=--max-old-space-size=4096` and one `vue-tsc -b` invocation.
- Isolated PostgreSQL 18.1 and Redis 8.4 with Docker 29.4.0. No production DSN, live model requests, Engine project changes or deployment.

上游 152 个提交的完整更新已合入，30 个冲突文件按[合并说明](../../changes/2026-11-30-upstream-v0.2.26.md)处理。原有 17 份未跟踪排查文件保留。无需新增迁移或 Ent schema；Wire 的依赖注入变动已与本地服务依赖合并。

## Completed checks / 已执行验证

Counts below are top-level tests unless otherwise stated. Test sets overlap and are not added together as a single total.

| Scope / 范围 | Result / 结果 | Record / 记录 |
| --- | --- | --- |
| Protocol service: tools, terminal context, Codex catalogs/default instructions, Anthropic usage, Antigravity/Gemini/Kimi/OpenCode | 479 of 483 passed; four pre-existing failures reproduced on the exact baseline | [Protocol report](protocol.md) |
| Protocol handlers | 27 passed | [Protocol report](protocol.md) |
| Network/Cyber/capability no-penalty race | 48 passed | [Protocol report](protocol.md) |
| Complete apicompat race; openai, apicompat, codexcontext, securityaudit packages | Passed; LF prompt follow-up passed | [Protocol report](protocol.md) |
| Moderation lazy queue, audit-only cold start, growth, config/evidence ownership, Compact, keepalive | 99 service tests and two handler tests passed | [Service log](raw/memory-service-unit.log), [handler log](raw/memory-handler-unit.log) |
| Moderation queue and memory race | 15 passed | [Race log](raw/memory-service-race.log) |
| Request-model owned strings and sticky CAS | Passed | [requestmodel](raw/memory-requestmodel-unit.log), [CAS](raw/memory-sticky-repository-unit.log) |
| Usage DTO, response-model ownership/redaction, account error statistics and asynchronous XLSX | Passed, including 18 supplemental usage handler tests | [Admin report](admin-validation.md) |
| Isolated migration replay, Redis CAS, error counts, username hydration, Grok fixed fees and channel cache | Passed | [Integration report](admin-validation.md) |
| Pricing, OAuth refresh, Grok free-quota gate, CN 429 classification and Composite platform | 134 passed | [Service log](raw/root-service-unit.log) |
| Config and Antigravity packages; API contracts | Passed | [Packages](raw/root-config-antigravity-unit.log), [API contracts](raw/root-api-contract-unit.log) |
| Frontend regression tests | 381 tests in 28 files passed after test-stub integration fixes | [Frontend report](frontend.md) |
| Locale completeness, TypeScript and Vite production build | Passed | [Frontend report](frontend.md) |
| ESLint across all changed/new TypeScript and Vue source files | 56 files passed | [Frontend report](frontend.md) |
| Production server build | Passed again after the final LF prompt change with Go 1.27.4 and the specified experiments | [Commands](commands.md) |
| Alternating baseline/current benchmarks | 101 paired cases, three rounds; five timing outliers retested for five rounds at one second each, no stable regression | [Performance](performance.md) |

Queue/race commands are saved in [memory-validation-commands.sh](raw/memory-validation-commands.sh). Additional root commands and the baseline export method are in [commands.md](commands.md).

Compact reordering reduced allocations from 117,475,904 to 16,787,224 bytes for the 16 MiB input and from 620,792,480 to 117,450,520 bytes for the 112 MiB input. Retry preparation, moderation, Codex conversion and WebSocket paths retain the existing hot-path allocation behavior; the complete measurements are in the performance report.

## Investigated failures / 失败对照与修复

- Windows `core.autocrlf=true` changed embedded TXT newlines, causing the Terra template to differ from its JSON reference. A scoped `.gitattributes` LF rule now keeps prompt bytes stable. The final template comparison passes; GPT-6.1 Sol uses its single JSON source.
- Two new upstream `terminal_info` assertions used an older `call_id` contract. They now test the retained local standalone output and `item_reference` requirements. The production validation rules were not weakened.
- Frontend first runs exposed lazy-component test stubs missing newly required props/event plumbing. The stubs were adjusted to the real component contract; all 381 final tests pass.
- Four service failures remain: alias routing expects `medium` instead of local `low`; an empty model-list fixture expects the input rather than `{"models":[]}`; two OAuth 401 tests omit the account-state repository. All four reproduce on `7db118a50` with the same assertions. Exact test names and outputs are in [protocol.md](protocol.md).

本次没有执行完整 service 全量套件，也没有执行 Docker 镜像构建或生产端到端验收。执行的是上表所列受影响路径与完整小包测试；新增功能和手工合并边界无未解释的新失败。

## Remote CI / 远端 CI

A read-only GitHub Actions permissions query on **2026-11-30** returned `enabled: false`. The latest listed `dev` workflows belong to commit `8666d6ef8e8f9b02f628e79f8e55d299a8f72847` from October 7, not this merge. Remote CI is disabled; this delivery relies on the recorded local verification. No workflow, production configuration or deployment setting was changed.

远端 Actions 当前关闭，本次没有远端 CI 成功记录。推送采用普通快进更新 `origin/dev`，推送前重新核对并获取远端分支。
