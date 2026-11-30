# v0.2.26 合并性能验证

本次比较覆盖 **101 个完全配对的基准子项**。首轮超过 5% 的五项耗时差异经五轮定向复测后，变化为 **−3.45% 至 +1.61%**。最终结果没有超过 5% 的耗时、字节分配或分配次数回退；不需要追加生产性能修改。

大请求压缩标记重排的分配显著下降：16 MiB 请求减少 **85.71%**，112 MiB 请求减少 **81.08%**。标记已经位于末尾时继续保持 **0 B/op、0 allocs/op**。

## 环境与方法

- 基线为本地合并前 `7db118a50`，由 `git archive` 导出到 `/tmp/sub2-merge026-baseline-PHu58n`；当前代码对应最终合并提交 `077656d7e799f4cba0370607fed7862e193ded8d`，两个父提交为 `7db118a50` 和上游 `f53641e53`（v0.2.26），包含最终模板 LF 修复。
- 两侧同用 Go **1.27.4 linux/amd64**、`GOEXPERIMENT=greenteagc,jsonv2`、`GOTOOLCHAIN=local`、`GOMAXPROCS=2`；编译使用 `-p 1 -tags=unit`。机器为 AMD Ryzen 7 9700X，WSL 暴露 12 个逻辑 CPU。完整记录见 [performance-environment.txt](raw/performance-environment.txt)。
- 先编译二进制，再运行三轮；每轮每套均按 **baseline → current** 交替，`-test.benchmem -test.benchtime=300ms -test.count=1`。计时期间团队暂停其他编译和测试。
- Compact 的 16/112 MiB 子项使用 `-test.benchtime=1x`，每侧仍各三次。上游新增的 `openai_compact_memory_test.go` 原样复制到基线导出目录后重编，使两侧使用完全相同的合成请求。
- 所有基准使用函数名限定选择器，选中的函数包含其全部子项。`before/after`、`legacy/sparse`、`legacy/shared`、`legacy/sources_only` 表示基准内部算法版本，始终在相同标签间比较合并前后。
- 原始三轮数据与五轮复测数据分别保留。最终完整表 [performance-final-medians.tsv](raw/performance-final-medians.tsv) 包含 101 行、每侧的 `ns/op`、`B/op`、`allocs/op`、变化比例及采样来源。

## 压缩重排

以下均为三次单次调用的中位数；`final=false` 表示必须移动压缩标记。

| 图片大小 / 标记位置 | 基线 → 合并耗时 | 耗时变化 | 基线 → 合并 B/op | 分配变化 | allocs/op |
|---|---:|---:|---:|---:|---:|
| 16 MiB / 需要重排 | 53.517 → 22.123 ms | −58.66% | 117,475,904 → 16,787,224 | −85.71% | 147 → 20 |
| 112 MiB / 需要重排 | 319.885 → 160.080 ms | −49.96% | 620,792,480 → 117,450,520 | −81.08% | 144 → 20 |
| 16 MiB / 已在末尾 | 10.668 → 10.474 ms | −1.82% | 0 → 0 | 0% | 0 → 0 |
| 112 MiB / 已在末尾 | 79.635 → 79.557 ms | −0.10% | 0 → 0 | 0% | 0 → 0 |

## 既有重试与兼容路径

表中重试准备均为现有缓存 `after` 子项，变换使用 `sparse`，时区使用 `sources_only`，审核使用 `shared`。标有“复测”的行为五轮 1 秒结果，其他为三轮 300 ms。

