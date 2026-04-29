package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"testing"
)

// newTestProxy 构造一个最小可用的 proxyHandler，配合传入的 RoundTripper
// 模拟"上游"。日志写入 io.Discard，避免污染测试输出。
func newTestProxy(t *testing.T, rt http.RoundTripper, maxBody int64) http.Handler {
	t.Helper()
	cfg := &Config{
		HeaderName: "X-Affinity-Key",
		Trigger:    TriggerConfig{OnThinking: true, OnTool: true, OnCache: true},
		Proxy:      ProxyConfig{MaxBodyBytes: maxBody, FlushIntervalMs: -1},
	}
	upstream, _ := url.Parse("http://upstream.invalid")
	cfg.upstreamURL = upstream

	logger := slog.New(slog.NewJSONHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelDebug}))

	rp := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(cfg.UpstreamURL())
			pr.Out.Host = cfg.UpstreamURL().Host
			// 与 main.go::buildServer 保持一致：撤销 ReverseProxy 自动删除
			// X-Forwarded-* 的行为，让前置网关注入的真实客户端信息原样透传。
			for _, h := range []string{"Forwarded", "X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto"} {
				if v := pr.In.Header.Values(h); len(v) > 0 {
					pr.Out.Header[h] = v
				}
			}
		},
		Transport: rt,
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
			w.WriteHeader(http.StatusBadGateway)
		},
	}
	return proxyHandler(cfg, logger, rp)
}

// rtFunc 把函数适配成 http.RoundTripper，便于在测试里精准控制上游行为。
type rtFunc func(*http.Request) (*http.Response, error)

func (f rtFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// TestProxyForwardsBodyAndInjectsAffinityKey 验证：
//  1. body 字节级原样转发到上游
//  2. strict 触发的请求被注入正确的 X-Affinity-Key
//  3. 响应头 X-Proxy-Request-ID 一定存在
func TestProxyForwardsBodyAndInjectsAffinityKey(t *testing.T) {
	body := []byte(turn1) // turn1 来自 affinity_test.go：strict 触发的典型样本
	wantKey := Inspect(body, allOn).AffinityKey
	if wantKey == "" {
		t.Fatal("turn1 should produce a non-empty key")
	}

	var (
		gotBody   []byte
		gotHeader string
	)
	rt := rtFunc(func(r *http.Request) (*http.Response, error) {
		b, _ := io.ReadAll(r.Body)
		gotBody = b
		gotHeader = r.Header.Get("X-Affinity-Key")
		return &http.Response{
			StatusCode: 200,
			Body:       io.NopCloser(strings.NewReader("ok")),
			Header:     http.Header{},
		}, nil
	})

	h := newTestProxy(t, rt, 32*1024*1024)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")

	h.ServeHTTP(rec, req)

	if rec.Code != 200 {
		t.Fatalf("status: want 200 got %d", rec.Code)
	}
	if !bytes.Equal(gotBody, body) {
		t.Fatalf("upstream body mismatch:\n want %d bytes\n got  %d bytes", len(body), len(gotBody))
	}
	if gotHeader != wantKey {
		t.Fatalf("X-Affinity-Key: want %q got %q", wantKey, gotHeader)
	}
	if rec.Header().Get("X-Proxy-Request-ID") == "" {
		t.Fatal("X-Proxy-Request-ID should be set on response")
	}
	// 确认 hash 是 SHA256 的 hex 形式（64 字符），即配置项 header_name 写法正确
	raw, err := hex.DecodeString(gotHeader)
	if err != nil || len(raw) != sha256.Size {
		t.Fatalf("X-Affinity-Key should be 64-char hex sha256, got %q", gotHeader)
	}
}

// TestProxyStreamsThroughWhenContentLengthExceedsLimit 验证：当客户端声明的
// Content-Length 超过 max_body_bytes 时，代理不应该 413 拒绝，而是跳过亲和
// 判断、把原始 body 字节级流式转发到上游。
//
// 这是"代理永不主动中断/拒绝请求"原则的体现：max_body_bytes 的语义是
// "hash 计算的最大体积"，超过此值的请求仍能被处理，只是失去会话亲和能力。
func TestProxyStreamsThroughWhenContentLengthExceedsLimit(t *testing.T) {
	const limit = 1024

	bigBody := bytes.Repeat([]byte("x"), limit*4) // 4 KB，远超 1 KB limit

	var (
		gotBody   []byte
		gotHeader string
		called    bool
	)
	rt := rtFunc(func(r *http.Request) (*http.Response, error) {
		called = true
		b, _ := io.ReadAll(r.Body)
		gotBody = b
		gotHeader = r.Header.Get("X-Affinity-Key")
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("ok"))}, nil
	})

	h := newTestProxy(t, rt, limit)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(bigBody))
	req.ContentLength = int64(len(bigBody))

	h.ServeHTTP(rec, req)

	if !called {
		t.Fatal("upstream MUST be called for oversize body (no 413 rejection)")
	}
	if rec.Code != 200 {
		t.Fatalf("status: want 200 (proxied through), got %d", rec.Code)
	}
	if !bytes.Equal(gotBody, bigBody) {
		t.Fatalf("upstream body mismatch: want %d bytes got %d bytes", len(bigBody), len(gotBody))
	}
	if gotHeader != "" {
		t.Fatalf("X-Affinity-Key MUST NOT be injected when body exceeds inspect limit, got %q", gotHeader)
	}
}

