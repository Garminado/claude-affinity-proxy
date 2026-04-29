package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"os"
	"os/signal"
	"runtime/debug"
	"strconv"
	"syscall"
	"time"
)

// MessagesPath 是唯一会走亲和键处理的路径，其它路径全部透传。
const MessagesPath = "/v1/messages"

func main() {
	var configPath string
	flag.StringVar(&configPath, "config", "", "config.yaml 路径（默认取 $CONFIG_PATH 或 ./config.yaml）")
	flag.Parse()

	cfg, err := LoadConfig(configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "config: %v\n", err)
		os.Exit(2)
	}

	logger, logCloser, err := newLogger(cfg.LogLevel, cfg.Log)
	if err != nil {
		fmt.Fprintf(os.Stderr, "logger: %v\n", err)
		os.Exit(2)
	}
	if logCloser != nil {
		defer logCloser.Close()
	}
	slog.SetDefault(logger)

	srv, err := buildServer(cfg, logger)
	if err != nil {
		logger.Error("build server", "err", err)
		os.Exit(1)
	}

	logger.Info("starting",
		"listen", cfg.Listen,
		"upstream", cfg.Upstream,
		"header", cfg.HeaderName,
		"log_file", cfg.Log.File,
	)

	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("server stopped", "err", err)
			os.Exit(1)
		}
	}()

	// 优雅关闭：监听 SIGINT / SIGTERM。
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	<-stop

	logger.Info("shutting down", "grace_s", cfg.Proxy.ShutdownGraceS)

	// ShutdownGraceS == 0 表示"无限等待进行中的请求自然结束"，由上游决定一切；
	// 设置为正数则在该秒数后强制关闭仍未结束的连接。
	shutdownCtx := context.Background()
	if cfg.Proxy.ShutdownGraceS > 0 {
		var cancel context.CancelFunc
		shutdownCtx, cancel = context.WithTimeout(shutdownCtx, time.Duration(cfg.Proxy.ShutdownGraceS)*time.Second)
		defer cancel()
	}
	_ = srv.Shutdown(shutdownCtx)
}

func buildServer(cfg *Config, logger *slog.Logger) (*http.Server, error) {
	dialer := &net.Dialer{
		Timeout:   time.Duration(cfg.Proxy.DialTimeoutS) * time.Second, // 0 表示走系统 TCP 默认
		KeepAlive: 30 * time.Second,
	}
	transport := &http.Transport{
		Proxy:               http.ProxyFromEnvironment,
		DialContext:         dialer.DialContext,
		ForceAttemptHTTP2:   true,
		MaxIdleConns:        1024,
		MaxIdleConnsPerHost: 256,
		IdleConnTimeout:     90 * time.Second, // 仅作连接池维护，不影响进行中的请求
		TLSHandshakeTimeout: time.Duration(cfg.Proxy.TLSHandshakeTimeoutS) * time.Second,
		// 必须保持为 0：上游响应头与响应体永远不超时。
		// 一旦请求开始转发，是否结束、何时结束完全由上游决定。
		ResponseHeaderTimeout: 0,
		ExpectContinueTimeout: 1 * time.Second,
	}

	rp := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(cfg.UpstreamURL())
			pr.Out.Host = cfg.UpstreamURL().Host

			// 关键的"透明代理"修正：
			//
			// httputil.ReverseProxy 在 Rewrite 模式下会主动删除客户端发来的
			// Forwarded / X-Forwarded-For / X-Forwarded-Host / X-Forwarded-Proto
			// （出于防伪考虑，见 net/http/httputil/reverseproxy.go 源码注释
			// "Strip client-provided forwarding headers"）。
			//
			// 本代理设计上部署在前置网关（nginx / Traefik 等）后面，那些 header
			// 是网关注入的真实客户端信息，必须原样透传到上游 new-api，否则上游
			// 拿不到真实客户端 IP。我们故意不调用 pr.SetXForwarded()——它会用
			// 代理自己看到的 RemoteAddr / Host / scheme 覆盖掉网关的真实值，
			// 典型 bug 是把网关注入的 X-Forwarded-Proto: https 覆盖成 http。
			//
			// 解法：把这些 header 从 pr.In 显式复制回 pr.Out，相当于"撤销"标准
			// 库的删除动作，回到"客户端发什么就透传什么"的语义。X-Real-IP 不在
			// 删除清单里，由 ReverseProxy 默认透传，无需特殊处理。
			for _, h := range []string{"Forwarded", "X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto"} {
				if v := pr.In.Header.Values(h); len(v) > 0 {
					pr.Out.Header[h] = v
				}
			}
		},
		Transport:     transport,
		FlushInterval: time.Duration(cfg.Proxy.FlushIntervalMs) * time.Millisecond,
		ErrorLog:      slog.NewLogLogger(logger.Handler(), slog.LevelWarn),
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			logger.Warn("upstream error",
				"req_id", reqIDFromCtx(r.Context()),
				"path", r.URL.Path,
				"err", err.Error(),
			)
			w.WriteHeader(http.StatusBadGateway)
		},
	}

	mux := http.NewServeMux()
	mux.Handle("/", proxyHandler(cfg, logger, rp))

	// 所有 server 端超时默认 0（不限制）。代理永远不会主动中断进行中的请求，
	// 中断完全由上游或客户端决定。
	return &http.Server{
		Addr:              cfg.Listen,
		Handler:           mux,
		ReadHeaderTimeout: time.Duration(cfg.Proxy.ReadHeaderTimeoutS) * time.Second,
		ReadTimeout:       time.Duration(cfg.Proxy.ReadTimeoutS) * time.Second,
		WriteTimeout:      time.Duration(cfg.Proxy.WriteTimeoutS) * time.Second,
		IdleTimeout:       time.Duration(cfg.Proxy.IdleTimeoutS) * time.Second,
	}, nil
}

