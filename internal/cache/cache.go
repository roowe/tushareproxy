package cache

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"go.etcd.io/bbolt"
)

const (
	entryFormatVersion byte = 1
	entryHeaderSize         = 1 + 2 + 8 + 8 // version(1) + statusCode(2) + timestamp(8) + expiresAt(8)
)

var namespacePattern = regexp.MustCompile(`^[A-Za-z0-9._:-]+$`)

// IsValidNamespace 校验命名空间字符是否合法。
func IsValidNamespace(namespace string) bool {
	return namespacePattern.MatchString(namespace)
}

// CacheManager 基于 bbolt 的本地持久化缓存管理器。
type CacheManager struct {
	db               *bbolt.DB
	dbFilePath       string
	defaultTTL       time.Duration
	defaultNamespace string
	gcInterval       time.Duration

	startOnce sync.Once
	stopOnce  sync.Once
	stopCh    chan struct{}
	wg        sync.WaitGroup
}

// CacheEntry 缓存条目。
type CacheEntry struct {
	ResponseBody []byte
	StatusCode   int
	Timestamp    int64
	ExpiresAt    int64
	Namespace    string
}

type expiredKey struct {
	bucket []byte
	key    []byte
}

// NewCacheManager 创建缓存管理器。
// dbPath 既支持目录路径（如 ./data/cache，自动打开其下 cache.db），也支持直接传 .db 文件路径。
func NewCacheManager(
	dbPath string,
	defaultTTLSeconds int,
	defaultNamespace string,
	gcInterval time.Duration,
) (*CacheManager, error) {
	dbFilePath, err := resolveDBFilePath(dbPath)
	if err != nil {
		return nil, err
	}

	db, err := bbolt.Open(dbFilePath, 0o600, &bbolt.Options{
		Timeout: 3 * time.Second,
	})
	if err != nil {
		return nil, fmt.Errorf("打开 bbolt 数据库失败: %w", err)
	}

	defaultTTL := time.Duration(defaultTTLSeconds) * time.Second
	defaultNamespace = strings.TrimSpace(defaultNamespace)
	if defaultNamespace == "" {
		defaultNamespace = "default"
	}
	if gcInterval <= 0 {
		gcInterval = 5 * time.Minute
	}

	slog.Info("缓存管理器初始化成功",
		"db_file", dbFilePath,
		"default_ttl_seconds", defaultTTLSeconds,
		"default_namespace", defaultNamespace,
		"gc_interval", gcInterval.String())

	return &CacheManager{
		db:               db,
		dbFilePath:       dbFilePath,
		defaultTTL:       defaultTTL,
		defaultNamespace: defaultNamespace,
		gcInterval:       gcInterval,
		stopCh:           make(chan struct{}),
	}, nil
}

func resolveDBFilePath(dbPath string) (string, error) {
	dbPath = strings.TrimSpace(dbPath)
	if dbPath == "" {
		return "", fmt.Errorf("缓存数据库路径不能为空")
	}

	if strings.HasSuffix(strings.ToLower(dbPath), ".db") {
		if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
			return "", fmt.Errorf("创建缓存目录失败: %w", err)
		}
		return dbPath, nil
	}

	if err := os.MkdirAll(dbPath, 0o755); err != nil {
		return "", fmt.Errorf("创建缓存目录失败: %w", err)
	}
	return filepath.Join(dbPath, "cache.db"), nil
}

// Close 停止后台清理协程并关闭数据库。
func (cm *CacheManager) Close() error {
	cm.stopOnce.Do(func() {
		close(cm.stopCh)
	})
	cm.wg.Wait()

	if cm.db != nil {
		slog.Info("正在关闭缓存数据库", "db_file", cm.dbFilePath)
		return cm.db.Close()
	}
	return nil
}

// DefaultTTL 返回默认 TTL。
func (cm *CacheManager) DefaultTTL() time.Duration {
	return cm.defaultTTL
}

// DefaultNamespace 返回默认命名空间。
func (cm *CacheManager) DefaultNamespace() string {
	return cm.defaultNamespace
}

// ResolveNamespace 解析命名空间。
func (cm *CacheManager) ResolveNamespace(namespace string) string {
	namespace = strings.TrimSpace(namespace)
	if namespace == "" {
		return cm.defaultNamespace
	}
	return namespace
}

