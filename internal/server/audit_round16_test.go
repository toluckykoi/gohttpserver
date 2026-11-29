package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// writeFileAtomic 不能把网页上传/编辑后的文件权限固定成 os.CreateTemp 的 0600：
// 覆盖已有文件必须沿用原权限位，否则 0755 的脚本会失去可执行位。
func TestWriteFileAtomicPreservesFileMode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX 权限位在 Windows 上没有对应语义")
	}
	root := t.TempDir()
	s := NewHTTPStaticServer(root, true)

	dst := filepath.Join(root, "run.sh")
	if err := os.WriteFile(dst, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	// WriteFile 的 perm 受 umask 影响，显式 chmod 以确保断言前提。
	if err := os.Chmod(dst, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := s.writeFileAtomic(dst, strings.NewReader("new"), 0); err != nil {
		t.Fatalf("writeFileAtomic: %v", err)
	}
	fi, err := os.Stat(dst)
	if err != nil {
		t.Fatal(err)
	}
	if got := fi.Mode().Perm(); got != 0o755 {
		t.Errorf("overwrite mode = %o, want 755 (原有权限位被 CreateTemp 的 0600 覆盖)", got)
	}
	if data, _ := os.ReadFile(dst); string(data) != "new" {
		t.Errorf("content = %q, want %q", data, "new")
	}

	// 新文件使用常规 0644，而不是 CreateTemp 的 0600。
	created := filepath.Join(root, "new.txt")
	if _, err := s.writeFileAtomic(created, strings.NewReader("x"), 0); err != nil {
		t.Fatalf("writeFileAtomic new: %v", err)
	}
	fi, err = os.Stat(created)
	if err != nil {
		t.Fatal(err)
	}
	if got := fi.Mode().Perm(); got != 0o644 {
		t.Errorf("new file mode = %o, want 644", got)
	}
}

// accessTables 隐藏的文件不能被写通道（编辑/fetch/删除）绕过：
// 目录级写权限不等于可以覆盖或删除该目录中被访问规则保护的文件。
func TestHiddenFileCannotBeOverwrittenOrDeleted(t *testing.T) {
	root := t.TempDir()
	secret := filepath.Join(root, "secret.bin")
	if err := os.WriteFile(secret, []byte("original"), 0o644); err != nil {
		t.Fatal(err)
	}
	conf := "upload: true\ndelete: true\nedit: true\n" +
		"accessTables:\n- regex: secret\\.bin\n  allow: false\n"
	if err := os.WriteFile(filepath.Join(root, ".ghs.yml"), []byte(conf), 0o644); err != nil {
		t.Fatal(err)
	}
	s := NewHTTPStaticServer(root, true)
	s.Edit = true

	// 1) PUT 编辑：必须 403，内容保持不变。
	req := httptest.NewRequest("PUT", "/secret.bin", strings.NewReader("pwned"))
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Errorf("PUT hidden file = %d, want 403 (body=%s)", rec.Code, rec.Body.String())
	}
	if data, _ := os.ReadFile(secret); string(data) != "original" {
		t.Errorf("hidden file overwritten via PUT: %q", data)
	}

	// 2) /-/fetch 目标为隐藏文件：鉴权阶段即 403，不会发起远端请求。
	form := url.Values{"url": {"http://192.0.2.1/x"}, "to": {"secret.bin"}}
	req = httptest.NewRequest("POST", "/-/fetch", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Errorf("fetch onto hidden file = %d, want 403 (body=%s)", rec.Code, rec.Body.String())
	}

	// 3) DELETE：隐藏文件应表现为不存在，且文件仍在。
	req = httptest.NewRequest("DELETE", "/secret.bin", nil)
	rec = httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Errorf("DELETE hidden file = %d, want 404 (body=%s)", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(secret); err != nil {
		t.Errorf("hidden file deleted: %v", err)
	}
}

// hInfo 的类型判定不能只看扩展名：带点的目录是目录，无扩展名的文件也不是目录。
func TestInfoTypeForDotNamedDirAndExtensionlessFile(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "v1.2"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "README"), []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}
	s := NewHTTPStaticServer(root, true)

	for _, tc := range []struct{ target, want string }{
		{"/v1.2?op=info", "dir"},
		{"/README?op=info", "text"},
	} {
		req := httptest.NewRequest("GET", tc.target, nil)
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d (body=%s)", tc.target, rec.Code, rec.Body.String())
		}
		var got FileJSONInfo
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatalf("decode %s: %v", tc.target, err)
		}
		if got.Type != tc.want {
			t.Errorf("%s type = %q, want %q", tc.target, got.Type, tc.want)
		}
	}
}
