# 智能路由（Auto）外部算法策略对接规范（Protocol v2.2）

本文档面向接入网关 `model: "auto"` 可插拔选路中间件的算法团队。网关已剥离所有内置算法逻辑，统一通过 **「慢变目录拉取（Pull）+ 逐请求实时决策（Push）」** 的无状态 HTTP 契约与各算法策略服务交互，并内置定向白名单、一致性哈希 A/B 实验、Shadow 旁路暗跑、超时/非法自动兜底（Fallback）、会话账本与同轮复用。

---

## 1. 职责边界与交互总览

```
                        ┌─────────────────────────────────────────┐
                        │               网关中间件                 │
 客户端请求 ───────────► │ 1. 候选整流（白名单/门控/定价/调度预览） │
 (OpenAI / Responses    │ 2. 流量分桶（白名单 → AB哈希 → 主策略）  │
  / Anthropic)          │ 3. 同轮复用与会话账本                    │
                        └──────┬───────────────────────────▲──────┘
                               │ POST /v1/route (Push)     │
                               │ 只在真正选路时调用          │ Top-K (Model, Effort)
                               ▼                           │ + Reusable + SessionMemo + Trace
                        ┌──────┴───────────────────────────┴──────┐
                        │        算法策略服务（无状态 HTTP）        │
                        │   后台定时 GET /api/autorouter/catalog   │
                        └─────────────────────────────────────────┘
```

- **网关负责硬约束与工程兜底（算法无需重复实现）**：
  1. **硬过滤**：自动剔除不在 API Key 白名单、当前分组无启用渠道、未配置有效价格、不满足请求模态/工具硬约束（Capability Gate）、或本请求内已尝试失败的模型；同一会话近 10 分钟内有请求在某个模型上失败过（请求换走了它，或最终在它上面失败），该模型对主策略、回退策略、`builtin` 与 Shadow 都不进候选，剔除后完整模型池里一个能服务的模型都不剩时这份名单不生效（客户端取消、请求非法、上下文超长、额度不足、推理参数非法这类客户端自己造成的失败不计入）；能力声明为空对象 `{}` 的模型按非对话模型（embedding、TTS、图片等）处理，同样不进候选。**推给算法的 `candidates[]` 100% 是当下可合法调度的模型。**
  2. **多协议改写**：客户端可能是 `/v1/chat/completions`、`/v1/responses` 或 `/v1/messages`，算法只需返回统一的 `(model, effort_mode, effort)`，网关负责把模型名与推理参数改写进对应协议或映射到后缀变体渠道。
  3. **0ms 换模重试**：算法首轮返回有序 Top-K `decisions[]` 后，若首选模型上游返回 429 / 5xx / 非本地 400 拒答，网关默认直接在内存顺延第 2、3 个候选，无需再次发起请求（也可按策略开启重试重算）。
  4. **高可用兜底**：算法服务超时、HTTP 非 200、主动弃权（`abstain`）或返回越权模型时，网关先切至配置的回退策略，再不行由网关内置兜底策略 `builtin` 接手（规则见 5.4），不会因实验策略抖动中断线上流量。
  5. **同轮复用**：策略在响应里声明 `reusable: true` 后，同一条人类指令的后续请求（Agent 循环里的工具轮）由网关直接沿用这次的路由；子 Agent 与上下文压缩沿用会话最近的路由。这些请求都不再调用策略，见第 6 节。
  6. **效果反馈**：策略可以在响应里请求网关在这条指令的最终回答末尾附上反馈链接，用户的 👍 / 👎 会推送给策略并写进下一轮的会话账本。是否插入由策略提出、网关把关，见第 7 节。

---

## 2. 网关侧策略注册项说明

算法服务上线时，在网关管理后台 **「系统设置 → 智能路由 → 基础与策略」** 注册一条策略，可配置项如下：

| 配置字段 | 默认值 | 说明 |
| --- | --- | --- |
| `id` | 必填 | 策略唯一标识（如 `team-b-router-v1`，最长 64 字符，不可为保留值 `none` / `builtin`） |
| `endpoint` | 必填 | 算法服务 HTTP/HTTPS 地址。若路径为空或 `/`（如 `http://router-svc:8310`），网关自动拼接 `/v1/route`；若带自定义路径（如 `http://router-svc:8000/api/route`）则原样请求 |
| `timeout_ms` | `1500` | 单次 `POST /v1/route` 超时上限（范围 `50 ~ 30000` ms；Shadow 旁路模式下封顶 `2500` ms） |
| 调用密钥 | 空 | 网关请求策略时携带 `Authorization: Bearer <key>`（支持在后台只写配置或绑定网关环境变量 `api_key_env`） |
| `candidate_models` | 空（不限） | 策略关注的候选基础模型池。留空时网关将该请求分组下所有可用模型筛过后推给策略；填写后仅在该子集内筛选 |
| `need_scheduler_preview` | `false` | 开启后网关在调策略前先向调度器发起只读预览（前 64 个候选），提前剔除调度器无容量的模型并填准 `preselected_channel_id` |
| `reroute_on_retry` | `false` | `false` 时上游报错按首轮 `decisions[]` 内存 0ms 顺延；`true` 时每次换模重试都重新请求策略，已失败的模型不在 `candidates` 里 |
| `feedback_endpoint` | 空（自动推导） | 接收用户评价的地址（`POST`，见第 7 节）。留空时从 `endpoint` 推导：路径为空、`/` 或以 `/v1/route` 结尾时替换为 `/v1/feedback`；`endpoint` 是其他自定义路径时不推导，也不推送 |

效果反馈另有两个全局配置：「反馈链接根地址」`autorouter_setting.feedback_base_url`（留空时回退系统的 `ServerAddress`，两者都为空时不插入反馈链接）和「反馈冷却秒数」`autorouter_setting.feedback_cooldown_seconds`（同一会话两次插入的最小间隔，默认 `60`，`0` 表示不限）。每把 API Key 还有「允许路由效果反馈」开关（默认开启），关闭后这把 Key 的回复一律不插入。

