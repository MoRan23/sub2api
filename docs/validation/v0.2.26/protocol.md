# v0.2.26 协议与提示词合并验证

验证日期：2026-11-30。合并前基线为 `7db118a50`，上游为 `f53641e53`；current 指本次保留本地定制行为的合并工作树。

## 终态结果

所有本节结果使用 WSL、Go 1.27.4、`GOEXPERIMENT=greenteagc,jsonv2`、`GOMAXPROCS=2`。服务与 handler 使用 `-tags=unit`。下表用例数按顶层 `Test...` 统计，不重复计入子测试。

| 范围 | 通过 | 失败 | 跳过 | 记录 |
| --- | ---: | ---: | ---: | --- |
| 协议 service，45 个测试文件 | 479 | 4 | 0 | [protocol-service-unit-retest.log](raw/protocol-service-unit-retest.log) |
| 协议 handler，4 个测试文件 | 27 | 0 | 0 | [protocol-handler-unit-retest.log](raw/protocol-handler-unit-retest.log) |
| network/cyber/capability service race，11 个测试文件 | 48 | 0 | 0 | [protocol-network-cyber-race.log](raw/protocol-network-cyber-race.log) |
| `internal/pkg/apicompat` 完整包 race | 包通过 | 0 | — | [protocol-apicompat-race.log](raw/protocol-apicompat-race.log) |
| `openai`、`apicompat`、`codexcontext`、`securityaudit` 四个完整小包 | 4 包通过 | 0 | — | [protocol-base-packages-unit.log](raw/protocol-base-packages-unit.log) |
| TXT 统一 LF 后的 `internal/pkg/openai` 复跑 | 包通过 | 0 | — | [protocol-openai-lf-retest.log](raw/protocol-openai-lf-retest.log) |

service 剩余 4 项失败均在合并前基线复现，实际失败断言与 current 相同。完整选择集保存在 [protocol-test-selection.json](raw/protocol-test-selection.json)：`service` 为 483 项，`handler` 为 27 项，`race` 为 48 项。每个分组按测试源文件列出准确的顶层测试名。

覆盖包含 Responses 工具能力切换、transport/no-penalty、Antigravity、Gemini、Kimi、OpenCode、Codex 目录与默认请求，以及：

- `gateway_tool_rewrite_stream_test.go`、`gateway_message_start_output_usage_test.go`、`gateway_streaming_test.go`、`gateway_thinking_filter_precheck_test.go`。
- apicompat 完整包中的 `anthropic_thinking_tokens_usage_test.go`、Responses stream lifecycle/terminal event、null tool index、object arguments、request invariants。

usage handler、DTO、memory/compact 以及总构建由相应专项记录覆盖，不计入本表的协议选择集。

## 四项基线失败的精确对照

对照记录：[protocol-baseline-failure-comparison.log](raw/protocol-baseline-failure-comparison.log)。该次基线运行还包含 `TestGPT61TerraBaseInstructionsUseOfficialTemplate`，用于核对初轮第 5 项失败；此项在 current 最终复跑中已通过。

| 完整失败测试名 | 断言期待 | `7db118a50` 实际结果 | current 实际结果 |
| --- | --- | --- | --- |
| `TestCodexAliasFailoverMappingHonorsModelRouting/routing_rule_resolves_the_alias` | 默认 reasoning 为 `"medium"` | `"low"` | `"low"` |
| `TestConvertOpenAIModelListToCodexManifestLeavesUnsupportedBodiesUnchanged/empty_data_unchanged` | `{"object":"list","data":[]}` 原样保留 | `{"models":[]}` | `{"models":[]}` |
| `TestFetchCodexModelsManifestOAuth401OnlyCoolsSelectedAuthorization` | `the failing slot should cool down` 为 true | `Should be true` 失败；状态仓库未配置 | 相同断言失败；状态仓库未配置 |
| `TestFetchCodexModelsManifestOAuth401TokenRevokedOnlyDisablesSelectedAuthorization` | `the failing authorization requires reauthorization` 非空 | `Should NOT be empty` 失败；状态仓库未配置 | 相同断言失败；状态仓库未配置 |

两个 OAuth 测试在两版都记录 `OpenAI OAuth account state repository is not configured`。第一项对应 `oauth_401_set_temp_unschedulable_failed`，第二项对应 `account_set_error_failed`。日志格式由基线文本日志变为 current JSON 日志，错误内容和断言结果一致。

没有为使上述旧断言通过而更改本地默认 reasoning、空目录转换或授权状态行为。

## 验证期间修复

### 内嵌提示词保持官方 LF

工作树配置 `core.autocrlf=true`，原 `.gitattributes` 未约束 TXT。检查时 10 个 `backend/internal/pkg/openai/instructions*.txt` 均为 CRLF；Go embed 会保留这些字节，而 JSON 的 `instructions_template` 解码为 LF。这使 current 的 `TestGPT61TerraBaseInstructionsUseOfficialTemplate` 逐行比较失败。

处理方式：

1. 在 `.gitattributes` 增加 `backend/internal/pkg/openai/instructions*.txt text eol=lf`。
2. 将上述 10 个文件的工作树换行统一为 LF，文字语义保持不变。
3. 核对 current Astra TXT：规范换行后与 upstream 原始文本、Terra JSON 中的模板均精确相同。

