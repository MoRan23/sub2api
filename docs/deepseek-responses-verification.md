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