---

## 3. 接口一：拉取慢变目录 `GET /api/autorouter/catalog`

模型单价、分组倍率、渠道费用倍率、上下文窗口上限、近 1 小时性能统计与 10 / 30 分钟模型成功率、平均 TTFT**不会塞入每次请求体**，由算法服务后台定时拉取并缓存在本地内存（建议间隔 **10 ~ 30 秒**）。

### 3.1 请求方式与鉴权

- **Method / Path**：`GET <GATEWAY_BASE_URL>/api/autorouter/catalog`
- **Request Header**：
  ```http
  Authorization: Bearer <CATALOG_API_KEY>
  ```
  > `<CATALOG_API_KEY>` 由平台管理员在「基础与策略 → Catalog 只读令牌」生成并提供，仅具备该只读脱敏目录的访问权限，绝不包含任何上游密钥或源站地址。
- **Response Header**：
  - `ETag: "<version>"`：`version` 为静态结构（分组倍率、模型价格、渠道拓扑与倍率、能力声明）的 SHA-256 摘要，**不包含**实时变化的 `metrics_10m`、`metrics_30m` 与容量分。若算法依赖实时容量与成功率，请每次轮询直接刷新内存快照，不要仅靠 `version` 跳过更新。

### 3.2 响应结构与示例

```json
{
  "version": "9f86d081884c7d659a2feaa0c55ad015",
  "generated_at": 1764684000,
  "group_ratios": {
    "default": 1.0,
    "vip": 0.8
  },
  "models": {
    "claude-sonnet-4-5": {
      "tokenizer_family": "claude",
      "max_input_tokens": 200000,
      "max_output_tokens": 64000,
      "declared_efforts": ["none", "low", "medium", "high"],
      "pricing": {
        "kind": "tiered",
        "tiers": [
          {
            "max_input_tokens": 200000,
            "input_price_per_mtok": 3.0,
            "output_price_per_mtok": 15.0,
            "cache_read_price_per_mtok": 0.3
          },
          {
            "input_price_per_mtok": 6.0,
            "output_price_per_mtok": 22.5,
            "cache_read_price_per_mtok": 0.6
          }
        ]
      },
      "channels": [
        {
          "channel_id": 12,
          "groups": ["default", "vip"],
          "priority": 10,
          "weight": 80,
          "cost_multiplier": 0.75,
          "efforts": ["low", "medium", "high"],
          "capacity_score": 0.86,
          "capacity_known": true
        },
        {
          "channel_id": 19,
          "groups": ["default"],
          "priority": 10,
          "weight": 20,
          "cost_multiplier": 1.0,
          "capacity_score": 1.0
        }
      ],
      "perf_1h": {
        "avg_ttft_ms": 620,
        "avg_latency_ms": 4850,
        "avg_tps": 74.2,
        "success_rate": 0.994
      },
      "metrics_10m": {
        "success_rate": 99.28,
        "samples": 138,
        "avg_ttft_ms": 640,
        "ttft_samples": 120
      },
      "metrics_30m": {
        "success_rate": 99.04,
        "samples": 415,
        "avg_ttft_ms": 610,
        "ttft_samples": 371
      }
    },
    "deepseek-v3": {
      "tokenizer_family": "unknown",
      "pricing": {
        "kind": "per_token",
        "input_price_per_mtok": 0.27,
        "output_price_per_mtok": 1.10,
        "cache_read_price_per_mtok": 0.07,
        "cache_write_price_per_mtok": 0.27
      },
      "channels": [
        {
          "channel_id": 5,
          "groups": ["default"],
          "priority": 0,
          "weight": 100,
          "cost_multiplier": 1.0,
          "capacity_score": 1.0
        }
      ],
      "metrics_10m": {
        "success_rate": 100,
        "samples": 60
      },
      "metrics_30m": {
        "success_rate": 100,
        "samples": 180
      }
    }
  }
}
```

`metrics_10m` / `metrics_30m` 与数据看板「模型可用性」表的 10 分钟、30 分钟窗口同源（按 `relay_attempts` 统计，窗口截止到当前整分钟，网关缓存 30 秒）：

- `success_rate`：成功尝试占模型侧尝试的百分比（0–100）。模型侧尝试 = 成功 + 流式中断 + 模型侧失败，调用方问题不计入（判定规则与模型可用性表相同）；`samples` 是模型侧尝试数。
- `avg_ttft_ms`：记到首 token 延迟的尝试的平均值，`ttft_samples` 是这类尝试数；窗口内没有 TTFT 记录时两个字段都省略。
- 窗口内没有模型侧尝试的模型不返回对应字段。样本量由策略自行判断是否足够。

### 3.3 价格、渠道倍率与真实平台成本换算公式

Catalog 中的 `pricing` 是不含分组倍率与渠道折扣的**目录基准美元价**（单位：USD / 1M tokens）。结合单次请求中的 `caller`、`turn_signals` 与 `candidates[i]`，某个候选模型 $m$ 的真实成本按以下步骤换算：

1. **取基础输入/输出/缓存单价**：
   - `pricing.kind == "per_token"`：直接读 `input_price_per_mtok`、`output_price_per_mtok`、`cache_read_price_per_mtok`。
   - `pricing.kind == "tiered"`（阶梯价）：取 `est = turn_signals.estimated_input_tokens_by_family[model.tokenizer_family]`（若 `<= 0` 按 `1`），顺序遍历 `pricing.tiers`，命中第一个 `max_input_tokens == 0`（无上限封顶档）或 `est <= max_input_tokens` 的档位。
   - `pricing.kind == "per_request"`：按次固定计费 `per_request_price_usd`。
2. **乘生效分组倍率**：
   - `group_ratio = candidates[i].group_ratio_override ?? caller.effective_group_ratio`（若 `<= 0` 按 `1.0`）。
