# 多模态平台：配置与验收

## 首次配置

1. 随后端运行迁移 `317_multimodal_platform.sql`，新建「多模态」分组和同平台 API Key 账号，关联分组。默认地址由服务器提供；如需指定网关，在管理端填写 Base URL。不要把上游密钥放进前端环境变量。
2. 保存后，在账号编辑页选择「检测并同步目录」。检测只读取目录，不发起生成。自动刷新周期 30 分钟。同步不会改写管理员的白名单、模型映射、分档价格或套餐。切换地址或密钥后需重新同步。
3. 设置套餐包含的模型、到期时间、分辨率及时长上限、并发。优先选择权益覆盖本次请求的账号。未配置权益、超限或到期时，只有开启「允许套餐外、超规格或到期后使用上游付费额度」的账号可按量接单。「添加全部」选取当时的目录；后续新增模型仍需符合套餐或付费策略。
4. 在渠道或分组的「分档定价」核对可用协议、规格、参考价、售价和同步状态。仅向下游开放符合路由、白名单、账号权益和价格条件的模型。上游目录未给出可识别的文本报价时，先补齐输入、输出单价。未知协议留待适配。
5. 给该分组签发本站 Key，用 `GET /v1/models` 查看最终目录。模型广场与此接口共用可用性判断。对话请按 `supported_endpoints` 使用 `/v1/responses`、`/v1/chat/completions` 或 `/v1/messages`。媒体参数以本次目录的 `parameters` 为准。

## 价格与计量

- 每档依次选择分组覆盖、渠道覆盖、最新有效目录报价、上次有效报价（过期）。清空覆盖值恢复跟随，填 `0` 明确免费。缺价的规格拒绝提交；停用模型优先于价格。价格表按版本保存，出现版本冲突时刷新后再修改。
- 例如给 `happywan` 的 `720p` 档设置每秒 0.10、最低 5 秒。2 秒按 0.50 计算；提交 20 秒先按 2.00 预留，实际完成 18 秒则按 1.80 结算。示例按 1 倍计算；最终应用本站分组、用户及适用的媒体倍率。账号套餐优惠单独计入成本。
- 文本按输入、输出和缓存分项计价，可覆盖长上下文及峰谷时段。图片按张与实际分辨率、像素区间或质量匹配；视频按秒或视频 Token 与参考视频档位匹配。其余媒体按目录声明的千字符、分钟、计量点或任务等单位计价。
- 如果请求参数无法确定预留数量，在分档定价中填写「预冻结用量」（以该模型的计价单位计，如每百万 Token 的 `0.1` 表示 10 万 Token）。未配置时尝试读取上游预估；无法取得可靠预估时拒绝提交。预留量不是最终账单，缺少实际计量时任务进入 `reconciling`，保留冻结并继续核对。
- 提交时固定价格版本与执行账号。账务事务对余额、订阅和总额度订阅执行预留、释放及实际扣费。后台通过数据库租约领取未完成任务；重启后自动继续。只有确认失败或取消才释放对应冻结；查询和重复回执不会重复扣费。

## 调用示例

`SITE` 为本站根地址（不含 `/v1`），`KEY` 为该组下游密钥。先查看模型和参数；提交生成会使用额度。以下假设目录包含 `happywan` 并允许 720p、20 秒。

```sh
curl -fsS -H "Authorization: Bearer $KEY" "$SITE/v1/models"
curl -fsS -H "Authorization: Bearer $KEY" "$SITE/v1/models/happywan"

curl -i -H "Authorization: Bearer $KEY" -H 'Content-Type: application/json' \
  -H "Idempotency-Key: $REQUEST_ID" \
  -d '{"model":"happywan","prompt":"云层间的日出","resolution":"720p","seconds":"20"}' \
  "$SITE/v1/videos"
```

每次新的生成设置唯一 `REQUEST_ID`。重试时使用同一 Key、同一幂等键和相同的 JSON 正文。保存 `Location` 或响应中的 `url`，例如 `/v1/videos/mt_…`，赋给 `JOB`。任务成功后，使用 `files[].url` 下载具体文件，或 `/content` 下载默认文件；所有路径均相对于本站。

```sh
curl -fsS -H "Authorization: Bearer $KEY" "$SITE$JOB"
curl -f -H "Authorization: Bearer $KEY" "$SITE$JOB/content" -o result.mp4
curl -f -H "Authorization: Bearer $KEY" -H 'Range: bytes=0-1023' \
  "$SITE$JOB/content" -o first-part.bin
```

| 生成入口（POST） | 查询路径（GET） |
| --- | --- |
| `/v1/images/generations`、`/v1/images/edits` | `/v1/images/tasks/{id}` |
| `/v1/videos` | `/v1/videos/{id}` |
| `/v1/audio/speech`、`/v1/audio/music`、`/v1/audio/sound-effects`、`/v1/audio/generations` | `/v1/audio/tasks/{id}` |
| `/v1/3d/tasks` | `/v1/3d/tasks/{id}` |
| `/v1/worlds/tasks` | `/v1/worlds/tasks/{id}` |

图片与语音合成默认等待同步结果，可加 `?async=true`。等待超时返回 `202`，继续查询原任务。图片支持 `response_format: "url"`。图片或视频可向任务路径发 `DELETE` 请求取消，视频也支持 `POST {任务路径}/cancel`。以任务最终状态确认取消。

参考素材通过 `POST /v1/media/uploads` 上传（multipart 的 `file` 和 `model` 字段），按模型参数引用返回的 `asset_id`。一组素材需归属于同一个执行账号，后续上传可传入 `previous_asset_id`。需要重试时请复用已上传的素材 ID。查询、取消和下载必须使用原用户、原分组和原 API Key。

## 验证记录

对照 [Cloud API 文档](https://open-design.ai/help/cloud-api/)、[媒体接口定义](https://amr-api.open-design.ai/api/v1/public/media/openapi.json) 与 [公开媒体目录](https://amr-api.open-design.ai/api/v1/public/media/catalog)。用目录脱敏快照和本次获取的公开 Schema 验证 30 个媒体模型、8 类能力；数量随上游变化，运行时以账号目录为准。

- 后端：平台、网关、协议选择、目录、定价、授权路由、用量导出等相关用例通过。覆盖 GPT、Claude 的 JSON/SSE、工具与缓存，以及 DeepSeek Responses 回放。针对多模态协议、服务与处理器运行 `-race`；带前端资源的后端构建通过。
- 数据库：使用独立 PostgreSQL 18 实例和本地测试入口替代 Docker 启动步骤，执行真实迁移和重复迁移。`TestMultimodalReservation` 的余额、订阅和总额度订阅分支均通过 `-race`，覆盖撤销、重复提交、重启、缺计量、八路并发结算、跨用户隔离和用量回读。
- 前端：12 个测试文件、176 个用例通过，包含中英文完整性；类型检查、改动文件 Lint 和生产构建通过。检查前端源码与构建产物，未发现上游品牌及域名。
- 基线差异：Windows 下 `TestUsageExportDownloadLeaseCloseAndCancellation` 在修改前的 `f1d3a1066` 同样失败（已关闭文件的 `Stat` 错误匹配）。上述后端回归单独排除此项。
- 部署验收：未使用生产凭据或发起收费生成。管理员接入后，先核对授权目录、文本分项报价和套餐，再用一个低成本规格核实预估、实际回执、下载及账单。特别是需要动态预估的模型，应验证该账号的预估接口可用性；也可在定价中明确设置预冻结用量。
