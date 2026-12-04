package serverlog

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestRedactQuotedSecretsWithSpaces(t *testing.T) {
	cases := []struct {
		name      string
		in        string
		forbidden []string
	}{
		{
			name:      "double_quoted_password_with_spaces",
			in:        `auth failed password="mysecretA mysecretB mysecretC" user=alice`,
			forbidden: []string{"mysecretA", "mysecretB", "mysecretC"},
		},
		{
			name:      "double_quoted_token_with_spaces",
			in:        `token="part1val part2val" next=ok`,
			forbidden: []string{"part1val", "part2val"},
		},
		{
			name:      "single_quoted_secret_with_spaces",
			in:        `secret='alphaVal betaVal gammaVal' done=1`,
			forbidden: []string{"alphaVal", "betaVal", "gammaVal"},
		},
		{
			name:      "json_quoted_password_with_spaces",
			in:        `{"password": "jsonPart1 jsonPart2", "ok": true}`,
			forbidden: []string{"jsonPart1", "jsonPart2"},
		},
		{
			name:      "api_key_quoted_with_spaces",
			in:        `api_key="example_api_key_part1 example_api_key_part2" status=401`,
			forbidden: []string{"example_api_key_part1", "example_api_key_part2"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := Redact(tc.in)
			for _, frag := range tc.forbidden {
				if strings.Contains(got, frag) {
					t.Errorf("Redact leaked fragment %q:\n  in:  %q\n  out: %q", frag, tc.in, got)
				}
			}
		})
	}
}

func TestRedactBase64WithPlusSlashEquals(t *testing.T) {
	cases := []struct {
		name      string
		tok       string
		forbidden []string
	}{
		{
			name:      "leading_plus_and_trailing_slash_34_chars",
			tok:       "+/AbCdEfGhIjKlMnOpQrStUvWxYz0123+/",
			forbidden: []string{"+/AbCdEfGhIjKlMnOpQrStUvWxYz0123+/", "AbCdEfGhIj", "Yz0123+/"},
		},
		{
			name:      "leading_slash_and_double_equals",
			tok:       "/AbCdEfGhIjKlMnOpQrStUvWxYz0123456==",
			forbidden: []string{"/AbCdEfGhIjKlMnOpQrStUvWxYz0123456==", "/AbCdEfG", "456=="},
		},
		{
			name:      "standard_32byte_base64_with_plus_slash_equals",
			tok:       "+9j/4AAQSkZJRgABAQEASABIAAD/2wABCD123456789=",
			forbidden: []string{"+9j/4AAQSkZJRgABAQEASABIAAD/2wABCD123456789=", "+9j/4AAQ", "6789="},
		},
		{
			name:      "exact_32_body_chars_starting_and_ending_with_symbols",
			tok:       "+AbCdEfGhIjKlMnOpQrStUvWxYz0123+",
			forbidden: []string{"+AbCdEfGhIjKlMnOpQrStUvWxYz0123+", "AbCdEfGhIj", "Yz0123+"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := "raw blob " + tc.tok + " end"
			got := Redact(in)
			for _, frag := range tc.forbidden {
				if strings.Contains(got, frag) {
					t.Errorf("Redact leaked base64 fragment %q:\n  in:  %q\n  out: %q", frag, in, got)
				}
			}
			if got != "raw blob [REDACTED] end" {
				t.Errorf("Redact did not cleanly replace whole base64 token (leading/trailing symbols leaked):\n  in:  %q\n  out: %q\n  want: %q", in, got, "raw blob [REDACTED] end")
			}
		})
	}
}

