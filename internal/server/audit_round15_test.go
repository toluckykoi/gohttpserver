package server

import (
	"archive/zip"
	"bytes"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func newUploadRequest(t *testing.T, fieldName, fileName string, content []byte, fields map[string]string) *http.Request {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, err := mw.CreateFormFile(fieldName, fileName)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fw.Write(content); err != nil {
		t.Fatal(err)
	}
	for k, v := range fields {
		if err := mw.WriteField(k, v); err != nil {
			t.Fatal(err)
		}
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("POST", "/", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	return req
}

// 文件夹上传的 path 会把文件写入子目录：目标目录自身的 upload:false 必须生效。
func TestUploadPathHonorsTargetDirConfig(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "store"), 0o755); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(root, ".ghs.yml"), []byte("upload: true\n"), 0o644)
	os.WriteFile(filepath.Join(root, "store", ".ghs.yml"), []byte("upload: false\n"), 0o644)
	s := NewHTTPStaticServer(root, true)

	req := newUploadRequest(t, "file", "pwn.txt", []byte("owned"), map[string]string{"path": "store/pwn.txt"})
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)

	if rec.Code != http.StatusForbidden {
		t.Fatalf("upload into upload:false dir = %d, want 403 (body=%s)", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(filepath.Join(root, "store", "pwn.txt")); !os.IsNotExist(err) {
		t.Fatalf("blocked upload was written: %v", err)
	}
}

// 解压条目的目标目录可能位于子目录：必须逐条按目标目录鉴权。
func TestUnzipHonorsTargetDirConfig(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "store"), 0o755); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(root, ".ghs.yml"), []byte("upload: true\n"), 0o644)
	os.WriteFile(filepath.Join(root, "store", ".ghs.yml"), []byte("upload: false\n"), 0o644)

	var zbuf bytes.Buffer
	zw := zip.NewWriter(&zbuf)
	fw, err := zw.Create("store/unzipped.txt")
	if err != nil {
		t.Fatal(err)
	}
	io.WriteString(fw, "owned")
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
	if _, err := os.Stat(filepath.Join(root, "store", "unzipped.txt")); !os.IsNotExist(err) {
		t.Fatalf("unzip bypassed subdir upload:false: %v", err)
	}
}

// accessTables 隐藏的目录不能通过 json 列表直接枚举内容。
func TestHiddenDirectoryListingBlocked(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "private"), 0o755); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(root, "private", "f.txt"), []byte("x"), 0o644)
	os.WriteFile(filepath.Join(root, ".ghs.yml"),
		[]byte("accessTables:\n- regex: private\n  allow: false\n"), 0o644)
	s := NewHTTPStaticServer(root, true)

	for _, target := range []string{"/private?json=true", "/private"} {
		req := httptest.NewRequest("GET", target, nil)
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404", target, rec.Code)
		}
	}
}
