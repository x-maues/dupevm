package daemon

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestNoBrowsers(t *testing.T) {
	ok := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})
	h := noBrowsers(ok)

	cases := []struct {
		name   string
		method string
		host   string
		header map[string]string
		want   int
	}{
		{"cli get", "GET", "127.0.0.1:7070", nil, 200},
		{"cli post", "POST", "127.0.0.1:7070", map[string]string{"Content-Type": "application/json"}, 200},
		{"json with charset", "POST", "localhost:7070", map[string]string{"Content-Type": "application/json; charset=utf-8"}, 200},
		{"ipv6", "GET", "[::1]:7070", nil, 200},
		{"html form", "POST", "127.0.0.1:7070", map[string]string{"Content-Type": "application/x-www-form-urlencoded"}, 415},
		{"text/plain fetch", "POST", "127.0.0.1:7070", map[string]string{"Content-Type": "text/plain"}, 415},
		{"no content type", "POST", "127.0.0.1:7070", nil, 415},
		{"browser origin", "POST", "127.0.0.1:7070", map[string]string{"Content-Type": "application/json", "Origin": "https://evil.example"}, 403},
		{"dns rebinding", "GET", "evil.example:7070", nil, 403},
		{"put file", "PUT", "127.0.0.1:7070", map[string]string{"Content-Type": "application/octet-stream"}, 200},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := httptest.NewRequest(c.method, "/v1/vms", strings.NewReader("{}"))
			r.Host = c.host
			for k, v := range c.header {
				r.Header.Set(k, v)
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != c.want {
				t.Errorf("got %d, want %d", w.Code, c.want)
			}
		})
	}
}
