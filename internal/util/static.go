package util

import (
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
	lower := strings.ToLower(p)
	for _, ext := range compressibleExt {
		if strings.HasSuffix(lower, ext) {
			return true
		}
	}
	return false
}

// StaticAssets 为内嵌前端加 gzip（仅 GET、无 Range 且客户端接受）与 Cache-Control：
// 带内容哈希的 /assets/ 缓存一年，SPA 外壳与 favicon 名字不变而内容可能变，需重新验证。
func StaticAssets(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isHashedAsset(r.URL.Path) {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		} else {
			// 内嵌文件没有验证器可用，纯 "no-cache" 会导致每次导航都全量重新下载
			w.Header().Set("Cache-Control", "no-cache, max-age=60")
		}

		if r.Method != http.MethodGet || r.Header.Get("Range") != "" ||
			!acceptsGzip(r.Header.Get("Accept-Encoding")) || !compressiblePath(r.URL.Path) {
			next.ServeHTTP(w, r)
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

		gw := &gzipResponseWriter{ResponseWriter: w, gz: gz}
		next.ServeHTTP(gw, r)
		// 仅当 handler 真正开始响应（写过状态码）时才关闭 gzip：
		// 否则 Close 会把空 gzip 流的字节写进一个没有 Content-Encoding 的空响应。
		if gw.headerSet {
			_ = gz.Close()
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
	gz        *gzip.Writer
	headerSet bool
}

func (w *gzipResponseWriter) WriteHeader(code int) {
	if !w.headerSet {
		w.headerSet = true
		h := w.Header()
		h.Del("Content-Length")
		h.Del("Accept-Ranges")
		h.Set("Content-Encoding", "gzip")
		h.Add("Vary", "Accept-Encoding")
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
