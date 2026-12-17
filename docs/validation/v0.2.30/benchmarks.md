# v0.2.30 网关性能复测

基线为本站 `903783330`，对照为合入 `v0.2.30` 后的代码。使用同一台 AMD Ryzen 7 9700X、WSL Linux amd64、Go 1.27.5，`GOEXPERIMENT=greenteagc,jsonv2`。两版分别编译带 `unit` 标签的 service 和 repository 测试二进制，在各自包目录交替执行。首轮基线先跑，第二轮交换顺序，第三轮恢复。每版每个场景跑 3 轮，表中各项分别取中位数。

## 结论

- 初次合并后，普通调度和强制 UF 调度每次多分配 120 字节、4 次，忙碌重选路径最多增加 240 字节、8 次。原因是普通调度也建立了视频渠道上下文。将这一步限定到请求 `OpenAIEndpointCapabilityCodexVideoRead` 的路径后，五个调度场景的字节数和分配次数都回到基线。
- 2,000 个账号的批量写入每次约有 11 万至 19 万次分配。三种变更比例下，前后分配次数中位数相差至多 4 次。DeepSeek 的 256 次工具回放仍为 4,711 次分配。
- 三轮中，SSE 解析和 8 MiB 推理配置两个场景耗时上升超过 4%。各加测 5 轮、每项 2 秒，结果如下。两项差值均小于 1%，没有复现最初的增幅。

| 场景 | 合并前 ns/op | 合并后 ns/op | 耗时变化 | B/op 前 → 后 | allocs/op 前 → 后 |
| --- | ---: | ---: | ---: | ---: | ---: |
| `ForwardingSSEDeltaView/legacy=false` | 195.1 | 195.8 | +0.4% | 0 → 0 | 0 → 0 |
| `OpenAIEffortPreparedLargeInput/bytes_8388608/configuration_true` | 5063807 | 5105235 | +0.8% | 608 → 608 | 13 → 13 |

## 三轮明细

场景名省略 Go 的 `Benchmark` 前缀和 `-2` 后缀。同一列中的箭头从合并前指向合并后。时间来自本机微基准，未连接生产上游。

