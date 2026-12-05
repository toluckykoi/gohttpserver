package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/codeskyblue/gohttpserver/internal/auth"
)

// requestPermissions 把目录列表需要的三个权限合并成一次会话解码，但其结果必须与
// 分别调用 canUpload/canDelete/canEdit 完全一致，尤其是 token 与登录会话并存的边界。
func TestRequestPermissionsMatchesIndividualChecks(t *testing.T) {
	conf := AccessConf{
		Upload: false,
		Delete: false,
		Edit:   false,
		Users: []UserControl{
			{Email: "u@example.com", Upload: true, Delete: true, Edit: true, Token: "tok"},
			{Email: "other@example.com", Upload: true, Delete: false, Edit: false, Token: "other"},
		},
	}

	newRequest := func(t *testing.T, login bool, token string) *http.Request {
		t.Helper()
		target := "/?json=true"
		if token != "" {
			target += "&token=" + token
		}
		req := httptest.NewRequest("GET", target, nil)
		if !login {
			return req
		}
		session, err := auth.Store.Get(req, auth.DefaultSessionName)
		if err != nil {
			t.Fatal(err)
		}
		session.Values["user"] = &auth.UserInfo{Email: "u@example.com"}
		rec := httptest.NewRecorder()
		if err := session.Save(req, rec); err != nil {
			t.Fatal(err)
		}
		for _, cookie := range rec.Result().Cookies() {
			req.AddCookie(cookie)
		}
		return req
	}

	cases := []struct {
		name  string
		login bool
		token string
	}{
		{"anonymous", false, ""},
		{"valid token", false, "tok"},
		{"unknown token", false, "nope"},
		{"logged in", true, ""},
		{"logged in with unknown token", true, "nope"},
		{"logged in with valid token", true, "tok"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := newRequest(t, tc.login, tc.token)
			upload, del, edit := conf.requestPermissions(req)
			if want := conf.canUpload(req); upload != want {
				t.Errorf("upload = %v, want %v", upload, want)
			}
			if want := conf.canDelete(req); del != want {
				t.Errorf("delete = %v, want %v", del, want)
			}
			if want := conf.canEdit(req); edit != want {
				t.Errorf("edit = %v, want %v", edit, want)
			}
		})
	}
}

type extraInfoFakeInfo struct {
	size int64
	mod  time.Time
}

func (i extraInfoFakeInfo) Name() string       { return "fake.apk" }
func (i extraInfoFakeInfo) Size() int64        { return i.size }
func (i extraInfoFakeInfo) Mode() os.FileMode  { return 0o644 }
func (i extraInfoFakeInfo) ModTime() time.Time { return i.mod }
func (i extraInfoFakeInfo) IsDir() bool        { return false }
func (i extraInfoFakeInfo) Sys() any           { return nil }

// APK/IPA 元数据解析需要打开 zip；同 (路径, size, mtime) 的重复请求应复用结果。
func TestCachedExtraInfoReusesAndInvalidatesByStat(t *testing.T) {
	key := filepath.Join(t.TempDir(), "app.apk")
	base := time.Now()
	fi := extraInfoFakeInfo{size: 10, mod: base}

	var calls atomic.Int32
	parse := func() any {
		calls.Add(1)
		return "metadata"
	}
	if got := cachedExtraInfo(key, fi, parse); got != "metadata" {
		t.Fatalf("first parse = %v", got)
	}
	if got := cachedExtraInfo(key, fi, parse); got != "metadata" {
		t.Fatalf("cached parse = %v", got)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("parse called %d times, want 1 for unchanged file", got)
	}

	changed := extraInfoFakeInfo{size: 11, mod: base.Add(time.Second)}
	if got := cachedExtraInfo(key, changed, parse); got != "metadata" {
		t.Fatalf("parse after stat change = %v", got)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("parse called %d times, want 2 after stat change", got)
	}
}

// 目录列表的 URL 键只规范化一次；子目录（含尾斜杠请求）仍要输出 "sub/file" 形式。
func TestJSONListSubdirPathKeys(t *testing.T) {
	root := t.TempDir()
	sub := filepath.Join(root, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "a.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	s := NewHTTPStaticServer(root, true)

	for _, target := range []string{"/sub?json=true", "/sub/?json=true"} {
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, httptest.NewRequest("GET", target, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s -> %d: %s", target, rec.Code, rec.Body.String())
		}
		var out struct {
			Files []HTTPFileInfo `json:"files"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("%s: bad JSON: %v", target, err)
		}
		if len(out.Files) != 1 || out.Files[0].Path != "sub/a.txt" || out.Files[0].Name != "a.txt" {
			t.Fatalf("%s: files = %+v, want one sub/a.txt entry", target, out.Files)
		}
	}
}

// 共享根被外部替换成普通文件时，不能把根路径本身当文件下载出去。
func TestHIndexRootAsFileIsNotFound(t *testing.T) {
	root := filepath.Join(t.TempDir(), "share")
	if err := os.WriteFile(root, []byte("must not be served"), 0o644); err != nil {
		t.Fatal(err)
	}
	s := NewHTTPStaticServer(root, true)

	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("GET / when root is a file -> %d, want 404 (body=%q)", rec.Code, rec.Body.String())
	}
}

// 8.3 短名序号可能达到两位（GHS~10.YML），必须与 webdav/zipx 的判定一致。
func TestAccessConfShortNameMultiDigit(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("8.3 short-name aliases only exist on Windows")
	}
	for _, name := range []string{"GHS~1.YML", "GHS~10.YML", "GHS~10.YAML"} {
		if !isAccessConfName(name) {
			t.Errorf("isAccessConfName(%q) = false, want true", name)
		}
	}
	for _, name := range []string{"GHS~10.TXT", "readme~1.md"} {
		if isAccessConfName(name) {
			t.Errorf("isAccessConfName(%q) = true, want false", name)
		}
	}
}
