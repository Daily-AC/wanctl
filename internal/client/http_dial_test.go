package client

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

func TestHTTPDialRejectsPartialOrInvalidSession(t *testing.T) {
	for _, tc := range []struct{ name, body string }{
		{"type_error", `{"session":"partial","session":[]}`},
		{"trailing", `{"session":"partial"}{}`},
		{"truncated", `{"session":"partial"`},
		{"oversized", `{"session":"partial"}` + strings.Repeat(" ", 64<<10)},
		{"missing", `{}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/h/dial" {
					_, _ = w.Write([]byte(tc.body))
				}
			}))
			defer srv.Close()
			c := NewWith(nil, nil, srv.URL, "synthetic", "http")
			nc, err := c.dialHTTPAt(t.Context(), srv.URL, "owner/box")
			if nc != nil {
				_ = nc.Close()
			}
			if err == nil || nc != nil {
				t.Fatal("dial accepted an invalid session response")
			}
		})
	}
}

func TestHTTPDialExactBodyLimit(t *testing.T) {
	const limit = 16 << 10
	for _, size := range []int{limit, limit + 1} {
		t.Run(strconv.Itoa(size), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/h/dial" {
					const object = `{"session":"boundary"}`
					w.(http.Flusher).Flush()
					_, _ = io.WriteString(w, object+strings.Repeat(" ", size-len(object)))
				}
			}))
			defer srv.Close()
			c := NewWith(nil, nil, srv.URL, "synthetic", "http")
			nc, err := c.dialHTTPAt(t.Context(), srv.URL, "owner/box")
			if nc != nil {
				_ = nc.Close()
			}
			if (err == nil) != (size == limit) || (nc != nil) != (size == limit) {
				t.Fatalf("dial with %d bytes: conn=%t err=%v", size, nc != nil, err)
			}
		})
	}
}
