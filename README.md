# autorouterd

遵循网关 `Protocol v2.2` 契约的独立无状态智能选路服务。服务不直连网关数据库或 Redis，通过后台轮询 `GET /api/autorouter/catalog` 同步模型单价、渠道倍率与容量/性能快照，并对外提供 `POST /v1/route` 实时选路。

## 目录结构

```text
cmd/autorouterd/    服务启动入口（监听默认 :8310）
standalone/         HTTP 服务、Catalog 同步、会话 Memo 与内嵌基准榜单 task_models.json
autorouter/         V2.1 协议 DTO、JEV 分类客户端与四维确定性效用选择算法
modelrank/          离线公开榜单抓取与 task_models.json 生成工具（cmd/modelrank）
jevexp/             JEV 分类离线回放评估工具
```

## 快速启动

```bash
go run ./cmd/autorouterd \
  -gateway-url http://127.0.0.1:3000 \
  -catalog-token <与网关一致的只读目录令牌>
```

或使用独立 JSON 配置文件调优权重、档位、Top-K 与自定义榜单（见 `config.example.json`）：

```bash
go run ./cmd/autorouterd -config ./config.json
```

**配置优先级**：`命令行显式参数 > 环境变量 > -config 配置文件 > 内置默认值`（环境变量见 `.env.example`）。

## HTTP 端点

| 方法与路径 | 说明 |
| --- | --- |
| `GET /healthz` | 存活探针（常驻 `200 OK`），返回 `catalog_synced`、`catalog_version`、`models_count` 与 `last_sync_error` |
| `GET /readyz` | 就绪探针：首次成功拉取网关 Catalog 前返回 `503 Service Unavailable`，同步成功后返回 `200 OK` |
| `POST /v1/route` | V2.2 实时选路端点；配置了 `-api-key` / `AUTOROUTER_SERVER_API_KEY` 时校验 `Authorization: Bearer <key>` |

## 选路与缓存

- 有指令文本的请求先查进程内分类缓存（键为令牌、问题版本、截断后的指令与上一条指令，TTL 由 `cache_ttl_seconds` 控制，默认 2 小时；jev 失败记 60 秒，期间不重试），没有命中才调用 jev，再按判断选榜单比价。分类缓存不跨副本共享，重启后清空。
- 拿到判断（jev 回答或分类缓存命中）并选出路由时，响应带 `reusable: true`，网关在同一条指令的后续请求里直接沿用这组 Top-K，不再调用本服务；jev 失败后的兜底路由不声明，下一轮会再来问。
- 子 Agent（无指令文本、有会话）和上下文压缩沿用 `session_context.last_turn`；`session_memo` 只记上一轮的路由和是否拿到过判断。
- 推理档位都由本服务写进请求（`effort_mode: set`），不沿用客户端自己的推理字段：判出任务类型时按难度定档；沿用上一轮时用上一轮写入的档位；jev 判成 unknown 且没有上一轮、jev 失败或退回第一个候选时用 `default_effort`。响应里的 `task_type` 照实上报 jev 的判断，包括 `unknown`。

## 选路留痕

- 每次 `POST /v1/route` 的完整过程写进响应的 `trace`（`schema: autorouterd.trace/v1`）：jev 的判断、有效性、任务变化、各榜单的效用对比和推理强度，结构与网关内置算法相同。网关把它原样存进选路日志 `auto_route_logs.detail.strategy_trace`，选路日志抽屉按内置算法的步骤展示。不含指令原文。
- 每条记录带 `build`（构建号）、`config`（影响选路的配置的指纹）、`catalog_version` 和 `ranking`（榜单生成时间），迭代时按它们区分版本。
- 效用对比只留效用最高的 10 行和 Top-K 成员，`pick.band_total` 是完整对比的行数；小数保留 4 位。网关的选路详情超过 32KB 时会先整块丢掉 `strategy_trace`，这样一条记录约 5KB。
- stdout 每个请求写一行 JSON 摘要（`msg` 为 `route`，按 `request_id` 检索），jev 调用失败另写一行 `WARN`。
- 构建号经 `-ldflags "-X autorouterd/standalone.Build=$(git rev-parse --short=9 HEAD)"` 写入，镜像构建传 `--build-arg GIT_SHA=$(git rev-parse --short=9 HEAD)`。不传时取 Go 构建时记下的 Git 修订号，取不到时为 `dev`。

## 离线刷新内置榜单

```bash
ARTIFICIAL_ANALYSIS_API_KEY=... DESIGN_ARENA_API_KEY=... \
  go run ./modelrank/cmd/modelrank -out standalone/task_models.json
```

公开榜单之外的模型（如内部部署名 glm-5.3-office）写在 `standalone/extra_models.json`：模型 → 画像 → 固定分数，`general` 画像的分数用于兜底列表 `default_models`。加载内置榜单时，这些分数替换生成的分数，模型按分数排进对应列表；画像名写错时服务启动失败。这个文件不由 modelrank 生成，重新生成 `task_models.json` 后照样生效，分数也不随公开榜单变化。
