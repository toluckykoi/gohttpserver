package auth

import (
	"net/http/httptest"
	"testing"
)

func TestSafeNextURLRejectsControlCharacters(t *testing.T) {
	r := httptest.NewRequest("GET", "http://example.com/-/login", nil)
	cases := []struct {
		next string
		want string
	}{
		{"/files/a", "/files/a"},
		{"/\t/evil.com", "/"},
		{"/\r/evil.com", "/"},
		{"/\n/evil.com", "/"},
		{"/\x00/evil.com", "/"},
		{"//evil.com", "/"},
		{`/\evil.com`, "/"},
		{"https://evil.com/x", "/"},
		{"https://example.com/x", "https://example.com/x"},
		{"javascript:alert(1)", "/"},
	}
	for _, tc := range cases {
		if got := safeNextURL(r, tc.next); got != tc.want {
			t.Errorf("safeNextURL(%q) = %q, want %q", tc.next, got, tc.want)
		}
	}
}