// TestProxyStreamsThroughChunkedOversize 验证：Content-Length 缺失（chunked）
// 且实际超 limit 时，代理也不应该 413，而是用 io.MultiReader 把已缓冲的前缀
// 与剩余流拼起来透传到上游。这是"代理永不主动拒绝请求"原则的彻底落地。
func TestProxyStreamsThroughChunkedOversize(t *testing.T) {
	const limit = 64

	// 构造一个明显超 limit 的 body，并故意不设 Content-Length 让代理走
	// MultiReader 拼接路径。
	bigBody := bytes.Repeat([]byte("y"), limit*4)

	var (
		gotBody   []byte
		gotHeader string
		called    bool
	)
	rt := rtFunc(func(r *http.Request) (*http.Response, error) {
		called = true
		b, _ := io.ReadAll(r.Body)
		gotBody = b
		gotHeader = r.Header.Get("X-Affinity-Key")
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("ok"))}, nil
	})

	h := newTestProxy(t, rt, limit)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(bigBody))
	req.ContentLength = -1 // 模拟 chunked / Content-Length 缺失

	h.ServeHTTP(rec, req)

	if !called {
		t.Fatal("upstream MUST be called for chunked oversize body (no 413 rejection)")
	}
	if rec.Code != 200 {
		t.Fatalf("status: want 200 (proxied through), got %d", rec.Code)
	}
	if !bytes.Equal(gotBody, bigBody) {
		t.Fatalf("upstream body MUST receive the full original body via MultiReader splicing:\n want %d bytes got %d bytes",
			len(bigBody), len(gotBody))
	}
	if gotHeader != "" {
		t.Fatalf("X-Affinity-Key MUST NOT be injected when body exceeds inspect limit, got %q", gotHeader)
	}
}