该测试已在最终 service 回归中通过；`internal/pkg/openai` 完整小包也单独复跑通过。6.1 Sol 继续以 JSON 模板作为单一来源，启动时解析一次；此次换行修复没有重新引入独立 TXT。

### terminal_info 测试遵循本地 Responses 契约

上游新增的两条 handler 测试仍按旧 `call_id` 规则断言，已在 `openai_page_context_test.go` 调整：

- `TestNormalizeCodexTerminalInfoIssue8991`：带名称的 standalone `function_call_output` 在归一化前也有效；应通过验证且不写错误响应。归一化后仍检查完整的 `<external_terminal_info>...</external_terminal_info>` 用户消息。
- `TestNormalizeCodexTerminalInfoPreservesUnrelatedResults`：归一化继续保留真实工具结果和无关结果；缺少配对上下文的 `call_real` 按本地规则触发 `requires item_reference ids matching each call_id`，不再期待缺失 `call_id` 的错误。

此次调整仅修正新增测试预期，保留本地 standalone output 与真实工具结果的上下文校验规则。最终 27 项 handler 协议测试全部通过。

## 可复现命令

以下命令在 WSL 的当前源码 `backend` 目录运行。选择集直接读取仓库内 JSON，不依赖本次会话的绝对临时二进制路径。`go test` 会以测试包目录为运行目录；若手动运行编译后的 binary，必须同样切到 `internal/service` 或 `internal/handler`，使相对 fixture 路径有效。

```bash
export GOTOOLCHAIN=go1.27.4
export GOEXPERIMENT=greenteagc,jsonv2
export GOMAXPROCS=2
selection=../docs/validation/v0.2.26/raw/protocol-test-selection.json

protocol_pattern() {
  python3 - "$selection" "$1" <<'PY'
import json
import sys
with open(sys.argv[1], encoding="utf-8") as source:
    groups = json.load(source)
names = [name for tests in groups[sys.argv[2]].values() for name in tests]
print("^(" + "|".join(names) + ")$")
PY
}

go test -p 1 -tags=unit ./internal/service \
  -run "$(protocol_pattern service)" -count=1 -timeout=10m -v
go test -p 1 -tags=unit ./internal/handler \
  -run "$(protocol_pattern handler)" -count=1 -timeout=10m -v
go test -p 1 -tags=unit -race ./internal/service \
  -run "$(protocol_pattern race)" -count=1 -timeout=10m -v

go test -p 1 ./internal/pkg/openai ./internal/pkg/apicompat \
  ./internal/pkg/codexcontext ./internal/securityaudit -count=1
go test -p 1 -race ./internal/pkg/apicompat -count=1
go test -p 1 ./internal/pkg/openai -count=1
```

本次为减少重复编译，实际先构建测试 binary，再运行同一选择器。等价的构建、运行模式如下；每条命令分别记录退出码，service 选择集因上述 4 项既有失败返回 1。

```bash
test_bin_dir=$(mktemp -d)
service_pattern=$(protocol_pattern service)
handler_pattern=$(protocol_pattern handler)
race_pattern=$(protocol_pattern race)

go test -p 1 -tags=unit -c -o "$test_bin_dir/service.test" ./internal/service
go test -p 1 -tags=unit -c -o "$test_bin_dir/handler.test" ./internal/handler
go test -p 1 -tags=unit -race -c -o "$test_bin_dir/service-race.test" ./internal/service

(cd internal/service && "$test_bin_dir/service.test" \
  -test.run="$service_pattern" -test.count=1 -test.timeout=10m -test.v)
(cd internal/handler && "$test_bin_dir/handler.test" \
  -test.run="$handler_pattern" -test.count=1 -test.timeout=10m -test.v)
(cd internal/service && "$test_bin_dir/service-race.test" \
  -test.run="$race_pattern" -test.count=1 -test.timeout=10m -test.v)
```

基线比较：分别在 `7db118a50` 的独立源码 checkout 与 current 的 `backend` 目录，使用上面的三个环境变量及下面的精确选择器。前四项复现表内失败；最后一项记录 Terra 模板修复前后的变化。

```bash
comparison_pattern='^(TestCodexAliasFailoverMappingHonorsModelRouting|TestConvertOpenAIModelListToCodexManifestLeavesUnsupportedBodiesUnchanged|TestFetchCodexModelsManifestOAuth401OnlyCoolsSelectedAuthorization|TestFetchCodexModelsManifestOAuth401TokenRevokedOnlyDisablesSelectedAuthorization|TestGPT61TerraBaseInstructionsUseOfficialTemplate)$'
go test -p 1 -tags=unit ./internal/service \
  -run "$comparison_pattern" -count=1 -timeout=5m -v
```

初轮记录保留在 `protocol-service-unit.log` 和 `protocol-handler-unit.log`；终态应读取带 `-retest` 的日志。`protocol-service-rebuild.log` 是一次 `-p1` 与 `-c` 组合被工具链拒绝的命令记录，随后改用上文的 `-p 1` 成功构建，记录为 `protocol-service-rebuild-corrected.log` 和 `protocol-handler-rebuild-corrected.log`。
