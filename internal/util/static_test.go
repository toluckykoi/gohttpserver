package util

import (
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// SecurityHeaders 须覆盖所有响应，包括登录页与内嵌 SPA 资源——
// 它们由文件服务包之外提供，曾完全不携带 CSP / X-Frame-Options。
func TestSecurityHeadersAppliedToEveryResponse(t *testing.T) {
	const csp = "default-src 'self'"
	h := SecurityHeaders(csp)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/-/login", nil))

	for header, want := range map[string]string{
		"Content-Security-Policy": csp,
		"X-Content-Type-Options":  "nosniff",
		"X-Frame-Options":         "DENY",
		"Referrer-Policy":         "strict-origin-when-cross-origin",
	} {
		if got := rec.Header().Get(header); got != want {
			t.Errorf("%s = %q, want %q", header, got, want)
		}
	}
	// 仅 TLS 下才发 HSTS：明文 HTTP 服务发它会把浏览器钉在无法提供的 https 上
	if got := rec.Header().Get("Strict-Transport-Security"); got != "" {
		t.Errorf("HSTS set on a non-TLS request: %q", got)
	}
}

func staticAssetServer() http.Handler {
	body := []byte(strings.Repeat("console.log('x');\n", 200))
	return StaticAssets(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/javascript")
		w.Header().Set("Content-Length", "0")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
	}))
}

func TestStaticAssetsCacheControl(t *testing.T) {
	h := staticAssetServer()

	cases := map[string]string{
		// 带内容哈希的产物文件可以永久缓存
		"/-/frontend/assets/index-DT3XY-O7.js": "public, max-age=31536000, immutable",
		// 文件名可能不变的内容必须重新验证
		"/-/frontend/favicon.png": "no-cache, max-age=60",
	}
	for path, want := range cases {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		if got := rec.Header().Get("Cache-Control"); got != want {
			t.Errorf("%s: Cache-Control = %q, want %q", path, got, want)
		}
	}
}

func TestStaticAssetsGzip(t *testing.T) {
	h := staticAssetServer()

	req := httptest.NewRequest("GET", "/-/frontend/assets/app-abc123.js", nil)
	req.Header.Set("Accept-Encoding", "gzip, deflate")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if got := rec.Header().Get("Content-Encoding"); got != "gzip" {
		t.Fatalf("Content-Encoding = %q, want gzip", got)
	}
	if got := rec.Header().Get("Content-Length"); got != "" {
		t.Errorf("Content-Length should be dropped when compressing, got %q", got)
	}
	if got := rec.Header().Get("Vary"); !strings.Contains(got, "Accept-Encoding") {
		t.Errorf("Vary = %q, want it to include Accept-Encoding", got)
	}

	zr, err := gzip.NewReader(rec.Body)
	if err != nil {
		t.Fatalf("body is not valid gzip: %v", err)
	}
	defer zr.Close()
	got, err := io.ReadAll(zr)
	if err != nil {
		t.Fatal(err)
	}
	want := strings.Repeat("console.log('x');\n", 200)
	if string(got) != want {
		t.Errorf("decompressed body mismatch: %d bytes, want %d", len(got), len(want))
	}
}

