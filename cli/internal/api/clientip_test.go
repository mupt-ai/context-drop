package api

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestClientIP(t *testing.T) {
	req := func(remote, xff string) *http.Request {
		r := httptest.NewRequest(http.MethodPost, "/", nil)
		r.RemoteAddr = remote
		if xff != "" {
			r.Header.Set("X-Forwarded-For", xff)
		}
		return r
	}
	cases := []struct {
		name string
		r    *http.Request
		hops int
		want string
	}{
		{"direct", req("192.0.2.7:5000", "203.0.113.1"), 0, "192.0.2.7"},
		{"one proxy", req("10.0.0.1:5000", "6.6.6.6, 203.0.113.1"), 1, "203.0.113.1"},
		{"load balancer", req("10.0.0.1:5000", "6.6.6.6, 203.0.113.1, 35.1.2.3"), 2, "203.0.113.1"},
		{"too few entries", req("10.0.0.1:5000", "203.0.113.1"), 2, "10.0.0.1"},
		{"ipv6 /64", req("[2001:db8:1:2:aaaa::1]:5000", ""), 0, "2001:db8:1:2::/64"},
	}
	for _, c := range cases {
		if got := ClientIP(c.r, c.hops); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}
