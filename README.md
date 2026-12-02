# autorouterd

遵循网关 `Protocol v2.1` 契约的独立无状态智能选路服务。服务不直连网关数据库或 Redis，通过后台轮询 `GET /api/autorouter/catalog` 同步模型单价、渠道倍率与容量/性能快照，并对外提供 `POST /v1/route` 实时选路。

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
| `POST /v1/route` | V2.1 实时选路端点；配置了 `-api-key` / `AUTOROUTER_SERVER_API_KEY` 时校验 `Authorization: Bearer <key>` |

## 离线刷新内置榜单

```bash
ARTIFICIAL_ANALYSIS_API_KEY=... DESIGN_ARENA_API_KEY=... \
  go run ./modelrank/cmd/modelrank -out standalone/task_models.json
```