3. **乘渠道成本倍率（`cost_multiplier`）与评估容量分（`capacity_score`）**：
   - 若 `candidates[i].preselected_channel_id > 0`（会话亲和已锁渠道、唯一可用渠道、或开启了调度器预览）：直接在 `model.channels` 中找到该 `channel_id`，取其 `cost_multiplier`（`<= 0` 按 `1.0`）与 `capacity_score`。
   - 若 `preselected_channel_id == 0`（多渠道动态分发）：在 `model.channels` 中筛出属于 `candidates[i].allowed_channel_ids` 的渠道，只保留最高 `priority` 那一层的渠道，按 `max(weight, 1)` 做加权平均，得到期望 `cost_multiplier` 与期望 `capacity_score`。

---

## 4. 接口二：逐请求选路 `POST /v1/route`（Protocol v2.2）

算法服务需暴露该无状态端点供网关实时调用。建议同时提供 `GET /healthz` 供容器探针检查。网关只在真正需要选路时调用它：同一条人类指令的后续请求、子 Agent 与上下文压缩若能沿用同轮路由，就不会到达策略（见第 6 节）。

### 4.1 HTTP 传输约定

- **Method**：`POST`
- **Request Headers**：
  - `Content-Type: application/json`
  - `X-Request-Id: <request_id>`（与网关日志表同源，强烈建议打入算法侧日志便于排查）
  - `Authorization: Bearer <STRATEGY_API_KEY>`（当网关为该策略配置了密钥时携带）
- **请求/响应体积与状态码要求**：
  - 网关读取算法响应上限为 **512 KB**，**仅 `HTTP 200 OK` 视为成功响应**；其他状态码或超时均记为 `strategy_error` / `strategy_timeout` 并触发 Fallback。

### 4.2 请求体 `RouteRequest` 示例

```json
{
  "version": "v2.2",
  "experiment": {
    "timeout_budget_ms": 1500
  },
  "caller": {
    "token_id": 308,
    "effective_group_ratio": 1.0,
    "auto_preference": "balanced",
    "feedback_eligible": true
  },
  "instruction": {
    "text": "定位 service/auto_middleware.go 在客户端断连时返回 503 而非 499 的原因并修复",
    "previous": "先看下目前选路中间件的超时逻辑",
    "session_id": "sess_91a8c2f0",
    "is_compaction": false
  },
  "turn_signals": {
    "estimated_input_tokens_by_family": {
      "openai": 13910,
      "claude": 14820,
      "claude4.7": 15100,
      "gemini": 13650,
      "unknown": 14200
    }
  },
  "session_context": {
    "last_turn": {
      "model": "claude-sonnet-4-5",
      "effort": "high",
      "effort_mode": "set",
      "task_type": "code.build",
      "classified": true,
      "user_rating": -1,
      "user_feedback_tags": ["slow"]
    },
    "strategy_memo": {
      "classified_intent": "code.build",
      "difficulty": 3
    }
  },
  "candidates": [
    {
      "model": "claude-sonnet-4-5",
      "allowed_efforts": ["low", "medium", "high"],
      "allows_client_reasoning": true,
      "allowed_channel_ids": [12, 19],
      "preselected_channel_id": 12,
      "channel_source": "affinity"
    },
    {
      "model": "deepseek-v3",
      "allows_client_reasoning": true,
      "allowed_channel_ids": [5],
      "preselected_channel_id": 5,
      "channel_source": "expected"
    }
  ]
}
```

### 4.3 请求字段详解

#### （1）`experiment`：超时预算
- `timeout_budget_ms`：网关给本次调用分配的硬超时毫秒数。**若算法内部还会调用小模型分类器，务必将内部子请求超时控制在 `timeout_budget_ms - 100ms` 以内**，宁可用本地兜底返回，也不要把整单拖入网关超时。

#### （2）`caller`：调用方令牌、分组倍率与偏好
- `token_id`：调用方 API Key 的 ID，可用作策略内部缓存（如分类结果缓存）的隔离键。
- `effective_group_ratio`：当前计费分组倍率；若某模型走 `auto` 跨分组且命中其他倍率分组，会在对应 `candidates[i].group_ratio_override` 单独给出。
- `auto_preference`：本次生效的用户成本/能力偏好，仅三个枚举值：
  - `"capability"`：能力优先（重模型质量，弱化价格敏感度）
  - `"balanced"`：均衡（默认；推荐按任务难度动态权衡质量与价格）
  - `"cost"`：成本优先（在能完成任务的前提下优先低价模型）
- `feedback_eligible`：本次请求是否具备插入反馈链接的前提条件（Key 允许、配置了链接根地址、不是压缩请求 / 父 Agent 任务 / 结构化输出、不在冷却期内）。为 `false` 时网关一定不会插入，策略不必为这类请求消耗抽样名额；为 `true` 也只是前提，最终是否插入还取决于这一轮的回复形态，见 7.2。

#### （3）`instruction`：脱敏人类指令与会话串联
- `text`：剥离客户端注入系统包裹（如 `<system-reminder>`、IDE 环境提示块等）后的**最新一条人类指令纯文本**。工具结果回传轮中，`text` 仍是本轮用户最初下达的那条人类指令。
- `previous`：上一条人类指令文本（首轮为空）。
- `session_id`：网关提取的会话标识，依次取请求体 `session_id` / `prompt_cache_key`、会话亲和规则命中值、`X-Session-Id` / `X-Conversation-Id` 头、提示词首块哈希。`text` 为空而 `session_id` 不为空时，通常是加密下发任务的子 Agent，建议沿用 `session_context.last_turn`。
- `is_compaction`：是否为客户端上下文压缩（Context Compaction）请求；压缩请求用于总结当前会话上下文，建议直接沿用 `session_context.last_turn.model` 避免中途切模。

