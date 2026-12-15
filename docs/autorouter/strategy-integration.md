# 智能路由（Auto）外部算法策略对接规范（Protocol v2.1）

本文档面向接入网关 `model: "auto"` 可插拔选路中间件的算法团队。网关已剥离所有内置算法逻辑，统一通过 **「慢变目录拉取（Pull）+ 逐请求实时决策（Push）」** 的无状态 HTTP 契约与各算法策略服务交互，并内置定向白名单、一致性哈希 A/B 实验、Shadow 旁路暗跑、超时/非法自动兜底（Fallback）及会话级 KV-Cache 账本。

---

## 1. 职责边界与交互总览

```
                        ┌─────────────────────────────────────────┐
                        │               网关中间件                 │
 客户端请求 ───────────► │ 1. 候选整流（白名单/门控/定价/调度预览） │
 (OpenAI / Responses    │ 2. 流量分桶（白名单 → AB哈希 → 主策略）  │
  / Anthropic)          │ 3. 会话账本与前缀哈希（KV-Cache 信号）   │
                        └──────┬───────────────────────────▲──────┘
                               │ POST /v1/route (Push)     │
                               │ 逐请求可行候选 + 实时信号   │ Top-K (Model, Effort)
                               ▼                           │ + SessionMemo + Trace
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
| `messages_mode` | `"none"` | 消息正文透传模式：<br>• `"none"`：不传 `messages`，仅传脱敏人类指令 `instruction` 与 `turn_signals`（体积最小，延迟最低）<br>• `"window"`：按 `head_messages` + `tail_messages`（各 `0 ~ 200`，至少一项 `>= 1`）截取首尾消息，中间插入 `omitted` 占位<br>• `"full_sanitized"`：透传完整对话结构（内联 base64 图片/音频/文件已替换为轻量 `media_ref`） |
| `need_scheduler_preview` | `false` | 开启后网关在调策略前先向调度器发起只读预览（前 64 个候选），提前剔除调度器无容量的模型并填准 `preselected_channel_id` |
| `reroute_on_retry` | `false` | `false` 时上游报错按首轮 `decisions[]` 内存 0ms 顺延；`true` 时每次换模重试带 `retry_state` 重新请求策略 |

---

## 3. 接口一：拉取慢变目录 `GET /api/autorouter/catalog`

模型单价、分组倍率、渠道费用倍率、上下文窗口上限、近 1 小时性能统计与 5 分钟成败计数**不会塞入每次请求体**，由算法服务后台定时拉取并缓存在本地内存（建议间隔 **10 ~ 30 秒**）。

### 3.1 请求方式与鉴权

- **Method / Path**：`GET <GATEWAY_BASE_URL>/api/autorouter/catalog`
- **Request Header**：
  ```http
  Authorization: Bearer <CATALOG_API_KEY>
  ```
  > `<CATALOG_API_KEY>` 由平台管理员在「基础与策略 → Catalog 只读令牌」生成并提供，仅具备该只读脱敏目录的访问权限，绝不包含任何上游密钥或源站地址。
- **Response Header**：
  - `ETag: "<version>"`：`version` 为静态结构（分组倍率、模型价格、渠道拓扑与倍率、能力声明）的 SHA-256 摘要，**不包含**每秒波动的 `metrics_5m` 与实时容量分。若算法依赖实时容量与 5 分钟成功率，请每次轮询直接刷新内存快照，不要仅靠 `version` 跳过更新。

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
      "metrics_5m": {
        "successes": 412,
        "failures": 3
      }
    },
    "deepseek-v3": {
      "tokenizer_family": "deepseek_v3",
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
      "metrics_5m": {
        "successes": 180,
        "failures": 0
      }
    }
  }
}
```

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
4. **多轮 KV-Cache 切换成本修正（可选高阶信号）**：
   - 若 `candidates[i].hot_cache_reachable == true` 且 `turn_signals.matched_prefix_bytes > 0`，说明继续选该模型时路由拓扑仍会落在上一轮同一渠道且 System/Tools 前缀未破坏。算法可结合 `session_context.last_turn.elapsed_ms`（距上一轮间隔）与 `cached_tokens` 自行评估缓存存活概率：将可复用前缀部分按 `cache_read_price_per_mtok` 折算，剩余新增输入按 `input_price_per_mtok` 估价；若切换到其他模型，则全量输入需按新模型全价（或 `cache_write`）冷启动计费。

---

## 4. 接口二：逐请求选路 `POST /v1/route`（Protocol v2.1）