| 场景 | 合并前 ns/op | 合并后 ns/op | 耗时变化 | B/op 前 → 后 | allocs/op 前 → 后 |
| --- | ---: | ---: | ---: | ---: | ---: |
| `SchedulerCacheReadSharing/accounts_2000_groups_1` | 164129 | 166199 | +1.3% | 50784 → 50784 | 64 → 64 |
| `SchedulerCacheReadSharing/accounts_2000_groups_10` | 161762 | 167430 | +3.5% | 50784 → 50784 | 64 → 64 |
| `SchedulerCacheReadSharing/accounts_2000_groups_100` | 166601 | 171361 | +2.9% | 50784 → 50784 | 64 → 64 |
| `SchedulerCacheWriteChanges/accounts_2000_changed_0_percent` | 56604460 | 57843739 | +2.2% | 53561579 → 53566604 | 114690 → 114694 |
| `SchedulerCacheWriteChanges/accounts_2000_changed_1_percent` | 58558536 | 56561969 | -3.4% | 53854275 → 53852268 | 115534 → 115532 |
| `SchedulerCacheWriteChanges/accounts_2000_changed_100_percent` | 121821248 | 121142429 | -0.6% | 82727995 → 82730371 | 194491 → 194493 |
| `DeepSeekResponsesHistoryUnchanged` | 24861 | 24323 | -2.2% | 516 → 516 | 3 → 3 |
| `DeepSeekResponsesSSETextPassThrough` | 57334 | 58633 | +2.3% | 98776 → 98774 | 1030 → 1030 |
| `DeepSeekResponsesHistoryReplay256Calls` | 1738461 | 1737780 | 0.0% | 3572771 → 3572771 | 4711 → 4711 |
| `DeepSeekResponsesSSEToolDelta` | 60628 | 61178 | +0.9% | 115159 → 115158 | 1030 → 1030 |
| `DeepSeekResponsesSSEReasoning` | 288786 | 295349 | +2.3% | 200296 → 200297 | 2135 → 2135 |
| `ForwardingSSEDeltaView/legacy=true` | 1135 | 1130 | -0.4% | 864 → 864 | 18 → 18 |
| `ForwardingSSEDeltaView/legacy=false` | 185.1 | 196.7 | +6.3% | 0 → 0 | 0 → 0 |
| `OpenAIAccountSchedulerSelectTopK/n_16_k_3/heap_topk` | 498.1 | 504.9 | +1.4% | 896 → 896 | 9 → 9 |
| `OpenAIAccountSchedulerSelectTopK/n_16_k_3/full_sort` | 662.7 | 685.9 | +3.5% | 1560 → 1560 | 4 → 4 |
| `OpenAIAccountSchedulerSelectTopK/n_64_k_3/heap_topk` | 770.6 | 737.6 | -4.3% | 896 → 896 | 9 → 9 |
| `OpenAIAccountSchedulerSelectTopK/n_64_k_3/full_sort` | 3937 | 3938 | 0.0% | 5528 → 5528 | 4 → 4 |
| `OpenAIAccountSchedulerSelectTopK/n_256_k_5/heap_topk` | 1676 | 1723 | +2.8% | 1408 → 1408 | 11 → 11 |
| `OpenAIAccountSchedulerSelectTopK/n_256_k_5/full_sort` | 17730 | 17697 | -0.2% | 21912 → 21912 | 4 → 4 |
| `CodexResponsesRoutingSendBoundary/64KiB/ordered` | 3560 | 3193 | -10.3% | 3936 → 3936 | 41 → 41 |
| `CodexResponsesRoutingSendBoundary/64KiB/ordered_no_service_tier` | 11432 | 11200 | -2.0% | 3936 → 3936 | 41 → 41 |
| `CodexResponsesRoutingSendBoundary/64KiB/reordered` | 50749 | 45825 | -9.7% | 77778 → 77778 | 45 → 45 |
| `CodexResponsesRoutingSendBoundary/1024KiB/ordered` | 3371 | 3161 | -6.2% | 3936 → 3936 | 41 → 41 |
| `CodexResponsesRoutingSendBoundary/1024KiB/ordered_no_service_tier` | 130928 | 135768 | +3.7% | 3936 → 3936 | 41 → 41 |
| `CodexResponsesRoutingSendBoundary/1024KiB/reordered` | 653008 | 650690 | -0.4% | 1060837 → 1060836 | 45 → 45 |
| `CodexResponsesRoutingSendBoundary/8192KiB/ordered` | 2975 | 2932 | -1.4% | 3936 → 3936 | 41 → 41 |
| `CodexResponsesRoutingSendBoundary/8192KiB/ordered_no_service_tier` | 1017639 | 992468 | -2.5% | 3936 → 3936 | 41 → 41 |
| `CodexResponsesRoutingSendBoundary/8192KiB/reordered` | 4897439 | 4954317 | +1.2% | 8400906 → 8400904 | 45 → 45 |
| `OpenAIEffortConfigurationLargeInput` | 259748 | 254174 | -2.1% | 40 → 40 | 3 → 3 |
| `OpenAIEffortPreparedLargeInput/bytes_65536/configuration_false` | 25674 | 25728 | +0.2% | 560 → 560 | 11 → 11 |
| `OpenAIEffortPreparedLargeInput/bytes_65536/configuration_true` | 41740 | 42232 | +1.2% | 608 → 608 | 13 → 13 |
| `OpenAIEffortPreparedLargeInput/bytes_1048576/configuration_false` | 400984 | 403315 | +0.6% | 560 → 560 | 11 → 11 |
| `OpenAIEffortPreparedLargeInput/bytes_1048576/configuration_true` | 633607 | 645063 | +1.8% | 608 → 608 | 13 → 13 |
| `OpenAIEffortPreparedLargeInput/bytes_8388608/configuration_false` | 3305647 | 3300812 | -0.1% | 560 → 560 | 11 → 11 |
| `OpenAIEffortPreparedLargeInput/bytes_8388608/configuration_true` | 5034734 | 5242969 | +4.1% | 608 → 608 | 13 → 13 |
| `OpenAIServiceTierUnchangedBody` | 98.31 | 97.78 | -0.5% | 48 → 48 | 3 → 3 |
| `OpenAIResponseSSETypeExtraction/legacy_double_parse` | 66.06 | 65.13 | -1.4% | 32 → 32 | 1 → 1 |
| `OpenAIResponseSSETypeExtraction/reused_single_parse` | 43.81 | 43.3 | -1.2% | 32 → 32 | 1 → 1 |
| `OpenAIUpstreamRequestBodySnapshot/bytes_1024` | 27.12 | 26.3 | -3.0% | 80 → 80 | 2 → 2 |
| `OpenAIUpstreamRequestBodySnapshot/bytes_1048576` | 25.46 | 25.86 | +1.6% | 80 → 80 | 2 → 2 |
| `OpenAIWSResponseExclusionCompatibility/absent` | 18.12 | 18.21 | +0.5% | 0 → 0 | 0 → 0 |
| `OpenAIWSResponseExclusionCompatibility/empty` | 12.54 | 12.34 | -1.6% | 0 → 0 | 0 → 0 |
| `OpenAIWSResponseExclusionCompatibility/defaults` | 12.46 | 12.26 | -1.6% | 0 → 0 | 0 → 0 |
| `CachedOpenAIUltrafastCapability/1` | 263.8 | 269.9 | +2.3% | 0 → 0 | 0 → 0 |
| `CachedOpenAIUltrafastCapability/100` | 289.3 | 290.6 | +0.4% | 0 → 0 | 0 → 0 |
| `UltrafastSchedulingCachedCatalog/ordinary` | 14631 | 14348 | -1.9% | 14912 → 14912 | 72 → 72 |
| `UltrafastSchedulingCachedCatalog/forced` | 12701 | 12264 | -3.4% | 14024 → 14024 | 50 → 50 |
| `UltrafastSchedulingCachedCatalog/ordinary_all_busy` | 16289 | 15852 | -2.7% | 17304 → 17304 | 95 → 95 |
| `UltrafastSchedulingCachedCatalog/forced_all_busy` | 27311 | 27123 | -0.7% | 22896 → 22896 | 197 → 197 |
| `UltrafastSchedulingCachedCatalog/forced_preferred_busy` | 27526 | 27429 | -0.4% | 22272 → 22272 | 184 → 184 |
| `OpenAIWSForwarderHotPath` | 71540 | 70973 | -0.8% | 33181 → 33181 | 847 → 847 |
| `OpenAIWSPoolAcquire` | 1154 | 1196 | +3.6% | 584 → 584 | 10 → 10 |