// GenerateKey 根据命名空间与请求要素生成缓存键。
func (cm *CacheManager) GenerateKey(namespace string, parts ...[]byte) string {
	resolvedNamespace := cm.ResolveNamespace(namespace)
	h := sha256.New()
	for i, part := range parts {
		if i > 0 {
			_, _ = h.Write([]byte{0})
		}
		_, _ = h.Write(part)
	}
	return fmt.Sprintf("%s:%s", resolvedNamespace, hex.EncodeToString(h.Sum(nil)))
}

func (cm *CacheManager) splitKey(key string) (string, []byte) {
	if idx := strings.LastIndexByte(key, ':'); idx > 0 && idx < len(key)-1 {
		return key[:idx], []byte(key[idx+1:])
	}
	return cm.defaultNamespace, []byte(key)
}

// Get 从缓存获取未过期数据。
func (cm *CacheManager) Get(key string) (*CacheEntry, bool) {
	bucketName, itemKey := cm.splitKey(key)
	now := time.Now()

	var entry *CacheEntry
	var needDelete bool

	err := cm.db.View(func(tx *bbolt.Tx) error {
		b := tx.Bucket([]byte(bucketName))
		if b == nil {
			return nil
		}

		raw := b.Get(itemKey)
		if raw == nil {
			return nil
		}

		statusCode, timestamp, expiresAt, ok := decodeEntryHeader(raw)
		if !ok {
			needDelete = true
			return nil
		}

		if expiresAt <= 0 || !now.Before(time.Unix(expiresAt, 0)) {
			needDelete = true
			return nil
		}

		body, err := gunzipBytes(raw[entryHeaderSize:])
		if err != nil {
			needDelete = true
			return fmt.Errorf("解压缓存数据失败: %w", err)
		}

		entry = &CacheEntry{
			ResponseBody: body,
			StatusCode:   statusCode,
			Timestamp:    timestamp,
			ExpiresAt:    expiresAt,
			Namespace:    bucketName,
		}
		return nil
	})

	if err != nil {
		slog.Error("读取缓存失败", "key", key, "error", err)
	}

	if needDelete {
		slog.Debug("缓存已过期或损坏，清理条目", "key", key)
		_ = cm.Delete(key)
		return nil, false
	}

	if entry == nil {
		slog.Debug("缓存未命中", "key", key)
		return nil, false
	}

	slog.Debug("缓存命中", "key", key)
	return entry, true
}

// Set 写入缓存数据（内部以 gzip 压缩存储，不落盘请求体）。
func (cm *CacheManager) Set(
	key string,
	namespace string,
	responseBody []byte,
	statusCode int,
	expiresAt time.Time,
) error {
	if !expiresAt.After(time.Now()) {
		return fmt.Errorf("缓存过期时间必须晚于当前时间")
	}
	if statusCode < 0 || statusCode > math.MaxUint16 {
		return fmt.Errorf("非法 HTTP 状态码: %d", statusCode)
	}

	bucketName, itemKey := cm.splitKey(key)
	if resolved := cm.ResolveNamespace(namespace); resolved != "" && bucketName == cm.defaultNamespace && !strings.Contains(key, ":") {
		bucketName = resolved
	}

	encoded, err := encodeEntry(statusCode, time.Now().Unix(), expiresAt.Unix(), responseBody)
	if err != nil {
		return fmt.Errorf("编码缓存条目失败: %w", err)
	}

	err = cm.db.Update(func(tx *bbolt.Tx) error {
		b, err := tx.CreateBucketIfNotExists([]byte(bucketName))
		if err != nil {
			return err
		}
		return b.Put(itemKey, encoded)
	})
	if err != nil {
		slog.Error("写入缓存失败", "key", key, "error", err)
		return fmt.Errorf("写入缓存失败: %w", err)
	}

	slog.Debug("缓存写入成功",
		"key", key,
		"namespace", bucketName,
		"expires_at", expiresAt.Unix(),
		"status_code", statusCode,
		"raw_size", len(responseBody),
		"stored_size", len(encoded))

	return nil
}

// Delete 删除指定缓存条目。
func (cm *CacheManager) Delete(key string) error {
	bucketName, itemKey := cm.splitKey(key)

	err := cm.db.Update(func(tx *bbolt.Tx) error {
		b := tx.Bucket([]byte(bucketName))
		if b == nil {
			return nil
		}
		return b.Delete(itemKey)
	})
	if err != nil {
		slog.Error("删除缓存失败", "key", key, "error", err)
		return fmt.Errorf("删除缓存失败: %w", err)
	}
	return nil
}

