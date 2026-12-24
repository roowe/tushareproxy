package server

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/roowe/tushareproxy/internal/config"
)

// HTTPServer HTTP 服务器封装。
type HTTPServer struct {
	server *http.Server
	config *config.ServerConfig
}

// NewHTTPServer 创建 HTTP 服务器实例。
func NewHTTPServer(cfg *config.ServerConfig, dataAPIHandler http.Handler) *HTTPServer {
	mux := http.NewServeMux()
	mux.Handle("/dataapi", dataAPIHandler)

	srv := &http.Server{
		Addr:              fmt.Sprintf("%s:%d", cfg.Host, cfg.Port),
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       time.Duration(cfg.ReadTimeout) * time.Second,
		WriteTimeout:      time.Duration(cfg.WriteTimeout) * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	return &HTTPServer{
		server: srv,
		config: cfg,
	}
}

// Start 启动 HTTP 服务。
func (s *HTTPServer) Start() error {
	slog.Info("HTTP服务器启动",
		"address", s.server.Addr,
		"read_timeout", s.config.ReadTimeout,
		"write_timeout", s.config.WriteTimeout)

	return s.server.ListenAndServe()
}

// Stop 优雅停止 HTTP 服务。
func (s *HTTPServer) Stop(ctx context.Context) error {
	if s.server == nil {
		return nil
	}

	slog.Info("正在停止HTTP服务器")
	return s.server.Shutdown(ctx)
}
