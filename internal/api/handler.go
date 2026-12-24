package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/roowe/tushareproxy/internal/cache"
	"golang.org/x/sync/singleflight"
)

// TushareAPIResult 用于检查 API 响应状态的简化结构体。
type TushareAPIResult struct {
	Code int             `json:"code"`
	Msg  string          `json:"msg"`
	Data *TushareAPIData `json:"data,omitempty"`
}

type TushareAPIData struct {
	Items []json.RawMessage `json:"items"`
}

const (
	DefaultTushareAPIURL   = "https://api.tushare.pro"
	DefaultUpstreamTimeout = 30 * time.Second
	DefaultMaxBodyBytes    = 4 << 20 // 4 MiB
)

const (
	cacheStatusHit      = "HIT"
	cacheStatusMiss     = "MISS"
	cacheStatusBypass   = "BYPASS"
	cacheStatusDisabled = "DISABLED"
)

type upstreamResult struct {
	body       []byte
	statusCode int
	fromCache  bool
}

// Handler 处理 /dataapi 代理和缓存逻辑。
type Handler struct {
	cacheManager *cache.CacheManager
	upstreamURL  string
	httpClient   *http.Client
	sfGroup      singleflight.Group
	maxBodyBytes int64
}

// NewHandler 创建带连接池复用和并发去重的代理处理器。
func NewHandler(
	cacheManager *cache.CacheManager,
	upstreamURL string,
	upstreamTimeout time.Duration,
) *Handler {
	upstreamURL = strings.TrimSpace(upstreamURL)
	if upstreamURL == "" {
		upstreamURL = DefaultTushareAPIURL
	}
	if upstreamTimeout <= 0 {
		upstreamTimeout = DefaultUpstreamTimeout
	}

	var transport *http.Transport
	if dt, ok := http.DefaultTransport.(*http.Transport); ok {
		transport = dt.Clone()
	} else {
		transport = &http.Transport{}
	}
	transport.MaxIdleConns = 64
	transport.MaxIdleConnsPerHost = 32
	transport.IdleConnTimeout = 90 * time.Second

	return &Handler{
		cacheManager: cacheManager,
		upstreamURL:  upstreamURL,
		httpClient: &http.Client{
			Timeout:   upstreamTimeout,
			Transport: transport,
		},
		maxBodyBytes: DefaultMaxBodyBytes,
	}
}