#### （4）`turn_signals`：本轮特征
- `estimated_input_tokens_by_family`：网关按分词器家族（`openai`、`claude`、`claude4.7`、`gemini`、`unknown`）预估的本次输入 token 数，与 Catalog 里的 `tokenizer_family` 对应，用于选阶梯价档位。

#### （5）`session_context`：策略隔离的会话账本
- 按 `(strategy_id, token_id, session_id)` 严格隔离（Redis / 内存，TTL 2 小时），A/B 不同策略的记忆互不污染；首轮无历史时省略该字段。
- `last_turn`：本会话上一轮实际落地的路由：`model`（基础模型名）、`effort`（实际写入的推理档位，保留客户端参数时为空）、`effort_mode`（上一轮的推理处置方式）、`task_type`、`classified`（上一轮是否拿到了任务分类）。选路后网关立即写入，换模重试成功后改写为实际回答的模型。用户对上一轮回复给出评价后，还会带上 `user_rating`（`1` 满意、`-1` 不佳）与 `user_feedback_tags`（用户点选的原因标签），它们只在评价之后的第一次选路请求里出现。
- `strategy_memo`：上一轮算法在 `RouteResponse.session_memo` 中交由网关代存的任意 JSON 原样回传（上限 **2048 字节**）。

#### （6）`candidates`：本次过门控的可行候选集合（核心输入）
- `model`：基础模型名（不含 `-high` 等档位后缀）。**策略返回的模型必须严格取自本数组。**
- `allowed_efforts`：该模型在本请求可用渠道上支持的推理档位列表（如 `["low", "medium", "high"]`）；若模型未做能力声明且无后缀变体，可能为空（此时仍支持 `"keep_client"` 或由网关按默认规则处理）。
- `allows_client_reasoning`：按客户端请求体原样携带的推理参数（如客户端传了 `reasoning_effort: "xhigh"`），该模型是否有渠道能直接服务。**若为 `false`，策略对该模型绝不能返回 `effort_mode: "keep_client"`，只能用 `"set"`（改写为它支持的档位）或 `"strip"`。**
- `allowed_channel_ids` / `preselected_channel_id` / `channel_source`（`"affinity"` | `"scheduler"` | `"expected"`）：用于结合 Catalog 渠道表精确计算倍率与容量。
- `group_ratio_override`：该模型命中的分组倍率与 `caller.effective_group_ratio` 不同时给出。

---

## 5. 响应契约 `RouteResponse` 与强校验规则

### 5.1 正常决策响应示例

```json
{
  "decisions": [
    {
      "model": "claude-sonnet-4-5",
      "effort_mode": "set",
      "effort": "high",
      "score": 0.914,
      "reason": "utility_top1"
    },
    {
      "model": "deepseek-v3",
      "effort_mode": "strip",
      "score": 0.842,
      "reason": "runner_up"
    }
  ],
  "task_type": "code.build",
  "reusable": true,
  "session_memo": {
    "classified_intent": "code.build",
    "difficulty": 3
  },
  "trace": {
    "classifier_latency_ms": 18,
    "cache_bonus_applied": 0.06,
    "algo_version": "2.4.0"
  },
  "feedback": {
    "request": true,
    "meta": {"arm": "trial_b"}
  }
}
```

### 5.2 主动弃权响应示例（交由 `fallback_strategy` 接管）

当实验策略只负责特定场景（如仅接管代码类 Agent 流量），遇到非目标场景希望平滑退回主备兜底策略时，返回 HTTP 200 并设 `abstain: true`：

```json
{
  "abstain": true,
  "abstain_reason": "non_coding_request",
  "trace": {
    "detected_domain": "creative_writing"
  }
}
```

### 5.3 字段与网关强校验规则（必读避坑）

1. **`decisions[]`（必填，除非 `abstain: true`）**：
   - 推荐每次返回 **3 ~ 5 个不重复模型**按优先级降序排列。第 1 个用于首跳执行，后续候选在默认 `reroute_on_retry=false` 下作为网关内存 0ms 故障转移队列。
   - `model`：**必须精确匹配本次 `req.candidates[].model` 中的某一项**（不要自行拼接 `-high` 后缀，也不要返回不在 `candidates` 里的榜单模型；越权或重复项会被网关静默过滤）。
   - `effort_mode` 与 `effort` 三种合法组合：
     | `effort_mode` | `effort` 填法 | 网关执行语义与校验条件 |
     | --- | --- | --- |
     | `"set"` | `"none"` / `"minimal"` / `"low"` / `"medium"` / `"high"` / `"xhigh"` / `"max"`（留空默认按 `"medium"`） | 覆写思考强度。若模型通过请求体传参，网关自动按渠道能力上下限 `Clamp` 收敛；若模型仅靠后缀变体渠道（如 `model-high`）提供推理，网关取最接近的可用档位变体，一个都没有时该决策项判无效跳过。Catalog 的 `declared_efforts` 与 `channels[].efforts` 列出了可用档位 |
     | `"keep_client"` | 留空 `""` | 原样保留客户端传入的推理参数。**强校验：该候选的 `allows_client_reasoning` 必须为 `true`**，否则该决策项会被网关直接剔除 |
     | `"strip"` | 留空 `""` | 剥离客户端请求中的思考/推理字段（适用于选中不支持推理的非思考模型，防止上游报 400） |
   - `score`（可选 `float64`）与 `reason`（可选字符串）：写入管理后台选路日志的「策略 Top-K 候选」表格供观测。
