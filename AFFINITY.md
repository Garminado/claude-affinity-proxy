# 亲和性计算规则穷举（实现现状）

本文档完整列出**每一种**会让代理注入 / 跳过 `X-Affinity-Key` 的请求模式，以及对应的 hash 输入字段。代码在 [affinity.go](affinity.go)，对应回归测试在 [affinity_test.go](affinity_test.go)。

## 决策流程图

```mermaid
flowchart TD
    Start[POST /v1/messages body] --> JSON{JSON 合法?}
    JSON -->|否| SkipInvalid[skip: invalid_json]
    JSON -->|是| Meta{含 metadata.user_id?}
    Meta -->|是| SkipMeta[skip: metadata_user_id<br/>由上游按 user_id 路由]
    Meta -->|否| Strict{strict 触发?<br/>thinking / tools[] / messages 内 thinking,tool_use,tool_result,cache_control}
    Strict -->|是| Fu{first_user 有 text?}
    Fu -->|否| SkipNoText[skip: no_first_user_text]
    Fu -->|是| HashStrict[tier=strict<br/>hash = tier+model+system+tools+first_user]
    Strict -->|否| Loose{loose 触发?<br/>system 或 tools 上有 cache_control}
    Loose -->|是| Empty{system 与 tools 皆空?}
    Empty -->|是| SkipEmpty[skip: loose_skipped_empty_prefix]
    Empty -->|否| HashLoose[tier=loose<br/>hash = tier+model+system+tools]
    Loose -->|否| None[tier=none<br/>不注入 header]
```

## 跳过场景（不注入 `X-Affinity-Key`）

| # | 场景 | 触发条件 | `skip_reason` | 上游期望行为 |
|---|------|---------|---------|---------|
| S0 | 非法 JSON | body 不是合法 JSON | `invalid_json` | 上游会自己返回 4xx |
| S1 | 客户端已带用户标识 | `metadata.user_id` 字段存在（包括空字符串）| `metadata_user_id` | 上游用 user_id 自行做亲和路由 |
| S2 | 普通 chat | 无任何 strict / loose 触发 | （日志 `tier=""`、`triggers=[]`）| 走原有权重 / 优先级策略 |
| S3 | strict 触发但首条 user 无 text | strict 触发命中，但 `messages` 中第一条 `role=user` 没有任何 `type=text` 块（例如 image-only）| `no_first_user_text` | 走原有权重路由 |
| S4 | loose 触发但前缀全空 | 仅有 `system` / `tools` 上的 `cache_control`，但规范化后的 `system` 和 `tools` 都是空字符串 | `loose_skipped_empty_prefix` | 走原有权重路由 |

## 命中场景（注入 `X-Affinity-Key`）

每种触发都会通过 `tier` 字段决定 hash 公式，**strict 永远优先于 loose**。

### Strict tier — `hash = SHA256(tier + model + system + tools + first_user)`

| # | 触发条件（任一即命中 strict） | hash 字段 | 跨渠道后果 |
|---|------|------|------|
| A1 | 顶层 `thinking.type` 存在且 ≠ `"disabled"` | tier, model, system, tools, first_user | **400** `Invalid signature in thinking block`（下一轮就会有 signature） |
| A2 | 顶层 `tools[]` 非空（即 `tools.0` 存在） | 同上 | **400** `unexpected tool_use_id`（下一轮就会有 tool_use） |
| A3 | `messages[*].content[*].type` 出现 `thinking` 或 `redacted_thinking` | 同上 | **400** `Invalid signature in thinking block` |
| A4 | `messages[*].content[*].type` 出现 `tool_use` / `tool_result` / `server_tool_use` | 同上 | **400** `unexpected tool_use_id` |
| A5 | `messages[*].content[*].cache_control` 存在 | 同上 | 仅 cache miss；走 strict 是为了同会话多轮稳定路由 + 多用户分散负载 |
| A6 | `tools[*].cache_control` 存在 | 同上（被 A2 一并触发，整体 strict） | 同 A2 |

### Loose tier — `hash = SHA256(tier + model + system + tools)`

| # | 触发条件（无任何 strict 触发时才生效） | hash 字段 | 跨渠道后果 |
|---|------|------|------|
| B1 | `system[*].cache_control` 存在 | tier, model, system, tools（**不含 first_user**） | 仅 cache miss；多用户共享同一 `system + tools` 会塌缩到同一渠道复用 cache |
| B2 | `tools[*].cache_control` 存在但 `tools[]` 为空（理论上不可能；列出仅为完整性）| — | 实际不会发生 |

