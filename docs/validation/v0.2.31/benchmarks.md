# v0.2.31 热路径性能对照

在同一台 AMD Ryzen 7 9700X 的 WSL2 Linux amd64 上，使用 Go 1.27.5 和 `GOEXPERIMENT=greenteagc,jsonv2`。分别编译本站 `7481b9602` 和合并版本的 service 测试二进制。为直接比较上游新增的三个 16 MiB 基准，只在基线的临时副本中补入同一份 `openai_ws_large_request_benchmark_test.go`，不改变基线生产代码。

## 五轮中位数

固定 CPU 4、8，`-test.cpu=2`。每个场景设为 800 ms，每轮交换先后顺序，各运行五轮。取每个指标的中位数，耗时变化按两侧中位数计算。负值表示耗时减少。场景名称省略 `Benchmark` 前缀。

| 场景 | 合并前 ns/op | 合并后 ns/op | 耗时变化 | B/op 前 → 后 | allocs/op 前 → 后 |
| --- | ---: | ---: | ---: | ---: | ---: |
| `CodexEngineBillingUsageEvent/aggregate` | 8639 | 8880 | +2.8% | 5745 → 5745 | 143 → 143 |
| `CodexEngineBillingUsageEvent/ttl` | 10956 | 10970 | +0.1% | 7002 → 7002 | 164 → 164 |
| `DeepSeekResponsesHistoryReplay256Calls` | 1643149 | 1652512 | +0.6% | 3572770 → 3572770 | 4711 → 4711 |
| `ForwardingSSEDeltaView/legacy=false` | 191 | 189 | -1.0% | 0 → 0 | 0 → 0 |
| `ForwardingSSEDeltaView/legacy=true` | 1163 | 1138 | -2.1% | 864 → 864 | 18 → 18 |
| `ForwardingWSComparable/bytes=1048576/escaped=false/legacy=false` | 619234 | 657212 | +6.1% | 2236 → 2239 | 38 → 38 |
| `ForwardingWSComparable/bytes=65536/escaped=false/legacy=false` | 41494 | 43296 | +4.3% | 2232 → 2232 | 38 → 38 |
| `OpenAIGroupAPIKeyCatalogHotEntry` | 11272 | 11248 | -0.2% | 18325 → 17253 | 80 → 80 |
| `OpenAILargeNativeRequest/api_key_store_false` | 61123704 | 63106971 | +3.2% | 21 → 21 | 2 → 2 |
| `OpenAILargeNativeRequest/input_ids` | 12918865 | 13078767 | +1.2% | 24 → 24 | 1 → 1 |
| `OpenAILargeNativeRequest/legacy_ingress` | 34415799 | 34540765 | +0.4% | 0 → 0 | 0 → 0 |
| `OpenAILargeNativeRequest/reasoning_replay` | 9826140 | 10281818 | +4.6% | 0 → 0 | 0 → 0 |
| `OpenAIResponses_LargeInputImageBillingRaw/32MB` | 13859563 | 13534568 | -2.3% | 104 → 104 | 2 → 2 |
| `OpenAIResponses_LargeInputImageBillingRaw/4MB` | 1678032 | 1680562 | +0.2% | 104 → 104 | 2 → 2 |
| `OpenAIWSLargeRequestBridgeRawField` | 9854590 | 3957599 | -59.8% | 16786049 → 24 | 8 → 1 |
| `OpenAIWSLargeRequestGrokNullSanitize` | 23012092 | 172074 | -99.3% | 100676309 → 0 | 53 → 0 |
| `OpenAIWSLargeRequestRawItemsPrefixReject` | 28991140 | 6.684 | ↓ >99.99% | 108019959 → 0 | 60 → 0 |
| `UltrafastSchedulingCachedCatalog/forced` | 12679 | 12701 | +0.2% | 14024 → 12696 | 50 → 50 |
| `UltrafastSchedulingCachedCatalog/forced_all_busy` | 27286 | 29391 | +7.7% | 22896 → 21584 | 197 → 197 |
| `UltrafastSchedulingCachedCatalog/forced_preferred_busy` | 26975 | 28115 | +4.2% | 22272 → 20960 | 184 → 184 |
| `UltrafastSchedulingCachedCatalog/ordinary` | 13947 | 14514 | +4.1% | 14912 → 13584 | 72 → 72 |
| `UltrafastSchedulingCachedCatalog/ordinary_all_busy` | 15472 | 15475 | 0.0% | 17304 → 15976 | 95 → 95 |
| `UsageRecordLifecycleAuthenticated/ws_replay/bytes=1048576/owned_snapshot` | 490288 | 524088 | +6.9% | 1061119 → 1061121 | 125 → 125 |
| `UsageRecordLifecycleAuthenticated/ws_replay/bytes=8192/owned_snapshot` | 11879 | 12227 | +2.9% | 20698 → 20698 | 125 → 125 |

