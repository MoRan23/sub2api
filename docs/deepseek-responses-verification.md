# DeepSeek Responses 验证记录

日期：2026-12-05。开发基线：`bd48132bf`。环境：Go 1.27.4、Windows amd64、AMD Ryzen 7 9700X。

## 覆盖范围

- OpenAI API Key、DeepSeek API Key；普通转发、透传、模型映射及自适应原生 Responses 路由。
- JSON、SSE、上游 SSE 聚合为非流式返回；真实 Forward 入口连续两轮恢复。
- 完整 raw reasoning、未知字段、大整数、顶层和内容分片签名；`store:false`、非 OpenAI 前缀 ID；已有原文优先、缺失项和占位项恢复。
- `effort:none` 原始意图在旧归一化前捕获；保留客户端明确提供的原文，不插入缺失推理。
- 工具结果前移、同批并行工具保序重排；重复、缺失配对及消息/推理/响应边界；custom、namespace 和 tool_search 转换后的缓存键一致。
- 混合 item ID/output_index、event header、分行 data、心跳、错误及截断；普通工具增量立即转发；超限有界缓冲后原样透传；独立内部批次 ID。
- Redis 多客户端共享、六维作用域隔离、逐引用七天 TTL、256 个引用容量、覆盖与淘汰清理、单批快照去重、64 KiB 边界、损坏值和 8×40 并发写入。
- 无会话身份时跳过缓存；缓存失败和超时放行；普通 OpenAI、OAuth、WebSocket、compact、Chat Completions 和 Anthropic 路径保持现有行为。

## 检查命令

```sh
go test -p 2 -tags unit ./internal/service \
  -run 'DeepSeek|Responses.*(Reasoning|ClientTool|Compact)|StoreFalse|InputItemID|WebSocketCompatibility' -count=1
go test -p 2 ./internal/repository -run 'TestGatewayCacheDeepSeekResponsesReplay' -count=1
go test -p 2 ./internal/pkg/apicompat -count=1
go test -p 2 -race ./internal/service ./internal/repository \
  -run 'Test(DeepSeek(NativeResponses|Responses)|GatewayCacheDeepSeekResponsesReplay)' -count=1
go build -p 2 -o <scratch>/deepseek-responses-server.exe ./cmd/server
git diff --check
```

功能检查通过：service 5.720s、repository 5.625s、apicompat 0.862s。Race 检查通过：service 6.687s、repository 2.509s。后端构建和差异格式检查通过。

## 性能

同一份 `BenchmarkDeepSeekResponsesNonDeepSeekCompatibility` 在基线与修改后各运行六次（`-benchmem -benchtime=300ms`），以下为中位数。该基准覆盖普通 OpenAI 的公共请求兼容入口；没有新增 Redis 调用或完整 JSON 对象解析。

| 输入 | 基线 ns/op | 修改后 ns/op | 两侧 B/op | 两侧 allocs/op |
| --- | ---: | ---: | ---: | ---: |
| 1 KiB | 5,210 | 5,302 | 45 | 3 |
| 64 KiB | 250,638 | 255,602 | 45 | 3 |
| 1 MiB | 4,066,222 | 4,063,996 | 45 | 3 |

耗时中位数变化约 -0.1% 至 +2.0%，分配量不变。

新增 DeepSeek 修补器的三轮基准中位数：

| 场景 | ns/op | B/op | allocs/op |
| --- | ---: | ---: | ---: |
| 约 49 KB 普通历史原样返回 | 23,726 | 516 | 3 |
| 约 555 KB、256 个工具引用，提取与恢复重排 | 1,931,246 | 3,572,772 | 4,711 |
| 512 个普通文本增量 | 85,836 | 98,719 | 1,030 |
| 512 个工具参数增量 | 84,157 | 115,105 | 1,030 |
| 512 个推理增量和终态补全 | 306,587 | 246,361 | 2,117 |

这些数字只测本地修补开销，不包含网络、Redis 往返或模型生成时间。

## 交付边界

Redis 验证使用隔离的 miniredis 实例。没有调用真实模型或付费搜索，没有部署或修改生产配置。远端 CI 按用户设置关闭；本次没有前端或数据库迁移。原有 17 份未跟踪排查文件保留。

## 通用会话身份修复验证

基线：`0e5c04e69`。继续使用上述 Go、操作系统和 CPU 环境，基准 `GOMAXPROCS=16`。