func TestRedactWanctlCredentialFormats(t *testing.T) {
	wanctlTok := "wanctl_0123456789abcdef0123456789abcdef01234567"
	wfdTok := "wfd_abcdef0123456789abcdef0123456789abcdef01"
	wcsTok := "wcs_fedcba9876543210fedcba9876543210fedcba98"
	woaTok := "woa1.eyJ2IjoxLCJhdWQiOiJ3YW5jdGwtbWNwIn0_AbCdEfGhIjKlMnOpQrStUvWxYz01"
	wogTok := "wog1.eyJ2IjoxLCJhdWQiOiJ3YW5jdGwtZ3JhbnQifQ_ZyXwVuTsRqPoNmLkJiHgFeDc98"
	adminSec := "example_admin_secret_0123456789abcdef012345"

	cases := []struct {
		name      string
		in        string
		forbidden []string
	}{
		{"wanctl_raw", "reject " + wanctlTok + " invalid", []string{wanctlTok, "0123456789abcdef"}},
		{"wfd_bearer", "Authorization: Bearer " + wfdTok, []string{wfdTok, "abcdef0123456789"}},
		{"wcs_query", "GET /agent/dial?token=" + wcsTok + "&x=1 HTTP/1.1", []string{wcsTok, "fedcba9876543210"}},
		{"woa1_bearer", "Authorization: Bearer " + woaTok, []string{woaTok, "AbCdEfGhIjKlMnOp"}},
		{"woa1_raw", "bad oauth token " + woaTok + " rejected", []string{"AbCdEfGhIjKlMnOp", "QrStUvWxYz01"}},
		{"wog1_raw", "stored grant " + wogTok + " rotated", []string{"ZyXwVuTsRqPoNmLk", "JiHgFeDc98"}},
		{"x_admin_secret_header", "X-Admin-Secret: " + adminSec, []string{adminSec, "example_admin_secret"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := Redact(tc.in)
			for _, frag := range tc.forbidden {
				if strings.Contains(got, frag) {
					t.Errorf("Redact leaked %q:\n  in:  %q\n  out: %q", frag, tc.in, got)
				}
			}
		})
	}
}

func TestBufferEvictionByMaxLinesAndTruncatedAccuracy(t *testing.T) {
	base := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	b := New(3, 4096)
	b.now = func() time.Time { return base.Add(10 * time.Minute) }

	// Append 5 entries at t+1m .. t+5m. Entries t+1m and t+2m are evicted; droppedThrough == t+2m.
	for i := 1; i <= 5; i++ {
		b.AppendAt(base.Add(time.Duration(i)*time.Minute), fmt.Sprintf("line-%d", i))
	}

	// cutoff == t+0m (< droppedThrough t+2m) => Truncated MUST be true.
	resp := b.Read(Query{Service: "relay", Since: 10 * time.Minute, Limit: 10})
	if !resp.Truncated {
		t.Fatalf("cutoff < droppedThrough: Truncated = false, want true (resp=%+v)", resp)
	}
	want := []string{"line-3", "line-4", "line-5"}
	if strings.Join(resp.Logs, ",") != strings.Join(want, ",") {
		t.Fatalf("logs = %v, want %v", resp.Logs, want)
	}

	// cutoff == t+2m (== droppedThrough t+2m) => Truncated MUST be true (!droppedThrough.Before(cutoff)).
	respEq := b.Read(Query{Service: "relay", Since: 8 * time.Minute, Limit: 10})
	if !respEq.Truncated {
		t.Fatalf("cutoff == droppedThrough: Truncated = false, want true")
	}

	// cutoff == t+3m (> droppedThrough t+2m) => evicted entries predate the requested window => Truncated MUST be false.
	respAfter := b.Read(Query{Service: "relay", Since: 7 * time.Minute, Limit: 10})
	if respAfter.Truncated {
		t.Fatalf("cutoff > droppedThrough: Truncated = true, want false (resp=%+v)", respAfter)
	}
	if len(respAfter.Logs) != 3 {
		t.Fatalf("logs len = %d, want 3", len(respAfter.Logs))
	}

	// Limit truncation without eviction in window: returns newest Limit lines and sets Truncated = true.
	respLim := b.Read(Query{Service: "relay", Since: 7 * time.Minute, Limit: 2})
	if !respLim.Truncated || strings.Join(respLim.Logs, ",") != "line-4,line-5" {
		t.Fatalf("limit truncation = %+v, want [line-4 line-5] truncated=true", respLim)
	}
}