- 16 MiB 字段提取的分配从约 16 MiB 降至 24 字节。Grok 无需修正的输入和首字节已可判定前缀不匹配的输入均降至零分配，后者只测快速拒绝分支。
- 目录热命中每次读取账号和发出 HTTP 请求均为 0，分配次数维持 80，字节数由 18,325 降至 17,253。仅在渠道有限制时追加缓存版本，避免未限制请求为版本字段额外分配。
- 1 MiB WS 对比的每轮原始耗时（ns/op）：原版 674432、619234、607638、605724、635359，合并后 674376、682244、657212、649769、632880。该场景遍历已验证的 JSON，排除 input、前序响应 ID 与传输元数据后重新编码；两版比较、跳过字段和扫描字符串的函数源码一致。

## 延长采样

将五轮中位耗时增加超过 4% 的七个场景分别延长到每次 2 秒，再各跑五轮。调换首轮运行顺序，其余参数相同。保留两轮数据，避免只展示更快的一组结果。

| 场景 | 合并前 ns/op | 合并后 ns/op | 耗时变化 | B/op 前 → 后 | allocs/op 前 → 后 |
| --- | ---: | ---: | ---: | ---: | ---: |
| `ForwardingWSComparable/bytes=1048576/escaped=false/legacy=false` | 630066 | 630545 | +0.1% | 2233 → 2235 | 38 → 38 |
| `ForwardingWSComparable/bytes=65536/escaped=false/legacy=false` | 42087 | 42692 | +1.4% | 2232 → 2232 | 38 → 38 |
| `OpenAILargeNativeRequest/reasoning_replay` | 10533821 | 10375868 | -1.5% | 0 → 0 | 0 → 0 |
| `UltrafastSchedulingCachedCatalog/forced_all_busy` | 27767 | 28865 | +4.0% | 22896 → 21584 | 197 → 197 |
| `UltrafastSchedulingCachedCatalog/forced_preferred_busy` | 27678 | 28219 | +2.0% | 22294 → 20981 | 184 → 184 |
| `UltrafastSchedulingCachedCatalog/ordinary` | 14196 | 14717 | +3.7% | 14912 → 13584 | 72 → 72 |
| `UsageRecordLifecycleAuthenticated/ws_replay/bytes=1048576/owned_snapshot` | 515779 | 524978 | +1.8% | 1061138 → 1061136 | 125 → 125 |

复测中 1 MiB WS 对比差异为 +0.1%，64 KiB 为 +1.4%。强制调度、所有候选账号均繁忙时增加约 1.10 µs/op（+4.0%），普通调度增加约 0.52 µs/op（+3.7%）；两者每次分配次数未变，分配字节数分别减少 1,312 和 1,328。这些数据测量单个函数或调用链，不包含上游网络等待。

## 复现命令

在各版本的 `backend` 目录编译，分别在其 `internal/service` 目录运行。基线临时副本需要上文提到的三个基准函数。将 `benchbin` 指向对应版本的绝对路径，分两批交替运行，第二批首轮由合并版先跑。

```bash
export GOEXPERIMENT=greenteagc,jsonv2
benchbin="$PWD/service.test"
go test -tags unit -c ./internal/service -o "$benchbin"
cd internal/service
taskset -c 4,8 "$benchbin" -test.run='^$' -test.cpu=2 -test.benchmem -test.benchtime=800ms \
  -test.bench='^Benchmark(OpenAILargeNativeRequest|OpenAIGroupAPIKeyCatalogHotEntry|UltrafastSchedulingCachedCatalog|CodexEngineBillingUsageEvent|ForwardingSSEDeltaView|DeepSeekResponsesHistoryReplay256Calls)$|^BenchmarkForwardingWSComparable$/^bytes=(65536|1048576)$/^escaped=false$/^legacy=false$|^BenchmarkUsageRecordLifecycleAuthenticated$/^ws_replay$/^bytes=(8192|1048576)$/^owned_snapshot$|^BenchmarkOpenAIResponses_LargeInputImageBillingRaw$/^(4MB|32MB)$|^BenchmarkOpenAIWSLargeRequest(BridgeRawField|RawItemsPrefixReject|GrokNullSanitize)$'
taskset -c 4,8 "$benchbin" -test.run='^$' -test.cpu=2 -test.benchmem -test.benchtime=2s \
  -test.bench='^BenchmarkForwardingWSComparable$/^bytes=(65536|1048576)$/^escaped=false$/^legacy=false$|^BenchmarkOpenAILargeNativeRequest$/^reasoning_replay$|^BenchmarkUltrafastSchedulingCachedCatalog$/^(forced_all_busy|forced_preferred_busy|ordinary)$|^BenchmarkUsageRecordLifecycleAuthenticated$/^ws_replay$/^bytes=1048576$/^owned_snapshot$'
```
