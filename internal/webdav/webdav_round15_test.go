package webdav

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 配额内覆盖写曾因 allowedDelta 多减一次 oldSize 被判 405，并把原文件截成 0 字节。
func TestQuotaOverwriteWithinQuotaKeepsFile(t *testing.T) {
	srv, root, cred, accountID := newQuotaDavServer(t, 100)
	payload := strings.Repeat("A", 60)

	user, pass, _ := strings.Cut(cred, ":")
	put := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest("PUT", "/dav/file.bin", bytes.NewReader([]byte(payload)))
		req.SetBasicAuth(user, pass)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	if rec := put(); rec.Code != http.StatusCreated {
		t.Fatalf("first PUT = %d, want 201 (body=%s)", rec.Code, rec.Body.String())
	}
	if used := srv.usage.Get(accountID); used != 60 {
		t.Fatalf("usage after first PUT = %d, want 60", used)
	}

	if err := os.Chmod(filepath.Join(root, "file.bin"), 0o600); err != nil {
		t.Fatal(err)
	}
	rec := put()
	if rec.Code < 200 || rec.Code >= 300 {
		t.Fatalf("overwrite within quota = %d, want 2xx (body=%s)", rec.Code, rec.Body.String())
	}
	if info, err := os.Stat(filepath.Join(root, "file.bin")); err != nil {
		t.Fatal(err)
	} else if info.Mode().Perm() != 0o600 {
		t.Fatalf("overwrite changed mode to %o, want 0600", info.Mode().Perm())
	}
	data, err := os.ReadFile(filepath.Join(root, "file.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != payload {
		t.Fatalf("file corrupted after overwrite: %d bytes, want %d", len(data), len(payload))
	}
	if used := srv.usage.Get(accountID); used != 60 {
		t.Fatalf("usage after overwrite = %d, want 60", used)
	}
}

// COPY 目录到自身子树会在 gdav 中递归创建上千层目录，必须在入口拒绝。
func TestCopyDirectoryIntoOwnSubtreeRejected(t *testing.T) {
	srv, root, cred, _ := newQuotaDavServer(t, 0)
	user, pass, _ := strings.Cut(cred, ":")

	do := func(method, path, dest string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, nil)
		req.SetBasicAuth(user, pass)
		if dest != "" {
			req.Header.Set("Destination", dest)
			req.Header.Set("Overwrite", "T")
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	if rec := do("MKCOL", "/dav/a", ""); rec.Code != http.StatusCreated {
		t.Fatalf("MKCOL = %d (body=%s)", rec.Code, rec.Body.String())
	}
	rec := do("COPY", "/dav/a", "http://example.com/dav/a/b")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("COPY dir into subtree = %d, want 403 (body=%s)", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(filepath.Join(root, "a", "b")); !os.IsNotExist(err) {
		t.Fatalf("subtree was created: %v", err)
	}
}

// 持久化失败时必须回滚内存修改，避免接口报错但账号属性已生效。
func TestUpdateAccountRollsBackOnPersistFailure(t *testing.T) {
	st := newPerfDavState(t)
	acc, _, err := st.CreateAccount(CreateAccountRequest{Remark: "before"}, "admin")
	if err != nil {
		t.Fatal(err)
	}
	st.db.Close()

	remark := "after"
	if err := st.UpdateAccount(acc.ID, UpdateAccountRequest{Remark: &remark}); err == nil {
		t.Fatal("UpdateAccount should fail when DB is closed")
	}
	got, ok := st.accountByID(acc.ID)
	if !ok {
		t.Fatal("account disappeared")
	}
	if got.Remark != "before" {
		t.Fatalf("in-memory remark = %q, want rollback to %q", got.Remark, "before")
	}
}

// 并发删除同一路径不得把用量扣减两次。
func TestConcurrentRemoveAllAccountsOnce(t *testing.T) {
	srv, root, cred, accountID := newQuotaDavServer(t, 0)
	user, pass, _ := strings.Cut(cred, ":")
	os.WriteFile(filepath.Join(root, "dup.bin"), bytes.Repeat([]byte("x"), 40), 0o644)
	srv.usage.setUsage(accountID, 40)

	const n = 8
	done := make(chan struct{}, n)
	for i := 0; i < n; i++ {
		go func() {
			defer func() { done <- struct{}{} }()
			req := httptest.NewRequest("DELETE", "/dav/dup.bin", nil)
			req.SetBasicAuth(user, pass)
			srv.ServeHTTP(httptest.NewRecorder(), req)
		}()
	}
	for i := 0; i < n; i++ {
		<-done
	}
	if used := srv.usage.Get(accountID); used < 0 {
		t.Fatalf("usage negative: %d", used)
	}
	// 多次 DELETE 只有一个真正删到 40 字节；用量不得被重复扣成 0 以下。
	if used := srv.usage.Get(accountID); used != 0 {
		t.Fatalf("usage after concurrent delete = %d, want 0", used)
	}
}