- 新增 8 个正文身份位置的连续两轮恢复，覆盖 OpenAI/DeepSeek API Key、普通转发、OpenAI 透传、JSON/SSE。
- 同一 Key 的两个会话交错使用相同 `call_id`、共享 `prompt_cache_key` 和不同 reasoning，各自恢复；身份解析不修改入站请求，出站身份继续遵循原有处理。
- 优先级、非字符串/空值、冲突、无身份、旧 Codex/Claude 缓存键、字段位置切换和执行 lane 均有回归。
- 两个 Redis scope 用相同 call ID 和批次 ID 并发读写仍隔离；B scope 写入 512 个引用发生淘汰，A scope 的旧调用和 reasoning 仍保留。
- 成功保存与缺推理错误的引用摘要可在同 scope 对照，跨 scope 不同；末尾最多 8 个，不记录原始身份、参数或 reasoning。

最终检查通过：

```sh
go test -p 2 -tags unit ./internal/service \
  -run '^(TestDeepSeek(Responses|NativeResponsesForward)|TestResolveOpenAIWS(ClientThreadID|ExecutionLane|ExecutionScope|DecisionByClientTransport)|TestOpenAIClientTransport)' -count=1
go test -p 2 -race -tags unit ./internal/service \
  -run '^TestDeepSeek(Responses|NativeResponsesForward)' -count=1
go test -p 2 ./internal/repository -run 'TestGatewayCacheDeepSeekResponsesReplay' -count=1
go build -p 2 -o <scratch>/deepseek-identity-server.exe ./cmd/server
git diff --check
```

Service 功能测试 5.395s，service race 7.215s；repository 功能测试 5.891s，新增两个并发/淘汰隔离测试 race 6.575s。后端构建通过。

HTTP 路径直接使用专用回放身份解析器，省去此前只供 WS 转发使用的重复作用域计算；WS/Unknown 路径仍调用原解析器。生产缓存接口、Lua、容量和 TTL 均未修改；每次历史查找/保存的 Redis 调用次数保持不变。

六轮交错基准的中位数如下。SSE、历史修补和成功保存基准使用同一测试代码分别编译基线与修改版；缓存使用内存测试实现，数值不含 Redis 网络耗时。

| 场景 | 基线 µs/op | 修改后 µs/op | 新增 B/op | 新增 allocs/op |
| --- | ---: | ---: | ---: | ---: |
| 普通响应观察 | 57.175 | 56.567 | 177 | 1 |
| 普通文本 SSE | 55.812 | 55.130 | 3 | 0 |
| 原样历史 | 20.089 | 20.124 | 0 | 0 |
| 256 个工具调用回填 | 1,738.390 | 1,655.789 | 0 | 0 |
| 保存 1 个工具引用并记录诊断 | 3.683 | 4.002 | 312 | 5 |
| 保存 8 个工具引用并记录诊断 | 8.303 | 9.175 | 1,097 | 19 |
| 保存 64 个工具引用并记录诊断 | 42.920 | 47.327 | 1,098 | 19 |

新增诊断只在成功保存后的终态计算一次引用摘要；64 个调用与 8 个调用的摘要分配量相当，开销受 8 条上限约束。普通文本 SSE 和原样历史的中位数基本不变。

完整旧 Forward 身份选择（包括原 WS 作用域计算）与新 HTTP 专用解析器，同进程六轮、2 MiB 请求的中位数：

| 身份来源 | 基线 µs/op | 修改后 µs/op | 基线 B/op → 修改后 | 基线 allocs/op → 修改后 |
| --- | ---: | ---: | ---: | ---: |
| thread header | 1,005.596 | 594.282 | 354 → 398 | 11 → 13 |
| session header | 1,969.193 | 592.524 | 445 → 398 | 15 → 13 |
| prompt_cache_key | 3,527.858 | 597.986 | 637 → 398 | 24 → 13 |
| Claude metadata | 4,386.228 | 591.252 | 1,356 → 526 | 22 → 14 |

小请求的 thread/session header 解析分别为 0.522 → 1.062 µs、0.790 → 1.063 µs；新增字段和冲突检查带来约 0.27～0.54 µs 的固定开销。小请求 prompt-cache/Claude 来源分别为 1.448 → 1.034 µs、1.632 → 1.321 µs。解析器读取浅层原始 JSON 字节，不解码完整请求体，也不复制大 input；转义 2 MiB 输入约为 0.398 ms、396 B/op、13 allocs/op。

本次仅提交并推送代码，未部署。部署后通过正常业务流量对照同 scope 的 `stored`/`hit`、身份来源和匿名工具引用，核对线上恢复及跨会话隔离。