2. **`task_type`（可选字符串）**：写入选路日志 `task_type` 列及下一轮 `session_context.last_turn.task_type`（仅作观测与会话回传，不影响下游渠道调度）。
3. **`reusable`（可选布尔，默认 `false`）**：声明这组 `decisions` 可在同一条人类指令的后续请求里复用。只应对拿到了任务判断的决策置 `true`；分类器失败时给出的兜底路由应保持 `false`，下一轮网关会再来调用，分类器恢复后即可重新分类。复用规则见第 6 节。
4. **`session_memo`（可选任意 JSON）**：最大 **2048 字节**。超出 2048 字节时网关会静默丢弃 `session_memo`（本次模型决策仍正常生效）。
5. **`trace`（可选任意 JSON）**：算法自定义诊断留痕，网关原样存入 `auto_route_logs.detail.strategy_trace`（仅管理员可见，普通用户 `/self` 接口服务端已自动脱敏剥离；整行 `detail` 超过 32KB 时优先裁剪该字段）。`schema` 为 `autorouterd.trace/v1` 的记录里 `trace.continuation.continued` 为 `true`、网关也落在 `trace.continuation.previous` 这个模型上，或 `trace.ladder` 里有 `outcome` 为 `inherited` 的一步且网关落在这一步的 `model` 上时，选路日志的判断记为 `session`（沿用会话路由），否则记为 `remote`。
6. **`feedback`（可选对象）**：请求网关在这条人类指令的最终回答末尾插入反馈链接。`request` 为 `true` 时生效；`meta` 是随评价原样回流给策略的自定义 JSON（最大 **2048 字节**，超出时丢弃）。它不参与决策校验，网关是否真的插入由回复形态等条件决定，完整规则见第 7 节。
7. **触发网关自动 Fallback 的全部情形**：
   - 连接失败或超过 `timeout_ms` → `fallback_reason = "strategy_timeout"` / `"strategy_error"`
   - HTTP 状态码非 `200` 或响应非合法 JSON → `fallback_reason = "strategy_error"`
   - `abstain == true` → `fallback_reason = "abstained"`
   - `decisions` 为空，或所有条目均未通过上述候选/档位校验 → `fallback_reason = "invalid_decision"`
   - 策略 ID 未注册 → `fallback_reason = "strategy_not_found"`；策略限定的 `candidate_models` 与本次候选没有交集 → `fallback_reason = "no_candidates"`

### 5.4 网关内置兜底策略 `builtin`

兜底顺序固定为：分流选中的主策略 → `fallback_strategy`（填 `none` 表示跳过）→ 内置 `builtin`。注册表为空时 `builtin` 直接就是主策略。选路日志里 `strategy_id = "builtin"`，`fallback_from` / `fallback_reason` 记第一个失败的策略和原因。

`builtin` 只做最小干预，不调用任何外部服务：

1. **沿用上一轮**：会话上一轮的模型仍在 `candidates` 里时排第一（它刚在本会话失败过时已被硬过滤剔除，不会再沿用），推理处置也照上一轮（上一轮的档位已不在 `allowed_efforts` 里时改用最高档）。它作为兜底接手时读写的是主策略名下的会话账本，所以"上一轮"就是真实的上一轮，不管当时由谁选出；主策略恢复后看到的上一轮也是真实的，`session_memo` 原样保留。
2. **按价格排其余候选**：用网关的混合单价（输入:输出按 3:1，含分组倍率）排序，能力优先（`capability`）从贵到便宜，其它偏好从便宜到贵；按次计价的模型排最后。
3. **锁定最高档**：每个模型取 `allowed_efforts` 的最后一档；没有可写档位时，客户端推理字段能用就保留，不能用就去掉。
4. 决策条数不超过 `max_retries + 1`，失败后按顺序 0ms 顺延。

---

## 6. 网关同轮复用与会话失败记忆

Agent 客户端的一条人类指令通常会带出一串工具轮请求，它们的 `instruction.text` 与 `previous` 都不变。网关把真正选路得到的结果记在缓存里（Redis 优先，否则单实例内存 LRU，TTL 2 小时），后续请求能复用时直接落地，不调用策略，也不跑 Shadow、不写选路日志。

### 6.1 三类缓存

| 缓存 | 键 | 写入时机 | 读取时机 |
| --- | --- | --- | --- |
| 指令路由 | 策略 ID + 令牌 + 客户端会话 ID + 指令文本 | 有指令文本的请求真正选路成功后；复用时续期；换模重试成功后改写为实际回答的那个决策 | 有指令文本的请求 |
| 会话路由 | 策略 ID + 令牌 + 客户端会话 ID | 同上，但父 Agent 下发的任务（如 Codex `NEW_TASK`）不写 | 无指令文本的子 Agent 请求、带会话的上下文压缩请求 |
| 会话失败模型 | 令牌 + `instruction.session_id`（与会话账本同一个会话标识） | 请求在某个模型上失败而换模，或最终失败在它上面；客户端自身错误（参数非法、上下文超长、额度不足、取消）不记 | 每个请求开始选路时，10 分钟内跳过这些模型 |

客户端会话 ID 取自 Codex 的 `client_metadata.session_id` 或 Claude Code 的 `metadata.user_id.session_id`；没有会话 ID 时，指令路由只按令牌和指令文本区分。上下文压缩请求本身不写缓存。

### 6.2 复用条件

指令路由要同时满足以下条件才复用，否则照常调用策略：

1. 记录的上一条指令与本轮 `previous` 相同。同一句话作为新一轮再发时上一条指令变了，会重新选路。
2. 记录时策略返回了 `reusable: true`。
3. 记录里的首选模型不在会话失败模型里、仍在该策略的 `candidate_models` 内，并按它的 `effort_mode` 在本次请求下仍可服务（令牌白名单、分组、渠道、能力门控都重新判定，比如中途加了图片、客户端推理参数变了）。

会话路由只看第 3 条。复用时其余备选进入重试队列：上游失败后按队列 0ms 顺延；策略开了 `reroute_on_retry` 时重新调用策略，这次调用算真正选路，会补写一条选路日志，复用的那次尝试记为失败。

会话失败模型剔除后，完整模型池里一个可服务的模型都不剩时，这份列表会被忽略。

### 6.3 多策略隔离

