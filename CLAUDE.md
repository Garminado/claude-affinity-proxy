# CLAUDE.md

> 面向 AI 助手（Claude Code / Cursor / Codex 等）的项目上下文。阅读完本文应能立即在此仓库中继续工作。

## 项目定位

**`claude-affinity-proxy`** 是一个用 Go 写的极简 Anthropic Messages API 反向代理。它**唯一的职责**是为多渠道 Claude 聚合网关（[new-api](https://github.com/Calcium-Ion/new-api) / one-api 等）补上"会话亲和（session affinity）"能力——

- 解析 `POST /v1/messages` 请求 body
- 识别该请求是否需要"被路由到与上一轮相同的上游渠道"
- 命中则把一个稳定的 `X-Affinity-Key`（SHA256 hex）写入请求头
- body 字节原样透明转发到上游

上游网关只要在自己的渠道选择算法里读取这个 header 做一致性哈希，就能修复 Claude 扩展思考 / 工具调用跨渠道时常见的 400 错误，同时让 prompt cache 真正能命中。

代理本身**完全无状态**，无外部依赖（Redis / DB / 任何缓存），可水平扩展。

## 核心问题（必读）

Claude 官方 API 对会话内容有严格的**服务端一致性**要求：

| 特性 | 跨渠道后果 |
|------|------|
| `thinking.signature` | **400** `Invalid signature in thinking block`（签名按 provider 加密） |
| `tool_use.id` ↔ `tool_result.tool_use_id` | **400** `unexpected tool_use_id` |
| `cache_control` | 缓存按 organization 隔离，跨渠道仅 cache miss 不报错 |

代理就是用来阻止"同一会话被打到不同渠道"的。

## 仓库结构

```
claude-affinity-proxy/
├── main.go            # HTTP server + httputil.ReverseProxy 装配
├── config.go          # YAML + 环境变量配置加载
├── affinity.go        # 核心：触发判断 + 字段规范化 + SHA256 hash
├── affinity_test.go   # 完整回归测试 + benchmark
├── logging.go         # slog JSON 日志 + 请求 ID 生成
├── config.example.yaml
├── README.md          # 使用者视角
├── AFFINITY.md        # 完整规则与 hash 字段穷举（精确规约）
└── CLAUDE.md          # 本文件
```

## 关键设计速查

### 1. 双档亲和（strict / loose / none）

```mermaid
flowchart TD
    Body[POST /v1/messages body] --> JSON{JSON 合法?}
    JSON -->|否| SkipInvalid[skip: invalid_json]
    JSON -->|是| Meta{含 metadata.user_id?}
    Meta -->|是| SkipMeta[skip: metadata_user_id<br/>由上游按 user_id 路由]
    Meta -->|否| Strict{strict 触发?}
    Strict -->|是| Fu{first_user 有 text?}
    Fu -->|否| SkipNoText[skip: no_first_user_text]
    Fu -->|是| HashStrict[tier=strict<br/>hash = tier+model+system+tools+first_user]
    Strict -->|否| Loose{loose 触发?}
    Loose -->|是| Empty{system 与 tools 皆空?}
    Empty -->|是| SkipEmpty[skip: loose_skipped_empty_prefix]
    Empty -->|否| HashLoose[tier=loose<br/>hash = tier+model+system+tools]
    Loose -->|否| None[tier=none<br/>不注入 header]
```

| tier | 触发条件 | hash 输入 | 是否含 first_user |
|------|------|------|------|
| **strict** | 顶层 thinking 启用 / 顶层 tools[] / messages 内 thinking·tool_use·tool_result·**cache_control** | tier+model+system+tools+first_user | ✓ |
| **loose** | 仅 `system[*].cache_control` | tier+model+system+tools | ✗ |
| **none** | 无触发 / metadata.user_id / first_user 无文本 / loose 但前缀全空 | — | — |

> **严禁**改回"messages 内 cache_control 走 loose"——会触发"全部流量塌到一个渠道"的灾难性 bug。已在 `TestLooseGuardEmptyPrefix` 锁死。

完整规则（含字段提取算法、特殊场景、不进 hash 的字段清单）见 [AFFINITY.md](AFFINITY.md)，是 hash 行为的**单一权威**。

### 2. 永不中断进行中的请求

代理永远不主动终止已经在转发的请求或响应：

- HTTP server 所有超时（`ReadHeaderTimeout` / `ReadTimeout` / `WriteTimeout` / `IdleTimeout`）默认 `0`
- `Transport.ResponseHeaderTimeout` **硬编码为 0**，不允许配置（见 `main.go::buildServer`）
- 优雅关闭 `shutdown_grace_s = 0` 表示无限等待 in-flight 请求完成
- 仅保留连接**建立**阶段的可配超时（`dial_timeout_s` / `tls_handshake_timeout_s`），且默认也是 0

修改任何超时相关代码前请确认不会破坏这个不变量。

### 3. body 字节零修改

只在 header 上写入 `X-Affinity-Key`，body 原样回填到 `r.Body`，包括 `Content-Length` 同步设置，确保上游看到的 body 与客户端发出的字节级一致。

### 4. 显式 panic 恢复（必须保留）

`proxyHandler` 内部有一层 `defer recover()`（见 `main.go::proxyHandler`），用于：

1. 用 `slog` 带 `req_id` + 完整栈记录 panic（默认 `net/http` 的 recovery 走 `Server.ErrorLog`，丢失关联）；
2. 在响应头尚未写出时返回 500，避免客户端只看到 EOF；
3. 给 `Inspect` / `gjson` / `ReverseProxy` 等所有调用点提供第二道防线。

约束：

- **必须**继续向上抛 `http.ErrAbortHandler` —— 这是 `net/http` 约定的"客户端断开"信号，吞掉会让客户端断开退化成 500 响应。回归在 `TestProxyDoesNotSwallowAbortHandler`。
- recovery 内部调 `WriteHeader` 时**必须**再套一层 `defer recover()`，防止连接已 RST 等场景下二次 panic。
- 进程级别"server.ListenAndServe 返回错误就 `os.Exit(1)`"是另一回事，不要混淆。

### 5. body 缓冲的内存策略

`POST /v1/messages` 必须把 body 完整读进内存才能算 hash，但代理**完全不做请求大小硬上限**。`max_body_bytes` 的语义是"hash 计算的最大体积"——超过此值不会 413 拒绝，所有路径都退化成透传：

| body 情况 | 行为 | 内存代价 |
|------|------|------|
| Content-Length ≤ limit | 缓冲 → Inspect → 注入 header → 转发 | ≤ limit |
| Content-Length 已知 > limit | 跳过 Inspect，原始 `r.Body` 流式转发（ReverseProxy ~32 KB 拷贝） | 0 额外 |
| Content-Length 缺失/撒谎，实际 > limit | 用 `io.MultiReader` 拼"已缓冲前缀 + 剩余流"透传，强制 chunked 转发 | limit+1 字节（前缀部分）|

后两种情况的日志都打 `skip_reason=body_too_large_for_inspect`。

关键优化（不要回退）：

- **`bytes.Buffer` + `Grow(int(r.ContentLength))`**：替代 `io.ReadAll`，按声明长度一次精确分配，消除 `io.ReadAll` 内部 append 倍增的 ~2x 峰值放大。
- **任何超限都透传**：代理永远不主动 413 拒绝。是否真正拒绝大请求是上游的职责（符合 §1 "永不主动中断/拒绝请求"原则）。
- **`io.MultiReader` 拼接 + 自定义 `{io.Reader, io.Closer}` 包装**：撒谎/chunked 路径下不能用 `io.NopCloser`，否则 net/http 在 handler 返回后没法关闭真实底层连接，会泄漏 fd。

回归在 `TestProxyStreamsThroughWhenContentLengthExceedsLimit` / `TestProxyStreamsThroughChunkedOversize`。

### 6. header 透明性（仅修改三个，其余原样）

代理对发往上游的请求头**只**做以下三件事：

| 修改 | 何时 |
|------|------|
| `X-Affinity-Key: <sha256>` | 命中亲和触发条件时注入 |
| `Host` 改写为上游 Host | 永远（HTTP 反向代理必须） |
| `Content-Length` 重新计算 | 仅当 body 被缓冲过 |

**不做** `SetXForwarded()` —— 本代理设计上部署在前置网关后面，`X-Real-IP` / `X-Forwarded-*` 应该是网关注入的真实客户端信息。代理自己加只会用代理看到的 RemoteAddr / Host / scheme **覆盖**网关的真实值（典型 bug：把 nginx 注入的 `X-Forwarded-Proto: https` 覆盖成 `http`）。

⚠️ Go 标准库的坑：`httputil.ReverseProxy` 在 Rewrite 模式下会**主动删除**客户端的 `Forwarded` / `X-Forwarded-For` / `X-Forwarded-Host` / `X-Forwarded-Proto`（出于防伪考虑）。所以 `Rewrite` 函数里必须显式从 `pr.In.Header` 复制这四个 header 回 `pr.Out.Header`，否则前置网关注入的真实客户端信息会丢失。

回归在 `TestProxyDoesNotInjectXForwardedHeaders`。

## 配置（YAML + 环境变量）

| 字段 | 环境变量 | 默认 |
|------|------|------|
| `listen` | `LISTEN_ADDR` | `:8787` |
| `upstream` | `UPSTREAM_URL` | `http://127.0.0.1:3000` |
| `header_name` | `HEADER_NAME` | `X-Affinity-Key` |
| `log_level` | `LOG_LEVEL` | `info` |
| `trigger.{on_thinking,on_tool,on_cache}` | — | 全 `true` |
| `proxy.flush_interval_ms` | — | `-1` |
| `proxy.{*_timeout_s,shutdown_grace_s}` | — | 全 `0`（不限制） |
| `proxy.max_body_bytes` | — | `33554432`（32 MiB，**示例 yaml 推荐 8 MiB**） |

> **`max_body_bytes` 不是请求大小硬上限**，而是"hash 计算上限"。超过此值的请求会跳过亲和判断、字节级流式转发到上游（不会 413）。一般生产推荐 4–16 MiB；只有希望让"PDF/大图集请求也能享受会话亲和"时才上调到 32–48 MiB。`config.example.yaml` 已下调到 8 MiB；代码里的 `defaultConfig()` 仍是 32 MiB，纯环境变量启动时会用这个值。

环境变量优先级最高。配置文件路径默认 `./config.yaml`，可通过 `CONFIG_PATH` 改变；文件不存在不报错。

## 开发命令（Windows PowerShell）

```powershell
# 编译
go build ./...

# 运行（默认从 ./config.yaml 读配置，没有就用默认 + 环境变量）
go run .

# 全部测试
go test ./...

# 测试 + 详细输出
go test ./... -v

# 单个测试
go test -run TestLooseGuardEmptyPrefix -v

# 性能基准
go test -run=NONE -bench=BenchmarkInspect -benchmem

# 静态检查
go vet ./...

# 发布构建（去符号 + 去调试信息）
go build -ldflags="-s -w" -o claude-affinity-proxy.exe
```

## 依赖

最小化原则，只有两个非标准库：

- `github.com/tidwall/gjson` — 零分配 JSON 路径访问，避免对超大 body 做完整反序列化
- `gopkg.in/yaml.v3` — 配置解析

其余全部标准库（`net/http`、`net/http/httputil`、`crypto/sha256`、`log/slog`）。

## 改动金线（修改前必读）

任何 PR / 改动都必须遵守：

1. **修改 hash 输入字段、tier 决策逻辑** → 必须同步更新 [AFFINITY.md](AFFINITY.md)，并新增对应回归测试。
2. **新增超时 / 中断机制** → 必须默认为 0（不限制），不能让代理主动中断进行中的请求。
3. **新增 trigger 类别** → 必须显式在 `TriggerConfig` 中暴露开关，并在 [README.md](README.md) 与 [AFFINITY.md](AFFINITY.md) 同步说明。
4. **修改 `firstUserText` / `normalizedSystem` / `canonicalTools`** → 高度敏感，会让所有线上会话的 hash 漂移导致跨版本断流。改前先在 issue 讨论。
5. **绝不**让任何 hash 输入字段依赖 `messages` 中第一条 user 之后的内容（破坏多轮 hash 稳定性）。
6. **绝不**让 `Transport.ResponseHeaderTimeout` 变成可配置且非 0 —— 这会让代理在等响应头超时后强行取消请求。
7. **绝不**让 messages 内 cache_control 走 loose tier —— 会触发"全部流量塌到一个渠道"的 bug，已经被 [`TestLooseGuardEmptyPrefix`](affinity_test.go) 锁死。
8. **绝不**移除 `proxyHandler` 内的 `defer recover()`。它不是装饰，而是连接 slog 上下文 / 返回 500 / 防御未来调用栈引入未知 panic 的关键。同时也**绝不**让它吞掉 `http.ErrAbortHandler`。
9. **绝不**让 `max_body_bytes` 超限走 413 拒绝路径——**任何**超限情况（已知 / 缺失 / 撒谎）都必须透传。"超限即透传"是本代理"永不主动拒绝请求"原则的具体落地。如果未来有真正的硬上限需求，应该新增一个独立配置项（例如 `max_request_bytes`），而不是改 `max_body_bytes` 的语义。
10. **绝不**调用 `pr.SetXForwarded()`，**绝不**移除 `Rewrite` 函数里的"复制 X-Forwarded-* 从 In 到 Out"循环。两者缺一不可——前者会用代理自己看到的值覆盖网关注入的真实客户端信息，后者会让 `httputil.ReverseProxy` 默认的"删除客户端 X-Forwarded-*"行为生效，把网关注入值清空。回归在 `TestProxyDoesNotInjectXForwardedHeaders`。
11. **绝不**在 chunked/撒谎透传路径上把 `r.Body` 包成 `io.NopCloser` —— 必须保留原 r.Body 的 Closer，否则 net/http 在 handler 返回后没法关闭真实底层 TCP 连接，会泄漏 fd。

## 当前回归测试一览（affinity_test.go 17 个顶层用例 + 13 个子用例；main_test.go 7 个 handler 用例）

| 测试 | 验证什么 |
|------|------|
| `TestAffinityStableAcrossTurns` | 同会话 3 轮 strict hash 完全相同 |
| `TestTriggerDetection` | 9 个子用例覆盖 strict/loose/none 各分支 |
| `TestLooseSharesAcrossUsers` | 多用户共享 system → 同一 loose key |
| `TestStrictDoesNotShareAcrossUsers` | 不同 first_user 的 strict 必须分散 |
| `TestLooseAndStrictNeverCollide` | tier 标签防碰撞 |
| `TestLooseGuardEmptyPrefix` | 防"塌到一个渠道" bug 的回归 |
| `TestMessagesCacheControlIsStrict` | 锁死 messages 内 cache_control 必须 strict |
| `TestLooseSafeWhenSystemNonEmpty` | system cache_control 正常路径 |
| `TestMetadataUserIDSkips` | 4 个子用例：metadata.user_id 短路 |
| `TestMetadataWithoutUserIDStillProcesses` | metadata 其它字段不触发短路 |
| `TestKeyChangesWhenIdentityChanges` | model/system/first_user/tools 变化必改变 hash |
| `TestToolOrderInvariant` | tools 数组次序不影响 hash |
| `TestNoFirstUserText` / `TestInvalidJSON` / `TestSystemAsTextArray` | 边界与降级 |
| `BenchmarkInspect` | 典型多轮 body 上 ~9 µs / ~3 KB / 34 allocs |
| `TestProxyForwardsBodyAndInjectsAffinityKey` | body 字节级转发 + X-Affinity-Key 注入 |
| `TestProxyStreamsThroughWhenContentLengthExceedsLimit` | Content-Length 已知超限：跳过 Inspect、原始流式透传 |
| `TestProxyStreamsThroughChunkedOversize` | chunked / 撒谎超限：用 MultiReader 拼前缀 + 剩余流透传，**永远不 413** |
| `TestProxyDoesNotInjectXForwardedHeaders` | 代理不修改 X-Real-IP / X-Forwarded-* / Authorization 等，前置网关注入值原样透传 |
| `TestProxyRecoversPanic` | 上游 panic 被 handler 捕获并返回 500 |
| `TestProxyDoesNotSwallowAbortHandler` | http.ErrAbortHandler 不被吞，继续向上抛 |
| `TestProxyPassThroughNonMessages` | 非 /v1/messages 不读 body / 不算 hash / 直接透传 |

## 上游对接（不在本仓库）

上游网关需要在自己的渠道选择策略里读取 `X-Affinity-Key`：

```go
key := c.GetHeader("X-Affinity-Key")
if key != "" && len(eligibleChannels) > 0 {
    h := fnv.New32a()
    _, _ = h.Write([]byte(key))
    return eligibleChannels[h.Sum32()%uint32(len(eligibleChannels))]
}
// fallback 走原本的权重策略
```

建议在选中渠道短暂故障时降级到普通策略，避免亲和把请求长期钉死在坏渠道上。

## 常见误区与 FAQ

- **Q: 为什么不把 messages 全部内容做 hash？**
  A: 多轮对话的 messages 每次都在变（追加新 message），整体 hash 不稳定 → 每轮换渠道 → 立刻 400。我们只取**会话期间永不变化的前缀**：`model + system + tools + first_user`。

- **Q: 为什么 Claude 强制 messages[0] 必须是 user？**
  A: 这是 Anthropic 服务端规则。利用这一点，"第一条 user 消息"等价于"会话起点"，是天然的会话身份。

- **Q: 不同用户共享同一 system 时，能跨用户复用 cache 吗？**
  A: 能，但前提是 `cache_control` 标在 `system`（loose tier）。如果标在 messages 里，messages 内容必然不同 → prefix 不同 → cache 不可能复用，所以代码把它判为 strict（按会话隔离）。

- **Q: 客户端断开会怎样？**
  A: Go 的 `http.Server` 会取消请求 ctx，`ReverseProxy` 据此关闭与上游的连接。这是"客户端中断"，不是"代理中断"，符合本代理的语义。

- **Q: 如何接 Claude Code CLI？**
  A: Claude Code CLI 自动发 `metadata.user_id`，本代理会**短路**（`skip_reason=metadata_user_id`），把路由权交给上游 —— 上游自己按 user_id 做亲和即可。
