# v0.2.27 合并性能与重试验证

基线为 `0699c4b69`，合并上游为 `4f41f253f`。使用同机 WSL Ubuntu-24.04、Go 1.27.4、`GOEXPERIMENT=greenteagc,jsonv2`、`GOMAXPROCS=2`，编译参数 `-p 1 -tags=unit`。基线通过 `git archive` 提取到 scratch，没有创建或修改用户工作树；只向基线复制本次新增的同一份缓存写入基准，生产源码未改。

先完成编译、race、隔离存储验证，再用测试二进制串行运行三轮：第 1/3 轮 baseline → merged，第 2 轮 merged → baseline。初轮覆盖 75 个基准子项，每项 300 ms；16/112 MiB Compact 每轮执行一次。针对缓存优化和初轮异常项目，追加独立的三轮 1 s 定向基准，共 14 子项。表内为三轮中位数，原始结果均保留，没有以最终数据覆盖初轮数据。

- [编译和环境命令](raw/performance-build-commands.sh)、[环境信息](raw/performance-environment.txt)
- [初轮运行脚本](raw/run-performance.sh)、[初轮全部中位数](raw/performance-medians.json)
- [优化后定向脚本](raw/run-performance-final.sh)、[最终定向中位数](raw/performance-final-medians.json)
- 原始输出：`raw/performance-{baseline,merged}-*-r{1,2,3}.txt`；最终输出增加 `final-` 前缀。入库时仅清理 Go 输出 CPU 名称行的行末空格，测量值保持原样。

## 缓存写入：性能发现及修复

使用 2,000 个模拟账号，每个账号携带较大凭据和扩展字段，比较 0%、1%、100% 的账号变化。Redis 使用同进程 miniredis；因此 ns/op 和 B/op 同时包含客户端与模拟 Redis 的开销。SET 与写入字节数通过客户端 hook 统计，只计算账号完整/精简记录，不含小型修订号键。

初次合并的分块去重实现，每块均回读 full/meta。全部账号变化时，B/op 从 79.35 MB 增至 102.67 MB（+29.4%），allocs/op 增加 23.4%；虽然三轮时间中位数仅增加 2.4%，分配增长可稳定复现。因此改为先比较 metadata，仅为 metadata 未变的账号读取 full。

任何一项载荷变化都会成对写入 full/meta；meta 使用 `SET GET` 检查真实覆盖的平台。这样既避免全量更新回读大凭据，也处理“读 meta 后另一写入者迁移平台、再读 full”的交错。仅两项都未变时跳过整条记录。凭据单独变化、full 键丢失、无效 metadata 和跨平台覆盖均有回归验证。

| 变化账号比例 | 基线 → 最终耗时 | 基线 → 最终 B/op | 基线 → 最终 allocs/op | 账号 SET/op | 写入载荷 B/op |
| --- | --- | --- | --- | --- | --- |
| 0% | 115.45 → 63.77 ms（-44.8%） | 79,343,615 → 53,569,962（-32.5%） | 174,117 → 114,704 | 4,000 → 0 | 21,413,358 → 0 |
| 1% | 134.32 → 63.22 ms（-52.9%） | 79,339,569 → 53,865,896（-32.1%） | 174,114 → 115,549 | 4,000 → 40 | 21,413,358 → 213,906 |
| 100% | 154.50 → 120.97 ms（-21.7%） | 79,345,577 → 82,727,430（+4.3%） | 174,119 → 194,501 | 4,000 → 4,000 | 21,413,358 → 21,413,358 |

全部变化场景保留 metadata 比较所需开销：16 次 MGET、约 3.38 MB 额外分配；不再读取完整旧账号。0%/1% 场景为 32 次 MGET。写入阶段始终只持有一个 chunk 的编码载荷（默认 256 账号），没有恢复为整批持有长凭据。所有未变化账号的有序 ID 仍完整返回，最终 chunk 即使未变也会发布之前变化平台的修订号。

## 读侧与请求热点

