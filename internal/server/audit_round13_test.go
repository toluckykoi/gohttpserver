package server

import (
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gorilla/mux"
)

// 服务端收到的 origin-form 请求 r.URL.Scheme 恒为空，HTTPS 直连必须按 r.TLS 判断；
// 否则 iOS 描述文件链接会误走 PlistProxy，未配置时直接 500。
func TestIpaLinkUsesTLSWhenURLSchemeEmpty(t *testing.T) {
	s := NewHTTPStaticServer(t.TempDir(), true)

	req := httptest.NewRequest("GET", "/app.ipa", nil)
	req.TLS = &tls.ConnectionState{}
	req = mux.SetURLVars(req, map[string]string{"path": "app.ipa"})
	rec := httptest.NewRecorder()
	s.hIpaLink(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("hIpaLink over TLS = %d, body %q, want 200", rec.Code, rec.Body.String())
	}
	// html/template 在 <script> 字符串上下文里会把 "/" 转义成 "\/"。
	body := rec.Body.String()
	if !strings.Contains(body, "https:\\/\\/example.com\\/-\\/ipa\\/plist\\/app.ipa") {
		t.Errorf("install page does not use https plist link: %s", body)
	}
}

func TestRequestScheme(t *testing.T) {
	cases := []struct {
		name string
		url  string
		tls  bool
		want string
	}{
		{name: "origin http", url: "/x", want: "http"},
		{name: "origin tls", url: "/x", tls: true, want: "https"},
		{name: "absolute scheme wins", url: "http://example.com/x", want: "http"},
		{name: "absolute https", url: "https://example.com/x", want: "https"},
		{name: "absolute pseudo scheme rejected", url: "javascript://example.com/x", want: "http"},
		{name: "absolute pseudo scheme on tls", url: "javascript://example.com/x", tls: true, want: "https"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest("GET", tc.url, nil)
			if tc.tls {
				req.TLS = &tls.ConnectionState{}
			}
			if got := requestScheme(req); got != tc.want {
				t.Errorf("requestScheme = %q, want %q", got, tc.want)
			}
		})
	}
}