// TestProxyDoesNotInjectXForwardedHeaders 验证：代理不主动添加任何
// X-Forwarded-* / X-Real-IP header，让上游网关（nginx 等）注入的真实客户端
// 信息能原样透传，避免代理把 X-Forwarded-Proto: https 覆盖成 http 之类的 bug。
//
// 用户希望的行为："只加 X-Affinity-Key（命中亲和性时），其余 header 原样透传"。
func TestProxyDoesNotInjectXForwardedHeaders(t *testing.T) {
	captured := http.Header{}
	rt := rtFunc(func(r *http.Request) (*http.Response, error) {
		captured = r.Header.Clone()
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(""))}, nil
	})

	h := newTestProxy(t, rt, 1024*1024)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader([]byte(turn1)))
	// 模拟 nginx 已经设置好的真实客户端信息。
	req.Header.Set("X-Real-IP", "1.2.3.4")
	req.Header.Set("X-Forwarded-For", "1.2.3.4")
	req.Header.Set("X-Forwarded-Host", "api.example.com")
	req.Header.Set("X-Forwarded-Proto", "https")
	req.Header.Set("Authorization", "Bearer secret")
	req.Header.Set("Anthropic-Version", "2023-06-01")

	h.ServeHTTP(rec, req)

	// nginx 设置的 X-Forwarded-* 必须保持原值，不能被代理覆盖。
	checks := map[string]string{
		"X-Real-IP":         "1.2.3.4",
		"X-Forwarded-For":   "1.2.3.4",
		"X-Forwarded-Host":  "api.example.com",
		"X-Forwarded-Proto": "https",
		"Authorization":     "Bearer secret",
		"Anthropic-Version": "2023-06-01",
	}
	for k, want := range checks {
		if got := captured.Get(k); got != want {
			t.Errorf("%s: want %q got %q (proxy must not modify pass-through headers)", k, want, got)
		}
	}
	// X-Affinity-Key 应该被注入（turn1 是 strict 触发）。
	if captured.Get("X-Affinity-Key") == "" {
		t.Error("X-Affinity-Key should still be injected for hit requests")
	}
}

// TestProxyRecoversPanic 验证：上游 RoundTripper panic 被 handler 的
// defer recover 捕获，返回 500，而不是让 connection 被裸断。
//
// 这是"必须 recover panic"承诺的核心回归：未来即使 Inspect / gjson /
// ReverseProxy 内任意一处出现 panic，进程都不应该把这个错误暴露成连接重置。
func TestProxyRecoversPanic(t *testing.T) {
	rt := rtFunc(func(*http.Request) (*http.Response, error) {
		panic("simulated upstream panic")
	})

	h := newTestProxy(t, rt, 1024*1024)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader([]byte(turn1)))

	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("panic should be recovered by proxyHandler, got: %v", r)
		}
	}()

	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status: want 500 got %d", rec.Code)
	}
}

// TestProxyDoesNotSwallowAbortHandler 验证：http.ErrAbortHandler 是 net/http
// 约定的"客户端断开"信号，代理必须继续向上抛出，让标准库正常处理（关闭连接，
// 不打错误日志）。这个不变量被吞掉会让客户端断开行为退化成 500 响应。
func TestProxyDoesNotSwallowAbortHandler(t *testing.T) {
	rt := rtFunc(func(*http.Request) (*http.Response, error) {
		panic(http.ErrAbortHandler)
	})

	h := newTestProxy(t, rt, 1024*1024)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader([]byte(turn1)))

	defer func() {
		r := recover()
		if r != http.ErrAbortHandler {
			t.Fatalf("ErrAbortHandler must be re-panicked, got: %v", r)
		}
	}()

	h.ServeHTTP(rec, req)
	t.Fatal("ServeHTTP should have re-panicked ErrAbortHandler")
}

// TestProxyPassThroughNonMessages 验证：非 /v1/messages 请求不读 body、
// 不计算 hash、不注入 header，但仍然走代理转发。
func TestProxyPassThroughNonMessages(t *testing.T) {
	var sawHeader string
	var sawBody []byte
	rt := rtFunc(func(r *http.Request) (*http.Response, error) {
		sawHeader = r.Header.Get("X-Affinity-Key")
		sawBody, _ = io.ReadAll(r.Body)
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("pong"))}, nil
	})

	h := newTestProxy(t, rt, 1024)

	rec := httptest.NewRecorder()
	body := []byte(`{"this":"is huge but not /v1/messages"}`)
	req := httptest.NewRequest(http.MethodPost, "/v1/models", bytes.NewReader(body))

	h.ServeHTTP(rec, req)

	if rec.Code != 200 {
		t.Fatalf("status: want 200 got %d", rec.Code)
	}
	if sawHeader != "" {
		t.Fatalf("non-/v1/messages should not get affinity header, got %q", sawHeader)
	}
	if !bytes.Equal(sawBody, body) {
		t.Fatalf("non-/v1/messages body should pass through unchanged")
	}
}
