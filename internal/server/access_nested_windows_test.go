//go:build windows

package server

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// Windows 8.3 短名必须解析回长名后再匹配 accessTables，否则精确规则可被绕过。
func TestHiddenLongFileShortNameBlocked(t *testing.T) {
	root := t.TempDir()
	longPath := filepath.Join(root, "verysecretfilename.bin")
	if err := os.WriteFile(longPath, []byte("TOPSECRET"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".ghs.yml"),
		[]byte("accessTables:\n- regex: '^verysecretfilename[.]bin$'\n  allow: false\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	short := windowsShortPath(t, longPath)
	shortBase := filepath.Base(short)
	if shortBase == filepath.Base(longPath) {
		t.Skip("volume did not generate an 8.3 short name")
	}

	s := NewHTTPStaticServer(root, true)
	for _, target := range []string{"/verysecretfilename.bin", "/" + shortBase} {
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, httptest.NewRequest("GET", target, nil))
		if rec.Code == http.StatusOK {
			t.Errorf("GET %s served hidden file (status %d)", target, rec.Code)
		}
	}
}

func windowsShortPath(t *testing.T, path string) string {
	t.Helper()
	long, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]uint16, 32768)
	n, err := syscall.GetShortPathName(long, &buf[0], uint32(len(buf)))
	if err != nil || n == 0 {
		t.Skipf("GetShortPathName failed: %v", err)
	}
	return syscall.UTF16ToString(buf[:n])
}