- 指令路由和会话路由都按实际给出路由的策略 ID 存放：主策略、兜底策略与各实验变体互不读取。主策略失败、由兜底策略给出的路由存在兜底策略名下，下一轮仍会先调用主策略。
- 白名单或实验分桶把令牌换到另一个策略后，原策略的记录不会被沿用。
- Shadow 策略只在真正选路时调用，不读也不写这些缓存，结果只进选路日志的 `detail.shadows[]`。
- 会话失败模型说的是上游模型本身，所有策略共用，同时从发给各策略的 `candidates` 里剔除。

---

## 7. 用户效果反馈（可选）

网关可以在回复末尾附上一行极简的反馈链接，让最终用户对这一次的自动选路给出 👍 / 👎。它把没有界面的 API 流量变成可用的效果信号：评价会推送给策略，并写进下一轮请求的 `session_context.last_turn`。是否插入由**策略提出、网关把关**。

### 7.1 策略如何提出

在 `RouteResponse` 里带上 `feedback`：

```json
{
  "decisions": ["..."],
  "feedback": {
    "request": true,
    "meta": {"arm": "trial_b"}
  }
}
```

- `request`：请求网关在这条人类指令的**最终回答**末尾插入反馈链接。建议只对需要评估的请求采样（例如探索性的降级尝试、A/B 实验组），每次都插入会让用户很快忽略它。
- `meta`（可选，最大 2048 字节）：随评价原样回流给策略的自定义 JSON，用来带上策略内部的实验分组、臂位等诊断信息。
- 请求里的 `caller.feedback_eligible` 告诉策略本次请求是否具备插入前提（见 7.2）。为 `false` 时网关一定不会插入，策略不必为它消耗抽样名额。
- **同轮复用不影响反馈**：策略只在一条人类指令的第一次请求被调用，`feedback` 的意图由网关随同轮路由一起保存，直到这条指令出现最终回答才插入，并且每条人类指令最多插入一次。Agent 任务先调用工具、最后才给出文字答案时，链接出现在最后那次回答上。
- Shadow 旁路策略与内置兜底策略 `builtin` 的 `feedback` 不生效。

### 7.2 网关的插入条件

以下条件全部满足才会插入，任一不满足则回复保持原样：

1. 这把 API Key 允许反馈（Key 上的「允许路由效果反馈」开关，默认开启）。
2. 网关配置了反馈链接的根地址（`feedback_base_url`，留空时回退系统 `ServerAddress`）。
3. 请求不是上下文压缩（`is_compaction`），不是父 Agent 下发的任务，也没有要求结构化输出（Chat Completions 的 `response_format`、Responses 的 `text.format` 为 JSON，或 Claude Messages 带了 `output_config.format`）。
4. 这一轮是**自然结束的最终回答**：上游以 `stop` / `end_turn` 结束、不带任何工具调用，并且有非空文本。文本整体是合法 JSON 时也不插入，以免破坏按程序方式解析回复的调用方。
5. 回复正文里没有出现过反馈链接（上游自己复述了链接时不重复插入）。
6. 距离同一会话上一次插入已超过冷却时间（`feedback_cooldown_seconds`，默认 60 秒，`0` 表示不限）。

反馈链接只追加在回复末尾，网关不缓冲正文，首字延迟不变；追加的文字不计入输出 token 计费。OpenAI Chat Completions、OpenAI Responses、Claude Messages 三种协议的流式与非流式回复都支持。

### 7.3 反馈链接与落地页

网关追加的内容固定为下面这一行 Markdown（`<host>` 是上面配置的根地址，`<code>` 是 12 位短码）：

```markdown
---
*路由反馈：[👍 满意](https://<host>/api/f?c=<code>&v=1) · [👎 不佳](https://<host>/api/f?c=<code>&v=-1)*
```

- 打开 `GET /api/f?c=<code>&v=1` 或 `v=-1` 得到一个极简的确认页，由页面在真实浏览器里向 `POST /api/f` 提交评价。`GET` 本身不记录任何内容，所以聊天客户端与安全网关对链接的预抓取不会产生误评价。
- 短码 7 天内有效。用户可以在确认页上补充原因标签和备注，也可以改选；改选与补充都作为新记录追加。
- 一次尝试被「上游拒答重试」丢弃时，它签发的短码随之作废，重试成功的回答会带上一个新的链接。

### 7.4 下一轮请求自动剥离

客户端会把带反馈链接的回答原样放进下一轮请求的历史消息里。网关只对 `auto` 请求做处理：在能力门控和选路之前，把历史 `assistant` 消息末尾的反馈链接剥掉，让上游看到的文本与它自己生成的一致，既不占用上下文，也避免模型学着输出假的反馈链接。剥离只匹配网关自己追加的完整格式，不会改动其他内容；非 `auto` 请求不受影响。

### 7.5 评价回流

用户确认评价后，网关做三件事：

1. **推送给策略**：`POST <feedback_endpoint>`，请求头带 `Authorization: Bearer <调用密钥>`（与 `/v1/route` 相同）和 `X-Request-Id`，请求体如下。网关不重试，策略服务应把它当作至多送达一次的信号，并按 `route_request_id` 与 `submitted_at` 做幂等处理。

   ```json
   {
     "version": "v2.2",
     "route_request_id": "202612191510301234567890abcdef",
     "answer_request_id": "202612191510451234567890fedcba",
     "strategy_id": "team-b-router-v1",
     "experiment_id": "exp_2026_12_ab",
     "variant": "treatment_b",
     "token_id": 308,
     "session_id": "sess_91a8c2f0",
     "model": "claude-sonnet-4-5",
     "effort": "high",
     "task_type": "code.build",
     "preference": "balanced",
     "rating": -1,
     "tags": ["slow"],
     "comment": "等了很久",
     "meta": {"arm": "trial_b"},
     "submitted_at": 1766123456
   }
   ```

   - `route_request_id` 是这条人类指令第一次选路时的 `request_id`（与 `auto_route_logs` 同源）；`answer_request_id` 是实际给出最终回答的那次请求的 `request_id`（与 `logs`、`relay_attempts` 同源）。单轮对话两者相同。
   - `rating` 为 `1`（满意）或 `-1`（不佳）；`tags` 与 `comment` 是用户在确认页上补充的内容，可能为空。
   - `experiment_id`、`variant` 取自这次请求命中的 A/B 分桶，没有实验时省略。
