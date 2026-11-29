package util

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func newStringFileCache() *FileCache[string] {
	return NewFileCache(func(data []byte) (*string, error) {
		s := string(data)
		return &s, nil
	})
}

// 负缓存：文件不存在的结果在 TTL 内直接复用，不再 stat；
// 文件出现后最多延迟 TTL 生效，避免每次请求在目录链每一层都做无效 stat。
func TestFileCacheNegativeTTL(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing.yml")
	cache := newStringFileCache()
	cache.SetNegativeTTL(50 * time.Millisecond)

	if _, err := cache.Get(path); !os.IsNotExist(err) {
		t.Fatalf("first Get error = %v, want IsNotExist", err)
	}

	if err := os.WriteFile(path, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	// TTL 内仍观察到否定结果（缓存命中，未 stat）。
	if _, err := cache.Get(path); !os.IsNotExist(err) {
		t.Fatalf("Get within negative TTL error = %v, want IsNotExist", err)
	}

	time.Sleep(80 * time.Millisecond)
	got, err := cache.Get(path)
	if err != nil {
		t.Fatalf("Get after negative TTL: %v", err)
	}
	if got == nil || *got != "hello" {
		t.Fatalf("Get after negative TTL = %v, want hello", got)
	}
}

// 关闭负缓存必须立即清除已有负项，而不是等 TTL 自然过期。
func TestFileCacheNegativeTTLDisabled(t *testing.T) {
	path := filepath.Join(t.TempDir(), "conf.yml")
	cache := newStringFileCache()
	cache.SetNegativeTTL(time.Hour)

	if _, err := cache.Get(path); !os.IsNotExist(err) {
		t.Fatalf("Get error = %v, want IsNotExist", err)
	}
	cache.SetNegativeTTL(0)
	if err := os.WriteFile(path, []byte("fresh"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := cache.Get(path)
	if err != nil {
		t.Fatalf("Get after disabling negative cache: %v", err)
	}
	if got == nil || *got != "fresh" {
		t.Fatalf("Get after disabling negative cache = %v, want fresh", got)
	}
}

// 正缓存仍按 mtime 失效，负缓存不能影响已有的正常路径。
func TestFileCachePositiveStillHonorsModTime(t *testing.T) {
	path := filepath.Join(t.TempDir(), "conf.yml")
	cache := newStringFileCache()
	cache.SetNegativeTTL(time.Hour)

	if err := os.WriteFile(path, []byte("v1"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got, err := cache.Get(path); err != nil || *got != "v1" {
		t.Fatalf("initial Get = %v, %v", got, err)
	}

	future := time.Now().Add(2 * time.Second)
	if err := os.WriteFile(path, []byte("v2"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, future, future); err != nil {
		t.Fatal(err)
	}
	if got, err := cache.Get(path); err != nil || *got != "v2" {
		t.Fatalf("Get after mtime change = %v, %v", got, err)
	}
}

// 未认证请求可用大量不存在的路径填充负缓存；容量必须有硬上限。
func TestFileCacheNegativeEntriesBounded(t *testing.T) {
	c := newStringFileCache()
	c.SetNegativeTTL(time.Minute)
	root := t.TempDir()
	for i := 0; i < defaultFileCacheMaxEntries*3; i++ {
		if _, err := c.Get(filepath.Join(root, "missing", strconv.Itoa(i), ".ghs.yml")); !os.IsNotExist(err) {
			t.Fatalf("expected not-exist, got %v", err)
		}
	}
	c.mu.RLock()
	n := len(c.cache)
	c.mu.RUnlock()
	if n > defaultFileCacheMaxEntries {
		t.Fatalf("cache grew to %d entries, want <= %d", n, defaultFileCacheMaxEntries)
	}
}

// 超长路径不进入缓存，避免单条 key 占用巨量内存。
func TestFileCacheSkipsOversizedKeys(t *testing.T) {
	c := newStringFileCache()
	c.SetNegativeTTL(time.Minute)
	long := filepath.Join(t.TempDir(), strings.Repeat("a/", maxFileCacheKeyLen), ".ghs.yml")
	if _, err := c.Get(long); err == nil {
		t.Fatal("expected stat error for oversized path")
	}
	c.mu.RLock()
	n := len(c.cache)
	c.mu.RUnlock()
	if n != 0 {
		t.Fatalf("oversized key was cached (%d entries)", n)
	}
}

// 反复写入/失效同一批 key 会让环形槽位产生陈旧引用，淘汰逻辑必须仍然有界。
func TestFileCacheBoundedAfterInvalidateChurn(t *testing.T) {
	cache := newStringFileCache()
	cache.SetNegativeTTL(time.Minute)
	for i := 0; i < 5000; i++ {
		key := "/churn/" + strconv.Itoa(i%37) + "/" + strconv.Itoa(i)
		cache.storeLocked(key, &cachedEntry[string]{missingUntil: time.Now().Add(time.Minute)})
		cache.Invalidate(key)
	}
	if len(cache.cache) > cache.maxEntries {
		t.Fatalf("cache grew to %d entries, max %d", len(cache.cache), cache.maxEntries)
	}
}

// 读取/解析失败也必须短 TTL 缓存：名为 .ghs.yml 的目录会让每次请求都 EISDIR，
// 否则低权限上传者可用".ghs.yml/x"条目把每请求日志与磁盘 I/O 放大成洪水。
func TestFileCacheNegativeTTLCoversReadErrors(t *testing.T) {
	dir := filepath.Join(t.TempDir(), ".ghs.yml")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	cache := newStringFileCache()
	cache.SetNegativeTTL(50 * time.Millisecond)

	if _, err := cache.Get(dir); err == nil || os.IsNotExist(err) {
		t.Fatalf("first Get on directory = %v, want read error", err)
	}
	// 第二次命中否定缓存，错误被归一为 ENOENT（调用方不再重复打日志）。
	if _, err := cache.Get(dir); !os.IsNotExist(err) {
		t.Fatalf("second Get within negative TTL = %v, want IsNotExist", err)
	}
}

func TestFileCacheNegativeTTLCoversParseErrors(t *testing.T) {
	path := filepath.Join(t.TempDir(), "broken.yml")
	if err := os.WriteFile(path, []byte("not: [valid"), 0o644); err != nil {
		t.Fatal(err)
	}
	bad := NewFileCache(func([]byte) (*string, error) {
		return nil, os.ErrInvalid
	})
	bad.SetNegativeTTL(50 * time.Millisecond)

	if _, err := bad.Get(path); err == nil {
		t.Fatal("first Get should surface the parse error")
	}
	if _, err := bad.Get(path); !os.IsNotExist(err) {
		t.Fatalf("second Get within negative TTL = %v, want IsNotExist", err)
	}
}
