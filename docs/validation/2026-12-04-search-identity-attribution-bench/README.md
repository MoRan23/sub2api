# 性能优化记录 / Performance follow-up

2026-12-04。旧基线为 `f1da75c41`，首次功能修复为 `1677158e1`，最终优化为本记录所在提交。

## 改动与测量范围

- Alpha 请求仅在入口校验 JSON 语法；使用一次字段遍历借用扩展原文，同时检测重复字段和大小写别名。特殊输入回到原标准 typed decoder，保留 null、对象合并、数组替换及错误行为。上游参数原样保留，不恢复已删除的上游参数语义校验。
- 命令数组只解析一次；复用操作字段表。先完成 payload 编码，再启动网络协程，避免新协程重复扩栈。单操作同步执行；批量仍最多四路并发，保留取消、部分成功和单次调用语义。
- 汇总输出预分配并直接拼接。借用的 raw 数据不进入缓存；原请求正文保持不变。
- 16 个以内分组成员比较采用零分配路径，超过 16 个保留线性 map 比较。成员相同时继续不写分组、不发通知。
- 账号版本展示只进行需要的 UA 归一化，避免构造完整出站身份；保留当前有效版本、原系统环境及固定 installation ID。

Alpha 基准执行真实 `DeepSeekAlphaAdapter.Execute`，每次为完整单查询或四查询批次，回调固定返回空的成功结果。包含请求解析、参数转发构造、协程调度及文本汇总；不包含真实网络、Redis、账号调度或扣费。没有调用真实模型、搜索或 QQ 接口。

Environment: Go 1.27.4, Linux/amd64 in WSL, AMD Ryzen 7 9700X, `GOEXPERIMENT=greenteagc,jsonv2`, `-cpu 4`, `-benchtime 500ms`. 每个版本 10 个样本，先后顺序逐轮交替。测试与编译结束后才开始计时。使用相同请求和输出断言。

## 首次实现到优化后的变化

下表中位数来自首次和最终两轮的各 10 个样本；原始数据保存在 `initial-after.txt`、`after.txt`，完整统计为 `optimization-benchstat.txt`。

| 场景 | 首次实现 | 最终优化 | 分配次数变化 |
| --- | ---: | ---: | ---: |
| Alpha 单查询 | 45.720 µs | 3.716 µs | 69 → 40 |
| Alpha 四查询 | 99.54 µs | 32.38 µs | 158 → 93 |
| 三系统版本展示 | 3.187 µs | 1.820 µs | 17 → 12 |
| OAuth 绑定及身份解析 | 2.109 µs | 1.803 µs | 19 → 19 |
| 2 个分组逆序比较 | 22.405 ns | 2.436 ns | 0 → 0 |
| 16 个分组逆序比较 | 328.95 ns | 33.945 ns | 3 → 0 |

16 个分组比较由 616 B/op 降为 0 B/op。Alpha 单查询由 3.856 KiB/op 降为 2.629 KiB/op，四查询由 9.864 KiB/op 降为 6.318 KiB/op。版本展示由 2.203 KiB/op 降为 1.812 KiB/op。

## 与更早旧逻辑的完整对照

`before.txt` 和 `after.txt` 是最终十轮交替运行；统计保存在 `benchstat.txt`。未隐藏仍有额外成本的指标：

| 场景 | f1da75c41 | 最终优化 | 说明 |
| --- | ---: | ---: | --- |
| Alpha 单查询 | 22.863 µs, 40 allocs | 3.716 µs, 40 allocs | 耗时下降 83.74%；完整转发额外字段后内存从 2.057 增至 2.629 KiB/op。 |
| Alpha 四查询 | 29.51 µs, 75 allocs | 32.38 µs, 93 allocs | 仍高 2.87 µs（9.73%）；内存从 4.669 增至 6.318 KiB/op。旧版会丢弃本次要求透传的 settings/扩展字段。 |
| 三系统版本展示 | 0.354 µs, 3 allocs | 1.820 µs, 12 allocs | 旧版仅克隆存储值，未更新过时的 UA 版本；新版另外完成有效版本和 UA 归一化。 |
| OAuth 绑定及身份解析 | 3.354 µs, 32 allocs | 1.803 µs, 19 allocs | 耗时下降 46.24%，内存下降 46.83%。 |
| 版本热缓存 | 34.90 ns, 0 allocs | 34.90 ns, 0 allocs | 无显著差异（p=0.838）。 |

旧分组比较会在首个逆序成员立即返回 false，导致不必要的后续写库和通知；新比较返回 true。其原始约 0.77 ns 与新集合比较的时间不是相同行为对比，本基准也未计入写库/通知成本，不用该比例声称端到端性能。

The optimization removes redundant parsing, copying, goroutine work and identity construction from the first implementation. The older baseline did less work (dropped search extensions and displayed stale UA values), so this record does not claim every metric returned to that baseline.

## 验证

- Alpha 单元测试通过，包含原文不变、未知/转义字段、大整数、大小写、重复字段、null、无效 JSON、四路并发、取消和部分成功。
- 最终 Alpha/service 与 handler race：通过，分别 1.268s / 1.309s。
- 同次优化的版本展示、DTO、admin、分组比较和 QQ 回归 race：通过；小集合边界覆盖 16、17、64 个成员。
- 隔离 PostgreSQL/Redis 的 `TestQQHealthAttributionPreservesUnchangedGroups`：通过（7.793s）；实际运行容器及迁移，覆盖异常、跳过、失败、取消后再次通过。
- 最终 Linux 后端构建通过：`CGO_ENABLED=0 GOEXPERIMENT=greenteagc,jsonv2 go build -trimpath ./cmd/server`。
- 前端未改变。远端 CI 按用户设置关闭，未查询。未部署、未改生产配置。

## 复现

使用独立导出目录，不在工作区添加临时 benchmark。下面从仓库根目录执行，`bench_root` 指向可删除的绝对临时目录，`optimized_revision` 指向本记录所在提交。Go 工具链由 backend/go.mod 选择。

```sh
fixtures="$PWD/docs/validation/2026-12-04-search-identity-attribution-bench"
mkdir -p "$bench_root/perf-before" "$bench_root/perf-after"
git archive f1da75c41 backend | tar -x -C "$bench_root/perf-before"
git archive "$optimized_revision" backend | tar -x -C "$bench_root/perf-after"
for variant in before after; do
  backend="$bench_root/perf-$variant/backend"
  cp "$fixtures/bench-alpha_test.go" "$backend/internal/service/zz_review_alpha_bench_test.go"
  cp "$fixtures/bench-identity-$variant"_test.go "$backend/internal/service/zz_review_identity_bench_test.go"
  cp "$fixtures/bench-groups-$variant"_test.go "$backend/internal/repository/zz_review_groups_bench_test.go"
  (cd "$backend" && GOEXPERIMENT=greenteagc,jsonv2 go test -c -tags unit -o "$bench_root/service-$variant.test" ./internal/service)
  (cd "$backend" && GOEXPERIMENT=greenteagc,jsonv2 go test -c -tags unit -o "$bench_root/repository-$variant.test" ./internal/repository)
done
sh "$fixtures/run-comparison.sh" "$bench_root"
```

For the original first-implementation comparison, export `1677158e1` as the `after` revision instead. Benchmark source, the alternating runner, initial samples and final samples are all included here. CPU profiles and executable binaries remain outside the repository.