2. **写进会话账本**：下一次真正调用策略时，`session_context.last_turn` 带上 `user_rating` 与 `user_feedback_tags`。它描述的是上一轮，只在评价之后的第一次选路请求里出现。
3. **点踩后重新选路**：`rating = -1` 时，网关让这条人类指令的同轮路由缓存失效，用户重新生成或追问时不再沿用被点踩的路由，而是重新调用策略，这一次请求里就能看到 `user_rating: -1`。网关不会直接把该模型列入会话失败名单，是否换模型由策略决定；`rating = 1` 不影响同轮复用。

### 7.6 评价的存储与查询

每条评价写入日志库的 `auto_route_feedbacks` 表，与 `auto_route_logs` 一样是追加写的遥测数据，保留期跟随 `route_log_retention_days`。列包括 `route_request_id`、`answer_request_id`、`short_code`、`user_id`、`token_id`、`using_group`、`strategy_id`、`experiment_id`、`variant`、`model`、`effort`、`task_type`、`preference`、`rating`、`tags`（JSON 数组）、`comment`、`meta`（策略的 `feedback.meta` 原样）与 `created_at`。常用维度已经冗余进来，统计好评率不需要关联其他表；同一个 `route_request_id` 取 `created_at` 最新的一行，就是用户最终的评价。

管理后台的选路日志列表与详情接口（`/api/auto-route-logs/`、`/api/auto-route-logs/:request_id` 及对应的 `/self` 接口）会在该次选路上附带 `feedback`（`rating`、`tags`、`comment`、`submitted_at`）。`meta` 只对管理员返回，`/self` 接口不返回。

---

## 8. 灰度上线演进与实验评估对齐

### 8.1 推荐上线四步走

在管理后台 **「系统设置 → 智能路由 → 灰度与实验」** 无需重启即可热切换：

1. **阶段一：Shadow 旁路暗跑（支持最多 4 个策略同单并行对比，零线上风险）**
   - 将一个或多个新策略选入 `旁路暗跑策略（shadow_strategies）`。正式请求真正选路时，网关把同一份 `RouteRequest` 异步并行发给各旁路策略（自动跳过与当前命中正式策略相同的 ID），绝不阻塞线上响应，并在选路日志 `detail.shadows[]` 中汇总各策略选模结果、耗时与线上一致率（`agreed_with_live`）。复用同轮路由的请求不调用旁路策略。
2. **阶段二：Allowlist 定向白名单内测**
   - 配置测试团队的 `user_ids` 或 `token_ids` 定向路由至新策略，同时把稳定基线策略设为 `Fallback 兜底策略`。
3. **阶段三：一致性哈希小流量 A/B 实验**
   - 开启 A/B 分桶实验（支持 `0.01%` 即 `1 bps` 精度，FNV-1a 一致性哈希）。
   - **分桶粒度（`unit`）选择建议**：多轮 Agent / 工具调用场景下，**务必使用默认 `token`（按 API Key）或 `token_session`（按会话）分桶**，避免同一会话中途切换策略破坏前缀缓存与 `session_context` 连续性。
4. **阶段四：全量切换主策略**
   - 指标验收通过后将新策略设为默认 `Active 主策略`，原主策略退居 `Fallback 兜底策略`。

### 8.2 实验日志关联口径

通过全局唯一的 **`request_id`** 关联三张核心日志表：

- **`auto_route_logs`（选路决策日志）**：
  - 由 `autorouter_setting.route_log_mode`（`on` / `off`）开关。开启时每次真正选路（调用了策略，或判定没有可用模型）写一行；复用同轮路由的请求不写，它们的路由摘要仍在 `logs` 的 `other.admin_info.auto_router` 里，判断为 `cache` / `session` / `compaction`。
  - `request_params` 自动注入检索标签：`"_auto_strategy"`、`"_auto_exp"`、`"_auto_var"`、`"_auto_fallback"`。
  - `detail` JSON 包含 `result`、`decisions`（Top-K 候选）、`attempts`（上游报错换模轨迹）、`shadows`（多策略旁路对比数组）与 `strategy_trace`。
- **`logs`（消费结算日志）**：关联同一 `request_id` 获取最终计费金额、输入/输出/缓存命中 token 数与端到端总耗时。
- **`relay_attempts`（上游尝试明细表）**：关联同一 `request_id` 获取每次上游调用的 HTTP 状态码、渠道 ID、TTFT、TPS、拒答标记与实际扣费。
- **`auto_route_feedbacks`（用户效果反馈）**：按 `route_request_id` 关联到选路那次的 `auto_route_logs`，按 `answer_request_id` 关联到最终回答的 `logs` 与 `relay_attempts`，见 7.6。

---

## 9. 最小可运行参考实现（Python FastAPI）

以下示例展示一个符合 V2.2 契约的最小无状态算法服务骨架（含后台定时拉取 Catalog、常量时间 Bearer 鉴权、平台真实成本估算、Top-K 返回与评价接收）：