> **注意**：B2 在工程上不会出现 —— 在 tool 上挂 `cache_control` 必然意味着 `tools[]` 非空，会被 A2 抢先触发为 strict。所以 **loose 实际上只能由 B1 单独触发**。

### 多触发并存的优先级

| 同时存在的特征 | 最终 tier | hash 字段 |
|------|------|------|
| A1 + B1（thinking + system cache）| strict | tier, model, system, tools, first_user |
| A2 + B1（tools[] + system cache）| strict | 同上 |
| A4 + B1（messages tool_use + system cache）| strict | 同上 |
| A5 + B1（messages cache_control + system cache）| strict | 同上 |
| A1..A6 任意 + B1 | strict | 同上 |
| 仅 B1 | loose | tier, model, system, tools |

**规则**：strict 一旦命中，后续所有 loose 触发都被吸收成 strict。

## hash 字段的精确取值规则

| 字段 | 取值规则 | 备注 |
|------|------|------|
| `tier` | 字符串 `"strict"` 或 `"loose"` | 显式带入 hash 防止两档碰撞（例如 strict 但 first_user 为空时仍与 loose 不同） |
| `model` | `body.model` 原样字符串 | 不做大小写 / 别名规范化 |
| `system` | 字符串形式：直接取值<br>数组形式：所有 `type=text` 块的 `text` 用 `\n` 拼接 | `cache_control` 字段被剥掉，**加/移除 cache_control 不改 hash** |
| `tools` | 每个 tool 取 `(name, description, input_schema.Raw)` 三元组，按 `name` 升序排序后拼接 | 工具次序改变不影响 hash；`cache_control` 被剥掉 |
| `first_user` | `messages` 中**第一条** `role=user` 消息的 `content`：字符串直接用；数组只拼接所有 `type=text` 块的 `text` | image / tool_result 等非文本块被忽略；空文本将走 S3 跳过 |

字段之间用不可打印分隔符 `\x00`（key/value 分隔）和 `\x01`（字段结尾）拼接，最后做一次 SHA256 → hex（64 字符）写入 `X-Affinity-Key`。

## "命中场景 ↔ hash 字段"的最终速查表

将上述所有命中模式（去掉跳过场景）压成一张快速对照表：

| 命中模式 | tier | 进入 hash 的字段 |
|------|------|------|
| 顶层 `thinking` 启用 | strict | `tier, model, system, tools, first_user` |
| 顶层 `tools[]` 非空 | strict | `tier, model, system, tools, first_user` |
| `messages` 内有 `thinking` / `redacted_thinking` 块 | strict | `tier, model, system, tools, first_user` |
| `messages` 内有 `tool_use` / `tool_result` / `server_tool_use` 块 | strict | `tier, model, system, tools, first_user` |
| `messages` 内任意 content 块带 `cache_control` | strict | `tier, model, system, tools, first_user` |
| `tools` 数组某个 tool 带 `cache_control`（必然触发 A2）| strict | `tier, model, system, tools, first_user` |
| 上述 strict 触发的任何组合 | strict | `tier, model, system, tools, first_user` |
| 仅 `system` 块带 `cache_control`（且无任何 strict 触发）| loose | `tier, model, system, tools` |

## 不进入 hash 的字段（明确清单，避免误解）

为了让"同一会话每轮 hash 完全相同"，下列字段一律**忽略**：

- `messages` 中除"第一条 user 消息"以外的全部内容（assistant 回复、后续 user 消息、tool_use、tool_result、thinking 块）
- 任何位置的 `cache_control` 字段本身（仅作为触发标识，不进 hash）
- `thinking.budget_tokens`、`max_tokens`、`temperature`、`top_p`、`top_k` 等推理参数
- `tool_choice`、`stream`、`stop_sequences` 等控制字段
- `metadata.*`（user_id 用于跳过判断，其余字段全部忽略）
- `anthropic-beta` / `anthropic-version` 等 HTTP header
- JSON 字段顺序、空格、换行（gjson 按字段名取值，不依赖原始字节）

## 与 [README.md](README.md) 的关系

README 是面向**使用者**的简介；本文档是面向**改造与排查**的精确规约。如果两者冲突，以本文档为准（同时请提交 issue 让 README 同步）。

## 改动审计

任何修改 hash 行为的 PR 都必须：

1. 同步更新本文档对应的表格行
2. 在 [affinity_test.go](affinity_test.go) 增加回归测试
3. 通过 `go test ./...` 全部用例
