package util

import (
	"bytes"
	"compress/gzip"
	"net/http"
	"net/http/httptest"
	"testing"
)

// 静态资源 gzip 曾每请求 NewWriterLevel（约 1MiB 内部状态）；池化后的基准。
func BenchmarkStaticAssetsGzip100KB(b *testing.B) {
	payload := bytes.Repeat([]byte("console.log('x');\n"), 6000) // 约 108KB
	h := StaticAssets(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/javascript")
		_, _ = w.Write(payload)
	}))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest("GET", "/-/frontend/assets/app-abc123.js", nil)
		req.Header.Set("Accept-Encoding", "gzip")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
	}
}

// 对照基线：每请求新建 gzip.Writer（池化前的行为），用于量化内存分配差异。
func BenchmarkGzipNewWriterPerRequest(b *testing.B) {
	payload := bytes.Repeat([]byte("console.log('x');\n"), 6000)
	buf := &bytes.Buffer{}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		gz, err := gzip.NewWriterLevel(buf, gzip.BestSpeed)
		if err != nil {
			b.Fatal(err)
		}
		_, _ = gz.Write(payload)
		_ = gz.Close()
		buf.Reset()
	}
}
