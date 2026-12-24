package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"

	"github.com/roowe/tushareproxy/internal/cache"
	"github.com/roowe/tushareproxy/pkg/logger"
)

const DefaultUpstreamURL = "https://api.tushare.pro"

// Config 主配置结构体。
type Config struct {
	Server   ServerConfig   `json:"server"`
	Upstream UpstreamConfig `json:"upstream"`
	Cache    CacheConfig    `json:"cache"`
	Log      LogConfig      `json:"log"`
}

// ServerConfig HTTP 服务配置。
type ServerConfig struct {
	Host         string `json:"host"`
	Port         int    `json:"port"`
	ReadTimeout  int    `json:"read_timeout"`
	WriteTimeout int    `json:"write_timeout"`
}

// UpstreamConfig 上游 Tushare 接口配置。
type UpstreamConfig struct {
	URL     string `json:"url"`
	Timeout int    `json:"timeout"`
}

// RedactedURL 返回去掉凭据与查询参数后的上游地址，避免日志泄露敏感信息。
func (u UpstreamConfig) RedactedURL() string {
	parsed, err := url.Parse(strings.TrimSpace(u.URL))
	if err != nil {
		return "<invalid-url>"
	}
	parsed.User = nil
	hasQuery := parsed.RawQuery != ""
	parsed.RawQuery = ""
	parsed.Fragment = ""
	if hasQuery {
		return parsed.String() + "?<redacted>"
	}
	return parsed.String()
}

// CacheConfig 缓存配置。
type CacheConfig struct {
	Enabled           bool   `json:"enabled"`
	DBPath            string `json:"db_path"`
	DefaultTTLSeconds int    `json:"default_ttl_seconds"`
	DefaultNamespace  string `json:"default_namespace"`
	GCIntervalSeconds int    `json:"gc_interval_seconds"`
}

// LogConfig 日志配置。
type LogConfig = logger.Config

// DefaultConfig 返回带完整默认值的配置。
func DefaultConfig() Config {
	return Config{
		Server: ServerConfig{
			Host:         "0.0.0.0",
			Port:         1155,
			ReadTimeout:  30,
			WriteTimeout: 45,
		},
		Upstream: UpstreamConfig{
			URL:     DefaultUpstreamURL,
			Timeout: 30,
		},
		Cache: CacheConfig{
			Enabled:           true,
			DBPath:            "./data/cache",
			DefaultTTLSeconds: 100 * 24 * 60 * 60,
			DefaultNamespace:  "default",
			GCIntervalSeconds: 300,
		},
		Log: logger.DefaultConfig(),
	}
}

// Load 从指定路径或默认搜索路径（./proxy.json, ./config/proxy.json）加载 JSON 配置。
func Load(configPath string) (*Config, string, error) {
	resolvedPath, err := resolveConfigPath(configPath)
	if err != nil {
		return nil, "", err
	}

	data, err := os.ReadFile(resolvedPath)
	if err != nil {
		return nil, "", fmt.Errorf("读取配置文件 %s 失败: %w", resolvedPath, err)
	}

	cfg := DefaultConfig()
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		return nil, "", fmt.Errorf("解析配置文件 %s 失败: %w", resolvedPath, err)
	}

	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, "", fmt.Errorf("配置文件 %s 只能包含一个 JSON 对象", resolvedPath)
	}

	if err := cfg.Validate(); err != nil {
		return nil, "", fmt.Errorf("配置验证失败: %w", err)
	}

	return &cfg, resolvedPath, nil
}

func resolveConfigPath(configPath string) (string, error) {
	configPath = strings.TrimSpace(configPath)
	if configPath != "" {
		if _, err := os.Stat(configPath); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return "", fmt.Errorf("指定的配置文件不存在: %s", configPath)
			}
			return "", fmt.Errorf("检查配置文件 %s 失败: %w", configPath, err)
		}
		return configPath, nil
	}

	candidates := []string{"./proxy.json", "./config/proxy.json"}
	for _, path := range candidates {
		if _, err := os.Stat(path); err == nil {
			return path, nil
		}
	}

	return "", fmt.Errorf("未找到配置文件 proxy.json，搜索路径: ./, ./config/")
}

// Validate 校验配置合法性。
func (c *Config) Validate() error {
	c.Server.Host = strings.TrimSpace(c.Server.Host)
	if c.Server.Host == "" {
		return fmt.Errorf("服务器主机地址不能为空")
	}
	if c.Server.Port < 1 || c.Server.Port > 65535 {
		return fmt.Errorf("无效的服务器端口: %d (端口范围: 1-65535)", c.Server.Port)
	}
	if c.Server.ReadTimeout <= 0 {
		return fmt.Errorf("读取超时时间必须大于0")
	}
	if c.Server.WriteTimeout <= 0 {
		return fmt.Errorf("写入超时时间必须大于0")
	}

	c.Upstream.URL = strings.TrimSpace(c.Upstream.URL)
	parsedURL, err := url.Parse(c.Upstream.URL)
	if err != nil || (parsedURL.Scheme != "http" && parsedURL.Scheme != "https") || parsedURL.Host == "" {
		return fmt.Errorf("无效的上游地址: %q (必须是合法 http/https URL)", c.Upstream.URL)
	}
	if c.Upstream.Timeout <= 0 {
		return fmt.Errorf("上游请求超时时间必须大于0")
	}

	if c.Cache.Enabled {
		c.Cache.DBPath = strings.TrimSpace(c.Cache.DBPath)
		c.Cache.DefaultNamespace = strings.TrimSpace(c.Cache.DefaultNamespace)
		if c.Cache.DBPath == "" {
			return fmt.Errorf("缓存数据库路径不能为空")
		}
		if c.Cache.DefaultTTLSeconds <= 0 {
			return fmt.Errorf("缓存默认 TTL 必须大于 0 秒")
		}
		if c.Cache.DefaultNamespace == "" {
			return fmt.Errorf("缓存默认 namespace 不能为空")
		}
		if !cache.IsValidNamespace(c.Cache.DefaultNamespace) {
			return fmt.Errorf("缓存默认 namespace 格式非法: %q", c.Cache.DefaultNamespace)
		}
		if c.Cache.GCIntervalSeconds <= 0 {
			return fmt.Errorf("缓存 GC 间隔必须大于 0 秒")
		}
	}

	if _, err := logger.ParseLevel(c.Log.Level); err != nil {
		return err
	}
	switch strings.ToLower(strings.TrimSpace(c.Log.Format)) {
	case "console", "text", "json":
	default:
		return fmt.Errorf("无效的日志格式: %q (可选: console, json)", c.Log.Format)
	}
	output := strings.ToLower(strings.TrimSpace(c.Log.Output))
	switch output {
	case "console":
	case "file", "both":
		if strings.TrimSpace(c.Log.FilePath) == "" {
			return fmt.Errorf("日志输出包含 file 时 file_path 不能为空")
		}
		if c.Log.MaxSize <= 0 {
			return fmt.Errorf("无效的日志最大大小: %d", c.Log.MaxSize)
		}
		if c.Log.MaxAge <= 0 {
			return fmt.Errorf("无效的日志最大保留天数: %d", c.Log.MaxAge)
		}
		if c.Log.MaxBackups <= 0 {
			return fmt.Errorf("无效的日志最大备份数: %d", c.Log.MaxBackups)
		}
	default:
		return fmt.Errorf("无效的日志输出方式: %q (可选: console, file, both)", c.Log.Output)
	}

	return nil
}