// RunGC 扫描并清理已过期或损坏的缓存条目。
func (cm *CacheManager) RunGC() (int, error) {
	now := time.Now()
	var expired []expiredKey

	err := cm.db.View(func(tx *bbolt.Tx) error {
		return tx.ForEach(func(bucketName []byte, b *bbolt.Bucket) error {
			return b.ForEach(func(k, v []byte) error {
				_, _, expiresAt, ok := decodeEntryHeader(v)
				if !ok || expiresAt <= 0 || !now.Before(time.Unix(expiresAt, 0)) {
					expired = append(expired, expiredKey{
						bucket: bytes.Clone(bucketName),
						key:    bytes.Clone(k),
					})
				}
				return nil
			})
		})
	})
	if err != nil {
		slog.Error("扫描过期缓存失败", "error", err)
		return 0, err
	}

	if len(expired) == 0 {
		slog.Debug("缓存过期扫描完成，无过期条目")
		return 0, nil
	}

	deleted := 0
	touchedBuckets := make(map[string]struct{})

	err = cm.db.Update(func(tx *bbolt.Tx) error {
		checkNow := time.Now()
		for _, item := range expired {
			b := tx.Bucket(item.bucket)
			if b == nil {
				continue
			}
			v := b.Get(item.key)
			if v == nil {
				continue
			}
			// 写事务内复查，避免误删并发刚刚刷新的条目
			_, _, expiresAt, ok := decodeEntryHeader(v)
			if ok && expiresAt > 0 && checkNow.Before(time.Unix(expiresAt, 0)) {
				continue
			}
			if err := b.Delete(item.key); err != nil {
				return err
			}
			deleted++
			touchedBuckets[string(item.bucket)] = struct{}{}
		}

		for bucketName := range touchedBuckets {
			b := tx.Bucket([]byte(bucketName))
			if b != nil {
				if k, _ := b.Cursor().First(); k == nil {
					if err := tx.DeleteBucket([]byte(bucketName)); err != nil {
						return err
					}
				}
			}
		}
		return nil
	})
	if err != nil {
		slog.Error("清理过期缓存失败", "error", err)
		return deleted, err
	}

	if deleted > 0 {
		var fileSize int64
		if info, statErr := os.Stat(cm.dbFilePath); statErr == nil {
			fileSize = info.Size()
		}
		slog.Info("缓存过期清理完成", "deleted_keys", deleted, "db_size_bytes", fileSize)
	}
	return deleted, nil
}

// StartGCRoutine 启动可优雅停止的后台过期清理协程。
func (cm *CacheManager) StartGCRoutine() {
	cm.startOnce.Do(func() {
		cm.wg.Add(1)
		go func() {
			defer cm.wg.Done()

			ticker := time.NewTicker(cm.gcInterval)
			defer ticker.Stop()

			for {
				select {
				case <-ticker.C:
					_, _ = cm.RunGC()
				case <-cm.stopCh:
					return
				}
			}
		}()

		slog.Info("缓存定时清理协程已启动", "gc_interval", cm.gcInterval.String())
	})
}

func encodeEntry(statusCode int, timestamp, expiresAt int64, body []byte) ([]byte, error) {
	var buf bytes.Buffer
	var header [entryHeaderSize]byte
	header[0] = entryFormatVersion
	binary.BigEndian.PutUint16(header[1:3], uint16(statusCode))
	binary.BigEndian.PutUint64(header[3:11], uint64(timestamp))
	binary.BigEndian.PutUint64(header[11:19], uint64(expiresAt))
	buf.Write(header[:])

	gz := gzip.NewWriter(&buf)
	if _, err := gz.Write(body); err != nil {
		_ = gz.Close()
		return nil, err
	}
	if err := gz.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func decodeEntryHeader(raw []byte) (statusCode int, timestamp, expiresAt int64, ok bool) {
	if len(raw) < entryHeaderSize || raw[0] != entryFormatVersion {
		return 0, 0, 0, false
	}
	statusCode = int(binary.BigEndian.Uint16(raw[1:3]))
	timestamp = int64(binary.BigEndian.Uint64(raw[3:11]))
	expiresAt = int64(binary.BigEndian.Uint64(raw[11:19]))
	return statusCode, timestamp, expiresAt, true
}

func gunzipBytes(compressed []byte) ([]byte, error) {
	r, err := gzip.NewReader(bytes.NewReader(compressed))
	if err != nil {
		return nil, err
	}
	defer r.Close()
	return io.ReadAll(r)
}
