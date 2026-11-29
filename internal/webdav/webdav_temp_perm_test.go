package webdav

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// WebDAV 上传走临时文件再 rename，临时文件必须按调用方传入的 perm 创建；
// os.CreateTemp 固定 0600 会让上传结果与直接落盘的 0666&^umask 不一致。
func TestCreateTempFileWithPermUsesRequestedMode(t *testing.T) {
	dir := t.TempDir()
	f, err := createTempFileWithPerm(dir, "report.txt", 0o400)
	if err != nil {
		t.Fatalf("create temp: %v", err)
	}
	name := f.Name()
	info, err := f.Stat()
	if err != nil {
		f.Close()
		t.Fatalf("stat temp: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close temp: %v", err)
	}
	t.Cleanup(func() { os.Remove(name) })

	if got := info.Mode().Perm(); got != 0o400 {
		t.Errorf("temp file mode = %o, want 400 (os.CreateTemp would force 600)", got)
	}
	if base := filepath.Base(name); !strings.HasPrefix(base, ".report.txt.davtmp-") {
		t.Errorf("temp file name = %q, want .report.txt.davtmp- prefix", base)
	}
}
