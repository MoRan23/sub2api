# 上游模型元数据回归验证

基线为 `54b9ba156`，使用 Go 1.27.5、Windows amd64。目录样本取自 OpenCode 的公开模型列表，测试只保留标识与能力字段。转发测试在本地捕获出站请求。

## 行为验证

- `TestOpenCodeModelCatalog` 覆盖上游同步、快照序列化、单账号和分组目录、条件请求及糖果测试。普通列表保留 37 个模型。Codex 和糖果测试保留 30 个聊天模型，其中 26 个支持图片、3 个支持音频。3 个上游默认档位分别为 `max`、`max` 和 `high`。6 个没有固定档位的推理模型沿用上游窗口，不生成默认档位。
- `TestOpenCodeModelCatalogRoutedLuna` 和 `TestOpenAIGroupCatalogPinnedMembershipAndPerAccountCapabilities` 覆盖同名模型的混合路由、单账号路由和固定目录来源。样本中的 Luna 混合路由窗口为 272,000，最大窗口为 872,000。仅路由到 OpenCode 时两者均为 1,050,000。
- `TestThirdPartyResponsesEffort` 覆盖第三方 API Key 原生 HTTP Responses 的 `minimal`、`none`、能力未知、兼容占位符、透传、别名、管理员映射及上限。另有测试覆盖 DeepSeek 回放和官方 GPT 限制。
- `TestUpstreamModelPartialSnapshot` 和 `TestAPIKeyCodexNativeLiveCapabilities` 覆盖部分声明、旧快照、扩展字段和显式空值。独立 PostgreSQL 17 实例中的三个投影测试通过，包含账号图片白名单和部分能力字段。

## 本地检查

后端服务构建和 OpenAI 协议包测试通过。定向测试通过 496 个 service 用例、56 个 handler 与 admin handler 用例。另有 91 个 service 用例通过 `-race`。全量 service 单元测试与基线均有 96 个顶层失败，用例名称对比无新增。

## 目录性能

同一台机器分别编译基线和修改后的 service 测试程序，以 `-cpu=4 -benchtime=500ms -benchmem` 交替运行五轮。表中为各项中位数。

| 场景 | 基线耗时 | 修改后耗时 | 基线 B/op | 修改后 B/op | 基线 allocs/op | 修改后 allocs/op |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| 2,000 账号单模型重建 | 3.627 ms | 0.737 ms | 1,464,686 | 4,823 | 91 | 89 |
| 2,000 账号缓存 304 | 40.43 µs | 38.79 µs | 27,414 | 27,449 | 40 | 40 |
| API Key 目录热缓存 | 15.66 µs | 15.11 µs | 18,240 | 18,336 | 80 | 80 |
| 固定来源 7 × 20 KiB 重建 | 2.244 ms | 2.089 ms | 2,093,703 | 2,101,159 | 423 | 515 |
| 2,000 账号 7 × 20 KiB 缓存 304 | 43.12 µs | 39.85 µs | 27,738 | 27,783 | 49 | 49 |

单模型重建避免复制完整账号切片，并跳过 Codex 不展示的默认专用媒体模型的路由扫描。固定长目录重建增加了逐模型能力解析，每次多分配 7,456 字节，热缓存分配次数保持不变。API Key 热缓存每次读取账号和访问上游的次数均为零。

```sh
cd backend
go test -tags=unit ./internal/service -run '^$' -bench '^Benchmark(OpenAIGroupModelsMetadata|GroupCatalogRepresentationComparison|OpenAIGroupAPIKeyCatalogHotEntry)$' -cpu=4 -benchtime=500ms -benchmem
```