算法服务需暴露该无状态端点供网关实时调用。建议同时提供 `GET /healthz` 供容器探针检查。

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
  "version": "v2.1",
  "request_id": "202612021510301234567890abcdef",
  "experiment": {
    "run_mode": "live",
    "strategy_id": "team-b-router-v1",
    "experiment_id": "exp_2026_12_ab",
    "variant": "treatment_b",
    "timeout_budget_ms": 1500
  },
  "caller": {
    "protocol": "anthropic",
    "user_id": 1042,
    "token_id": 308,
    "using_group": "default",
    "effective_group_ratio": 1.0,
    "auto_preference": "balanced",
    "channel_routing_mode": "balanced",
    "is_stream": true,
    "client_max_output_tokens": 16384
  },
  "instruction": {
    "text": "定位 service/auto_middleware.go 在客户端断连时返回 503 而非 499 的原因并修复",
    "previous": "先看下目前选路中间件的超时逻辑",
    "session_id": "sess_91a8c2f0",
    "session_key_source": "client_metadata",
    "human_turns": 2,
    "is_agent": true,
    "is_compaction": false
  },
  "turn_signals": {
    "is_tool_result_turn": true,
    "has_signed_thinking_blocks": true,
    "client_cache_control": true,
    "system_unchanged": true,
    "tools_unchanged": true,
    "matched_prefix_bytes": 48210,
    "total_prompt_bytes": 51940,
    "estimated_input_tokens_by_family": {
      "claude": 14820,
      "deepseek_v3": 13650,
      "gpt4o": 13910,
      "qwen": 13790,
      "unknown": 14200
    }
  },
  "needs": {
    "input_modalities": ["text"],
    "has_tools": true,
    "tools_count": 12,
    "tool_choice_mode": "auto"
  },
  "session_context": {
    "turn_count": 4,
    "same_instruction_step": 2,
    "consecutive_turns_on_model": 3,
    "model_switch_count": 0,
    "cumulative_cost_usd": 0.1428,
    "last_turn": {
      "request_id": "202612021510229876543210fedcba",
      "completed_at_ms": 1764688224110,
      "elapsed_ms": 5890,
      "model": "claude-sonnet-4-5",
      "resolved_model": "claude-sonnet-4-5",
      "effort": "high",
      "effort_mode": "set",
      "channel_id": 12,
      "task_type": "code.build",
      "classified": true,
      "input_tokens": 13900,
      "cached_tokens": 12400,
      "cache_creation_tokens": 1500,
      "output_tokens": 480,
      "reasoning_tokens": 210,
      "actual_cost_usd": 0.0189,
      "ttft_ms": 590,
      "total_latency_ms": 4120,
      "tps": 82.5,
      "finish_reason": "tool_calls",
      "retry_count": 0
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
      "affinity_channel_id": 12,
      "channel_source": "affinity",
      "hot_cache_reachable": true
    },
    {
      "model": "deepseek-v3",
      "allows_client_reasoning": true,
      "allowed_channel_ids": [5],
      "preselected_channel_id": 5,
      "channel_source": "expected",
      "hot_cache_reachable": false
    }
  ]
}
```

### 4.3 请求字段详解

#### （1）`experiment`：分流上下文与超时预算
- `run_mode`：`"live"`（正式流量）或 `"shadow"`（旁路影子对比）。Shadow 请求与正式请求完全同构，但其返回结果不会修改线上路由、也不会写入正式会话账本。
- `strategy_id` / `experiment_id` / `variant`：当前命中的策略 ID、A/B 实验 ID 及实验桶名称。
- `timeout_budget_ms`：网关给本次调用分配的硬超时毫秒数。**若算法内部还会调用小模型分类器，务必将内部子请求超时控制在 `timeout_budget_ms - 100ms` 以内**，宁可用本地兜底返回，也不要把整单拖入网关超时。

#### （2）`caller`：调用方偏好与协议约束
- `protocol`：入站协议，取值 `"chat"`（OpenAI Chat Completions）、`"responses"`（OpenAI Responses API）、`"anthropic"`（Claude `/v1/messages`）。
- `auto_preference`：本次生效的用户成本/能力偏好，仅三个枚举值：
  - `"capability"`：能力优先（重模型质量，弱化价格敏感度）
  - `"balanced"`：均衡（默认；推荐按任务难度动态权衡质量与价格）
  - `"cost"`：成本优先（在能完成任务的前提下优先低价模型）
- `channel_routing_mode`：令牌上的下游渠道倾向（`""`/`"balanced"`/`"price"`/`"throughput"`/`"latency"`/`"quality"`），仅供参考。
- `effective_group_ratio`：当前计费分组倍率；若某模型走 `auto` 跨分组且命中其他倍率分组，会在对应 `candidates[i].group_ratio_override` 单独给出。

#### （3）`instruction`：脱敏人类指令与会话串联
- `text`：剥离客户端注入系统包裹（如 `<system-reminder>`、IDE 环境提示块等）后的**最新一条人类指令纯文本**。注意：纯工具结果回传轮（`turn_signals.is_tool_result_turn == true`）中，`text` 仍保持本轮用户最初下达的那条人类指令。
- `previous`：上一条人类指令文本（首轮为空）。
- `session_id` & `session_key_source`：网关提取的会话标识及来源（`client_metadata` / `prompt_cache_key` / `affinity_header` / `prefix_chain` / `instruction_chain`）。
- `is_agent`：是否识别为多工具 Agent 循环流量（如 Claude Code / Codex / Cursor 等）。
- `is_compaction`：是否为客户端上下文压缩（Context Compaction）请求；压缩请求用于总结当前会话上下文，建议直接沿用 `session_context.last_turn.model` 避免中途切模。

#### （4）`turn_signals`：步态与跨轮前缀重合度
- `is_tool_result_turn`：最后一条消息是否为纯 `tool_result` / `role: "tool"` 回传（即处于同一用户指令下的工具执行中间步）。
- `has_signed_thinking_blocks`：历史消息中是否包含带加密签名的 `thinking` / `redacted_thinking` 块（Anthropic 协议常见；网关转换层虽有兼容处理，但保留在同家族模型通常更稳妥）。
- `system_unchanged` / `tools_unchanged`：相对本会话上一轮，System Prompt 与 Tools 定义是否完全未变（首轮无历史时为 `null`/省略）。
- `matched_prefix_bytes` / `total_prompt_bytes`：分块哈希算出的与上一轮精确匹配的请求前缀字节数及当前总字节数。
- `estimated_input_tokens_by_family`：网关按五类分词器家族（`claude`、`gpt4o`、`deepseek_v3`、`qwen`、`unknown`）预估的本次输入 token 数。

#### （5）`session_context`：策略隔离的多轮会话账本
- 按 `(strategy_id, token_id, session_id)` 严格隔离（Redis / 内存双层缓存，TTL 2 小时），A/B 不同策略的记忆互不污染；首轮无历史时省略该字段。
- `turn_count`：当前是本会话第几轮（从 2 开始，因第 1 轮尚无历史）。
- `same_instruction_step`：同一条人类指令下的连续 Agent 步数（如连续调工具第 1、2、3 步）。
- `consecutive_turns_on_model` / `model_switch_count` / `cumulative_cost_usd`：在上一模型上的连续轮数、本会话累计换模次数与累计真实美元花费。
- `last_turn`：上一轮结算账本（含真实 `input_tokens`、`cached_tokens`、`cache_creation_tokens`、`output_tokens`、`reasoning_tokens`、`actual_cost_usd`、`ttft_ms`、`total_latency_ms`、`tps`、`finish_reason`、`channel_id`、`elapsed_ms` 距今毫秒数）。
  > **并发时序说明**：Agent 客户端收到流式末尾 chunk 后可能立即发出下一跳，此时网关先写入了上一轮的**乐观账本**（`model`、`effort`、`channel_id`、`strategy_memo` 立即可读），随后在异步计费完成瞬间按同一 `request_id` 原地补齐 token 与美元花费。因此极紧密连发时 `last_turn.input_tokens` 可能短暂为 `0`，属正常现象。
- `strategy_memo`：上一轮算法在 `RouteResponse.session_memo` 中交由网关代存的任意 JSON 原样回传（上限 **2048 字节**），可用于实现无状态服务的同轮钉住、分类缓存或 Bandit 状态传递。

#### （6）`messages`：可选脱敏消息列表（取决于 `messages_mode`）
仅当网关侧该策略配置为 `"window"` 或 `"full_sanitized"` 时出现：
- 每项为 `{"role": "system|developer|user|assistant|tool|omitted", "parts": [...], "omitted_count": N}`。
- 当 `messages_mode == "window"` 且总消息数超过 `head + tail` 时，中间被裁掉的消息合并为一条 `{"role": "omitted", "omitted_count": 18}`。
- `parts[]` 元素结构：
  - 文本：`{"type": "text", "text": "..."}`
  - 思考块：`{"type": "thinking", "text": "...(最长2KB)", "signed": true}`
  - 工具调用：`{"type": "tool_use", "tool_name": "bash", "text": "{...参数预览最长4KB}"}`
  - 工具结果：`{"type": "tool_result", "text": "...结果预览最长8KB"}`
  - 媒体占位（不传原始 base64）：`{"type": "media_ref", "media_kind": "image|audio|video|file", "mime": "image/png", "approx_bytes": 245760}`

#### （7）`candidates`：本次过门控的可行候选集合（核心输入）
- `model`：基础模型名（不含 `-high` 等档位后缀）。**策略返回的模型必须严格取自本数组。**
- `allowed_efforts`：该模型在本请求可用渠道上支持的推理档位列表（如 `["low", "medium", "high"]`）；若模型未做能力声明且无后缀变体，可能为空（此时仍支持 `"keep_client"` 或由网关按默认规则处理）。
- `allows_client_reasoning`：按客户端请求体原样携带的推理参数（如客户端传了 `reasoning_effort: "xhigh"`），该模型是否有渠道能直接服务。**若为 `false`，策略对该模型绝不能返回 `effort_mode: "keep_client"`，只能用 `"set"`（改写为它支持的档位）或 `"strip"`。**
- `allowed_channel_ids` / `preselected_channel_id` / `affinity_channel_id` / `channel_source`（`"affinity"` | `"scheduler"` | `"expected"`）：用于结合 Catalog 渠道表精确计算倍率与容量。
- `hot_cache_reachable`：布尔值，网关仅基于确定性路由拓扑与前缀不变量判定**「同模型 + 首跳仍落入上一轮同一渠道 + System/Tools 未变」**（不绑死固定过期时间；KV-Cache 随时间的衰减请结合 `session_context.last_turn.elapsed_ms` 自行建模）。

#### （8）`retry_state`：换模重试上下文
仅当策略注册开启了 `reroute_on_retry: true` 且本请求前序模型上游调用失败时传入（此前已失败的模型网关已从本次 `candidates` 中剔除）：
```json
{
  "attempt_index": 1,
  "failed_attempts": [
    {
      "model": "claude-sonnet-4-5",
      "resolved_model": "claude-sonnet-4-5",
      "effort": "high",
      "channel_id": 12,
      "http_status": 529,
      "error_code": "bad_response_status_code",
      "is_refusal": false,
      "sent_first_token": false,
      "latency_ms": 840
    }
  ]
}
```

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
      "reason": "hot_cache_utility_top1"
    },
    {
      "model": "deepseek-v3",
      "effort_mode": "strip",
      "score": 0.842,
      "reason": "runner_up"
    }
  ],
  "task_type": "code.build",
  "session_memo": {
    "classified_intent": "code.build",
    "difficulty": 3
  },
  "trace": {
    "classifier_latency_ms": 18,
    "cache_bonus_applied": 0.06,
    "algo_version": "2.4.0"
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
     | `"set"` | `"none"` / `"minimal"` / `"low"` / `"medium"` / `"high"` / `"xhigh"` / `"max"`（留空默认按 `"medium"`） | 覆写思考强度。若模型通过请求体传参，网关自动按渠道能力上下限 `Clamp` 收敛；若模型仅靠后缀变体渠道（如 `model-high`）提供推理且对应后缀渠道不存在，则该决策项判无效跳过。建议优先从 `candidate.allowed_efforts` 选取 |
     | `"keep_client"` | 留空 `""` | 原样保留客户端传入的推理参数。**强校验：该候选的 `allows_client_reasoning` 必须为 `true`**，否则该决策项会被网关直接剔除 |
     | `"strip"` | 留空 `""` | 剥离客户端请求中的思考/推理字段（适用于选中不支持推理的非思考模型，防止上游报 400） |
   - `score`（可选 `float64`）与 `reason`（可选字符串）：写入管理后台选路日志的「策略 Top-K 候选」表格供观测。
2. **`task_type`（可选字符串）**：写入选路日志 `task_type` 列及下一轮 `session_context.last_turn.task_type`（仅作观测与会话回传，不影响下游渠道调度）。
3. **`session_memo`（可选任意 JSON）**：最大 **2048 字节**。超出 2048 字节时网关会静默丢弃 `session_memo`（本次模型决策仍正常生效）。
4. **`trace`（可选任意 JSON）**：算法自定义诊断留痕，网关原样存入 `auto_route_logs.detail.strategy_trace`（仅管理员可见，普通用户 `/self` 接口服务端已自动脱敏剥离；整行 `detail` 超过 32KB 时优先裁剪该字段）。
5. **触发网关自动 Fallback 的全部情形**：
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

## 6. 灰度上线演进与实验评估对齐

### 6.1 推荐上线四步走

在管理后台 **「系统设置 → 智能路由 → 灰度与实验」** 无需重启即可热切换：

1. **阶段一：Shadow 旁路暗跑（支持最多 4 个策略同单并行对比，零线上风险）**
   - 将一个或多个新策略选入 `旁路暗跑策略（shadow_strategies）`。网关对正式请求异步并行复制 `run_mode = "shadow"` 请求发给各旁路策略（自动跳过与当前命中正式策略相同的 ID），绝不阻塞线上响应，并在选路日志 `detail.shadows[]` 中汇总各策略选模结果、耗时与线上一致率（`agreed_with_live`）。
2. **阶段二：Allowlist 定向白名单内测**
   - 配置测试团队的 `user_ids` 或 `token_ids` 定向路由至新策略，同时把稳定基线策略设为 `Fallback 兜底策略`。
3. **阶段三：一致性哈希小流量 A/B 实验**
   - 开启 A/B 分桶实验（支持 `0.01%` 即 `1 bps` 精度，FNV-1a 一致性哈希）。
   - **分桶粒度（`unit`）选择建议**：多轮 Agent / 工具调用场景下，**务必使用默认 `token`（按 API Key）或 `token_session`（按会话）分桶**，避免同一会话中途切换策略破坏前缀缓存与 `session_context` 连续性。
4. **阶段四：全量切换主策略**
   - 指标验收通过后将新策略设为默认 `Active 主策略`，原主策略退居 `Fallback 兜底策略`。

### 6.2 实验日志关联口径

通过全局唯一的 **`request_id`** 关联三张核心日志表：

- **`auto_route_logs`（选路决策日志）**：
  - `request_params` 自动注入检索标签：`"_auto_strategy"`、`"_auto_exp"`、`"_auto_var"`、`"_auto_fallback"`。
  - `detail` JSON 包含 `result`、`decisions`（Top-K 候选）、`attempts`（上游报错换模轨迹）、`shadows`（多策略旁路对比数组）与 `strategy_trace`。
- **`logs`（消费结算日志）**：关联同一 `request_id` 获取最终计费金额、输入/输出/缓存命中 token 数与端到端总耗时。
- **`relay_attempts`（上游尝试明细表）**：关联同一 `request_id` 获取每次上游调用的 HTTP 状态码、渠道 ID、TTFT、TPS、拒答标记与实际扣费。

---

## 7. 最小可运行参考实现（Python FastAPI）

以下示例展示一个符合 V2.1 契约的最小无状态算法服务骨架（含后台定时拉取 Catalog、常量时间 Bearer 鉴权、平台真实成本估算与 Top-K 返回）：

```python
import asyncio
import hmac
import os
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

    # 示例策略：按热缓存加成与预估成本排序，返回 Top-3 候选
    scored = []
    for cand in candidates:
        cost = estimate_blended_cost(cand, req)
        cache_bonus = 0.25 if cand.get("hot_cache_reachable") else 0.0
        score = round(1.0 / (1.0 + cost) + cache_bonus, 4)

        allowed_efforts = cand.get("allowed_efforts") or []
        if "medium" in allowed_efforts:
            effort_mode, effort = "set", "medium"
        elif cand.get("allows_client_reasoning"):
            effort_mode, effort = "keep_client", ""
        elif allowed_efforts:
            effort_mode, effort = "set", allowed_efforts[0]
        else:
            effort_mode, effort = "strip", ""

        scored.append((score, {
            "model": cand["model"],
            "effort_mode": effort_mode,
            "effort": effort,
            "score": score,
            "reason": "cost_and_cache_rank",
        }))

    scored.sort(key=lambda x: x[0], reverse=True)
    top_decisions = [item for _, item in scored[:3]]

    return {
        "decisions": top_decisions,
        "task_type": "general.chat",
        "session_memo": {"last_picked": top_decisions[0]["model"]},
        "trace": {
            "catalog_version": catalog_snapshot.get("version", ""),
            "candidate_count": len(candidates),
        },
    }
```

启动与联调验证：
```bash
AUTOROUTER_GATEWAY_URL=http://127.0.0.1:3000 \
AUTOROUTER_CATALOG_TOKEN=<catalog_token> \
uvicorn app:app --host 0.0.0.0 --port 8320
```
随后在网关后台添加策略 `endpoint = http://127.0.0.1:8320/v1/route` 即可先通过 Shadow 模式验证线上实时流量。