## 复现

在每个版本的 `backend` 目录执行以下命令。交替测试时重复执行命令并交换版本顺序，或使用 `go test -c` 预先编译后用相同的 `-test.*` 参数运行。

```bash
export GOTOOLCHAIN=go1.27.5 GOEXPERIMENT=greenteagc,jsonv2
export GOMAXPROCS=2 GOMEMLIMIT=4GiB
go test -tags=unit -mod=readonly -vet=off -run '^$' -count=1 -benchmem -cpu=2 -benchtime=800ms -bench '^(BenchmarkCodexResponsesRoutingSendBoundary|BenchmarkDeepSeekResponsesHistoryUnchanged|BenchmarkDeepSeekResponsesHistoryReplay256Calls|BenchmarkOpenAIWSPoolAcquire|BenchmarkUltrafastSchedulingCachedCatalog|BenchmarkCachedOpenAIUltrafastCapability|BenchmarkOpenAIEffortPreparedLargeInput|BenchmarkOpenAIEffortConfigurationLargeInput|BenchmarkOpenAIWSForwarderHotPath|BenchmarkOpenAIServiceTierUnchangedBody|BenchmarkOpenAIWSResponseExclusionCompatibility|BenchmarkDeepSeekResponsesSSETextPassThrough|BenchmarkDeepSeekResponsesSSEToolDelta|BenchmarkDeepSeekResponsesSSEReasoning|BenchmarkOpenAIAccountSchedulerSelectTopK|BenchmarkForwardingSSEDeltaView|BenchmarkOpenAIResponseSSETypeExtraction|BenchmarkOpenAIUpstreamRequestBodySnapshot)$' ./internal/service
go test -tags=unit -mod=readonly -vet=off -run '^$' -count=1 -benchmem -cpu=2 -benchtime=800ms -bench '^(BenchmarkSchedulerCacheReadSharing|BenchmarkSchedulerCacheWriteChanges)$' ./internal/repository
go test -tags=unit -mod=readonly -vet=off -run '^$' -count=1 -benchmem -cpu=2 -benchtime=2s -bench '^BenchmarkForwardingSSEDeltaView$/^legacy=false$' ./internal/service
go test -tags=unit -mod=readonly -vet=off -run '^$' -count=1 -benchmem -cpu=2 -benchtime=2s -bench '^BenchmarkOpenAIEffortPreparedLargeInput$/^bytes_8388608$/^configuration_true$' ./internal/service
```
