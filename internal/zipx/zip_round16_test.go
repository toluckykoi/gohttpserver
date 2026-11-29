package zipx

import (
	"archive/zip"
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// 第 16 轮审计回归：解压只做词法校验且原样落盘归档 mode。

func TestRound16UnzipRejectsProtectedDirectorySegment(t *testing.T) {
	dest := t.TempDir()
	zipPath := buildRound8Zip(t, map[string]string{
		".ghs.yml/inner.txt":      "EVIL",
		"sub/.ghs.yaml/inner.txt": "EVIL",
		"normal.txt":              "ok",
	})
	if err := UnzipFile(context.Background(), zipPath, dest, nil); err != nil {
		t.Fatalf("UnzipFile: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(dest, ".ghs.yml")); !os.IsNotExist(err) {
		t.Errorf(".ghs.yml directory was created: err=%v", err)
	}
	if _, err := os.Lstat(filepath.Join(dest, "sub", ".ghs.yaml")); !os.IsNotExist(err) {
		t.Errorf(".ghs.yaml directory was created under sub: err=%v", err)
	}
	if got, err := os.ReadFile(filepath.Join(dest, "normal.txt")); err != nil || string(got) != "ok" {
		t.Errorf("normal entry missing: %q err=%v", got, err)
	}
}

func TestRound16UnzipRefusesSymlinkParent(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation requires privileges on Windows")
	}
	outside := t.TempDir()
	dest := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(dest, "www")); err != nil {
		t.Fatal(err)
	}
	zipPath := buildRound8Zip(t, map[string]string{"www/pwned.txt": "pwned"})
	err := UnzipFile(context.Background(), zipPath, dest, nil)
	if err == nil {
		t.Fatal("UnzipFile accepted an entry whose parent is a symlink")
	}
	if _, statErr := os.Lstat(filepath.Join(outside, "pwned.txt")); !os.IsNotExist(statErr) {
		t.Errorf("file escaped through symlink: err=%v", statErr)
	}
}

func TestRound16UnzipStripsSpecialModeBits(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix permission bits are not meaningful on Windows")
	}
	dest := t.TempDir()
	zipPath := filepath.Join(t.TempDir(), "mode.zip")
	f, err := os.Create(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	h := &zip.FileHeader{Name: "tool.sh", Method: zip.Deflate}
	h.SetMode(0o4755)
	w, err := zw.CreateHeader(h)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("#!/bin/sh\n")); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	if err := UnzipFile(context.Background(), zipPath, dest, nil); err != nil {
		t.Fatalf("UnzipFile: %v", err)
	}
	info, err := os.Lstat(filepath.Join(dest, "tool.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&os.ModeSetuid != 0 || info.Mode()&os.ModeSetgid != 0 {
		t.Errorf("special bits survived unzip: %v", info.Mode())
	}
	if info.Mode().Perm() != 0o755 {
		t.Errorf("perm = %o, want 755", info.Mode().Perm())
	}
}
