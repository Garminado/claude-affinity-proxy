# syntax=docker/dockerfile:1.7

# ========================================
# 构建阶段：使用与 go.mod 一致的 Go 工具链
# ========================================
FROM golang:1.26.1-alpine AS builder

WORKDIR /src

# 先拷贝依赖描述文件，利用 docker layer 缓存：源码改动不会击穿依赖下载层
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download

# 拷贝其余源码并静态构建
COPY . .

# CGO_ENABLED=0 + -trimpath + -ldflags="-s -w" → 生成完全静态、最小化的二进制
# 可直接放进 alpine / scratch 运行
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=linux go build \
        -trimpath \
        -ldflags="-s -w" \
        -o /out/claude-affinity-proxy .

# ========================================
# 运行阶段：alpine 体积小且自带 shell / wget / nc，便于线上排查
# ========================================
FROM alpine:3.20

# ca-certificates → HTTPS 上游必需；tzdata → 让按本地时区的日轮转使用正确时区
RUN apk add --no-cache ca-certificates tzdata \
    && addgroup -S app \
    && adduser -S -G app -h /app app \
    && mkdir -p /app/logs \
    && chown -R app:app /app

WORKDIR /app

COPY --from=builder /out/claude-affinity-proxy /app/claude-affinity-proxy

USER app

# CONFIG_PATH 默认指向 /app/config.yaml；通过 docker-compose.yml 挂载即可生效
# TZ 默认上海，按需在 compose 里覆盖
ENV CONFIG_PATH=/app/config.yaml \
    TZ=Asia/Shanghai

EXPOSE 8787

ENTRYPOINT ["/app/claude-affinity-proxy"]
