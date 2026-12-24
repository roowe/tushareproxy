package logger

import (
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"gopkg.in/natefinch/lumberjack.v2"
)

// Config 日志配置。
type Config struct {
	Level      string `json:"level"`       // debug, info, warn, error
	Format     string `json:"format"`      // console, json
	Output     string `json:"output"`      // console, file, both
	FilePath   string `json:"file_path"`   // 日志文件路径
	MaxSize    int    `json:"max_size"`    // 单个日志文件最大大小(MB)
	MaxBackups int    `json:"max_backups"` // 最大备份文件数
	MaxAge     int    `json:"max_age"`     // 日志文件最大保存天数
	Compress   bool   `json:"compress"`    // 是否压缩备份文件
}

var (
	mu         sync.Mutex
	fileCloser io.Closer
)

// DefaultConfig 返回默认日志配置。
func DefaultConfig() Config {
	return Config{
		Level:      "info",
		Format:     "console",
		Output:     "console",
		FilePath:   "logs/proxy.log",
		MaxSize:    10,
		MaxBackups: 10,
		MaxAge:     30,
		Compress:   false,
	}
}

// ParseLevel 解析日志级别。
func ParseLevel(raw string) (slog.Level, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "debug":
		return slog.LevelDebug, nil
	case "info":
		return slog.LevelInfo, nil
	case "warn", "warning":
		return slog.LevelWarn, nil
	case "error":
		return slog.LevelError, nil
	default:
		return slog.LevelInfo, fmt.Errorf("不支持的日志级别: %q (可选: debug, info, warn, error)", raw)
	}
}

// Init 初始化并替换全局 slog 默认日志器。
func Init(cfg Config) error {
	level, err := ParseLevel(cfg.Level)
	if err != nil {
		return err
	}

	output := strings.ToLower(strings.TrimSpace(cfg.Output))
	var writers []io.Writer
	var closer io.Closer

	switch output {
	case "console":
		writers = append(writers, os.Stdout)
	case "file", "both":
		if strings.TrimSpace(cfg.FilePath) == "" {
			return fmt.Errorf("文件日志输出时 file_path 不能为空")
		}
		if err := os.MkdirAll(filepath.Dir(cfg.FilePath), 0o755); err != nil {
			return fmt.Errorf("创建日志目录失败: %w", err)
		}
		lj := &lumberjack.Logger{
			Filename:   cfg.FilePath,
			MaxSize:    cfg.MaxSize,
			MaxBackups: cfg.MaxBackups,
			MaxAge:     cfg.MaxAge,
			Compress:   cfg.Compress,
		}
		closer = lj
		if output == "both" {
			writers = append(writers, os.Stdout)
		}
		writers = append(writers, lj)
	default:
		return fmt.Errorf("不支持的日志输出方式: %q (可选: console, file, both)", cfg.Output)
	}

	var w io.Writer
	if len(writers) == 1 {
		w = writers[0]
	} else {
		w = io.MultiWriter(writers...)
	}

	opts := &slog.HandlerOptions{
		Level:     level,
		AddSource: true,
		ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
			if a.Key == slog.SourceKey {
				if src, ok := a.Value.Any().(*slog.Source); ok && src != nil {
					src.File = filepath.Base(src.File)
				}
			}
			return a
		},
	}

	format := strings.ToLower(strings.TrimSpace(cfg.Format))
	var handler slog.Handler
	switch format {
	case "json":
		handler = slog.NewJSONHandler(w, opts)
	case "console", "text":
		handler = slog.NewTextHandler(w, opts)
	default:
		if closer != nil {
			_ = closer.Close()
		}
		return fmt.Errorf("不支持的日志格式: %q (可选: console, json)", cfg.Format)
	}

	mu.Lock()
	prevCloser := fileCloser
	fileCloser = closer
	slog.SetDefault(slog.New(handler))
	mu.Unlock()

	if prevCloser != nil {
		_ = prevCloser.Close()
	}

	return nil
}

// Close 关闭当前日志文件句柄（如有）。
func Close() error {
	mu.Lock()
	closer := fileCloser
	fileCloser = nil
	mu.Unlock()

	if closer != nil {
		return closer.Close()
	}
	return nil
}
