# v0.2.29 合并性能复测

在同一台机器的 WSL Ubuntu 24.04 上用 Go 1.27.5、linux/amd64 和 `GOEXPERIMENT=greenteagc,jsonv2` 构建两套单元测试二进制。基线为本站 `f1aee8f3e`，合并版本包含上游 `b0d971761` 及冲突处理。两边使用相同的编译器，隔离代码变更的影响。

每个场景分别测三次。第一、三轮先跑基线，第二轮先跑合并版。每轮使用 `GOMAXPROCS=2`、`-test.cpu=2`、`-test.benchtime=800ms` 和 `-test.benchmem`，不并行跑其他测试或构建。表内为三轮中位数，正数代表耗时增加，负数代表耗时减少。各场景的单次操作含义不同，只横向比较同一行。

首轮排查发现非 GPT-6.3 模型也会执行别名规范化，推理强度处理多出 1 次分配、16 B。模型名不含 `6.3` 时直接返回，复测中 7 个推理强度场景的分配数及字节数已与基线一致。调度缓存写入测试以 2,000 个账号为一批，分配计数有轻微波动。37 个场景耗时中位数变化在 −6.4% 到 +3.0% 之间。这些是本地微基准，未测生产端到端延迟。

| 场景（省略 Benchmark 前缀） | 原 ns/op | 合并 ns/op | 变化 | B/op | allocs/op |
| --- | ---: | ---: | ---: | ---: | ---: |
| `SchedulerCacheReadSharing/accounts_2000_groups_1` | 165012 | 168038 | +1.8% | 50784 → 50784 | 64 → 64 |
| `SchedulerCacheReadSharing/accounts_2000_groups_10` | 170305 | 161406 | -5.2% | 50784 → 50784 | 64 → 64 |
| `SchedulerCacheReadSharing/accounts_2000_groups_100` | 168654 | 166308 | -1.4% | 50784 → 50784 | 64 → 64 |
| `SchedulerCacheWriteChanges/accounts_2000_changed_0_percent` | 61221563 | 63079561 | +3% | 53562929 → 53563830 | 114689 → 114691 |
| `SchedulerCacheWriteChanges/accounts_2000_changed_1_percent` | 60548642 | 61641494 | +1.8% | 53854457 → 53854290 | 115535 → 115534 |
| `SchedulerCacheWriteChanges/accounts_2000_changed_100_percent` | 122835775 | 116441486 | -5.2% | 82724974 → 82729472 | 194488 → 194491 |
| `DeepSeekResponsesHistoryUnchanged` | 24853 | 24555 | -1.2% | 516 → 516 | 3 → 3 |
| `DeepSeekResponsesHistoryReplay256Calls` | 1831065 | 1714180 | -6.4% | 3572770 → 3572771 | 4711 → 4711 |
| `CodexResponsesRoutingSendBoundary/64KiB/ordered` | 3515 | 3367 | -4.2% | 3936 → 3936 | 41 → 41 |
| `CodexResponsesRoutingSendBoundary/64KiB/ordered_no_service_tier` | 11897 | 11947 | +0.4% | 3936 → 3936 | 41 → 41 |
| `CodexResponsesRoutingSendBoundary/64KiB/reordered` | 48926 | 46242 | -5.5% | 77778 → 77778 | 45 → 45 |
| `CodexResponsesRoutingSendBoundary/1024KiB/ordered` | 3273 | 3209 | -2% | 3936 → 3936 | 41 → 41 |
| `CodexResponsesRoutingSendBoundary/1024KiB/ordered_no_service_tier` | 129341 | 131260 | +1.5% | 3936 → 3936 | 41 → 41 |
| `CodexResponsesRoutingSendBoundary/1024KiB/reordered` | 678023 | 681884 | +0.6% | 1060837 → 1060836 | 45 → 45 |
| `CodexResponsesRoutingSendBoundary/8192KiB/ordered` | 3137 | 2977 | -5.1% | 3936 → 3936 | 41 → 41 |
| `CodexResponsesRoutingSendBoundary/8192KiB/ordered_no_service_tier` | 1019631 | 986214 | -3.3% | 3936 → 3936 | 41 → 41 |
| `CodexResponsesRoutingSendBoundary/8192KiB/reordered` | 5141833 | 5084116 | -1.1% | 8400905 → 8400902 | 45 → 45 |
| `OpenAIEffortConfigurationLargeInput` | 260195 | 256541 | -1.4% | 40 → 40 | 3 → 3 |
| `OpenAIEffortPreparedLargeInput/bytes_65536/configuration_false` | 26359 | 25675 | -2.6% | 560 → 560 | 11 → 11 |
| `OpenAIEffortPreparedLargeInput/bytes_65536/configuration_true` | 42033 | 42253 | +0.5% | 608 → 608 | 13 → 13 |
| `OpenAIEffortPreparedLargeInput/bytes_1048576/configuration_false` | 414992 | 402706 | -3% | 560 → 560 | 11 → 11 |
| `OpenAIEffortPreparedLargeInput/bytes_1048576/configuration_true` | 661444 | 647329 | -2.1% | 608 → 608 | 13 → 13 |
| `OpenAIEffortPreparedLargeInput/bytes_8388608/configuration_false` | 3388341 | 3418527 | +0.9% | 560 → 560 | 11 → 11 |
| `OpenAIEffortPreparedLargeInput/bytes_8388608/configuration_true` | 5373058 | 5231534 | -2.6% | 608 → 608 | 13 → 13 |
| `OpenAIServiceTierUnchangedBody` | 102.9 | 100.3 | -2.5% | 48 → 48 | 3 → 3 |
| `OpenAIWSResponseExclusionCompatibility/absent` | 18.1 | 18.13 | +0.2% | 0 → 0 | 0 → 0 |
| `OpenAIWSResponseExclusionCompatibility/empty` | 12.67 | 12.94 | +2.1% | 0 → 0 | 0 → 0 |
| `OpenAIWSResponseExclusionCompatibility/defaults` | 13.06 | 12.61 | -3.4% | 0 → 0 | 0 → 0 |
| `CachedOpenAIUltrafastCapability/1` | 281.5 | 273.4 | -2.9% | 0 → 0 | 0 → 0 |
| `CachedOpenAIUltrafastCapability/100` | 304.8 | 289.3 | -5.1% | 0 → 0 | 0 → 0 |
| `UltrafastSchedulingCachedCatalog/ordinary` | 15422 | 15286 | -0.9% | 14912 → 14912 | 72 → 72 |
| `UltrafastSchedulingCachedCatalog/forced` | 13521 | 13318 | -1.5% | 14024 → 14024 | 50 → 50 |
| `UltrafastSchedulingCachedCatalog/ordinary_all_busy` | 17103 | 17058 | -0.3% | 17304 → 17304 | 95 → 95 |
| `UltrafastSchedulingCachedCatalog/forced_all_busy` | 29254 | 29511 | +0.9% | 22896 → 22896 | 197 → 197 |
| `UltrafastSchedulingCachedCatalog/forced_preferred_busy` | 28603 | 28235 | -1.3% | 22272 → 22272 | 184 → 184 |
| `OpenAIWSForwarderHotPath` | 73006 | 70603 | -3.3% | 33178 → 33179 | 847 → 847 |
| `OpenAIWSPoolAcquire` | 1219 | 1208 | -0.9% | 584 → 584 | 10 → 10 |