// Range 请求必须以 identity 编码应答：压缩流的字节区间不等于客户端所请求文件的区间。
func TestStaticAssetsSkipsGzipForRangeAndHead(t *testing.T) {
	h := staticAssetServer()

	for name, req := range map[string]*http.Request{
		"range": httptest.NewRequest("GET", "/-/frontend/assets/app-abc123.js", nil),
		"head":  httptest.NewRequest("HEAD", "/-/frontend/assets/app-abc123.js", nil),
	} {
		req.Header.Set("Accept-Encoding", "gzip")
		if name == "range" {
			req.Header.Set("Range", "bytes=0-9")
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if got := rec.Header().Get("Content-Encoding"); got != "" {
			t.Errorf("%s request was compressed (Content-Encoding=%q)", name, got)
		}
	}
}

// q=0 才是拒绝；q=0.5 必须接受，"xgzip" 这种前缀相同的编码不能误判为 gzip。
func TestStaticAssetsGzipQualityEncoding(t *testing.T) {
	h := staticAssetServer()
	cases := map[string]bool{
		"gzip":           true,
		"GZIP;q=0.5":     true,
		"br, gzip;q=0.8": true,
		"gzip;q=0":       false,
		"gzip;q=0.0":     false,
		"xgzip":          false,
		"br":             false,
	}
	for enc, wantGzip := range cases {
		req := httptest.NewRequest("GET", "/-/frontend/assets/app-abc123.js", nil)
		req.Header.Set("Accept-Encoding", enc)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		gotGzip := rec.Header().Get("Content-Encoding") == "gzip"
		if gotGzip != wantGzip {
			t.Errorf("Accept-Encoding %q: gzip=%v, want %v", enc, gotGzip, wantGzip)
		}
	}
}

// handler 完全没写响应时不得留下没有 Content-Encoding 的 gzip 字节。
func TestStaticAssetsNoGzipBytesForEmptyResponse(t *testing.T) {
	h := StaticAssets(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	req := httptest.NewRequest("GET", "/-/frontend/app.js", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Body.Len() != 0 {
		t.Errorf("empty response got %d bytes of body: %q", rec.Body.Len(), rec.Body.String())
	}
	if ce := rec.Header().Get("Content-Encoding"); ce != "" {
		t.Errorf("empty response has Content-Encoding %q", ce)
	}
}

// 内嵌资源不可变，第二次请求应直接复用压缩结果，不再调用下游 handler 重新 gzip。
func TestStaticAssetsGzipCacheReusesCompressedBody(t *testing.T) {
	payload := []byte(strings.Repeat("console.log('cached');\n", 400))
	var calls atomic.Int32
	h := StaticAssets(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/javascript")
		_, _ = w.Write(payload)
	}))

	fetch := func() []byte {
		req := httptest.NewRequest("GET", "/-/frontend/assets/cache-abc123.js", nil)
		req.Header.Set("Accept-Encoding", "gzip")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if got := rec.Header().Get("Content-Encoding"); got != "gzip" {
			t.Fatalf("Content-Encoding = %q, want gzip", got)
		}
		zr, err := gzip.NewReader(rec.Body)
		if err != nil {
			t.Fatalf("body is not valid gzip: %v", err)
		}
		defer zr.Close()
		body, err := io.ReadAll(zr)
		if err != nil {
			t.Fatal(err)
		}
		return body
	}

	if got := fetch(); string(got) != string(payload) {
		t.Fatalf("first body mismatch: %d bytes", len(got))
	}
	if got := fetch(); string(got) != string(payload) {
		t.Fatalf("cached body mismatch: %d bytes", len(got))
	}
	if got := calls.Load(); got != 1 {
		t.Errorf("downstream handler called %d times, want 1 (second request must hit cache)", got)
	}

	// 缓存属于 StaticAssets 实例：另一个实例同名路径必须使用自己的内容，不能串扰。
	otherPayload := []byte("different asset body")
	other := StaticAssets(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/javascript")
		_, _ = w.Write(otherPayload)
	}))
	req := httptest.NewRequest("GET", "/-/frontend/assets/cache-abc123.js", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	rec := httptest.NewRecorder()
	other.ServeHTTP(rec, req)
	zr, err := gzip.NewReader(rec.Body)
	if err != nil {
		t.Fatalf("other body is not valid gzip: %v", err)
	}
	defer zr.Close()
	got, err := io.ReadAll(zr)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(otherPayload) {
		t.Errorf("separate StaticAssets instance shared cached body: got %q", got)
	}
}

func TestAccessTypeOf(t *testing.T) {
	cases := map[string]string{
		"127.0.0.1":      "LOCAL",
		"::1":            "LOCAL",
		"192.168.1.20":   "LOCAL",
		"10.1.2.3":       "LOCAL",
		"100.99.39.39":   "LOCAL", // CGNAT / Tailscale
		"fe80::1":        "LOCAL",
		"203.0.113.77":   "FRP",
		"8.8.8.8":        "FRP",
		"":               "UNKNOWN",
		"not-an-ip-addr": "UNKNOWN",
	}
	for ip, want := range cases {
		if got := AccessTypeOf(ip); got != want {
			t.Errorf("AccessTypeOf(%q) = %q, want %q", ip, got, want)
		}
	}
}

func TestIsPrivateIPNil(t *testing.T) {
	if IsPrivateIP(nil) {
		t.Error("IsPrivateIP(nil) = true, want false")
	}
}