func TestBufferEvictionByMaxBytesAndOversizedLine(t *testing.T) {
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)

	t.Run("evicts_oldest_when_maxBytes_exceeded", func(t *testing.T) {
		b := New(100, 20)
		b.now = func() time.Time { return now.Add(time.Minute) }
		b.AppendAt(now, "aaaaaaaaaa") // 10 bytes
		b.AppendAt(now.Add(time.Second), "bbbbbbbbbb")
		b.AppendAt(now.Add(2*time.Second), "cccccccccc") // forces eviction of aaaaaaaaaa

		resp := b.Read(Query{Service: "relay", Since: 5 * time.Minute, Limit: 10})
		if !resp.Truncated {
			t.Fatalf("expected Truncated=true after byte eviction")
		}
		if strings.Join(resp.Logs, ",") != "bbbbbbbbbb,cccccccccc" {
			t.Fatalf("logs = %v, want [bbbbbbbbbb cccccccccc]", resp.Logs)
		}
	})

	t.Run("oversized_single_line_trimmed_to_tail_and_evicts_prior", func(t *testing.T) {
		b := New(10, 8)
		b.now = func() time.Time { return now }
		b.AppendAt(now, "prev")
		b.AppendAt(now, "0123456789ABCDEF")
		resp := b.Read(Query{Service: "relay", Since: time.Minute, Limit: 10})
		if len(resp.Logs) != 1 || resp.Logs[0] != "89ABCDEF" {
			t.Fatalf("AppendAt oversized = %+v, want [89ABCDEF]", resp)
		}

		bw := New(10, 8)
		bw.now = func() time.Time { return now }
		n, err := bw.Write([]byte("0123456789ABCDEF\n"))
		if err != nil || n != 17 {
			t.Fatalf("Write oversized = (%d, %v), want (17, nil)", n, err)
		}
		respW := bw.Read(Query{Service: "relay", Since: time.Minute, Limit: 10})
		if len(respW.Logs) != 1 || len(respW.Logs[0]) > 8 || respW.Logs[0] != "9ABCDEF" {
			t.Fatalf("Write oversized = %+v, want [9ABCDEF]", respW)
		}
	})

	t.Run("zero_capacity_buffer_retains_nothing", func(t *testing.T) {
		for _, b := range []*Buffer{New(0, 100), New(10, 0)} {
			b.AppendAt(now, "hello")
			if _, err := b.Write([]byte("world\n")); err != nil {
				t.Fatalf("Write error: %v", err)
			}
			resp := b.Read(Query{Service: "relay", Since: time.Hour, Limit: 10})
			if len(resp.Logs) != 0 {
				t.Fatalf("zero-budget buffer retained %v", resp.Logs)
			}
		}
	})
}

func TestBufferWriteSplitChunkCRLF(t *testing.T) {
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	b := New(10, 1024)
	b.now = func() time.Time { return now }

	chunks := []string{"first\r", "\nsecond\r\nthi", "rd\r", "\nunterminated"}
	for _, c := range chunks {
		n, err := b.Write([]byte(c))
		if err != nil || n != len(c) {
			t.Fatalf("Write(%q) = (%d, %v)", c, n, err)
		}
	}
	resp := b.Read(Query{Service: "relay", Since: time.Minute, Limit: 10})
	want := []string{"first", "second", "third"}
	if strings.Join(resp.Logs, "|") != strings.Join(want, "|") {
		t.Fatalf("split CRLF logs = %#v, want %#v", resp.Logs, want)
	}
	for _, line := range resp.Logs {
		if strings.Contains(line, "\r") {
			t.Errorf("line retained CR: %q", line)
		}
	}

	// Finishing the pending line delivers it cleanly.
	_, _ = b.Write([]byte("\r\n"))
	resp2 := b.Read(Query{Service: "relay", Since: time.Minute, Limit: 10})
	if len(resp2.Logs) != 4 || resp2.Logs[3] != "unterminated" {
		t.Fatalf("after completing pending line = %#v", resp2.Logs)
	}
}

