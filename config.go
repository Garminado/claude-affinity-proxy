package main

import (
	"fmt"
	"net/url"
	"os"
	"strings"

	"gopkg.in/yaml.v3"
)

// TriggerConfig 控制各类亲和性触发条件的开关。任一关闭后，该类特征即使
// 出现也不会触发亲和键计算。
type TriggerConfig struct {
	OnThinking bool `yaml:"on_thinking"`
	OnTool     bool `yaml:"on_tool"`
	OnCache    bool `yaml:"on_cache"`
}

// LogConfig 控制日志输出与轮转。默认行为保持向后兼容：
//
//	File 为空 → 仅写入 stdout（与历史版本一致），其它字段被忽略。
//	File 非空 → 写入指定文件，按 MaxSizeMB 大小 + 每日 0 点轮转，
//	            历史文件保留 MaxAgeDays 天后自动清理。
//
// 同时设置 AlsoStdout=true 时，会双写到 stdout（适合容器场景，
// 既能让 docker logs 看到，又能把完整日志落盘做长期保留）。
type LogConfig struct {
	// File 为日志文件绝对/相对路径。空字符串 = 不写文件，仅 stdout。
	File string `yaml:"file"`

	// MaxSizeMB 是单个日志文件的体积上限（MB），达到后会自动轮转。
	// 默认 100。
	MaxSizeMB int `yaml:"max_size_mb"`

	// MaxAgeDays 是历史日志的保留天数。超过此天数的轮转文件会被自动
	// 删除。默认 14。设为 0 表示不按天数清理（仅受 MaxBackups 控制）。
	MaxAgeDays int `yaml:"max_age_days"`

	// MaxBackups 是历史日志最多保留的文件数。0 = 不限制（仅受
	// MaxAgeDays 控制），与 MaxAgeDays 取并集：满足任一条件即删除。
	MaxBackups int `yaml:"max_backups"`

	// Compress 控制历史日志是否 gzip 压缩。默认 false（更便于
	// grep/tail 直接查看）。
	Compress bool `yaml:"compress"`

	// LocalTime 控制轮转文件名中的时间戳与当日轮转时机使用本地时区
	// 还是 UTC。默认 true（本地时区）。
	LocalTime bool `yaml:"local_time"`

	// DailyRotate 开启后，会有一个后台 goroutine 在每天本地 0 点
	// 触发一次 Rotate()，配合 MaxAgeDays 实现"按天存储"。默认 true。
	DailyRotate bool `yaml:"daily_rotate"`

	// AlsoStdout 控制是否同时写一份到 stdout。仅在 File 非空时有意义。
	// 默认 false。
	AlsoStdout bool `yaml:"also_stdout"`
}

// ProxyConfig 是反向代理的运行参数。
type ProxyConfig struct {
	FlushIntervalMs int `yaml:"flush_interval_ms"`

	// 以下所有超时默认 0，即"永不主动中断进行中的请求"。代理只会在上游
	// 自己关闭连接或返回错误时才停止转发。
	ReadHeaderTimeoutS   int `yaml:"read_header_timeout_s"`
	ReadTimeoutS         int `yaml:"read_timeout_s"`
	WriteTimeoutS        int `yaml:"write_timeout_s"`
	IdleTimeoutS         int `yaml:"idle_timeout_s"`
	DialTimeoutS         int `yaml:"dial_timeout_s"`
	TLSHandshakeTimeoutS int `yaml:"tls_handshake_timeout_s"`

	// ShutdownGraceS 控制收到 SIGINT/SIGTERM 后等待进行中请求结束的秒数。
	// 0 = 无限等待（仅由上游决定何时结束）；任意正数则在该秒数后强制关闭。
	ShutdownGraceS int `yaml:"shutdown_grace_s"`

	MaxBodyBytes int64 `yaml:"max_body_bytes"`
}