| 路径 | 基线 → 合并耗时 | 变化 | 基线 → 合并 B/op | allocs/op |
|---|---:|---:|---:|---:|
| 8 MiB 重试准备 / 1 次 | 63.706 → 61.192 ms | −3.95% | 97,386,683 → 99,066,294 | 285 → 288 |
| 8 MiB 重试准备 / 5 次 | 63.776 → 65.431 ms | +2.60% | 99,066,404 → 100,747,004 | 288 → 294 |
| 8 MiB 重试准备 / 15 次 | 63.157 → 64.193 ms | +1.64% | 99,066,340 → 99,066,395 | 288 → 288 |
| Codex 1 MiB 文本变换 / 5 次（复测） | 7.644 → 7.767 ms | +1.61% | 26,228,446 → 26,228,706 | 372 → 373 |
| Codex 8 MiB 图片变换 / 1 次（复测） | 11.277 → 10.888 ms | −3.45% | 41,956,110 → 41,956,429 | 87 → 88 |
| 32 MiB 时区投影 / 8 次 | 300.434 → 283.121 ms | −5.76% | 537,120,200 → 537,120,200 | 1,360 → 1,360 |
| 1 MiB 图片审核提取（复测） | 1.556 → 1.538 ms | −1.19% | 1,060,704 → 1,060,704 | 20 → 20 |
| 32 MiB 图片审核提取 | 46.046 → 44.560 ms | −3.23% | 33,566,560 → 33,566,560 | 20 → 20 |
| Codex 0.169 / 8 MiB normalize | 3.143 → 3.051 ms | −2.92% | 9,766 → 9,766 | 165 → 165 |
| Codex 0.172 / valid trace | 127.1 → 121.2 ns | −4.64% | 32 → 32 | 2 → 2 |
| WS pool acquire | 1.210 → 1.186 µs | −1.98% | 584 → 584 | 10 → 10 |
| WS forwarder | 79.187 → 73.755 µs | −6.86% | 33,176 → 33,176 | 847 → 847 |
| WS error field reuse | 618.2 → 581.6 ns | −5.92% | 488 → 488 | 13 → 13 |
| Codex 0.170 / 1 MiB Chat bridge | 7.959 → 8.005 ms | +0.57% | 18,976,294 → 18,951,593 | 199 → 195 |
| Codex 0.172 / 64 KiB Messages（复测） | 386.873 → 382.590 µs | −1.11% | 428,629 → 428,507 | 41 → 41 |

8 MiB 的缓存准备在 1、5、15 次尝试下仍约为 99–101 MB/op，保留一次准备后复用的行为；同一 fixture 的 `before/15attempts` 为 1,351,477,248 B/op。审核 URL 图片新增支持也保留单遍提取和独立持有结果的分配水平。

## 超过 5% 项目的定向复测

首轮以任一指标中位数增加超过 5% 为筛选条件，共五项，均为耗时。随后针对精确子项交替运行五轮，每次 1 秒；期间不修改代码、不重编二进制。

| 子项 | 首轮耗时变化 | 五轮复测耗时变化 | 复测 B/op 变化 | 复测 allocs/op 变化 |
|---|---:|---:|---:|---:|
| 0.172 / text64KiB / Messages | +8.92% | −1.11% | −0.028% | 0% |
| Transform / 1MiB / image_false / attempts_5 / sparse | +8.79% | +1.61% | +0.001% | +0.27% |
| Transform / 1MiB / image_true / attempts_5 / sparse | +5.18% | +0.70% | +0.001% | +0.26% |
| Transform / 8MiB / image_true / attempts_1 / sparse | +10.13% | −3.45% | +0.001% | +1.15% |
| Moderation / 1MiB / image / shared | +8.30% | −1.19% | 0% | 0% |

原始中位数见 [performance-initial-medians.tsv](raw/performance-initial-medians.tsv)；五轮全部样本及中位数见 [performance-repeat-summary.json](raw/performance-repeat-summary.json)。所有初测与复测原始输出均保留在 `raw/performance-{baseline,current}-*-r*.txt` 和 `raw/performance-repeat-{baseline,current}-c*-r*.txt`。

## 复现

从 WSL 的 `backend` 目录执行；脚本中的基线目录和二进制路径对应本次保留的构建产物。

```sh
bash ../docs/validation/v0.2.26/raw/run-performance.sh
python3 ../docs/validation/v0.2.26/raw/summarize-performance.py
python3 ../docs/validation/v0.2.26/raw/repeat-performance.py
python3 ../docs/validation/v0.2.26/raw/summarize-performance.py
```

当前 service/handler 使用 `/tmp/sub2-merge026-protocol-{service,handler}.test`，apicompat 使用 `/tmp/sub2-merge026-current-apicompat.test`；基线三包使用 `/tmp/sub2-merge026-baseline-{service,handler,apicompat}.test`。选择器、运行顺序和参数由 [run-performance.sh](raw/run-performance.sh) 与 [repeat-performance.py](raw/repeat-performance.py) 完整记录。
