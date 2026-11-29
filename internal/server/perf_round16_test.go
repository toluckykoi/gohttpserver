package server

import (
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

// 目录列表 JSON 是高频率热路径（前端每次切换目录都会调用）。基准固化 1000 个文件的
// 单目录场景，便于评估访问配置读取、条目构造与序列化的开销。
func BenchmarkJSONList1000Files(b *testing.B) {
	root := b.TempDir()
	for i := 0; i < 1000; i++ {
		name := filepath.Join(root, fmt.Sprintf("file-%04d.txt", i))
		if err := os.WriteFile(name, []byte("x"), 0o644); err != nil {
			b.Fatal(err)
		}
	}
	s := NewHTTPStaticServer(root, true)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest("GET", "/?json=true", nil)
		rec := httptest.NewRecorder()
		s.hJSONList(rec, req)
		if rec.Code != 200 {
			b.Fatalf("status = %d", rec.Code)
		}
	}
}
