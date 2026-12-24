package api

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/roowe/tushareproxy/internal/cache"
)

func TestDataAPICacheLifecycle(t *testing.T) {
	var upstreamCalls atomic.Int32
	var lastForwarded map[string]any
	var mu sync.Mutex

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := upstreamCalls.Add(1)
		body, _ := io.ReadAll(r.Body)

		var req map[string]any
		_ = json.Unmarshal(body, &req)
		mu.Lock()
		lastForwarded = req
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		switch req["api_name"] {
		case "error_api":
			_, _ = w.Write([]byte(`{"code":40203,"msg":"rate limit"}`))
		case "empty_api":
			_, _ = w.Write([]byte(`{"code":0,"msg":"","data":{"fields":["ts_code"],"items":[]}}`))
		default:
			_, _ = w.Write([]byte(`{"code":0,"msg":"","data":{"fields":["ts_code","call"],"items":[["000001.SZ",` + itoa(int(n)) + `]]}}`))
		}
	}))
	defer upstream.Close()

	dbDir := t.TempDir()
	cm, err := cache.NewCacheManager(dbDir, 300, "default", time.Minute)
	if err != nil {
		t.Fatalf("NewCacheManager failed: %v", err)
	}
	defer cm.Close()

	h := NewHandler(cm, upstream.URL, 5*time.Second)

	post := func(payload string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/dataapi", bytes.NewBufferString(payload))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// 1. 首次请求未命中，转发时剥离 _cache，响应带 X-Cache: MISS
	rec1 := post(`{
		"api_name": "daily",
		"token": "secret-token-should-not-hit-disk",
		"params": {"end_date": "20240131", "start_date": "20240101"},
		"fields": "ts_code,close",
		"_cache": {"namespace": "proj:daily", "ttl": 60}
	}`)
	if rec1.Code != http.StatusOK || rec1.Header().Get("X-Cache") != cacheStatusMiss {
		t.Fatalf("unexpected first response: status=%d x-cache=%q body=%s", rec1.Code, rec1.Header().Get("X-Cache"), rec1.Body.String())
	}
	mu.Lock()
	_, hasCacheField := lastForwarded["_cache"]
	mu.Unlock()
	if hasCacheField {
		t.Fatalf("expected _cache to be stripped before forwarding to upstream")
	}

	// 2. 参数键顺序不同但语义一致 -> 命中缓存，不回源
	rec2 := post(`{
		"api_name": "daily",
		"token": "secret-token-should-not-hit-disk",
		"params": {"start_date": "20240101", "end_date": "20240131"},
		"fields": "ts_code,close",
		"_cache": {"namespace": "proj:daily", "ttl": 60}
	}`)
	if rec2.Header().Get("X-Cache") != cacheStatusHit {
		t.Fatalf("expected HIT, got %q", rec2.Header().Get("X-Cache"))
	}
	if rec2.Body.String() != rec1.Body.String() {
		t.Fatalf("cached body mismatch: got %s, want %s", rec2.Body.String(), rec1.Body.String())
	}
	if upstreamCalls.Load() != 1 {
		t.Fatalf("expected 1 upstream call, got %d", upstreamCalls.Load())
	}

	// 3. no_cache=true -> 直接回源且不覆盖缓存
	rec3 := post(`{
		"api_name": "daily",
		"token": "secret-token-should-not-hit-disk",
		"params": {"start_date": "20240101", "end_date": "20240131"},
		"fields": "ts_code,close",
		"_cache": {"namespace": "proj:daily", "no_cache": true}
	}`)
	if rec3.Header().Get("X-Cache") != cacheStatusBypass {
		t.Fatalf("expected BYPASS, got %q", rec3.Header().Get("X-Cache"))
	}
	if upstreamCalls.Load() != 2 {
		t.Fatalf("expected 2 upstream calls after bypass, got %d", upstreamCalls.Load())
	}
	rec4 := post(`{
		"api_name": "daily",
		"token": "secret-token-should-not-hit-disk",
		"params": {"start_date": "20240101", "end_date": "20240131"},
		"fields": "ts_code,close",
		"_cache": {"namespace": "proj:daily"}
	}`)
	if rec4.Header().Get("X-Cache") != cacheStatusHit || rec4.Body.String() != rec1.Body.String() {
		t.Fatalf("expected bypass not to overwrite cache: x-cache=%q body=%s", rec4.Header().Get("X-Cache"), rec4.Body.String())
	}

	// 4. 错误码与空数据均不写缓存
	for _, apiName := range []string{"error_api", "empty_api"} {
		payload := `{"api_name":"` + apiName + `","token":"t","params":{},"_cache":{"namespace":"proj:err","ttl":60}}`
		before := upstreamCalls.Load()
		_ = post(payload)
		_ = post(payload)
		if upstreamCalls.Load()-before != 2 {
			t.Fatalf("expected %s not to be cached, upstream calls delta=%d", apiName, upstreamCalls.Load()-before)
		}
	}

	// 5. 验证数据库文件不含明文 token
	dbBytes, err := os.ReadFile(filepath.Join(dbDir, "cache.db"))
	if err != nil {
		t.Fatalf("read cache.db failed: %v", err)
	}
	if bytes.Contains(dbBytes, []byte("secret-token-should-not-hit-disk")) {
		t.Fatalf("expected plaintext token not to be stored on disk")
	}
}

