package auth

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// 第 16 轮审计回归：登录限流、口令长度与 --prefix 跳转。

func TestRound16BeginLoginAttemptReservesInflight(t *testing.T) {
	st := newRound10LoginState(t)
	const ip = "203.0.113.9"
	for i := 0; i < 5; i++ {
		if !st.beginLoginAttempt(ip) {
			t.Fatalf("beginLoginAttempt #%d rejected before reaching maxAttempts", i+1)
		}
	}
	if st.beginLoginAttempt(ip) {
		t.Fatal("beginLoginAttempt allowed a 6th concurrent attempt past maxAttempts")
	}
	// 并发 wave 全部失败后应直接进入锁定。
	for i := 0; i < 5; i++ {
		st.finishLoginAttempt(ip, false)
	}
	if st.checkRateLimit(ip) {
		t.Fatal("IP was not locked after maxAttempts failed logins")
	}
}

func TestRound16ValidatePasswordCountsRunes(t *testing.T) {
	if err := ValidatePassword("密码密码"); err == nil {
		t.Fatal("4-rune / 12-byte password passed the 8-character policy")
	}
	if err := ValidatePassword("密码密码密码密码"); err != nil {
		t.Fatalf("8-rune password rejected: %v", err)
	}
	if err := ValidatePassword(strings.Repeat("a", 73)); err == nil {
		t.Fatal("73-byte password passed the bcrypt byte limit")
	}
}

func TestRound16LoginRedirectIncludesPrefix(t *testing.T) {
	st := newRound10LoginState(t)
	h := LoginAuthMiddleware("/foo", st, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("protected handler reached without a session")
	}))
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "http://example.com/foo/files/x", nil)
	req.Header.Set("Accept", "text/html")
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusFound {
		t.Fatalf("status = %d, want 302", rec.Code)
	}
	loc := rec.Header().Get("Location")
	if !strings.HasPrefix(loc, "/foo/-/login?next=") {
		t.Fatalf("Location = %q, want /foo/-/login?next=...", loc)
	}
}
