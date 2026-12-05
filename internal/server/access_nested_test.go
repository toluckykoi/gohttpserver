package server

import (
	"archive/zip"
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// accessTables 隐藏目录后，其子文件不能再通过“知道完整路径”读取，也不能被打包/搜索泄露。
func TestHiddenDirectoryContentsAreInaccessible(t *testing.T) {
	root := t.TempDir()
	privateDir := filepath.Join(root, "visible", "secret")
	if err := os.MkdirAll(privateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	secretFile := filepath.Join(privateDir, "file.txt")
	if err := os.WriteFile(secretFile, []byte("TOPSECRET-CONTENT"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".ghs.yml"),
		[]byte("accessTables:\n- regex: '^secret$'\n  allow: false\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	s := NewHTTPStaticServer(root, true)
	s.Upload = true
	s.Delete = true
	s.Edit = true
	if err := s.makeIndex(); err != nil {
		t.Fatal(err)
	}

	for _, target := range []string{
		"/visible/secret/file.txt",
		"/visible/secret/file.txt?op=info",
		"/visible/secret/file.txt?op=archive",
		"/visible/secret/",
		"/visible/secret/?json=true",
	} {
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, httptest.NewRequest("GET", target, nil))
		if rec.Code != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404 (body=%q)", target, rec.Code, rec.Body.String())
		}
	}

	// 列表不能通过深路径合并泄露隐藏目录名。
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest("GET", "/?json=true", nil))
	if strings.Contains(rec.Body.String(), "secret") {
		t.Errorf("root listing leaked hidden directory: %s", rec.Body.String())
	}

	// 搜索不能返回隐藏目录下的文件。
	rec = httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest("GET", "/?json=true&search=file", nil))
	if strings.Contains(rec.Body.String(), "secret") {
		t.Errorf("search leaked hidden directory: %s", rec.Body.String())
	}

	// 打包可见父目录时不能递归带出隐藏子树。
	for name, req := range map[string]*http.Request{
		"archive-root":      httptest.NewRequest("GET", "/?op=archive", nil),
		"archive-visible":   httptest.NewRequest("GET", "/visible?op=archive", nil),
		"zip-multi-visible": httptest.NewRequest("POST", "/-/zip", strings.NewReader(`{"paths":["/visible"]}`)),
	} {
		rec = httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		for _, entry := range zipEntryNames(t, rec.Body.Bytes()) {
			if strings.Contains(entry, "secret") {
				t.Errorf("%s leaked hidden entry %q", name, entry)
			}
		}
	}

	// 写通道同样不能借可见父目录操作隐藏子树。
	if s.canWritePath(httptest.NewRequest("POST", "/visible/secret", nil), filepath.Join(privateDir, "new.txt")) {
		t.Error("canWritePath allowed writing inside a hidden directory")
	}
	rec = httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest("DELETE", "/visible/secret/file.txt", nil))
	if rec.Code != http.StatusNotFound {
		t.Errorf("DELETE hidden file = %d, want 404", rec.Code)
	}
	if _, err := os.Stat(secretFile); err != nil {
		t.Errorf("hidden file was deleted: %v", err)
	}

	// 直接访问/写被拒后，文件内容保持不可见。
	rec = httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest("GET", "/visible/secret/file.txt", nil))
	if strings.Contains(rec.Body.String(), "TOPSECRET") {
		t.Error("hidden file content leaked")
	}
}

func zipEntryNames(t *testing.T, data []byte) []string {
	t.Helper()
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatalf("zip.NewReader: %v", err)
	}
	names := make([]string, 0, len(zr.File))
	for _, f := range zr.File {
		names = append(names, f.Name)
	}
	return names
}

// 解压条目写入隐藏目录时必须被 allow 回调拒绝。
func TestUnzipCannotWriteIntoHiddenDirectory(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "visible", "secret"), 0o755); err != nil {
		t.Fatal(err)
	}
	conf := "upload: true\naccessTables:\n- regex: '^secret$'\n  allow: false\n"
	if err := os.WriteFile(filepath.Join(root, ".ghs.yml"), []byte(conf), 0o644); err != nil {
		t.Fatal(err)
	}

	var zbuf bytes.Buffer
	zw := zip.NewWriter(&zbuf)
	fw, err := zw.Create("visible/secret/pwn.txt")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fw.Write([]byte("owned")); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}

	s := NewHTTPStaticServer(root, true)
	req := newUploadRequest(t, "file", "evil.zip", zbuf.Bytes(), map[string]string{"unzip": "true"})
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code >= 300 {
		t.Fatalf("zip upload failed: %d body=%s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(filepath.Join(root, "visible", "secret", "pwn.txt")); !os.IsNotExist(err) {
		t.Fatalf("unzip wrote into hidden directory: %v", err)
	}
}

// Windows 会忽略尾部点/空格；隐藏文件的这些 URL 变体不能绕过 accessTables。
func TestHiddenFileWindowsNameVariantsBlocked(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows filename normalization only applies on Windows")
	}
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "secret.bin"), []byte("TOPSECRET"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".ghs.yml"),
		[]byte("accessTables:\n- regex: '^secret[.]bin$'\n  allow: false\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	s := NewHTTPStaticServer(root, true)

	for _, target := range []string{"/secret.bin", "/secret.bin.", "/secret.bin%20", "/SECRET.BIN", "/secret.bin::$DATA"} {
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, httptest.NewRequest("GET", target, nil))
		if rec.Code == http.StatusOK {
			t.Errorf("GET %s served hidden file (status %d, body %q)", target, rec.Code, rec.Body.String())
		}
	}
}