| 场景 | 基线 → 合并/最终耗时 | 分配情况 |
| --- | --- | --- |
| 2,000 账号共享 100 分组读取 | 160.10 → 162.76 μs | 50,784 B / 64 alloc，均不变 |
| 上述读侧 decoded retained heap | 47,903,008 → 47,902,744 B | 基本一致 |
| 112 MiB Compact，标记已在末尾 | 72.82 → 73.11 ms | 0 B / 0 alloc |
| 112 MiB Compact，需要移动标记 | 153.99 → 144.83 ms | 117,450,520 B / 20 alloc，均不变 |
| 8 MiB 请求准备，5 次重试（最终复测） | 56.95 → 58.24 ms（+2.3%） | B/op -1.5%，allocs/op -1.4% |
| 8 MiB 审核输入文本（最终复测） | 53.79 → 55.51 ms（+3.2%） | 73,999,328 B / 12 alloc，均不变 |
| 8 MiB 提示词关键词审核 | 25.64 → 24.84 ms | 约 33.58 MB / 75 alloc，基本不变 |
| WS payload 热路径（最终复测） | 81.66 → 79.24 μs | 约 33.18 KB / 847 alloc，基本不变 |
| WS 错误字段微基准（最终复测） | 580.8 → 653.3 ns（+72.5 ns） | 488 B / 13 alloc，均不变 |

初轮 8 MiB、5 次请求准备出现 +29.7% 时间差，延长样本后降为 +2.3%，没有增加正文分配；16 MiB WS 转义正文初轮的分配差异在最终复测中也消失。Codex 转换最终 4 项时间变化为 -11.4% 至 +5.6%，B/op 基本不变。共享 0%/50%/100% 的缓存热读扫描三项分别为 -1.0%/-3.6%/-3.6%，未改变分配量。

WS 错误字段微基准仍观测到约 72.5 ns 增量；对应 `openai_ws_forwarder_logutil.go` 与 `openai_ws_forwarder_support.go` 相对基线无代码差异，未据此改动未变的错误解析逻辑。此项保留在结果中，不能归因为本次生产逻辑变化。

## 正确性验证

- [Service 定向测试](raw/performance-owned-service-tests.txt)：35 个顶层测试、含子项 83 个通过。覆盖 reset 分类、全请求一次额外重放、跨 Forward/切号预算、已交付不重放、不可重放正文、取消/超时、插件 RequestSent、归因请求保持原尝试，以及网络/Cyber 不处罚、Retry-After。
- [Repository 最终测试](raw/performance-owned-repository-final-tests.txt)：91 个顶层测试、含子项 160 个通过。覆盖分块去重、完整凭据变化/缺键修复、两次读取之间的平台迁移、SET GET 实际旧平台、部分批次失败失效、LastUsed 单调侧键、共享缓存并发及 Grok tier 投影。
- 真实 Redis 验证由存储任务执行，最终 4 项通过，包括新加的 meta/full 读取间平台迁移交错；最终后端 embed 编译通过，详见本目录存储验证记录。
- 上游“mock 清空 GetBody”用例原本修改的是本地 telemetry/native-scope 克隆请求，不能清空 Forward 保留的可重放请求；改为真实 one-shot `io.NopCloser` 请求直接验证重放 guard。没有为测试改变请求克隆行为。
- 缓存 recorder 的批次数/故障注入同步到读取与写入分离后的实际阶段，断言仍验证最终修订号发布、故障后的全局失效及返回内容。

## English summary

Three alternating baseline/merged rounds covered 75 cases. Fourteen targeted cases were repeated for three longer rounds after investigating noisy timings and a reproducible allocation increase. Raw first-pass and final outputs are retained separately.

Metadata-first comparison removed the full-payload readback cost on wholly changed snapshots. On 2,000 accounts, unchanged and 1%-changed snapshots reduced account writes by 100% and 99%; final median runtimes fell 44.8% and 52.9%. Wholly changed snapshots fell 21.7% in measured runtime, with a 4.3% allocation overhead for metadata reads instead of the initial 29.4%. Every changed record rewrites full and metadata together, and `SET GET` checks the platform actually replaced. Encoded payload retention stays bounded to one chunk.

Read-cache retained heap stayed at approximately 47.9 MB for 2,000 accounts shared by 100 groups. Large Compact normalization retained its zero-allocation fast path. Retry preparation, Codex conversion, moderation and WS payload checks showed no additional whole-body copies. The unchanged WS error-parsing microbenchmark retained a 72.5 ns timing increase with identical allocations; it is reported without attributing it to a source change.

Owned service tests passed 83 cases and repository tests passed 160 cases including subtests. Four real-Redis cases and the final backend build passed in the storage validation job. No real model, paid search, production configuration or deployment was used for these measurements.
