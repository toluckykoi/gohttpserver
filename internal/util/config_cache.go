package util

import (
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// ParseFunc 把文件原始字节解析为 T 类型值。
type ParseFunc[T any] func(data []byte) (*T, error)

// FileCache 按 mtime 失效缓存文件解析结果；为避开与 server 包的 import 循环而做成泛型。
type FileCache[T any] struct {
	mu          sync.RWMutex
	cache       map[string]*cachedEntry[T]
	parse       ParseFunc[T]
	negativeTTL time.Duration
	// maxEntries 限制缓存条目数：未认证请求可用任意长的不存在路径填充负缓存，
	// 无上限会让内存随请求无限增长（见 audit round 15）。
	maxEntries int
	// ring/cursor 提供 O(1) 均摊淘汰，做法与 server 的哈希缓存一致。
	ring   []string
	cursor int
}

const (
	defaultFileCacheMaxEntries = 1024
	// 超长路径（多由攻击者构造）不缓存，避免少量条目占用大量内存。
	maxFileCacheKeyLen = 4096
)

type cachedEntry[T any] struct {
	value   *T
	modTime time.Time
	// value 为 nil 时表示负缓存（文件不存在），在 missingUntil 之前不再 stat。
	missingUntil time.Time
}

// NewFileCache 创建缓存。
func NewFileCache[T any](parse ParseFunc[T]) *FileCache[T] {
	return &FileCache[T]{
		cache:      make(map[string]*cachedEntry[T]),
		parse:      parse,
		maxEntries: defaultFileCacheMaxEntries,
		ring:       make([]string, defaultFileCacheMaxEntries),
	}
}

// storeLocked 写入缓存并按环形槽位淘汰最旧 key；调用方必须持有写锁。
func (c *FileCache[T]) storeLocked(key string, entry *cachedEntry[T]) {
	if len(key) > maxFileCacheKeyLen {
		// 超长 key 不缓存，但仍返回本次解析结果。
		return
	}
	if c.maxEntries > 0 {
		if _, exists := c.cache[key]; !exists {
			slot := c.cursor % c.maxEntries
			c.cursor++
			if len(c.cache) >= c.maxEntries {
				// 环形槽位可能已被 Invalidate/SetNegativeTTL 删除而成为陈旧引用，
				// 从当前槽位起找第一个仍存活的 key 淘汰，并复用它的槽位；
				// 全部陈旧时兜底删任意一项，保证 cache 长度不会无限增长。
				evictSlot := -1
				for i := 0; i < c.maxEntries; i++ {
					idx := (slot + i) % c.maxEntries
					old := c.ring[idx]
					if old == "" {
						continue
					}
					if _, ok := c.cache[old]; ok {
						evictSlot = idx
						break
					}
					c.ring[idx] = ""
				}
				if evictSlot >= 0 {
					delete(c.cache, c.ring[evictSlot])
					slot = evictSlot
				} else {
					for old := range c.cache {
						delete(c.cache, old)
						break
					}
					for i := 0; i < c.maxEntries; i++ {
						idx := (slot + i) % c.maxEntries
						if c.ring[idx] == "" {
							slot = idx
							break
						}
					}
				}
			}
			c.ring[slot] = key
		}
	}
	c.cache[key] = entry
}

// SetNegativeTTL 设置「文件不存在」结果的缓存时长；d<=0 关闭负缓存并清除已有负项。
// 目录链上每层都要探测一次 .ghs.yml，负缓存能显著减少高频请求下的无效 stat 系统调用。
func (c *FileCache[T]) SetNegativeTTL(d time.Duration) {
	c.mu.Lock()
	c.negativeTTL = d
	if d <= 0 {
		for key, entry := range c.cache {
			if entry.value == nil {
				delete(c.cache, key)
			}
		}
	}
	c.mu.Unlock()
}

// Get 返回 filePath 的缓存值；文件不存在时按 negativeTTL 缓存否定结果，
// mtime 变化则重新解析并刷新。
func (c *FileCache[T]) Get(filePath string) (*T, error) {
	key := filepath.Clean(filePath)

	c.mu.RLock()
	entry, ok := c.cache[key]
	c.mu.RUnlock()
	if ok && entry.value == nil && time.Now().Before(entry.missingUntil) {
		return nil, &os.PathError{Op: "stat", Path: key, Err: os.ErrNotExist}
	}

	info, err := os.Stat(key)
	if err != nil {
		if os.IsNotExist(err) {
			c.mu.Lock()
			if c.negativeTTL > 0 {
				c.storeLocked(key, &cachedEntry[T]{missingUntil: time.Now().Add(c.negativeTTL)})
			} else {
				delete(c.cache, key)
			}
			c.mu.Unlock()
		}
		return nil, err
	}
	modTime := info.ModTime()

	c.mu.RLock()
	entry, ok = c.cache[key]
	c.mu.RUnlock()

	if ok && entry.value != nil && modTime.Equal(entry.modTime) {
		return entry.value, nil
	}

	if c.parse == nil {
		return nil, os.ErrInvalid
	}

	data, err := os.ReadFile(key)
	if err != nil {
		// 读取失败（EISDIR/EACCES 等）同样进负缓存：上传者可造出名为 .ghs.yml
		// 的目录，若每次请求都重读，会把日志和磁盘 I/O 放大成可远程触发的洪水。
		c.storeNegative(key)
		return nil, err
	}

	value, err := c.parse(data)
	if err != nil {
		Logger().Warn("failed to parse cached file", ErrorAttr(err), slog.String("file", key))
		c.storeNegative(key)
		return nil, err
	}

	c.mu.Lock()
	c.storeLocked(key, &cachedEntry[T]{
		value:   value,
		modTime: modTime,
	})
	c.mu.Unlock()

	return value, nil
}

// storeNegative 把一次读取/解析失败记录为短 TTL 的否定缓存（negativeTTL<=0 时仅清除旧条目）。
func (c *FileCache[T]) storeNegative(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.negativeTTL > 0 {
		c.storeLocked(key, &cachedEntry[T]{missingUntil: time.Now().Add(c.negativeTTL)})
		return
	}
	delete(c.cache, key)
}

// Invalidate 从缓存中移除单个路径。
func (c *FileCache[T]) Invalidate(filePath string) {
	key := filepath.Clean(filePath)
	c.mu.Lock()
	delete(c.cache, key)
	c.mu.Unlock()
}

// InvalidateAll 清空整个缓存。
func (c *FileCache[T]) InvalidateAll() {
	c.mu.Lock()
	c.cache = make(map[string]*cachedEntry[T])
	for i := range c.ring {
		c.ring[i] = ""
	}
	c.cursor = 0
	c.mu.Unlock()
}
