# v0.2.28 frontend merge validation

## Environment and result

Validated on 2026-12-07 in the dedicated `merge-upstream-v0-2-28/sub2api` worktree on Windows using Node v24.11.1 and pnpm 10.27.0. Local baseline: `908f72a6a`; upstream: `aa5d53fe81509314f371d53e3b3aa6495ac88b00`.

| Check | Observed result |
| --- | --- |
| Lockfile regeneration | Passed; dependency changes limited to DOMPurify 3.5.1 and vue-i18n/@intlify 11.4.25 |
| Fresh frozen-lockfile installation | Passed; dependencies installed in the new worktree |
| Focused regression selection | 83 test files, 1,493 tests passed; no failed or skipped tests |
| Final account merge assertions | Create/Edit suites rerun after strengthening compression integration assertions: 259 tests passed |
| Translation completeness | 3 tests passed, executed by the production build |
| TypeScript | `vue-tsc --noEmit` and production `vue-tsc -b` passed |
| Changed-file ESLint | Passed without `--fix`; final two edited test files also passed |
| Production build | Passed; 1,243 modules transformed; Vite bundling completed in 21.20 seconds |
| Whitespace check | `git diff HEAD --check -- frontend` passed |

The 259-test rerun repeats tests from the 1,493-test selection; it is not an additional unique test count. No test failures occurred in these runs and no assertions were weakened. Production assets were generated in the standard ignored `backend/internal/web/dist` directory for the embedded backend build.

## Merge decisions verified

- Combined Ollama Cloud adaptive protocols, legacy/monthly credits settings, custom URL preservation and whitelist initialization with the local account form behavior.
- Added `codex_request_compression` while preserving installation pin on create and changed-only attribution/Daybreak submission on edit. Existing compression tests now explicitly check these merge boundaries and absence of the removed `codex_fingerprint_mode` field.
- Kept the removed fingerprint-mode UI, type, translations, reset and serialization removed.
- Preserved custom account model catalog controls for OpenAI API Key accounts, the `/codex/models` input default, and the independent catalog helper. Accepted default client manifest download `format=codex` while explicit client versions still use `client_version`.
- Preserved UF/Fast mutual exclusion, independent free tiers, Daybreak, model service-tier modal, excluded groups and QQ configuration.
- Combined CC Switch transport selection with the local telemetry-disabled configuration.
- Kept dual-wallet display tests and accepted server-side global user usage sorting. Provider count remains `PROVIDERS.length`.
- Kept `xlsx` removed and `@testing-library/vue` installed. Replaced the two newly upstream-added untyped Ollama fixtures with `Account`-typed fixtures.

## Reproduction commands

Run from `frontend` unless otherwise stated:

```bash
pnpm install --lockfile-only --ignore-scripts
pnpm install --frozen-lockfile
pnpm run typecheck

pnpm exec vitest run \
  src/components/account/__tests__ \
  src/views/admin/__tests__/GroupsView.openaiForcedTier.spec.ts \
  src/views/admin/__tests__/GroupsView.codexManifest.spec.ts \
  src/views/admin/__tests__/GroupsView.compositePlatforms.spec.ts \
  src/components/admin/account/__tests__ \
  src/api/__tests__/codex.spec.ts \
  src/api/__tests__/settings.authSourceDefaults.spec.ts \
  src/utils/__tests__/ccswitchImport.spec.ts \
  src/utils/__tests__/codexCatalogConfig.spec.ts \
  src/utils/__tests__/modelAttribution.spec.ts \
  src/components/keys/__tests__/UseKeyModal.spec.ts \
  src/views/user/__tests__/KeysView.spec.ts \
  src/views/admin/__tests__/UsersView.spec.ts \
  src/views/admin/__tests__/ChannelMonitorView.grok.spec.ts \
  src/views/admin/__tests__/SettingsView.spec.ts \
  src/views/admin/__tests__/QQNotificationsView.spec.ts \
  src/views/admin/__tests__/ProxiesView.filters.spec.ts \
  src/components/common/__tests__/ProxySelector.testing.spec.ts \
  src/components/admin/user/__tests__/UserPlatformQuotaModal.spec.ts \
  src/components/user/__tests__/PlatformUsageBreakdown.spec.ts \
  src/composables/__tests__/useModelWhitelist.spec.ts \
  src/constants/__tests__/platforms.spec.ts \
  src/views/admin/__tests__/channelPlatformOptions.spec.ts \
  src/api/admin/__tests__/modelAttribution.spec.ts \
  --maxWorkers=4 --minWorkers=1

git diff HEAD --name-only -- . | sed 's|^frontend/||' \
  | rg '\.(vue|[cm]?[jt]sx?)$' | tr '\n' '\0' | xargs -0 pnpm exec eslint

pnpm run build

pnpm exec vitest run \
  src/components/account/__tests__/CreateAccountModal.spec.ts \
  src/components/account/__tests__/EditAccountModal.spec.ts \
  --maxWorkers=2 --minWorkers=1
pnpm exec eslint \
  src/components/account/__tests__/CreateAccountModal.spec.ts \
  src/components/account/__tests__/EditAccountModal.spec.ts
```

The final account rerun followed test-only assertion edits, so production assets remain current.

## Non-fatal output and logs

Installation reported ignored dependency build scripts for esbuild, msw and vue-demi; test/build execution succeeded with the installed packages. Tests emitted handled failure-path logs from AccountUsageCell and Vue fixture warnings in SettingsView (router-link stubs and the mocked locale watch source). Browserslist reported old caniuse-lite data. Vite reported mixed static/dynamic imports and a chunk exceeding 500 kB. These messages did not fail the checks; dependency refreshes or bundling changes beyond the approved versions were not introduced.

Raw logs for this session are in `C:/Users/Admin/.fastctx/world/conversations/codex-bdf98084/scratch/`:

- `frontend-tests.log`
- `frontend-merge-regressions.log`
- `frontend-lint.log`
- `frontend-build.log`

The typecheck output is in the same conversation's `out/j-hvqnfu.log`; installation output is in `out/j-y8ffm3.log`.