func TestBufferConcurrentWriteReadAppendAt(t *testing.T) {
	b := New(64, 4096)
	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(3)
		id := g
		go func() {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				_, _ = fmt.Fprintf(b, "writer-%d line-%d token=wanctl_%040d\r\n", id, i, i)
			}
		}()
		go func() {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				b.AppendAt(time.Now(), fmt.Sprintf("append-%d line-%d", id, i))
			}
		}()
		go func() {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				resp := b.Read(Query{Service: "relay", Since: time.Hour, Limit: 20, Grep: "line"})
				for _, line := range resp.Logs {
					if strings.Contains(line, "wanctl_0000000000") {
						t.Errorf("concurrent read leaked unredacted token: %q", line)
					}
				}
			}
		}()
	}
	wg.Wait()
}

func TestParseQueryAndReadLimitBounds(t *testing.T) {
	valid := []struct {
		name      string
		values    url.Values
		wantSince time.Duration
		wantLimit int
	}{
		{"defaults", url.Values{}, DefaultSince, DefaultLimit},
		{"zero_since", url.Values{"since": {"0s"}, "limit": {"1"}}, 0, 1},
		{"custom", url.Values{"since": {"2h30m"}, "limit": {"500"}}, 2*time.Hour + 30*time.Minute, 500},
		{"cap_limit", url.Values{"limit": {"50000"}}, DefaultSince, MaxLimit},
	}
	for _, tc := range valid {
		t.Run("valid/"+tc.name, func(t *testing.T) {
			q, err := ParseQuery(tc.values)
			if err != nil {
				t.Fatalf("ParseQuery(%v) err = %v", tc.values, err)
			}
			if q.Since != tc.wantSince || q.Limit != tc.wantLimit {
				t.Fatalf("got (since=%v, limit=%d), want (%v, %d)", q.Since, q.Limit, tc.wantSince, tc.wantLimit)
			}
		})
	}

	invalid := []struct {
		name   string
		values url.Values
	}{
		{"negative_since", url.Values{"since": {"-1s"}}},
		{"negative_since_minutes", url.Values{"since": {"-5m"}}},
		{"malformed_since", url.Values{"since": {"notaduration"}}},
		{"zero_limit", url.Values{"limit": {"0"}}},
		{"negative_limit", url.Values{"limit": {"-10"}}},
		{"non_int_limit", url.Values{"limit": {"abc"}}},
	}
	for _, tc := range invalid {
		t.Run("invalid/"+tc.name, func(t *testing.T) {
			if q, err := ParseQuery(tc.values); err == nil {
				t.Errorf("ParseQuery(%v) = %+v, want error", tc.values, q)
			}
		})
	}

	// Read itself applies DefaultLimit when Limit < 1 and caps at MaxLimit.
	b := New(MaxLimit+50, 1<<20)
	now := time.Now()
	b.now = func() time.Time { return now }
	for i := 0; i < DefaultLimit+5; i++ {
		b.AppendAt(now, fmt.Sprintf("e-%d", i))
	}
	resp := b.Read(Query{Service: "relay", Since: time.Minute, Limit: 0})
	if len(resp.Logs) != DefaultLimit || !resp.Truncated {
		t.Fatalf("Read(Limit=0) len=%d truncated=%v, want %d true", len(resp.Logs), resp.Truncated, DefaultLimit)
	}
}

