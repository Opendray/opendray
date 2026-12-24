package gateway

import (
	"net"
	"net/http"
	"strings"
)

// realIP replaces chi's middleware.RealIP, which v5.4.0 deprecated for
// trusting forwarded headers from any peer (GHSA-3fxj-6jh8-hvhx). Here the
// client IP is informational only (request logs and the
// X-OpenDray-Forwarded-For header handed to integrations), but it must not
// be spoofable: forwarded headers are honored only when the direct peer is
// loopback — the cloudflared tunnel running on this host. A LAN peer keeps
// its socket address no matter what headers it sends.
func realIP(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
			if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
				if v := forwardedClientIP(r.Header); v != "" {
					r.RemoteAddr = v
				}
			}
		}
		next.ServeHTTP(w, r)
	})
}

// forwardedClientIP extracts the client IP a trusted local proxy reported,
// or "" if none parses as an IP. Cloudflare's CF-Connecting-IP wins over
// the leftmost X-Forwarded-For entry, then X-Real-IP.
func forwardedClientIP(h http.Header) string {
	candidates := make([]string, 0, 3)
	candidates = append(candidates, h.Get("CF-Connecting-IP"))
	if xff := h.Get("X-Forwarded-For"); xff != "" {
		if i := strings.IndexByte(xff, ','); i >= 0 {
			xff = xff[:i]
		}
		candidates = append(candidates, xff)
	}
	candidates = append(candidates, h.Get("X-Real-IP"))
	for _, c := range candidates {
		c = strings.TrimSpace(c)
		if c != "" && net.ParseIP(c) != nil {
			return c
		}
	}
	return ""
}
