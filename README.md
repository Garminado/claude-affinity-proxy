# claude-affinity-proxy

一个**零状态、极简、高性能**的 Go 反向代理，专门解决 Claude API 多渠道聚合网关（如 [new-api](https://github.com/Calcium-Ion/new-api)）在使用扩展思考（extended thinking）、工具调用（tool use）、提示缓存（prompt caching）时**会话亲和（session affinity）** 的问题。

> 上游网关（new-api、one-api 等）只负责负载均衡，本代理负责告诉它们"哪些请求必须打到同一个渠道"。

## 为什么需要它

Claude 官方 API 对会话内容有**严格的服务端一致性要求**：

| 特性 | 服务端要求 | 跨渠道（不同账号 / Bedrock 区域）后果 |
|------|------|------|
| `thinking` 块 | 后续轮次必须原样回传带 `signature` 的块，服务端解密签名重建上下文 | **400** `Invalid signature in thinking block` |
| `tool_use` / `tool_result` | `tool_result.tool_use_id` 必须能匹配上一轮该 provider 返回的 `tool_use.id` | **400** `unexpected tool_use_id found in tool_result blocks` |
| `cache_control` | 缓存按 organization / workspace 隔离，prefix 字节级精确匹配才命中 | 缓存全部 miss（性能损失，不报错） |

如果你的网关把同一个客户端的连续两次请求随机打到不同渠道，前两类错误会**直接 400**，第三类会**白白浪费缓存折扣**。

本代理的工作方式：

1. 拦截所有 `POST /v1/messages` 请求；
2. 解析 body，识别是否包含 thinking / tool_use / tool_result / tools / cache_control 等"需要会话亲和"的特征；
3. 若命中，从 body 中挑选**多轮对话中绝对稳定**的字段（`model` + `system` + `tools` 定义 + 第一条 user 消息的纯文本）做 SHA256；
4. 把 hex 编码的 hash 写入请求头 `X-Affinity-Key`；
5. **body 字节原样**透明转发到上游。

上游只需在渠道选择策略里读取 `X-Affinity-Key`，对其做一致性哈希落到具体渠道（例如 `channel = channels[hash(key) % len(channels)]`），即可实现"同一会话粘连同一渠道"。

代理本身**完全无状态**：不存任何会话信息、不依赖 Redis、不做内存 LRU，可水平扩展。

完整的亲和性触发规则与 hash 字段穷举见 [AFFINITY.md](AFFINITY.md)；面向 AI / 后续维护者的项目全貌见 [CLAUDE.md](CLAUDE.md)。

## 快速开始

```bash
git clone https://github.com/Garminado/claude-affinity-proxy
cd claude-affinity-proxy
cp config.example.yaml config.yaml
# 改一下 upstream 指向你的 new-api / one-api
go run .
```

或者纯环境变量启动（不读配置文件）：

```bash
LISTEN_ADDR=:8787 UPSTREAM_URL=http://127.0.0.1:3000 go run .
```

## 配置

YAML 文件 + 环境变量覆盖（**环境变量优先级最高**）。

| YAML 字段 | 环境变量 | 默认值 | 说明 |
|------|------|------|------|
| `listen` | `LISTEN_ADDR` | `:8787` | HTTP 监听地址 |
| `upstream` | `UPSTREAM_URL` | `http://127.0.0.1:3000` | 上游 base URL |
| `header_name` | `HEADER_NAME` | `X-Affinity-Key` | 注入的亲和键请求头名 |
| `log_level` | `LOG_LEVEL` | `info` | `debug` / `info` / `warn` / `error` |
| `log.file` | `LOG_FILE` | `""` | 日志文件路径；空字符串 = 仅 stdout（与历史版本完全一致）|
| `log.max_size_mb` | — | `100` | 单文件体积上限（MB），达到即轮转 |
| `log.max_age_days` | — | `14` | 历史文件保留天数（0 = 不按天数清理） |
| `log.max_backups` | — | `0` | 历史文件最多保留个数（0 = 不限制） |
| `log.compress` | — | `false` | 历史文件是否 gzip 压缩 |
| `log.local_time` | — | `true` | 轮转文件名时间戳 / 切日时机使用本地时区还是 UTC |
| `log.daily_rotate` | — | `true` | 每天本地 0 点强制轮转一次（"按天存储"）|
| `log.also_stdout` | — | `false` | 文件输出时是否同时写一份到 stdout（容器场景常用）|
| `trigger.on_thinking` | — | `true` | thinking 命中即注入 |
| `trigger.on_tool` | — | `true` | tools / tool_use / tool_result 命中即注入 |
| `trigger.on_cache` | — | `true` | cache_control 命中即注入 |
| `proxy.flush_interval_ms` | — | `-1` | 流式响应刷新间隔（-1 = 立即） |
| `proxy.read_header_timeout_s` | — | `0` | 读请求头超时，0 = 不限制 |
| `proxy.read_timeout_s` | — | `0` | 读完整请求超时，0 = 不限制 |
| `proxy.write_timeout_s` | — | `0` | 写响应超时，0 = 不限制（SSE 必须为 0） |
| `proxy.idle_timeout_s` | — | `0` | keep-alive 空闲超时，0 = 不主动断 |
| `proxy.dial_timeout_s` | — | `0` | 拨号到上游的 TCP 超时，0 = 走系统 TCP 默认 |
| `proxy.tls_handshake_timeout_s` | — | `0` | 上游 TLS 握手超时，0 = 不限制 |
| `proxy.shutdown_grace_s` | — | `0` | 优雅关闭等待时长，0 = 永远等待进行中的请求自然结束 |
| `proxy.max_body_bytes` | — | `33554432`（示例 yaml 推荐 `8388608`）| **hash 计算的最大体积**（不是请求大小硬上限）。超过此值的请求会跳过亲和判断、字节级流式转发到上游，不会被代理 413 拒绝。经验值：4 MiB（纯文本/Code CLI）、8 MiB（一般生产）、16 MiB（长上下文 + 图）、48 MiB（PDF）。详见 [config.example.yaml](config.example.yaml) |

### 关键设计：永不中断请求

本代理**不会主动中止任何已经开始处理的请求或正在传输的响应**——一旦数据流开始，是否结束、何时结束**完全由上游（或客户端自己断开连接）决定**。为此：

- 所有 server 端超时（`ReadHeaderTimeout` / `ReadTimeout` / `WriteTimeout` / `IdleTimeout`）默认 `0`
- Transport 端只保留连接**建立**阶段的超时（`dial_timeout_s` / `tls_handshake_timeout_s`），且默认也是 `0`；`ResponseHeaderTimeout` 在代码里**硬编码为 0** 不允许配置（设了它会在等响应头超时后强行取消请求）
- 收到 `SIGINT` / `SIGTERM` 时，`shutdown_grace_s = 0` 表示**无限等待**所有进行中的 SSE / 长请求自然完成才退出（k8s 滚动升级时建议配合 `terminationGracePeriodSeconds` 一起调）

如果你出于运维安全希望加超时，把对应字段改成正整数即可；但请记住"代理超时 < 上游响应时长"会直接表现为**请求被代理中断**。

配置文件路径默认 `./config.yaml`，可通过 `CONFIG_PATH` 指定其他位置。文件不存在时使用纯默认值 + 环境变量，不报错。

## 亲和键生成规则（双档策略）

代理按"跨渠道是否会出错"把亲和需求分成两档，**strict 优先于 loose**：

| 档位 | 触发条件 | 跨渠道后果 | hash 输入 |
|------|------|------|------|
| **strict（强亲和）** | 顶层 `thinking` 启用 / 顶层 `tools[]` 非空 / `messages[*].content` 出现 `thinking` / `tool_use` / `tool_result` / **`cache_control`** 任一 | 思考/工具：**400 错误**；消息级 cache：仅会话内 cache miss | `tier + model + system + tools + first_user` |
| **loose（弱亲和）** | `cache_control` 出现在 `system` 或 `tools` 顶层（且无 strict 触发） | 仅 cache miss，不报错 | `tier + model + system + tools`（**不含 first_user**） |
| **none** | 普通 chat / loose 但 `system` 与 `tools` 皆空（防退化保护）/ 含 `metadata.user_id` 短路 | 无 | 不注入 header |

`cache_control` 三种位置的归属（很重要）：

| 位置 | tier | 为什么 |
|------|------|------|
| `system[*].cache_control` | **loose** | 缓存的是 system 前缀，多用户共享同一 system 时能真正复用 |
| `tools[*].cache_control` | strict（被同时存在的 `tools[]` 触发覆盖）| `tools[]` 本身就是 strict，整体走会话级路由 |
| `messages[*].content[*].cache_control` | **strict** | 缓存的前缀必然包含会变的 messages 历史，多用户**根本不可能**复用，唯一受益场景是同会话多轮增量缓存——这就是 strict 的会话级亲和 |

**`metadata.user_id` 短路**：如果 body 里已经带了该字段（Claude Code CLI 等客户端会自动加），代理直接跳过亲和判断，把路由权交给上游 —— 上游可以按 user_id 自己做亲和。日志显示 `skip_reason=metadata_user_id`。

**防退化保护**：如果 loose 档触发时 `system` 与 `tools` 都为空，hash 会退化成 `tier+model` 这种近似常量，导致全部流量塌到一个渠道。代理检测到这种情况会**直接跳过**注入 header（`skip_reason=loose_skipped_empty_prefix`）。

写入请求头（hex 编码 SHA256，64 字符）：

```
X-Affinity-Key: 4f3a8c2b...
```

完整规则与精确字段定义见 [AFFINITY.md](AFFINITY.md)。

## 上游对接示例

上游网关需要在自己的渠道选择逻辑里读取本代理写入的 header。最小改造（伪代码）：

```go
key := c.GetHeader("X-Affinity-Key")
if key != "" && len(eligibleChannels) > 0 {
    h := fnv.New32a()
    _, _ = h.Write([]byte(key))
    return eligibleChannels[h.Sum32()%uint32(len(eligibleChannels))]
}
// fallback 走原本的权重 / 优先级算法
```

建议在选中的渠道短暂故障时再降级到普通策略，避免亲和把请求长期钉死在坏渠道上。

## 推荐部署拓扑

本代理设计上**部署在前置网关（nginx / Traefik 等）后面**，专心做亲和判断，把 TLS 终止 / 真实 IP 注入 / 限流等交给网关。

```
客户端(IP=1.2.3.4)
    │  HTTPS
    ▼
┌──────────┐  ──HTTP──>  ┌────────────────────────┐  ──HTTP──>  ┌─────────┐
│  nginx   │             │ claude-affinity-proxy  │             │ new-api │
└──────────┘             └────────────────────────┘             └─────────┘
   设置:                    只加 X-Affinity-Key                  读取
   X-Real-IP: 1.2.3.4      其余 header 原样透传                  X-Real-IP
   X-Forwarded-For: ...    （包括上游网关注入的真实 IP）          得到 1.2.3.4
   X-Forwarded-Proto: https
```

### 客户端真实 IP 是怎么保住的

代理在请求头上**只**做以下三件事：

| 修改 | 何时 |
|------|------|
| `X-Affinity-Key: <sha256>` | 命中亲和触发条件时注入 |
| `Host` 改写为上游 Host | 永远（HTTP 反向代理必须） |
| `Content-Length` 重新计算 | 仅当 body 被缓冲过（≤ `max_body_bytes`）|

**没有**对 `X-Real-IP` / `X-Forwarded-*` / `Authorization` / `x-api-key` / `anthropic-*` 等做任何修改。注意一个 Go 标准库的坑：`httputil.ReverseProxy` 在 Rewrite 模式下会**主动删除**客户端发来的 `X-Forwarded-*`（出于防伪），代理在 `Rewrite` 函数里显式把它们从 `pr.In` 复制回 `pr.Out` 撤销了这个动作。所以无论是否调用 `pr.SetXForwarded()`，前置网关注入的真实值都能完整透传。

### 配套的 nginx 配置（关键参数）

```nginx
upstream affinity_proxy {
    server 127.0.0.1:8787;
    keepalive 64;
}

server {
    listen 443 ssl http2;
    server_name your-domain.com;
    # ... ssl 证书 ...

    location /v1/ {
        proxy_pass http://affinity_proxy;

        # ===== 客户端 IP 注入（这三行决定 new-api 能否拿到真实 IP）=====
        proxy_set_header Host              $host;
        proxy_set_header X-Real-IP         $remote_addr;
        proxy_set_header X-Forwarded-For   $proxy_add_x_forwarded_for;
        proxy_set_header X-Forwarded-Proto $scheme;

        # ===== SSE 流式响应（Claude API 是 SSE）=====
        proxy_buffering         off;
        proxy_http_version      1.1;
        proxy_set_header        Connection "";

        # ===== 关掉请求体缓冲，否则代理要等 nginx 把整个 body 写完才能开始处理 =====
        proxy_request_buffering off;

        # ===== 长会话超时（思考 + 工具调用循环可能 1-5 分钟）=====
        proxy_connect_timeout 30s;
        proxy_send_timeout    3600s;
        proxy_read_timeout    3600s;
    }
}
```

`proxy_request_buffering off` 与 `proxy_buffering off` 是必须的——前者让代理能尽早开始处理请求，后者保证 SSE 流式响应不被 nginx 攒包。

## 日志样例

```json
{"time":"2026-04-29T14:30:00+08:00","level":"INFO","msg":"proxy",
 "req_id":"01HW...","method":"POST","path":"/v1/messages",
 "model":"claude-sonnet-4-6","body_bytes":12480,
 "tier":"strict","triggers":["thinking","tool"],"affinity_key":"4f3a...",
 "duration_ms":523,"status":200}
```

`tier` 取值：`strict` / `loose` / `""`（未命中）。未命中时 `triggers=[]`、`affinity_key=""`，方便统计触发率与档位分布；`skip_reason` 字段标记跳过原因。

## 日志文件与轮转

默认行为：日志只写 stdout（与历史版本一致），无任何文件落地、无依赖。

通过 `log.file` 启用文件输出后，会按以下规则轮转，无需 logrotate / cron 等外部组件：

- **大小轮转**：单个文件达到 `log.max_size_mb`（默认 100 MB）立即切到新文件
- **按天轮转**：`log.daily_rotate=true`（默认）时，每天本地 0 点强制切一次
- **保留窗口**：超过 `log.max_age_days`（默认 14）天的历史文件自动删除
- **可选压缩**：`log.compress=true` 时历史文件 gzip 压缩
- **双写**：`log.also_stdout=true` 时同时写一份到 stdout（便于 docker logs 查看）

文件命名形如 `proxy.log`（当前）、`proxy-2026-04-29T00-00-00.000.log`（轮转后历史）。

最小化启用（YAML）：

```yaml
log:
  file: "./logs/proxy.log"
  max_size_mb: 100
  max_age_days: 14
  daily_rotate: true
```

或用环境变量临时启用（仅启用文件输出，其余字段走默认 100 MB / 14 天 / 每天轮转）：

```bash
LOG_FILE=/var/log/claude-affinity-proxy/proxy.log ./claude-affinity-proxy
```

## 构建与部署

### 本地编译

```bash
go build -ldflags="-s -w" -o claude-affinity-proxy
./claude-affinity-proxy
```

二进制约 7 MiB，无需任何额外文件即可运行（配置文件可选）。

### Docker / Docker Compose

仓库自带 [`Dockerfile`](Dockerfile)（多阶段构建，运行镜像基于 `alpine:3.20`，约 15 MiB）与 [`docker-compose.yml`](docker-compose.yml)。

最简启动：

```bash
cp config.example.yaml config.yaml
# 改一下 upstream 指向你的 new-api / one-api
mkdir -p logs

docker compose up -d --build
docker compose logs -f
```

Compose 已经做好的事：

- 把宿主 `./config.yaml` 只读挂载到容器内 `/app/config.yaml`
- 把宿主 `./logs` 挂载到容器内 `/app/logs`，配合 `LOG_FILE=/app/logs/proxy.log` 把日志落到宿主磁盘
- 设置 `LOG_LEVEL=info`、容器时区为 `Asia/Shanghai`，可按需在 `environment:` 里改
- `restart: unless-stopped` + `stop_grace_period: 30s`，匹配 `shutdown_grace_s = 0`（无限等待）的语义；如果你愿意把 `shutdown_grace_s` 设成正数，把这里也调一致即可
- `logging.driver=json-file` 限制 `docker logs` 自身大小，避免 docker 自带日志在长时间运行后撑爆磁盘

升级与重启：

```bash
git pull
docker compose up -d --build
```

k8s 部署时记得调大 `terminationGracePeriodSeconds` 以匹配 `shutdown_grace_s` 行为。

## 不做的事

- 不维护任何会话状态，不依赖外部存储
- 不解密、不修改 body —— 哪怕注入 header，转发的 body 字节也保持原样
- 不做鉴权、不做限流（由上游负责）
- **不做请求大小硬限制** —— 超过 `max_body_bytes` 的请求不会被 413 拒绝，只会跳过亲和判断、原样流式转发到上游。是否真正拒绝大请求由上游决定
- 不主动注入 `X-Real-IP` / `X-Forwarded-*`（由前置网关负责，代理只透传）
- 不做请求重试（流式响应重试不可靠，交给客户端 SDK）
