package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/roowe/tushareproxy/internal/api"
	"github.com/roowe/tushareproxy/internal/cache"
	"github.com/roowe/tushareproxy/internal/config"
	"github.com/roowe/tushareproxy/internal/server"
	"github.com/roowe/tushareproxy/pkg/logger"
)

var (
	version   = "dev"
	buildTime = "unknown"
)

func main() {
	showVersion := flag.Bool("version", false, "显示版本信息")
	flag.Parse()

	if *showVersion {
		fmt.Printf("tushareproxy %s (built %s)\n", version, buildTime)
		return
	}

	// 启动阶段先用默认控制台日志
	if err := logger.Init(logger.DefaultConfig()); err != nil {
		fmt.Fprintf(os.Stderr, "初始化默认日志失败: %v\n", err)
		os.Exit(1)
	}
	defer func() {
		_ = logger.Close()
	}()

	configPath := flag.Arg(0)
	cfg, resolvedPath, err := config.Load(configPath)
	if err != nil {
		slog.Error("加载配置文件失败", "error", err)
		os.Exit(1)
	}

	if err := logger.Init(cfg.Log); err != nil {
		slog.Error("初始化日志系统失败", "error", err)
		os.Exit(1)
	}

	slog.Info("配置与日志初始化成功",
		"version", version,
		"build_time", buildTime,
		"config_file", resolvedPath,
		"upstream_url", cfg.Upstream.RedactedURL())

	var cacheManager *cache.CacheManager
	if cfg.Cache.Enabled {
		cacheManager, err = cache.NewCacheManager(
			cfg.Cache.DBPath,
			cfg.Cache.DefaultTTLSeconds,
			cfg.Cache.DefaultNamespace,
			time.Duration(cfg.Cache.GCIntervalSeconds)*time.Second,
		)
		if err != nil {
			slog.Error("初始化缓存失败", "error", err)
			os.Exit(1)
		}
		cacheManager.StartGCRoutine()
	} else {
		slog.Info("缓存功能已禁用")
	}

	dataAPIHandler := api.NewHandler(
		cacheManager,
		cfg.Upstream.URL,
		time.Duration(cfg.Upstream.Timeout)*time.Second,
	)
	httpServer := server.NewHTTPServer(&cfg.Server, dataAPIHandler)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	errCh := make(chan error, 1)
	go func() {
		if err := httpServer.Start(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case err := <-errCh:
		if err != nil {
			slog.Error("HTTP服务器运行失败", "error", err)
			if cacheManager != nil {
				_ = cacheManager.Close()
			}
			_ = logger.Close()
			os.Exit(1)
		}
	case <-ctx.Done():
		slog.Info("收到关闭信号，开始优雅关闭")
		gracefulShutdown(httpServer, cacheManager)
	}
}

func gracefulShutdown(httpServer *server.HTTPServer, cacheManager *cache.CacheManager) {
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if httpServer != nil {
		if err := httpServer.Stop(shutdownCtx); err != nil {
			slog.Error("停止HTTP服务器失败", "error", err)
		} else {
			slog.Info("HTTP服务器已停止")
		}
	}

	if cacheManager != nil {
		if err := cacheManager.Close(); err != nil {
			slog.Error("关闭缓存失败", "error", err)
		} else {
			slog.Info("缓存系统已关闭")
		}
	}

	slog.Info("优雅关闭流程完成")
}
