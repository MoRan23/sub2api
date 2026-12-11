# Codex 0.177.1 本地验证

日期：2026-12-11（北京时间）。修改前基线：`a6c216d72`。Codex 来源：本地 `D:/Code/codex/codex` 的 Rust workspace 0.177.1，无 Git 历史。

## 结果

- `internal/service` 使用 `-tags=unit` 编译测试二进制，定向 **263 个顶层测试全部通过，包含子用例共 973 项**。
- `go test ./internal/pkg/openai ./internal/pkg/codexnative` 通过。
- `GOOS=linux GOARCH=amd64 CGO_ENABLED=0 GOEXPERIMENT=jsonv2 go build -trimpath ... ./cmd/server` 通过。
- 修改文件格式检查及 `git diff --check` 通过。
- 原始目录资源未修改：12 条非 Daybreak 描述符扣除已记录的本地兼容扩展后，与 0.177.1 来源一致；保留两条本地 Daybreak 描述符。

服务测试覆盖裁剪头四种构建路径、客户端空值和管理员覆盖、指纹总开关、WS 握手与续传兼容、正文原文保留和范围、压缩与重试、UF 快照、遥测字段与时长、版本优先级、完整目录与 ETag，以及 DeepSeek 会话隔离和 reasoning 回放。测试列表从对应测试文件中的 Test 函数生成，含 `openai_codex_version_consistency_test.go` 和 `openai_codex_request_compression_test.go` 的 unit 用例。

## 修正的测试期望

原 HEAD 可复现以下两个失败，原因是 OAuth 默认启用 zstd 后，旧测试仍把捕获的压缩字节直接交给 gjson：

- `TestOpenAIGatewayService_OAuthRetriesExactRejectedStatus`
- `TestOpenAIGatewayService_OpenAIHTTPStripsInputNamespacesBeforeFirstForward`

现根据真实 Content-Encoding 解压捕获正文，再检查被拒字段恢复和嵌套 namespace 保留，保留生产压缩默认值。

压缩组合测试还分别检查实际出站对象的有序语义快照、压缩后的 GetBody 重放，以及调用方原请求保持原文、未被压缩。最终策略处理可能克隆请求，不要求原调用对象同步改变字段顺序。

## 性能方法

环境：Windows/amd64，AMD Ryzen 7 9700X，Go 1.27.4，`GOEXPERIMENT=greenteagc,jsonv2`，`-test.cpu=2`。基线从 HEAD 导出到临时目录，仅加入同一份、只依赖既有网关 API 的 `openai_codex_routing_boundary_benchmark_test.go`。

前后均用 `go test -tags=unit -c` 构建。在同机没有其他构建任务时，交替执行三轮 baseline → final，`-test.benchtime=500ms -test.count=1`。下表为三轮中位数。发送边界基准关闭压缩，以本地 stub 消费请求，不包含网络或上游生成时间；原 HEAD 没有执行字段前置，因此表中明确呈现新增工作的绝对成本，不将其描述为首字提速证据。

基准选择：

```text
BenchmarkCodexResponsesRoutingSendBoundary
BenchmarkDeepSeekResponsesHistoryUnchanged
BenchmarkDeepSeekResponsesHistoryReplay256Calls
BenchmarkOpenAIWSPoolAcquire
```

| 发送边界场景 | HEAD | 最终 | HEAD / 最终分配次数 |
| --- | ---: | ---: | ---: |
| 64 KiB，三字段已前置 | 4.61 μs | 4.06 μs | 41 / 41 |
| 1 MiB，三字段已前置 | 4.00 μs | 4.34 μs | 41 / 41 |
| 8 MiB，三字段已前置 | 3.79 μs | 3.89 μs | 41 / 41 |
| 64 KiB，已前置、无 service_tier | 4.31 μs | 12.71 μs | 41 / 41 |
| 1 MiB，已前置、无 service_tier | 3.93 μs | 146.05 μs | 41 / 41 |
| 8 MiB，已前置、无 service_tier | 3.95 μs | 1.15 ms | 41 / 41 |
| 64 KiB，需要重排 | 4.42 μs | 61.32 μs | 41 / 45 |
| 1 MiB，需要重排 | 4.07 μs | 0.795 ms | 41 / 45 |
| 8 MiB，需要重排 | 4.10 μs | 6.395 ms | 41 / 45 |

已前置路径的发送边界均保持 3936 B/op。需要重排时，新增分配由一个正文缓冲区及请求重放包装组成，8 MiB 场景合计约 8.40 MB/op。

独立 helper 使用 `-test.benchtime=300ms -test.count=3`：

- 三字段已前置：约 92–96 ns/op，**0 B/op、0 allocs/op**，不扫描大 input。
- 无 service_tier：不分配正文，8 MiB 约 1.12 ms；保留一次扫描以识别晚出现或转义的路由键。
- 需要重排：**一次正文缓冲分配**；最多四段非路由原文直接拼接，不创建嵌套对象。一次字段定位扫描、一次有效性检查和一次输出复制。
- 两个裁剪头的 WS 兼容键：缺失、显式空值、默认值均 **0 B/op、0 allocs/op**。

| 未改变语义的现有路径 | HEAD | 最终 | 分配 |
| --- | ---: | ---: | --- |
| DeepSeek history unchanged | 33.09 μs | 30.92 μs | 两边均 516 B、3 次 |
| DeepSeek replay 256 calls | 2.73 ms | 2.32 ms | 两边均 3,572,770 B、4,711 次 |
| WS pool parallel acquire | 1.10 μs | 1.01 μs | 两边均 584 B、10 次 |

这些耗时差异仅记录观测值，不主张未修改的 DeepSeek 路径获得了代码层面的加速。已解决初版 WS 多出的 48 B／2 次分配、发送快照多出的 80 B／2 次分配，以及重排过程第三遍字段扫描。初版 8 MiB 重排发送边界约 7.8 ms，最终约 6.4 ms。

## 交付边界

没有修改独立适配器、生产配置或远端 CI，没有发起真实模型请求或部署生产服务。已有工作区临时文件保留，测试二进制与原始日志位于本机临时验证目录，不纳入提交。