## 复测命令

在两个版本的 `backend` 目录分别执行下列命令，按上述次序交替三轮。测试筛选式仅运行这里列出的基准。

```bash
export GOTOOLCHAIN=go1.27.5 GOEXPERIMENT=greenteagc,jsonv2 GOMAXPROCS=2 GIN_MODE=release
go test -mod=readonly -tags=unit -run '^$' -bench '^(BenchmarkCodexResponsesRoutingSendBoundary|BenchmarkDeepSeekResponsesHistoryUnchanged|BenchmarkDeepSeekResponsesHistoryReplay256Calls|BenchmarkOpenAIWSPoolAcquire|BenchmarkUltrafastSchedulingCachedCatalog|BenchmarkCachedOpenAIUltrafastCapability|BenchmarkOpenAIEffortPreparedLargeInput|BenchmarkOpenAIEffortConfigurationLargeInput|BenchmarkOpenAIWSForwarderHotPath|BenchmarkOpenAIServiceTierUnchangedBody|BenchmarkOpenAIWSResponseExclusionCompatibility)$' -benchmem -cpu=2 -benchtime=800ms -count=1 ./internal/service
go test -mod=readonly -tags=unit -run '^$' -bench '^(BenchmarkSchedulerCacheReadSharing|BenchmarkSchedulerCacheWriteChanges)$' -benchmem -cpu=2 -benchtime=800ms -count=1 ./internal/repository
```
