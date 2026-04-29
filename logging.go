package main

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gopkg.in/natefinch/lumberjack.v2"
)

// newLogger 按指定级别构造一个 JSON 格式的 slog logger。
//
// 行为分两档：
//   - lc.File == ""           → 仅写 stdout（与历史版本完全一致）
//   - lc.File != ""           → 写入文件，按 lc.MaxSizeMB 大小轮转，
//     保留最近 lc.MaxAgeDays 天 / 最多 lc.MaxBackups 个历史；
//     若 lc.DailyRotate=true 还会额外在每日 0 点强制 Rotate 一次，
//     用来实现"按天存储"。
//   - 当 lc.File != "" 且 lc.AlsoStdout=true 时双写到 stdout，方便容器
//     场景下既能 docker logs 看实时，又能落盘做长期保留。
//
// 返回的 io.Closer 在 lc.File 非空时为底层 lumberjack.Logger，
// 调用方应在进程退出前 Close() 一次以确保最后一段写入安全 flush；
// 文件未启用时返回 nil。
func newLogger(level string, lc LogConfig) (*slog.Logger, io.Closer, error) {
	var l slog.Level
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "debug":
		l = slog.LevelDebug
	case "warn", "warning":
		l = slog.LevelWarn
	case "error":
		l = slog.LevelError
	default:
		l = slog.LevelInfo
	}

	var (
		writers []io.Writer
		closer  io.Closer
	)

	if lc.File != "" {
		// 自动建好日志目录，避免容器里挂载点路径不存在导致启动失败。
		if dir := filepath.Dir(lc.File); dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return nil, nil, fmt.Errorf("mkdir log dir %q: %w", dir, err)
			}
		}

		lj := &lumberjack.Logger{
			Filename:   lc.File,
			MaxSize:    lc.MaxSizeMB,  // 单文件大小上限（MB）
			MaxAge:     lc.MaxAgeDays, // 历史文件保留天数
			MaxBackups: lc.MaxBackups, // 历史文件最多保留个数
			LocalTime:  lc.LocalTime,
			Compress:   lc.Compress,
		}
		writers = append(writers, lj)
		closer = lj

		if lc.DailyRotate {
			startDailyRotator(lj, lc.LocalTime)
		}
	}

	if lc.File == "" || lc.AlsoStdout {
		writers = append(writers, os.Stdout)
	}

	var w io.Writer
	switch len(writers) {
	case 0:
		// 理论上不会进这里（前面两个分支至少一个会成立），保险兜底。
		w = os.Stdout
	case 1:
		w = writers[0]
	default:
		w = io.MultiWriter(writers...)
	}

	h := slog.NewJSONHandler(w, &slog.HandlerOptions{Level: l})
	return slog.New(h), closer, nil
}

// startDailyRotator 起一个后台 goroutine，每天 0 点（按 useLocal 决定时区）
// 调用一次 lj.Rotate() 强制切日。这样即便流量稀少、单文件远未达到 MaxSize，
// 也能保证日志文件名按天划分，配合 MaxAge 实现"近 N 天"的清理语义。
//
// 这个 goroutine 没有显式停止机制：它只在进程退出时随 runtime 一起结束。
// 代理本身长驻进程、生命周期 = 进程生命周期，无需可中断设计。
func startDailyRotator(lj *lumberjack.Logger, useLocal bool) {
	go func() {
		for {
			now := time.Now()
			if !useLocal {
				now = now.UTC()
			}
			loc := now.Location()
			next := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc).Add(24 * time.Hour)
			// 多睡 1 秒，避免恰好卡在 0:00:00 的边界上。
			time.Sleep(time.Until(next) + time.Second)

			// Rotate 失败一般是磁盘 IO 异常，无法在这里报告（尚无 logger 引用），
			// 静默忽略，等下个周期再试；下一次写日志失败时 slog 会暴露。
			_ = lj.Rotate()
		}
	}()
}

// newRequestID 生成一个 16 位 hex 的随机请求 ID，开销低、足以做日志关联。
func newRequestID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}
