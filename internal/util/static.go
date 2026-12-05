package util

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
)

// gzipWriterPool 复用压缩器：每次 NewWriterLevel 会分配约 1MB（defLate 状态 +
// 哈希表），SPA 首次加载要压数十个 JS/CSS，池化后热路径几乎零分配。
var gzipWriterPool = sync.Pool{
	New: func() any {
		gz, err := gzip.NewWriterLevel(io.Discard, gzip.BestSpeed)
		if err != nil {
			return nil
		}
		return gz
	},
}

var compressibleExt = []string{".js", ".mjs", ".css", ".html", ".svg", ".json", ".map", ".txt", ".ico"}

func compressiblePath(p string) bool {
	// 只比较扩展名，避免为每个静态请求把整条 URL 小写化。
	dot := strings.LastIndexByte(p, '.')
	if dot < 0 || dot < strings.LastIndexByte(p, '/') {
		return false
	}
	ext := p[dot:]
	for _, candidate := range compressibleExt {
		if strings.EqualFold(ext, candidate) {
			return true
		}
	}
	return false
}

// 内嵌前端产物在进程生命周期内不可变，压缩结果可安全地按路径缓存。
// 每次 SPA 首屏都会请求近 1MB 的 JS/CSS，重复 gzip 是纯 CPU 浪费；
// 缓存放在 StaticAssets 闭包内，测试或多次挂载互不串扰。
const (
	staticGzipCacheMaxEntries = 128
	staticGzipCacheMaxBytes   = 32 << 20
	staticGzipCacheMaxEntry   = 4 << 20
)

type cachedGzipAsset struct {
	body        []byte
	contentType string
}

type staticGzipCache struct {
	mu     sync.Mutex
	items  map[string]*cachedGzipAsset
	ring   [staticGzipCacheMaxEntries]string
	cursor int
	bytes  int
}

func (c *staticGzipCache) get(key string) *cachedGzipAsset {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.items[key]
}