// ServeHTTP 实现 http.Handler，处理 /dataapi 请求。
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	startTime := time.Now()
	w.Header().Set("Content-Type", "application/json")

	if r.Method != http.MethodPost {
		slog.Warn("不支持的HTTP方法", "method", r.Method)
		sendErrorResponse(w, "只支持POST方法", http.StatusMethodNotAllowed)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, h.maxBodyBytes)
	body, err := io.ReadAll(r.Body)
	_ = r.Body.Close()
	if err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			slog.Warn("请求体超过大小限制", "limit_bytes", maxBytesErr.Limit)
			sendErrorResponse(w, "请求体超过大小限制", http.StatusRequestEntityTooLarge)
			return
		}
		slog.Error("读取请求体失败", "error", err)
		sendErrorResponse(w, "读取请求体失败", http.StatusBadRequest)
		return
	}

	preparedRequest, err := parseIncomingRequest(body)
	if err != nil {
		slog.Warn("解析请求体失败", "error", err)
		sendErrorResponse(w, err.Error(), http.StatusBadRequest)
		return
	}

	var cacheKey string
	var namespace string
	var response []byte
	var statusCode int
	var isFromCache bool
	cacheStatus := cacheStatusDisabled

	if h.cacheManager != nil {
		if err := preparedRequest.Policy.Validate(h.cacheManager.DefaultNamespace(), startTime); err != nil {
			slog.Warn("缓存策略校验失败", "error", err)
			sendErrorResponse(w, err.Error(), http.StatusBadRequest)
			return
		}

		namespace = preparedRequest.Policy.ResolvedNamespace(h.cacheManager.DefaultNamespace())
		cacheKey = h.cacheManager.GenerateKey(namespace, []byte(h.upstreamURL), preparedRequest.ForwardBody)
		cacheStatus = cacheStatusMiss

		if preparedRequest.Policy.NoCache {
			cacheStatus = cacheStatusBypass
		} else if entry, found := h.cacheManager.Get(cacheKey); found {
			response = entry.ResponseBody
			statusCode = entry.StatusCode
			isFromCache = true
			cacheStatus = cacheStatusHit
			slog.Info("使用缓存响应",
				"api_name", preparedRequest.APIName,
				"cache_key", cacheKey,
				"namespace", namespace,
				"status_code", statusCode)
		}
	}

	if !isFromCache {
		if h.cacheManager != nil && !preparedRequest.Policy.NoCache {
			res, err := h.fetchWithSingleflight(r.Context(), cacheKey, namespace, preparedRequest)
			if err != nil {
				if r.Context().Err() != nil {
					slog.Warn("等待上游响应时客户端取消", "api_name", preparedRequest.APIName, "error", r.Context().Err())
					return
				}
				slog.Error("转发请求到tushare API失败", "api_name", preparedRequest.APIName, "error", err)
				sendErrorResponse(w, "请求tushare API失败", http.StatusInternalServerError)
				return
			}
			response = res.body
			statusCode = res.statusCode
			if res.fromCache {
				isFromCache = true
				cacheStatus = cacheStatusHit
			}
		} else {
			slog.Info("转发tushare API请求",
				"api_name", preparedRequest.APIName,
				"namespace", namespace,
				"cache_status", cacheStatus,
				"no_cache", preparedRequest.Policy.NoCache)

			response, statusCode, err = h.forwardRawRequest(r.Context(), preparedRequest.ForwardBody)
			if err != nil {
				if r.Context().Err() != nil {
					slog.Warn("上游请求因客户端取消而中止", "api_name", preparedRequest.APIName, "error", err)
					return
				}
				slog.Error("转发请求到tushare API失败", "api_name", preparedRequest.APIName, "error", err)
				sendErrorResponse(w, "请求tushare API失败", http.StatusInternalServerError)
				return
			}
		}
	}

	w.Header().Set("X-Cache", cacheStatus)
	w.WriteHeader(statusCode)
	if _, err := w.Write(response); err != nil {
		slog.Error("写入响应失败", "error", err)
	}

	slog.Info("请求处理完成",
		"duration", time.Since(startTime).String(),
		"from_cache", isFromCache,
		"cache_status", cacheStatus,
		"namespace", namespace,
		"cache_key", cacheKey,
		"api_name", preparedRequest.APIName)
}

func (h *Handler) fetchWithSingleflight(
	ctx context.Context,
	cacheKey string,
	namespace string,
	preparedRequest *PreparedRequest,
) (upstreamResult, error) {
	ch := h.sfGroup.DoChan(cacheKey, func() (any, error) {
		// 并发进入时二次查缓存，避免前一个 leader 刚写入完毕后重复回源
		if entry, found := h.cacheManager.Get(cacheKey); found {
			return upstreamResult{
				body:       entry.ResponseBody,
				statusCode: entry.StatusCode,
				fromCache:  true,
			}, nil
		}

		slog.Info("转发tushare API请求",
			"api_name", preparedRequest.APIName,
			"namespace", namespace,
			"cache_status", cacheStatusMiss,
			"no_cache", false)

		// 共享回源不绑定单个调用方的 ctx，避免一个客户端断开拖垮其他等待者；超时由 httpClient.Timeout 兜底
		respBody, statusCode, err := h.forwardRawRequest(context.Background(), preparedRequest.ForwardBody)
		if err != nil {
			return nil, err
		}

		h.maybeStoreCache(cacheKey, namespace, preparedRequest, respBody, statusCode)

		return upstreamResult{
			body:       respBody,
			statusCode: statusCode,
		}, nil
	})

	select {
	case <-ctx.Done():
		return upstreamResult{}, ctx.Err()
	case sfRes := <-ch:
		if sfRes.Err != nil {
			return upstreamResult{}, sfRes.Err
		}
		return sfRes.Val.(upstreamResult), nil
	}
}

