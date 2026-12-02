package api

import (
	"net"
	"net/http"
	"strings"
)

// ClientIP identifies who sent a request. Behind proxyHops trusted proxies it takes
// the X-Forwarded-For entry that many places from the right: each proxy appends
// one entry, and anything further left is client-supplied. IPv6 clients are
// keyed by their /64, since one host can hold many addresses in it.
func ClientIP(r *http.Request, proxyHops int) string {
	ip := ""
	if proxyHops > 0 {
		entries := strings.Split(r.Header.Get("X-Forwarded-For"), ",")
		if len(entries) >= proxyHops {
			ip = strings.TrimSpace(entries[len(entries)-proxyHops])
		}
	}
	if ip == "" {
		host, _, err := net.SplitHostPort(r.RemoteAddr)
		if err != nil {
			host = r.RemoteAddr
		}
		ip = host
	}
	if parsed := net.ParseIP(ip); parsed != nil && parsed.To4() == nil {
		return parsed.Mask(net.CIDRMask(64, 128)).String() + "/64"
	}
	return ip
}
