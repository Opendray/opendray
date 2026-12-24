package gateway

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestRealIP(t *testing.T) {
	tests := []struct {
		name       string
		remoteAddr string
		headers    map[string]string
		want       string
	}{
		{
			name:       "loopback peer trusts CF-Connecting-IP",
			remoteAddr: "127.0.0.1:52801",
			headers:    map[string]string{"CF-Connecting-IP": "203.0.113.9", "X-Forwarded-For": "198.51.100.7"},
			want:       "203.0.113.9",
		},
		{
			name:       "loopback peer falls back to leftmost XFF",
			remoteAddr: "127.0.0.1:52801",
			headers:    map[string]string{"X-Forwarded-For": "198.51.100.7, 10.0.0.1"},
			want:       "198.51.100.7",
		},
		{
			name:       "loopback peer falls back to X-Real-IP",
			remoteAddr: "[::1]:52801",
			headers:    map[string]string{"X-Real-IP": "198.51.100.8"},
			want:       "198.51.100.8",
		},
		{
			name:       "LAN peer ignores forwarded headers",
			remoteAddr: "192.168.3.50:41000",
			headers:    map[string]string{"CF-Connecting-IP": "203.0.113.9", "X-Forwarded-For": "198.51.100.7"},
			want:       "192.168.3.50:41000",
		},
		{
			name:       "loopback peer without headers keeps socket address",
			remoteAddr: "127.0.0.1:52801",
			want:       "127.0.0.1:52801",
		},
		{
			name:       "garbage header values are ignored",
			remoteAddr: "127.0.0.1:52801",
			headers:    map[string]string{"CF-Connecting-IP": "evil\nvalue", "X-Forwarded-For": "not-an-ip"},
			want:       "127.0.0.1:52801",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got string
			h := realIP(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				got = r.RemoteAddr
			}))
			r := httptest.NewRequest(http.MethodGet, "/", nil)
			r.RemoteAddr = tt.remoteAddr
			for k, v := range tt.headers {
				r.Header.Set(k, v)
			}
			h.ServeHTTP(httptest.NewRecorder(), r)
			if got != tt.want {
				t.Errorf("RemoteAddr = %q, want %q", got, tt.want)
			}
		})
	}
}