// Config 是整个代理的运行配置（YAML + 环境变量覆盖）。
type Config struct {
	Listen     string        `yaml:"listen"`
	Upstream   string        `yaml:"upstream"`
	HeaderName string        `yaml:"header_name"`
	LogLevel   string        `yaml:"log_level"`
	Log        LogConfig     `yaml:"log"`
	Trigger    TriggerConfig `yaml:"trigger"`
	Proxy      ProxyConfig   `yaml:"proxy"`

	upstreamURL *url.URL
}

func defaultConfig() Config {
	return Config{
		Listen:     ":8787",
		Upstream:   "http://127.0.0.1:3000",
		HeaderName: "X-Affinity-Key",
		LogLevel:   "info",
		Log: LogConfig{
			File:        "",
			MaxSizeMB:   100,
			MaxAgeDays:  14,
			MaxBackups:  0,
			Compress:    false,
			LocalTime:   true,
			DailyRotate: true,
			AlsoStdout:  false,
		},
		Trigger: TriggerConfig{
			OnThinking: true,
			OnTool:     true,
			OnCache:    true,
		},
		Proxy: ProxyConfig{
			FlushIntervalMs:      -1,
			ReadHeaderTimeoutS:   0,
			ReadTimeoutS:         0,
			WriteTimeoutS:        0,
			IdleTimeoutS:         0,
			DialTimeoutS:         0,
			TLSHandshakeTimeoutS: 0,
			ShutdownGraceS:       0,
			MaxBodyBytes:         32 * 1024 * 1024,
		},
	}
}

// LoadConfig 读取 YAML 配置文件（如果存在），再叠加环境变量覆盖。
// 文件不存在不报错，会用默认值 + 环境变量。
func LoadConfig(path string) (*Config, error) {
	cfg := defaultConfig()

	if path == "" {
		path = envOr("CONFIG_PATH", "config.yaml")
	}

	if data, err := os.ReadFile(path); err == nil {
		if err := yaml.Unmarshal(data, &cfg); err != nil {
			return nil, fmt.Errorf("parse %s: %w", path, err)
		}
	} else if !os.IsNotExist(err) {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}

	if v := os.Getenv("LISTEN_ADDR"); v != "" {
		cfg.Listen = v
	}
	if v := os.Getenv("UPSTREAM_URL"); v != "" {
		cfg.Upstream = v
	}
	if v := os.Getenv("HEADER_NAME"); v != "" {
		cfg.HeaderName = v
	}
	if v := os.Getenv("LOG_LEVEL"); v != "" {
		cfg.LogLevel = v
	}
	if v := os.Getenv("LOG_FILE"); v != "" {
		cfg.Log.File = v
	}

	if err := cfg.validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

func (c *Config) validate() error {
	if c.Listen == "" {
		return fmt.Errorf("listen address is empty")
	}
	if c.HeaderName == "" {
		return fmt.Errorf("header_name is empty")
	}
	u, err := url.Parse(strings.TrimSpace(c.Upstream))
	if err != nil {
		return fmt.Errorf("upstream %q: %w", c.Upstream, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("upstream %q: scheme must be http or https", c.Upstream)
	}
	if u.Host == "" {
		return fmt.Errorf("upstream %q: host is empty", c.Upstream)
	}
	c.upstreamURL = u

	if c.Proxy.MaxBodyBytes <= 0 {
		c.Proxy.MaxBodyBytes = 32 * 1024 * 1024
	}

	// 仅在启用文件日志时校正/补齐参数；File 为空时 LogConfig 其它字段
	// 全部不参与运行时行为，无需校正。
	if c.Log.File != "" {
		if c.Log.MaxSizeMB <= 0 {
			c.Log.MaxSizeMB = 100
		}
		if c.Log.MaxAgeDays < 0 {
			c.Log.MaxAgeDays = 0
		}
		if c.Log.MaxBackups < 0 {
			c.Log.MaxBackups = 0
		}
	}
	return nil
}

// UpstreamURL 返回解析后的上游 URL（仅 scheme + host[:port] 起作用，路径与
// query 在反向代理时按客户端原样保留）。
func (c *Config) UpstreamURL() *url.URL { return c.upstreamURL }

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
