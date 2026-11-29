package server

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// fetch 只需要 url/to 两个短字段；无上限的表单解析会把请求体整段缓冲到内存/临时目录。
// 这里直接驱动 handler，确认超限在拨号前就被 413 拒绝。
func TestFetchRejectsOversizedFormBody(t *testing.T) {
	s := NewHTTPStaticServer(t.TempDir(), true)
	s.Upload = true

	body := "url=http://example.com/&to=x&pad=" + strings.Repeat("a", 128<<10)
	req := httptest.NewRequest(http.MethodPost, "/-/fetch/", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()

	s.hFetch(rec, req)

	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized fetch body = %d, want %d; body %q", rec.Code, http.StatusRequestEntityTooLarge, rec.Body.String())
	}
}

// 正常大小的表单应通过体积检查，继续走到 URL 校验阶段（而不是被误判为超限）。
func TestFetchAcceptsSmallFormBody(t *testing.T) {
	s := NewHTTPStaticServer(t.TempDir(), true)
	s.Upload = true

	body := "url=ftp://example.com/x&to=x"
	req := httptest.NewRequest(http.MethodPost, "/-/fetch/", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()

	s.hFetch(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("ftp fetch = %d, want 400; body %q", rec.Code, rec.Body.String())
	}
}

// 并发首次 /-/info 请求同一文件时必须共享结果，且不能因 singleflight 返回零值。
func TestComputeFileHashCachedConcurrent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "large.bin")
	if err := os.WriteFile(path, []byte(strings.Repeat("hash-me-", 128)), 0600); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	const n = 32
	type result struct {
		md5, sha string
	}
	results := make([]result, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			m5, s2 := computeFileHashCached(path, fi)
			results[i] = result{m5, s2}
		}(i)
	}
	wg.Wait()

	for i, got := range results {
		if got.md5 == "" || got.sha == "" {
			t.Fatalf("goroutine %d got empty hash: %+v", i, got)
		}
		if got != results[0] {
			t.Fatalf("goroutine %d hash mismatch: %+v vs %+v", i, got, results[0])
		}
	}
}
