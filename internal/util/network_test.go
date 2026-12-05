package util

import (
	"net"
	"testing"
	"time"
)

func TestIsUsableUnicastAddress(t *testing.T) {
	cases := []struct {
		addr string
		want bool
	}{
		{"192.168.1.10", true},
		{"10.0.0.2", true},
		{"8.8.8.8", true},
		{"100.99.39.39", true},
		{"2001:db8::1", true},
		{"::1", false},
		{"127.0.0.1", false},
		{"169.254.1.2", false},
		{"fe80::1", false},
		{"0.0.0.0", false},
		{"224.0.0.1", false},
		{"", false},
	}
	for _, tc := range cases {
		if got := isUsableUnicastAddress(net.ParseIP(tc.addr)); got != tc.want {
			t.Errorf("isUsableUnicastAddress(%q) = %v, want %v", tc.addr, got, tc.want)
		}
	}
}

func TestWaitForNetwork(t *testing.T) {
	if !waitForNetwork(0, func() bool { return true }) {
		t.Fatal("timeout=0 should still report an already-ready network")
	}
	if waitForNetwork(0, func() bool { return false }) {
		t.Fatal("timeout=0 must not wait")
	}

	polls := 0
	start := time.Now()
	if !waitForNetwork(2*time.Second, func() bool {
		polls++
		return polls >= 2
	}) {
		t.Fatal("network should become ready on a later poll")
	}
	if time.Since(start) < time.Second {
		t.Fatalf("poll interval too short: %v", time.Since(start))
	}
}

func TestIsLocalIPRecognizesLoopback(t *testing.T) {
	for _, s := range []string{"127.0.0.1", "::1"} {
		if !IsLocalIP(net.ParseIP(s)) {
			t.Errorf("IsLocalIP(%q) = false, want true", s)
		}
	}
	if IsLocalIP(nil) {
		t.Fatal("IsLocalIP(nil) = true, want false")
	}
}