func TestFetchContract(t *testing.T) {
	t.Run("missing_url_or_secret", func(t *testing.T) {
		q := Query{Service: "relay", Since: time.Minute, Limit: 10}
		if _, err := Fetch(context.Background(), http.DefaultClient, "", "sec", q); err == nil {
			t.Error("Fetch with empty baseURL succeeded")
		}
		if _, err := Fetch(context.Background(), http.DefaultClient, "http://example.invalid", "", q); err == nil {
			t.Error("Fetch with empty secret succeeded")
		}
	})

	t.Run("happy_path_headers_and_query", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet || r.URL.Path != "/admin/logs" {
				t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			}
			if got := r.Header.Get("X-Admin-Secret"); got != "wanctl_admin_test_secret" {
				t.Errorf("X-Admin-Secret = %q", got)
			}
			if r.URL.Query().Get("service") != "portal" || r.URL.Query().Get("limit") != "25" || r.URL.Query().Get("grep") != "err" {
				t.Errorf("query = %v", r.URL.Query())
			}
			WriteJSON(w, Response{Service: "portal", Logs: []string{"err one"}, Truncated: true})
		}))
		defer srv.Close()

		got, err := Fetch(context.Background(), srv.Client(), srv.URL+"/", "wanctl_admin_test_secret", Query{
			Service: "portal", Since: 5 * time.Minute, Limit: 25, Grep: "err",
		})
		if err != nil {
			t.Fatalf("Fetch: %v", err)
		}
		if got.Service != "portal" || !got.Truncated || len(got.Logs) != 1 || got.Logs[0] != "err one" {
			t.Fatalf("Fetch response = %+v", got)
		}
	})

	t.Run("non_200_error_body_is_truncated", func(t *testing.T) {
		huge := strings.Repeat("Z", 10000)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(huge))
		}))
		defer srv.Close()

		_, err := Fetch(context.Background(), srv.Client(), srv.URL, "wanctl_admin_test_secret", Query{
			Service: "relay", Since: time.Minute, Limit: 10,
		})
		if err == nil {
			t.Fatal("expected error on 502 response")
		}
		if !strings.Contains(err.Error(), "502") {
			t.Errorf("error missing status code: %v", err)
		}
		if len(err.Error()) > 4200 {
			t.Errorf("non-200 error body was not bounded: len=%d", len(err.Error()))
		}
	})

	t.Run("invalid_json_returns_decode_error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("{not-json"))
		}))
		defer srv.Close()

		if _, err := Fetch(context.Background(), srv.Client(), srv.URL, "wanctl_admin_test_secret", Query{
			Service: "relay", Since: time.Minute, Limit: 10,
		}); err == nil || !strings.Contains(err.Error(), "decode") {
			t.Fatalf("expected decode error, got %v", err)
		}
	})
}

type failingWriter struct{ err error }

func (f failingWriter) Write([]byte) (int, error) { return 0, f.err }

func TestWriteJSONAndFormat(t *testing.T) {
	rr := httptest.NewRecorder()
	want := Response{Service: "relay", Logs: []string{"a", "b"}, Truncated: true}
	WriteJSON(rr, want)
	if ct := rr.Header().Get("Content-Type"); ct != "application/json" {
		t.Fatalf("Content-Type = %q, want application/json", ct)
	}
	var decoded Response
	if err := json.Unmarshal(rr.Body.Bytes(), &decoded); err != nil {
		t.Fatalf("unmarshal WriteJSON: %v", err)
	}
	if decoded.Service != want.Service || decoded.Truncated != want.Truncated || strings.Join(decoded.Logs, ",") != "a,b" {
		t.Fatalf("decoded = %+v, want %+v", decoded, want)
	}

	var buf bytes.Buffer
	if err := Format(&buf, Response{Logs: []string{"one", "two"}, Truncated: false}); err != nil {
		t.Fatal(err)
	}
	if buf.String() != "one\ntwo\n" {
		t.Fatalf("Format untruncated = %q", buf.String())
	}

	buf.Reset()
	if err := Format(&buf, Response{Logs: []string{"one"}, Truncated: true}); err != nil {
		t.Fatal(err)
	}
	if buf.String() != "one\n[wanctl: results truncated]\n" {
		t.Fatalf("Format truncated = %q", buf.String())
	}

	buf.Reset()
	if err := Format(&buf, Response{}); err != nil {
		t.Fatal(err)
	}
	if buf.String() != "" {
		t.Fatalf("Format empty = %q, want empty", buf.String())
	}

	sentinel := errors.New("disk full")
	if err := Format(failingWriter{err: sentinel}, Response{Logs: []string{"one"}, Truncated: true}); !errors.Is(err, sentinel) {
		t.Fatalf("Format write error = %v, want %v", err, sentinel)
	}
}
