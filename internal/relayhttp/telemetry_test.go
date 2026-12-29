package relayhttp

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
)

func TestLANMetricsRetryRequiresExplicitRejection(t *testing.T) {
	const rejection = `event[12]: json: unknown field "lan_detail"`
	for _, tc := range []struct {
		name              string
		status            int
		body              string
		truncated, legacy bool
	}{
		{"other_field", 400, `event[12]: json: unknown field "lan_detail_extra"`, false, false},
		{"different_validation", 400, `event[12]: invalid lan_detail`, false, false},
		{"trailing_error", 400, rejection + "\nalso invalid", false, false},
		{"server_failure", 503, rejection, false, false},
		{"oversized", 400, rejection + strings.Repeat(" ", 4097), false, false},
		{"truncated", 400, rejection, true, false},
		{"already_legacy", 400, rejection, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var posts atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				posts.Add(1)
				if tc.truncated {
					w.Header().Set("Content-Length", strconv.Itoa(len(tc.body)+1))
				}
				w.WriteHeader(tc.status)
				w.(http.Flusher).Flush()
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()
			var s LANMetricsSupport
			s.Observe(http.Header{"X-Wanctl-Lan-Metrics": {"1"}})
			raw := []byte(`{"events":[{"routing":{"lan_detail":{}}}]}`)
			legacy := []byte(`{"events":[{"routing":{}}]}`)
			if tc.legacy {
				raw = legacy
			}
			resp, err := s.Post(t.Context(), srv.Client(), srv.URL, nil, raw, func() ([]byte, error) { return legacy, nil })
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			got, err := io.ReadAll(resp.Body)
			if posts.Load() != 1 || !s.supported || resp.StatusCode != tc.status || !bytes.Equal(got, []byte(tc.body)) || (err != nil) != tc.truncated {
				t.Fatalf("unrelated rejection changed or replayed: posts=%d supported=%t status=%d len=%d err=%v", posts.Load(), s.supported, resp.StatusCode, len(got), err)
			}
		})
	}
}