// put 按环形槽位淘汰最旧条目；条目数与总字节数都有硬上限，避免异常路径撑爆内存。
func (c *staticGzipCache) put(key string, entry *cachedGzipAsset) {
	if entry == nil || len(entry.body) == 0 || len(entry.body) > staticGzipCacheMaxEntry {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.items == nil {
		c.items = make(map[string]*cachedGzipAsset)
	}
	if old, ok := c.items[key]; ok {
		c.bytes -= len(old.body)
		delete(c.items, key)
	}
	for len(c.items) >= staticGzipCacheMaxEntries || c.bytes+len(entry.body) > staticGzipCacheMaxBytes {
		slot := c.cursor % staticGzipCacheMaxEntries
		c.cursor++
		oldKey := c.ring[slot]
		c.ring[slot] = ""
		if old, ok := c.items[oldKey]; ok {
			c.bytes -= len(old.body)
			delete(c.items, oldKey)
			continue
		}
		// 环形槽位可能已被同一 key 的重复写入覆盖，退化为删任意一项保证有界。
		if len(c.items) == 0 {
			break
		}
		for k, old := range c.items {
			c.bytes -= len(old.body)
			delete(c.items, k)
			break
		}
	}
	c.ring[c.cursor%staticGzipCacheMaxEntries] = key
	c.cursor++
	c.items[key] = entry
	c.bytes += len(entry.body)
}

// StaticAssets 为内嵌前端加 gzip（仅 GET、无 Range 且客户端接受）与 Cache-Control：
// 带内容哈希的 /assets/ 缓存一年，SPA 外壳与 favicon 名字不变而内容可能变，需重新验证。
func StaticAssets(next http.Handler) http.Handler {
	cache := &staticGzipCache{}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isHashedAsset(r.URL.Path) {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		} else {
			// 内嵌文件没有验证器可用，纯 "no-cache" 会导致每次导航都全量重新下载
			w.Header().Set("Cache-Control", "no-cache, max-age=60")
		}
		// 响应内容取决于 Accept-Encoding；identity 响应也必须声明，否则共享缓存
		// 可能把未压缩版本提供给支持 gzip 的客户端（反之亦然）。
		w.Header().Add("Vary", "Accept-Encoding")

		if r.Method != http.MethodGet || r.Header.Get("Range") != "" ||
			!acceptsGzip(r.Header.Get("Accept-Encoding")) || !compressiblePath(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}

		if cached := cache.get(r.URL.Path); cached != nil {
			h := w.Header()
			h.Set("Content-Encoding", "gzip")
			if cached.contentType != "" {
				h.Set("Content-Type", cached.contentType)
			}
			h.Del("Accept-Ranges")
			h.Set("Content-Length", strconv.Itoa(len(cached.body)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(cached.body)
			return
		}

		var gz *gzip.Writer
		if pooled, ok := gzipWriterPool.Get().(*gzip.Writer); ok && pooled != nil {
			gz = pooled
			gz.Reset(w)
		} else {
			var err error
			gz, err = gzip.NewWriterLevel(w, gzip.BestSpeed)
			if err != nil {
				next.ServeHTTP(w, r)
				return
			}
		}
		defer func() {
			gz.Reset(io.Discard)
			gzipWriterPool.Put(gz)
		}()

		capture := &bytes.Buffer{}
		gw := &gzipResponseWriter{
			ResponseWriter: w,
			gz:             gz,
			capture:        capture,
		}
		next.ServeHTTP(gw, r)
		// 仅当 handler 真正开始响应（写过状态码）时才关闭 gzip：
		// 否则 Close 会把空 gzip 流的字节写进一个没有 Content-Encoding 的空响应。
		if gw.headerSet {
			_ = gz.Close()
			if gw.statusCode == http.StatusOK {
				cache.put(r.URL.Path, &cachedGzipAsset{
					body:        capture.Bytes(),
					contentType: gw.contentType,
				})
			}
		}
	})
}

// isHashedAsset 判断路径是否指向 Vite 的内容哈希产物（/-/frontend/assets/<name>-<hash>.<ext>）。
func isHashedAsset(p string) bool {
	return strings.Contains(p, "/assets/")
}

// acceptsGzip 解析 Accept-Encoding，仅当 gzip 的 q 值大于 0 时接受。
// 注意不能按 "q=0" 子串判断：那会把 "gzip;q=0.5" 也误判为拒绝。
func acceptsGzip(header string) bool {
	for _, part := range strings.Split(header, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		params := strings.Split(part, ";")
		if !strings.EqualFold(strings.TrimSpace(params[0]), "gzip") {
			continue
		}
		q := 1.0
		for _, param := range params[1:] {
			param = strings.TrimSpace(param)
			if len(param) < 3 || (param[0] != 'q' && param[0] != 'Q') || param[1] != '=' {
				continue
			}
			if v, err := strconv.ParseFloat(strings.TrimSpace(param[2:]), 64); err == nil {
				q = v
			}
		}
		if q > 0 {
			return true
		}
	}
	return false
}

// gzipResponseWriter 压缩响应体，并去掉 http.ServeContent 可能已写入的框架头
// （压缩后 Content-Length / Accept-Ranges 不再成立）。
type gzipResponseWriter struct {
	http.ResponseWriter
	gz          *gzip.Writer
	headerSet   bool
	statusCode  int
	contentType string
	capture     *bytes.Buffer
}

func (w *gzipResponseWriter) WriteHeader(code int) {
	if !w.headerSet {
		w.headerSet = true
		w.statusCode = code
		w.contentType = w.Header().Get("Content-Type")
		h := w.Header()
		h.Del("Content-Length")
		h.Del("Accept-Ranges")
		h.Set("Content-Encoding", "gzip")
		if w.capture != nil {
			w.gz.Reset(io.MultiWriter(w.ResponseWriter, w.capture))
		}
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *gzipResponseWriter) Write(b []byte) (int, error) {
	if !w.headerSet {
		w.WriteHeader(http.StatusOK)
	}
	return w.gz.Write(b)
}

// Flush 先刷 gzip writer 再刷底层，保证流式响应及时送达。
func (w *gzipResponseWriter) Flush() {
	// gz 直接写在底层 ResponseWriter 上，必须先经过 WriteHeader 设置 Content-Encoding，
	// 否则 gzip 字节会在没有任何压缩头的情况下到达客户端。
	if !w.headerSet {
		w.WriteHeader(http.StatusOK)
	}
	_ = w.gz.Flush()
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}