func TestDataAPISingleflight(t *testing.T) {
	var upstreamCalls atomic.Int32
	started := make(chan struct{}, 1)
	release := make(chan struct{})

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls.Add(1)
		select {
		case started <- struct{}{}:
		default:
		}
		<-release
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code":0,"msg":"","data":{"fields":["ts_code"],"items":[["000001.SZ"]]}}`))
	}))
	defer upstream.Close()

	cm, err := cache.NewCacheManager(t.TempDir(), 300, "default", time.Minute)
	if err != nil {
		t.Fatalf("NewCacheManager failed: %v", err)
	}
	defer cm.Close()

	h := NewHandler(cm, upstream.URL, 5*time.Second)

	const workers = 5
	payload := `{"api_name":"stock_basic","token":"tok","params":{"list_status":"L"},"_cache":{"namespace":"sf:test","ttl":60}}`

	var wg sync.WaitGroup
	results := make([]string, workers)
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodPost, "/dataapi", bytes.NewBufferString(payload))
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			results[idx] = rec.Body.String()
		}(i)
	}

	<-started
	time.Sleep(30 * time.Millisecond) // 等待其他协程汇入 singleflight
	close(release)
	wg.Wait()

	if got := upstreamCalls.Load(); got != 1 {
		t.Fatalf("expected singleflight to collapse %d concurrent misses into 1 upstream call, got %d", workers, got)
	}
	want := `{"code":0,"msg":"","data":{"fields":["ts_code"],"items":[["000001.SZ"]]}}`
	for i, body := range results {
		if body != want {
			t.Fatalf("worker %d body mismatch: got %s, want %s", i, body, want)
		}
	}
}

func TestDataAPIUpstreamTimeoutReturnsJSONError(t *testing.T) {
	done := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-done:
		case <-r.Context().Done():
		}
	}))
	defer func() {
		close(done)
		upstream.Close()
	}()

	cm, err := cache.NewCacheManager(t.TempDir(), 300, "default", time.Minute)
	if err != nil {
		t.Fatalf("NewCacheManager failed: %v", err)
	}
	defer cm.Close()

	h := NewHandler(cm, upstream.URL, 50*time.Millisecond)
	req := httptest.NewRequest(
		http.MethodPost,
		"/dataapi",
		bytes.NewBufferString(`{"api_name":"daily","token":"tok","params":{},"_cache":{"namespace":"timeout:test","ttl":60}}`),
	)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected HTTP 200 error envelope, got %d", rec.Code)
	}
	var res TushareAPIResult
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
		t.Fatalf("expected valid JSON error body on upstream timeout, got %q: %v", rec.Body.String(), err)
	}
	if res.Code != http.StatusInternalServerError || res.Msg == "" {
		t.Fatalf("unexpected error payload: %+v", res)
	}
}

func TestDataAPICacheIsolatedByUpstreamURL(t *testing.T) {
	newUpstream := func(tag string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"code":0,"msg":"","data":{"fields":["src"],"items":[["` + tag + `"]]}}`))
		}))
	}

	upA := newUpstream("upstream-A")
	defer upA.Close()
	upB := newUpstream("upstream-B")
	defer upB.Close()

	cm, err := cache.NewCacheManager(t.TempDir(), 300, "default", time.Minute)
	if err != nil {
		t.Fatalf("NewCacheManager failed: %v", err)
	}
	defer cm.Close()

	payload := `{"api_name":"stock_basic","token":"tok","params":{},"_cache":{"namespace":"shared","ttl":60}}`

	recA := httptest.NewRecorder()
	NewHandler(cm, upA.URL, 5*time.Second).ServeHTTP(recA, httptest.NewRequest(http.MethodPost, "/dataapi", bytes.NewBufferString(payload)))

	recB := httptest.NewRecorder()
	NewHandler(cm, upB.URL, 5*time.Second).ServeHTTP(recB, httptest.NewRequest(http.MethodPost, "/dataapi", bytes.NewBufferString(payload)))

	if recB.Header().Get("X-Cache") != cacheStatusMiss {
		t.Fatalf("expected different upstream to miss cache, got %q", recB.Header().Get("X-Cache"))
	}
	if !bytes.Contains(recB.Body.Bytes(), []byte("upstream-B")) {
		t.Fatalf("expected response from upstream-B, got %s", recB.Body.String())
	}
}

func itoa(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}
