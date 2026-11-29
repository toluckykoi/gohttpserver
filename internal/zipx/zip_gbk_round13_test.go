package zipx

import (
	"archive/zip"
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
)

// GBK 条目名只能解码条目本身，不能把 UTF-8 的 dest 一起交给 GB18030 解码器。
// 旧实现解码整个绝对路径，中文 dest 会被静默转成乱码，解压直接失败或落错目录。
func TestUnzipGBKNameWithUnicodeDest(t *testing.T) {
	// "中文.txt" 的 GBK 字节，且不是合法 UTF-8（bit 11 未置位即按 GBK 处理）。
	gbkName := string([]byte{0xD6, 0xD0, 0xCE, 0xC4, '.', 't', 'x', 't'})

	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.CreateHeader(&zip.FileHeader{Name: gbkName, Method: zip.Deflate})
	if err != nil {
		t.Fatalf("create header: %v", err)
	}
	if _, err := w.Write([]byte("hello-gbk")); err != nil {
		t.Fatalf("write entry: %v", err)
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("close zip: %v", err)
	}

	// 前置条件：归档确实没有 UTF-8 标志，否则走不到 GBK 分支。
	zr, err := zip.NewReader(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
	if err != nil {
		t.Fatalf("read zip: %v", err)
	}
	if len(zr.File) != 1 || zr.File[0].Flags&(1<<11) != 0 {
		t.Fatalf("test archive precondition failed: %#v", zr.File)
	}

	zipPath := filepath.Join(t.TempDir(), "gbk.zip")
	if err := os.WriteFile(zipPath, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(t.TempDir(), "中文目录")
	if err := os.MkdirAll(dest, 0o755); err != nil {
		t.Fatal(err)
	}

	if err := UnzipFile(context.Background(), zipPath, dest, nil); err != nil {
		t.Fatalf("unzip GBK archive into unicode dest: %v", err)
	}

	data, err := os.ReadFile(filepath.Join(dest, "中文.txt"))
	if err != nil {
		t.Fatalf("expected decoded entry under dest: %v", err)
	}
	if string(data) != "hello-gbk" {
		t.Fatalf("entry content = %q, want hello-gbk", data)
	}
}