type ctxKey int

const ctxKeyReqID ctxKey = 1

func reqIDFromCtx(ctx context.Context) string {
	if v, ok := ctx.Value(ctxKeyReqID).(string); ok {
		return v
	}
	return ""
}

// proxyHandler 仅对 POST /v1/messages 做亲和处理，其余请求一律透传。
func proxyHandler(cfg *Config, logger *slog.Logger, rp *httputil.ReverseProxy) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqID := newRequestID()
		ctx := context.WithValue(r.Context(), ctxKeyReqID, reqID)
		r = r.WithContext(ctx)
		w.Header().Set("X-Proxy-Request-ID", reqID)

		start := time.Now()
		sw := &statusWriter{ResponseWriter: w, status: 200}

		// 显式 panic 恢复：net/http 自身的 (*conn).serve 已经能兜住进程不崩，
		// 这里加这一层是为了：
		//   1. 让 panic 走 slog（带 req_id + 完整栈），便于和 access log 关联；
		//   2. 在响应头尚未写出时返回 500，而不是直接断连让客户端看到 EOF；
		//   3. 给 Inspect / gjson / ReverseProxy 等所有调用点加第二道防线。
		// http.ErrAbortHandler 是 net/http 约定的"客户端断开"信号，按惯例继续抛出，
		// 让标准库正常关闭连接而不当成异常。
		defer func() {
			rec := recover()
			if rec == nil {
				return
			}
			if rec == http.ErrAbortHandler {
				panic(rec)
			}
			logger.Error("panic recovered",
				"req_id", reqID,
				"method", r.Method,
				"path", r.URL.Path,
				"panic", fmt.Sprint(rec),
				"stack", string(debug.Stack()),
				"duration_ms", time.Since(start).Milliseconds(),
			)
			if !sw.wroteHeader {
				// WriteHeader 本身也可能 panic（例如连接已被对端 RST），
				// 用一层 recover 保护一下，避免 defer 里二次 panic 把进程留下脏状态。
				func() {
					defer func() { _ = recover() }()
					http.Error(sw, "internal server error", http.StatusInternalServerError)
				}()
			}
		}()

		isMessages := r.Method == http.MethodPost && r.URL.Path == MessagesPath
		var (
			model    string
			tier     AffinityTier
			triggers []string
			key      string
			reason   string
			bodyLen  int
		)

		if isMessages {
			limit := cfg.Proxy.MaxBodyBytes

			// max_body_bytes 的语义是"hash 计算的最大体积"，不是请求大小硬上限。
			// 代理本身不做限流——是否接受大请求由上游决定。本路径有三种分支：
			//
			//   1. Content-Length 已知 ≤ limit：缓冲 → 算 hash → 注入 header → 转发
			//   2. Content-Length 已知 > limit：跳过 hash，原始 r.Body 流式透传
			//      （ReverseProxy 内部 ~32 KB buffer 拷贝，零额外内存）
			//   3. Content-Length 缺失/撒谎且实际 > limit：用 io.MultiReader 把
			//      "已缓冲前缀 + 剩余流"拼起来透传，跳过 hash，强制 chunked 转发
			//      （内存代价：每个这种请求会占 limit+1 字节直到前缀被读完）
			//
			// 三种情况都不会 413 拒绝——这是"代理永不主动中断/拒绝请求"的体现。
			if cl := r.ContentLength; cl > 0 && cl > limit {
				bodyLen = int(cl)
				reason = "body_too_large_for_inspect"
				logger.Info("body exceeds inspect limit, streaming through",
					"req_id", reqID,
					"limit", limit,
					"content_length", cl,
				)
			} else {
				// 用 bytes.Buffer + Grow 替代 io.ReadAll，按 Content-Length 一次
				// 精确分配，避免 io.ReadAll 内部 append 倍增带来的 ~2x 峰值放大。
				var buf bytes.Buffer
				if cl := r.ContentLength; cl > 0 {
					buf.Grow(int(cl))
				}
				// LimitReader 的 limit+1 用来区分"恰好等于 limit"和"实际超过 limit"。
				n, err := io.Copy(&buf, io.LimitReader(r.Body, limit+1))
				if err != nil {
					_ = r.Body.Close()
					logger.Warn("read body", "req_id", reqID, "err", err.Error())
					http.Error(w, "read body", http.StatusBadRequest)
					return
				}
				if n > limit {
					// Content-Length 缺失（chunked）或撒谎且实际超过 limit：
					// 用 MultiReader 把已缓冲前缀和未读完的 r.Body 拼起来，跳过
					// 亲和判断、走 chunked 透传给上游。前缀占 limit+1 字节内存，
					// 待 ReverseProxy 读完该部分后由 GC 回收。
					bodyLen = int(n) // 至少这么多；总长度未知
					reason = "body_too_large_for_inspect"
					logger.Info("body exceeds inspect limit (chunked or lying content-length), streaming through",
						"req_id", reqID,
						"limit", limit,
						"buffered", n,
						"content_length", r.ContentLength,
					)
					origBody := r.Body
					// Reader 是 MultiReader（buf 在前，剩余流在后），Closer 委托
					// 给原 r.Body —— 不能用 io.NopCloser，否则 net/http 在 handler
					// 返回后没法关闭真实底层连接，会泄漏。
					r.Body = struct {
						io.Reader
						io.Closer
					}{
						Reader: io.MultiReader(&buf, origBody),
						Closer: origBody,
					}
					// 总长度不可信：让 net/http Transport 用 chunked 编码转发。
					r.ContentLength = -1
					r.Header.Del("Content-Length")
				} else {
					_ = r.Body.Close()
					body := buf.Bytes()
					bodyLen = len(body)

					res := Inspect(body, cfg.Trigger)
					model = res.Model
					tier = res.Tier
					triggers = res.Triggers
					key = res.AffinityKey
					reason = res.Reason

					if key != "" {
						r.Header.Set(cfg.HeaderName, key)
					}

					r.Body = io.NopCloser(bytes.NewReader(body))
					r.ContentLength = int64(len(body))
					r.Header.Set("Content-Length", strconv.Itoa(len(body)))
				}
			}
		}

		rp.ServeHTTP(sw, r)

		if isMessages {
			attrs := []any{
				"req_id", reqID,
				"method", r.Method,
				"path", r.URL.Path,
				"model", model,
				"body_bytes", bodyLen,
				"tier", string(tier),
				"triggers", triggers,
				"affinity_key", key,
				"duration_ms", time.Since(start).Milliseconds(),
				"status", sw.status,
			}
			if reason != "" {
				attrs = append(attrs, "skip_reason", reason)
			}
			logger.Info("proxy", attrs...)
		} else if logger.Enabled(r.Context(), slog.LevelDebug) {
			logger.Debug("proxy",
				"req_id", reqID,
				"method", r.Method,
				"path", r.URL.Path,
				"duration_ms", time.Since(start).Milliseconds(),
				"status", sw.status,
			)
		}
	})
}

// statusWriter 在记录响应状态码的同时，保留 SSE 流式响应所需的 http.Flusher
// 等能力（通过在外层提供 Flush 方法 + Unwrap 让标准库能找到原始 ResponseWriter）。
type statusWriter struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
}

func (s *statusWriter) WriteHeader(code int) {
	if !s.wroteHeader {
		s.status = code
		s.wroteHeader = true
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusWriter) Write(p []byte) (int, error) {
	if !s.wroteHeader {
		s.wroteHeader = true
	}
	return s.ResponseWriter.Write(p)
}

func (s *statusWriter) Flush() {
	if f, ok := s.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (s *statusWriter) Unwrap() http.ResponseWriter { return s.ResponseWriter }
