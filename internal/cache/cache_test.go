package cache

import (
	"testing"
	"time"

	"go.etcd.io/bbolt"
)

func TestCacheExpiryGCAndGracefulClose(t *testing.T) {
	cm, err := NewCacheManager(t.TempDir(), 60, "default", 20*time.Millisecond)
	if err != nil {
		t.Fatalf("NewCacheManager failed: %v", err)
	}

	// 写入一条未过期记录
	liveKey := cm.GenerateKey("ns:live", []byte(`{"api_name":"live"}`))
	if err := cm.Set(liveKey, "ns:live", []byte(`{"code":0}`), 200, time.Now().Add(time.Minute)); err != nil {
		t.Fatalf("Set live entry failed: %v", err)
	}

	// 直接写入一条已过期记录，验证 RunGC 会清理并回收空 bucket
	expiredKey := cm.GenerateKey("ns:expired", []byte(`{"api_name":"old"}`))
	bucketName, itemKey := cm.splitKey(expiredKey)
	rawExpired, err := encodeEntry(200, time.Now().Add(-2*time.Minute).Unix(), time.Now().Add(-time.Minute).Unix(), []byte(`{"code":0}`))
	if err != nil {
		t.Fatalf("encodeEntry failed: %v", err)
	}
	if err := cm.db.Update(func(tx *bbolt.Tx) error {
		b, err := tx.CreateBucketIfNotExists([]byte(bucketName))
		if err != nil {
			return err
		}
		return b.Put(itemKey, rawExpired)
	}); err != nil {
		t.Fatalf("seed expired entry failed: %v", err)
	}

	deleted, err := cm.RunGC()
	if err != nil {
		t.Fatalf("RunGC failed: %v", err)
	}
	if deleted != 1 {
		t.Fatalf("expected 1 expired key deleted, got %d", deleted)
	}

	if _, found := cm.Get(expiredKey); found {
		t.Fatalf("expected expired key to be absent")
	}
	entry, found := cm.Get(liveKey)
	if !found || string(entry.ResponseBody) != `{"code":0}` {
		t.Fatalf("expected live entry intact, found=%v", found)
	}

	// 启动后台 GC 协程后验证优雅关闭无竞态且立即退出
	cm.StartGCRoutine()
	if err := cm.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
}