```python
import asyncio
import hmac
import os
import random
from contextlib import asynccontextmanager
from typing import Any

import httpx
from fastapi import FastAPI, Header, HTTPException, Request

GATEWAY_BASE_URL = os.getenv("AUTOROUTER_GATEWAY_URL", "http://127.0.0.1:3000").rstrip("/")
CATALOG_TOKEN = os.getenv("AUTOROUTER_CATALOG_TOKEN", "")
SERVER_API_KEY = os.getenv("AUTOROUTER_SERVER_API_KEY", "")
CATALOG_INTERVAL_SEC = int(os.getenv("AUTOROUTER_CATALOG_INTERVAL_SEC", "15"))

catalog_snapshot: dict[str, Any] = {"version": "", "group_ratios": {}, "models": {}}


async def sync_catalog_loop() -> None:
    headers = {"Authorization": f"Bearer {CATALOG_TOKEN}"} if CATALOG_TOKEN else {}
    async with httpx.AsyncClient(timeout=10.0) as client:
        while True:
            try:
                resp = await client.get(f"{GATEWAY_BASE_URL}/api/autorouter/catalog", headers=headers)
                if resp.status_code == 200:
                    global catalog_snapshot
                    catalog_snapshot = resp.json()
            except Exception as exc:
                print(f"[warn] catalog sync failed: {exc}")
            await asyncio.sleep(CATALOG_INTERVAL_SEC)


@asynccontextmanager
async def lifespan(_: FastAPI):
    task = asyncio.create_task(sync_catalog_loop())
    yield
    task.cancel()


app = FastAPI(lifespan=lifespan)


def estimate_blended_cost(cand: dict[str, Any], req: dict[str, Any]) -> float:
    model_meta = catalog_snapshot.get("models", {}).get(cand["model"])
    if not model_meta:
        return 999.0
    pricing = model_meta.get("pricing", {})
    kind = pricing.get("kind")
    if kind == "per_token":
        in_p, out_p = pricing.get("input_price_per_mtok", 0.0), pricing.get("output_price_per_mtok", 0.0)
    elif kind == "tiered" and pricing.get("tiers"):
        fam = model_meta.get("tokenizer_family", "unknown")
        est = req.get("turn_signals", {}).get("estimated_input_tokens_by_family", {}).get(fam, 1)
        picked = pricing["tiers"][-1]
        for tier in pricing["tiers"]:
            max_tok = tier.get("max_input_tokens", 0)
            if max_tok == 0 or est <= max_tok:
                picked = tier
                break
        in_p, out_p = picked.get("input_price_per_mtok", 0.0), picked.get("output_price_per_mtok", 0.0)
    else:
        return 999.0

    group_ratio = cand.get("group_ratio_override") or req.get("caller", {}).get("effective_group_ratio") or 1.0
    base_blended = (3.0 * in_p + out_p) / 4.0 * group_ratio

    channels = model_meta.get("channels") or []
    preselected = cand.get("preselected_channel_id") or 0
    if preselected > 0:
        for ch in channels:
            if ch.get("channel_id") == preselected:
                return base_blended * (ch.get("cost_multiplier") or 1.0)
    return base_blended


@app.get("/healthz")
async def healthz():
    return {
        "ok": bool(catalog_snapshot.get("version")),
        "catalog_version": catalog_snapshot.get("version", ""),
        "models_loaded": len(catalog_snapshot.get("models", {})),
    }


@app.post("/v1/route")
async def route(request: Request, authorization: str | None = Header(default=None)):
    if SERVER_API_KEY:
        provided = (authorization or "").removeprefix("Bearer ").strip()
        if not hmac.compare_digest(provided.encode(), SERVER_API_KEY.encode()):
            raise HTTPException(status_code=401, detail="unauthorized")

    req = await request.json()
    candidates = req.get("candidates") or []
    if not candidates:
        return {"decisions": []}

    # 示例策略：按预估成本排序，返回 Top-3 候选
    scored = []
    for cand in candidates:
        cost = estimate_blended_cost(cand, req)
        score = round(1.0 / (1.0 + cost), 4)

        declared = catalog_snapshot.get("models", {}).get(cand["model"], {}).get("declared_efforts") or []
        if "medium" in declared:
            effort_mode, effort = "set", "medium"
        elif cand.get("allows_client_reasoning"):
            effort_mode, effort = "keep_client", ""
        else:
            effort_mode, effort = "strip", ""

        scored.append((score, {
            "model": cand["model"],
            "effort_mode": effort_mode,
            "effort": effort,
            "score": score,
            "reason": "cost_rank",
        }))

    scored.sort(key=lambda x: x[0], reverse=True)
    top_decisions = [item for _, item in scored[:3]]

    # 只对十分之一的请求请求反馈链接，并记下抽样标记；网关只在回复满足条件时才插入
    feedback = {"request": True, "meta": {"arm": "baseline"}} if random.random() < 0.1 else None

    return {
        "decisions": top_decisions,
        "task_type": "general.chat",
        # 排序只看指令以外的信号，同一条指令的工具轮可直接复用这组结果
        "reusable": True,
        "session_memo": {"last_picked": top_decisions[0]["model"]},
        "trace": {
            "catalog_version": catalog_snapshot.get("version", ""),
            "candidate_count": len(candidates),
        },
        "feedback": feedback,
    }


@app.post("/v1/feedback")
async def feedback(request: Request, authorization: str | None = Header(default=None)):
    if SERVER_API_KEY:
        provided = (authorization or "").removeprefix("Bearer ").strip()
        if not hmac.compare_digest(provided.encode(), SERVER_API_KEY.encode()):
            raise HTTPException(status_code=401, detail="unauthorized")

    # rating 为 1（满意）或 -1（不佳）；这里只打日志，真实策略可据此更新模型评分或实验权重。
    print(f"[feedback] {await request.json()}")
    return {"ok": True}
```

启动与联调验证：
```bash
AUTOROUTER_GATEWAY_URL=http://127.0.0.1:3000 \
AUTOROUTER_CATALOG_TOKEN=<catalog_token> \
uvicorn app:app --host 0.0.0.0 --port 8320
```
随后在网关后台添加策略 `endpoint = http://127.0.0.1:8320/v1/route` 即可先通过 Shadow 模式验证线上实时流量。
