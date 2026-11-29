package webdav

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 第 16 轮审计回归：目录级操作绕过受保护文件名、COPY 根到子树、MOVE 未加路径锁。

func round16Do(t *testing.T, srv *WebdavServer, cred, method, path, dest string, body string) *httptest.ResponseRecorder {
	t.Helper()
	var req *http.Request
	if body != "" {
		req = httptest.NewRequest(method, path, strings.NewReader(body))
	} else {
		req = httptest.NewRequest(method, path, nil)
	}
	user, pass, _ := strings.Cut(cred, ":")
	req.SetBasicAuth(user, pass)
	if dest != "" {
		req.Header.Set("Destination", dest)
		req.Header.Set("Overwrite", "T")
	}
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	return rec
}

func TestRound16DeleteDirectoryWithProtectedFileRejected(t *testing.T) {
	srv, root, cred, _ := newQuotaDavServer(t, 0)
	sub := filepath.Join(root, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, ".ghs.yml"), []byte("upload: true\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "keep.txt"), []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}

	rec := round16Do(t, srv, cred, "DELETE", "/dav/sub", "", "")
	if rec.Code == http.StatusNoContent {
		t.Fatalf("DELETE removed a directory containing .ghs.yml (status %d)", rec.Code)
	}
	if _, err := os.Stat(filepath.Join(sub, ".ghs.yml")); err != nil {
		t.Fatalf(".ghs.yml was deleted: %v", err)
	}
	if _, err := os.Stat(filepath.Join(sub, "keep.txt")); err != nil {
		t.Fatalf("directory content was deleted: %v", err)
	}
}

func TestRound16MoveDirectoryWithProtectedFileRejected(t *testing.T) {
	srv, root, cred, _ := newQuotaDavServer(t, 0)
	sub := filepath.Join(root, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, ".ghs.yml"), []byte("upload: true\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	rec := round16Do(t, srv, cred, "MOVE", "/dav/sub", "http://example.com/dav/moved", "")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("MOVE directory with .ghs.yml = %d, want 403 (body=%s)", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(filepath.Join(sub, ".ghs.yml")); err != nil {
		t.Fatalf("source directory was moved: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "moved")); !os.IsNotExist(err) {
		t.Fatalf("destination was created: %v", err)
	}
}

func TestRound16CopyRootIntoSubtreeRejected(t *testing.T) {
	srv, root, cred, _ := newQuotaDavServer(t, 0)
	if err := os.MkdirAll(filepath.Join(root, "a"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "a", "file.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	rec := round16Do(t, srv, cred, "COPY", "/dav/", "http://example.com/dav/a/b", "")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("COPY root into subtree = %d, want 403 (body=%s)", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(filepath.Join(root, "a", "b")); !os.IsNotExist(err) {
		t.Fatalf("subtree was created: %v", err)
	}
}