func (h *Handler) maybeStoreCache(
	cacheKey string,
	namespace string,
	preparedRequest *PreparedRequest,
	response []byte,
	statusCode int,
) {
	if !shouldCacheResponse(statusCode, response) {
		return
	}

	now := time.Now()
	cacheExpiresAt, err := resolveCacheExpiration(
		preparedRequest.Policy,
		h.cacheManager.DefaultTTL(),
		now,
	)
	if err != nil {
		slog.Error("解析缓存过期时间失败", "cache_key", cacheKey, "error", err)
		return
	}

	if !cacheExpiresAt.After(now) {
		slog.Info("上游响应返回时已超过缓存过期时间，跳过写入",
			"cache_key", cacheKey,
			"namespace", namespace,
			"expires_at", cacheExpiresAt.Unix())
		return
	}

	if err := h.cacheManager.Set(
		cacheKey,
		namespace,
		response,
		statusCode,
		cacheExpiresAt,
	); err != nil {
		slog.Error("设置缓存失败", "cache_key", cacheKey, "error", err)
		return
	}

	slog.Debug("响应已缓存",
		"cache_key", cacheKey,
		"namespace", namespace,
		"expires_at", cacheExpiresAt.Unix())
}

func shouldCacheResponse(statusCode int, response []byte) bool {
	if statusCode != http.StatusOK || len(response) == 0 {
		return false
	}

	var result TushareAPIResult
	if err := json.Unmarshal(response, &result); err != nil {
		slog.Error("解析tushare API响应失败", "error", err)
		return false
	}

	if result.Code != 0 {
		slog.Warn("tushare API返回错误码，不缓存", "code", result.Code, "msg", result.Msg)
		return false
	}

	itemCount := result.itemCount()
	if itemCount == 0 {
		slog.Info("tushare API响应成功但无数据，不缓存", "code", result.Code, "item_count", itemCount)
		return false
	}

	slog.Debug("tushare API响应成功，可以缓存", "code", result.Code, "item_count", itemCount)
	return true
}

func (h *Handler) forwardRawRequest(ctx context.Context, body []byte) ([]byte, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.upstreamURL, bytes.NewReader(body))
	if err != nil {
		return nil, 0, fmt.Errorf("创建HTTP请求失败: %w", err)
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "tushareproxy/1.0")

	resp, err := h.httpClient.Do(req)
	if err != nil {
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			urlErr.URL = redactURL(urlErr.URL)
		}
		return nil, 0, fmt.Errorf("发送HTTP请求失败: %w", err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, resp.StatusCode, fmt.Errorf("读取响应失败: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		slog.Warn("tushare API返回非200状态码",
			"status_code", resp.StatusCode,
			"response_size", len(respBody))
	}

	return respBody, resp.StatusCode, nil
}

func redactURL(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return "<invalid-url>"
	}
	u.User = nil
	hasQuery := u.RawQuery != ""
	u.RawQuery = ""
	u.Fragment = ""
	if hasQuery {
		return u.String() + "?<redacted>"
	}
	return u.String()
}

// sendErrorResponse 发送与 tushare 协议兼容的错误响应（HTTP 状态码保持 200）。
func sendErrorResponse(w http.ResponseWriter, message string, statusCode int) {
	w.WriteHeader(http.StatusOK)

	errorResp := TushareAPIResult{
		Code: statusCode,
		Msg:  message,
	}

	response, _ := json.Marshal(errorResp)
	_, _ = w.Write(response)
}

func (r TushareAPIResult) itemCount() int {
	if r.Data == nil {
		return 0
	}
	return len(r.Data.Items)
}
