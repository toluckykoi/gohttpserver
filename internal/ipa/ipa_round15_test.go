package ipa

import (
	"archive/zip"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// zip64 声明尺寸 2^63 会溢出为负 int64；修复前 make([]byte, declared) 直接 panic。
func TestParseIPARejectsNegativeDeclaredSize(t *testing.T) {
	path := filepath.Join(t.TempDir(), "evil.ipa")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	hdr := &zip.FileHeader{
		Name:               "Payload/Evil.app/Info.plist",
		Method:             zip.Store,
		UncompressedSize64: 1 << 63,
		CompressedSize64:   0,
	}
	if _, err := zw.CreateRaw(hdr); err != nil {
		t.Fatalf("CreateRaw: %v", err)
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zip close: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	func() {
		defer func() {
			if r := recover(); r != nil {
				t.Fatalf("ParseIPA panicked: %v", r)
			}
		}()
		info, err := ParseIPA(path)
		if err == nil {
			t.Fatalf("expected error, got info=%+v", info)
		}
		if !strings.Contains(err.Error(), "size") {
			t.Logf("error (acceptable): %v", err)
		}
	}()
}
