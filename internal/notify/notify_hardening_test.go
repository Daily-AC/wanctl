package notify

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type funcResolver func(context.Context, string) ([]net.IPAddr, error)

func (f funcResolver) LookupIPAddr(ctx context.Context, host string) ([]net.IPAddr, error) {
	return f(ctx, host)
}

func TestForbiddenIPAndCheckedIPsMatrix(t *testing.T) {
	forbiddenCases := []struct {
		name string
		ip   string
	}{
		{"ipv4_loopback", "127.0.0.1"},
		{"ipv4_loopback_high", "127.255.255.254"},
		{"ipv6_loopback", "::1"},
		{"aws_imds_link_local", "169.254.169.254"},
		{"ipv4_link_local", "169.254.0.1"},
		{"cgnat_base", "100.64.0.0"},
		{"cgnat_first", "100.64.0.1"},
		{"cgnat_last", "100.127.255.255"},
		{"rfc1918_10", "10.0.0.1"},
		{"rfc1918_172", "172.16.0.1"},
		{"rfc1918_192", "192.168.1.1"},
		{"ipv6_ula_fc00", "fc00::1"},
		{"ipv6_aws_imds_fd00", "fd00:ec2::254"},
		{"ipv6_link_local", "fe80::1"},
		{"ipv4_mapped_loopback", "::ffff:127.0.0.1"},
		{"ipv4_mapped_rfc1918", "::ffff:10.0.0.1"},
		{"ipv4_mapped_imds", "::ffff:169.254.169.254"},
		{"ipv4_mapped_cgnat", "::ffff:100.64.0.1"},
		{"ipv4_unspecified", "0.0.0.0"},
		{"ipv6_unspecified", "::"},
		{"ipv4_multicast", "224.0.0.1"},
		{"ipv6_multicast", "ff02::1"},
		{"ipv4_broadcast", "255.255.255.255"},
	}
	if !forbiddenIP(nil) {
		t.Error("forbiddenIP(nil) = false, want true")
	}
	for _, tc := range forbiddenCases {
		t.Run("forbidden/"+tc.name, func(t *testing.T) {
			ip := net.ParseIP(tc.ip)
			if ip == nil {
				t.Fatalf("failed to parse test IP %q", tc.ip)
			}
			if !forbiddenIP(ip) {
				t.Errorf("forbiddenIP(%s) = false, want true", tc.ip)
			}
			res := staticResolver{"target.example": {{IP: ip}}}
			if _, err := checkedIPs(context.Background(), res, "target.example"); err == nil {
				t.Errorf("checkedIPs accepted forbidden resolved IP %s", tc.ip)
			}
		})
	}

	allowedCases := []string{
		"203.0.113.8",
		"1.1.1.1",
		"100.63.255.255",
		"100.128.0.0",
		"2001:4860:4860::8888",
	}
	for _, raw := range allowedCases {
		ip := net.ParseIP(raw)
		if forbiddenIP(ip) {
			t.Errorf("forbiddenIP(%s) = true, want false for public IP", raw)
		}
		res := staticResolver{"public.example": {{IP: ip}}}
		got, err := checkedIPs(context.Background(), res, "public.example")
		if err != nil || len(got) != 1 || !got[0].IP.Equal(ip) {
			t.Errorf("checkedIPs(%s) = (%v, %v), want allowed", raw, got, err)
		}
	}

	t.Run("multi_ip_mixed_public_and_private_must_reject", func(t *testing.T) {
		mixedSets := [][]net.IPAddr{
			{{IP: net.ParseIP("203.0.113.8")}, {IP: net.ParseIP("127.0.0.1")}},
			{{IP: net.ParseIP("127.0.0.1")}, {IP: net.ParseIP("203.0.113.8")}},
			{{IP: net.ParseIP("203.0.113.8")}, {IP: net.ParseIP("100.64.0.1")}},
			{{IP: net.ParseIP("203.0.113.8")}, {IP: net.ParseIP("fd00:ec2::254")}},
			{{IP: net.ParseIP("203.0.113.8")}, {IP: net.ParseIP("::ffff:10.0.0.1")}},
		}
		for i, ips := range mixedSets {
			res := staticResolver{"mixed.example": ips}
			if _, err := checkedIPs(context.Background(), res, "mixed.example"); err == nil {
				t.Errorf("case %d: checkedIPs accepted mixed public+private set %v", i, ips)
			}
		}
	})

	t.Run("empty_and_error_dns_responses", func(t *testing.T) {
		if _, err := checkedIPs(context.Background(), staticResolver{"empty.example": nil}, "empty.example"); err == nil {
			t.Error("checkedIPs accepted empty IP list")
		}
		sentinel := errors.New("dns servfail")
		errRes := funcResolver(func(context.Context, string) ([]net.IPAddr, error) {
			return nil, sentinel
		})
		if _, err := checkedIPs(context.Background(), errRes, "err.example"); !errors.Is(err, sentinel) {
			t.Errorf("checkedIPs error = %v, want wrapped %v", err, sentinel)
		}
	})

	t.Run("literal_ip_urls_bypass_dns_and_enforce_policy", func(t *testing.T) {
		neverLookup := funcResolver(func(_ context.Context, host string) ([]net.IPAddr, error) {
			t.Fatalf("LookupIPAddr unexpectedly called for literal IP host %q", host)
			return nil, nil
		})
		forbiddenURLs := []string{
			"https://127.0.0.1/hook",
			"https://127.0.0.1:8443/hook",
			"https://[::1]/hook",
			"https://169.254.169.254/latest/meta-data/",
			"https://100.64.0.1/hook",
			"https://[fc00::1]/hook",
			"https://[fd00:ec2::254]/hook",
			"https://[fe80::1]/hook",
			"https://[::ffff:127.0.0.1]/hook",
			"https://[::ffff:10.0.0.1]/hook",
			"https://0.0.0.0/hook",
			"https://224.0.0.1/hook",
		}
		for _, raw := range forbiddenURLs {
			if err := ValidateDestinationURL(context.Background(), raw, neverLookup); err == nil {
				t.Errorf("ValidateDestinationURL(%q) = nil, want forbidden IP rejection", raw)
			}
		}
		for _, raw := range []string{"https://203.0.113.8/hook", "https://[2001:4860:4860::8888]/hook"} {
			if err := ValidateDestinationURL(context.Background(), raw, neverLookup); err != nil {
				t.Errorf("ValidateDestinationURL(%q) = %v, want nil", raw, err)
			}
		}
	})
}

func TestNewSenderDefaultTransportBlocksDNSRebindingAtDialTime(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	_, port, err := net.SplitHostPort(srv.Listener.Addr().String())
	if err != nil {
		t.Fatalf("split listener addr: %v", err)
	}

	rebindTargets := []struct {
		name string
		ips  []net.IPAddr
	}{
		{"loopback_v4", []net.IPAddr{{IP: net.ParseIP("127.0.0.1")}}},
		{"loopback_v6", []net.IPAddr{{IP: net.ParseIP("::1")}}},
		{"imds", []net.IPAddr{{IP: net.ParseIP("169.254.169.254")}}},
		{"cgnat", []net.IPAddr{{IP: net.ParseIP("100.64.0.1")}}},
		{"ipv4_mapped_loopback", []net.IPAddr{{IP: net.ParseIP("::ffff:127.0.0.1")}}},
		{"mixed_public_and_private", []net.IPAddr{{IP: net.ParseIP("203.0.113.8")}, {IP: net.ParseIP("127.0.0.1")}}},
	}

	for _, tc := range rebindTargets {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			rebindRes := funcResolver(func(_ context.Context, host string) ([]net.IPAddr, error) {
				n := calls.Add(1)
				if n == 1 {
					// Pre-flight ValidateDestinationURL sees a public IP.
					return []net.IPAddr{{IP: net.ParseIP("203.0.113.8")}}, nil
				}
				// Dial-time lookup inside checkedDialContext rebinds to a forbidden address.
				return tc.ips, nil
			})

			// Do NOT set Options.Client: exercise NewSender's REAL default transport and checkedDialContext.
			s := NewSender(Options{Resolver: rebindRes, MaxAttempts: 1})
			tr, ok := s.client.Transport.(*http.Transport)
			if !ok {
				t.Fatalf("default transport type = %T, want *http.Transport", s.client.Transport)
			}
			if tr.Proxy != nil {
				t.Fatal("default transport must disable Proxy to prevent proxy-based SSRF bypass")
			}
			if s.client.Timeout != 5*time.Second {
				t.Fatalf("default timeout = %v, want 5s", s.client.Timeout)
			}

			dst := Destination{URL: "https://rebind.example:" + port + "/hook", Format: FormatJSON}
			_, err := s.Send(context.Background(), dst, fixedEvent())
			if err == nil {
				t.Fatal("Send succeeded despite DNS rebinding to forbidden IP at dial time")
			}
			if !strings.Contains(err.Error(), "forbidden address") {
				t.Fatalf("expected forbidden address rejection at dial time, got: %v", err)
			}
			if gotCalls := calls.Load(); gotCalls < 2 {
				t.Fatalf("resolver calls = %d, want >= 2 (pre-flight + dial-time check)", gotCalls)
			}
			if hits.Load() != 0 {
				t.Fatalf("local TLS server received %d requests after DNS rebinding", hits.Load())
			}
		})
	}

	t.Run("checkedDialContext_rejects_malformed_address", func(t *testing.T) {
		dial := checkedDialContext(publicResolver())
		if _, err := dial(context.Background(), "tcp", "missing-port"); err == nil {
			t.Fatal("checkedDialContext accepted address without port")
		}
	})
}

func TestNewSenderRejectsInsecureRedirects(t *testing.T) {
	res := staticResolver{
		"hook.example":      {{IP: net.ParseIP("203.0.113.8")}},
		"downgrade.example": {{IP: net.ParseIP("203.0.113.9")}},
		"internal.example":  {{IP: net.ParseIP("127.0.0.1")}},
	}
	s := NewSender(Options{Resolver: res, MaxAttempts: 1})

	t.Run("default_client_enforces_CheckRedirect", func(t *testing.T) {
		if s.client.CheckRedirect == nil {
			t.Fatal("NewSender default http.Client has nil CheckRedirect: Go's default policy follows up to 10 redirects, allowing HTTPS->HTTP downgrade and redirect to arbitrary hosts")
		}
		originReq, _ := http.NewRequest(http.MethodPost, "https://hook.example/webhook", nil)
		via := []*http.Request{originReq}

		badTargets := []struct {
			name string
			url  string
		}{
			{"https_to_http_downgrade", "http://downgrade.example/steal"},
			{"redirect_with_userinfo", "https://user:pass@downgrade.example/steal"},
			{"redirect_to_loopback_literal", "https://127.0.0.1/admin"},
			{"redirect_to_imds_literal", "https://169.254.169.254/latest/meta-data/"},
			{"redirect_to_private_resolved_host", "https://internal.example/admin"},
		}
		for _, tc := range badTargets {
			nextReq, err := http.NewRequest(http.MethodGet, tc.url, nil)
			if err != nil {
				t.Fatalf("new request %s: %v", tc.url, err)
			}
			if err := s.client.CheckRedirect(nextReq, via); err == nil {
				t.Errorf("%s (%s): CheckRedirect returned nil, allowing insecure redirect", tc.name, tc.url)
			}
		}
	})

	t.Run("live_tls_302_and_307_must_not_downgrade_to_http", func(t *testing.T) {
		for _, status := range []int{http.StatusFound, http.StatusTemporaryRedirect} {
			var plainHits atomic.Int32
			var leakedBody atomic.Value
			plainSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				plainHits.Add(1)
				b, _ := io.ReadAll(r.Body)
				leakedBody.Store(string(b))
				w.WriteHeader(http.StatusNoContent)
			}))

			tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, plainSrv.URL+"/downgraded", status)
			}))

			// Preserve NewSender's exact CheckRedirect policy while trusting httptest's self-signed TLS cert.
			client := &http.Client{
				Transport:     tlsSrv.Client().Transport,
				CheckRedirect: s.client.CheckRedirect,
				Timeout:       5 * time.Second,
			}
			req, err := http.NewRequest(http.MethodPost, tlsSrv.URL+"/hook", strings.NewReader(`{"event":"approval.pending"}`))
			if err != nil {
				tlsSrv.Close()
				plainSrv.Close()
				t.Fatal(err)
			}
			resp, err := client.Do(req)
			if resp != nil {
				_ = resp.Body.Close()
			}
			tlsSrv.Close()
			plainSrv.Close()

			if plainHits.Load() != 0 {
				t.Errorf("HTTP %d from HTTPS webhook downgraded to plaintext HTTP (%d hits, leaked body=%v)", status, plainHits.Load(), leakedBody.Load())
			}
			if err == nil && resp != nil && resp.StatusCode >= 200 && resp.StatusCode < 300 {
				t.Errorf("HTTP %d redirect ended with 2xx status %d after following redirect", status, resp.StatusCode)
			}
		}
	})
}

func TestValidateURLAndValidateDestination(t *testing.T) {
	validURLs := []string{
		"https://hook.example/topic",
		"https://hook.example:8443/a/b?k=v",
		"https://oapi.dingtalk.com/robot/send?access_token=wanctl_tok_123",
	}
	for _, u := range validURLs {
		if err := ValidateURL(u); err != nil {
			t.Errorf("ValidateURL(%q) = %v, want nil", u, err)
		}
	}

	invalidURLs := []string{
		"",
		"   ",
		"http://hook.example/topic",
		"ftp://hook.example/topic",
		"ws://hook.example/topic",
		"wss://hook.example/topic",
		"javascript:alert(1)",
		"file:///etc/passwd",
		"https:///missing-host",
		"hook.example/no-scheme",
		"https://user@hook.example/topic",
		"https://user:pass@hook.example/topic",
		"https://hook.example/\nheader-inject",
	}
	for _, u := range invalidURLs {
		if err := ValidateURL(u); err == nil {
			t.Errorf("ValidateURL(%q) = nil, want error", u)
		}
	}

	dstCases := []struct {
		name    string
		dst     Destination
		wantErr bool
	}{
		{"json_valid", Destination{URL: "https://hook.example/x", Format: FormatJSON}, false},
		{"feishu_valid", Destination{URL: "https://open.feishu.cn/open-apis/bot/v2/hook/id", Format: FormatFeishu}, false},
		{"dingtalk_valid", Destination{URL: "https://oapi.dingtalk.com/robot/send?access_token=tok123", Format: FormatDingTalk}, false},
		{"dingtalk_uppercase_host", Destination{URL: "https://OAPI.DINGTALK.COM/robot/send?access_token=tok123", Format: FormatDingTalk}, false},
		{"dingtalk_wrong_host", Destination{URL: "https://evil.dingtalk.com/robot/send?access_token=tok123", Format: FormatDingTalk}, true},
		{"dingtalk_suffix_spoof_host", Destination{URL: "https://oapi.dingtalk.com.evil.example/robot/send?access_token=tok123", Format: FormatDingTalk}, true},
		{"dingtalk_wrong_path", Destination{URL: "https://oapi.dingtalk.com/robot/send/extra?access_token=tok123", Format: FormatDingTalk}, true},
		{"dingtalk_missing_token", Destination{URL: "https://oapi.dingtalk.com/robot/send", Format: FormatDingTalk}, true},
		{"dingtalk_empty_token", Destination{URL: "https://oapi.dingtalk.com/robot/send?access_token=", Format: FormatDingTalk}, true},
		{"dingtalk_http_scheme", Destination{URL: "http://oapi.dingtalk.com/robot/send?access_token=tok123", Format: FormatDingTalk}, true},
		{"dingtalk_userinfo", Destination{URL: "https://u:p@oapi.dingtalk.com/robot/send?access_token=tok123", Format: FormatDingTalk}, true},
		{"unsupported_format", Destination{URL: "https://hook.example/x", Format: "slack"}, true},
		{"empty_format", Destination{URL: "https://hook.example/x", Format: ""}, true},
		{"uppercase_format", Destination{URL: "https://hook.example/x", Format: "JSON"}, true},
	}
	for _, tc := range dstCases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateDestination(tc.dst)
			if (err != nil) != tc.wantErr {
				t.Errorf("ValidateDestination(%+v) err = %v, wantErr = %v", tc.dst, err, tc.wantErr)
			}
		})
	}

	t.Run("whitespace_padded_url_must_not_panic", func(t *testing.T) {
		noPanic := func(label string, fn func()) {
			defer func() {
				if r := recover(); r != nil {
					t.Errorf("%s panicked on whitespace-padded URL: %v", label, r)
				}
			}()
			fn()
		}
		noPanic("ValidateDestination(DingTalk)", func() {
			_ = ValidateDestination(Destination{
				URL:    " https://oapi.dingtalk.com/robot/send?access_token=tok123 ",
				Format: FormatDingTalk,
			})
		})
		noPanic("ValidateDestinationURL(loopback)", func() {
			if err := ValidateDestinationURL(context.Background(), " https://127.0.0.1/hook ", publicResolver()); err == nil {
				t.Error("ValidateDestinationURL accepted whitespace-padded loopback URL")
			}
		})
		noPanic("DingTalkSignedURL", func() {
			_, _ = DingTalkSignedURL(" https://oapi.dingtalk.com/robot/send?access_token=tok123 ", "sec", 1600000000000)
		})
	})
}

func TestMaskURLStripsCredentials(t *testing.T) {
	cases := []struct {
		name      string
		raw       string
		want      string
		forbidden []string
	}{
		{
			name:      "dingtalk_query_secret",
			raw:       "https://oapi.dingtalk.com/robot/send?access_token=wanctl_super_secret_9876",
			want:      "https://oapi.dingtalk.com/...9876",
			forbidden: []string{"access_token", "wanctl_super_secret", "/robot/send"},
		},
		{
			name:      "feishu_path_secret",
			raw:       "https://open.feishu.cn/open-apis/bot/v2/hook/abcdef0123456789",
			want:      "https://open.feishu.cn/...6789",
			forbidden: []string{"abcdef012345", "bot/v2/hook"},
		},
		{
			name:      "userinfo_not_leaked",
			raw:       "https://alice:topsecretpass@hook.example/secretpath/abcd",
			want:      "https://hook.example/...abcd",
			forbidden: []string{"alice", "topsecretpass", "secretpath"},
		},
		{name: "empty", raw: "", want: ""},
		{name: "malformed", raw: "://bad", want: ""},
		{name: "no_host", raw: "https:///path/only", want: ""},
		{name: "relative", raw: "/just/a/path", want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := MaskURL(tc.raw)
			if got != tc.want {
				t.Errorf("MaskURL(%q) = %q, want %q", tc.raw, got, tc.want)
			}
			for _, secret := range tc.forbidden {
				if strings.Contains(got, secret) {
					t.Errorf("MaskURL(%q) leaked %q in %q", tc.raw, secret, got)
				}
			}
		})
	}
}

func TestSenderRetryMatrixAndContextCancel(t *testing.T) {
	dst := Destination{URL: "https://hook.example/topic", Format: FormatJSON}

	t.Run("no_retry_on_non_retryable_4xx", func(t *testing.T) {
		for _, status := range []int{http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusUnprocessableEntity} {
			var calls int
			client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				calls++
				return response(status, "client error"), nil
			})}
			s := NewSender(Options{Client: client, Resolver: publicResolver(), MaxAttempts: 3, RetryBackoff: time.Millisecond})
			res, err := s.Send(context.Background(), dst, fixedEvent())
			if err == nil {
				t.Errorf("status %d: expected error, got nil", status)
			}
			if calls != 1 || res.Attempts != 1 || res.HTTPStatus != status {
				t.Errorf("status %d: calls=%d res=%+v, want 1 attempt with no retry", status, calls, res)
			}
		}
	})

	t.Run("retries_up_to_MaxAttempts_on_429_and_5xx", func(t *testing.T) {
		for _, status := range []int{http.StatusTooManyRequests, http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout} {
			var calls int
			client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				calls++
				return response(status, "transient"), nil
			})}
			s := NewSender(Options{Client: client, Resolver: publicResolver(), MaxAttempts: 3, RetryBackoff: time.Millisecond})
			res, err := s.Send(context.Background(), dst, fixedEvent())
			if err == nil {
				t.Errorf("status %d: expected error after exhausting retries", status)
			}
			if calls != 3 || res.Attempts != 3 || res.HTTPStatus != status {
				t.Errorf("status %d: calls=%d res=%+v, want 3 attempts", status, calls, res)
			}
		}
	})

	t.Run("succeeds_on_retry_after_429_and_503", func(t *testing.T) {
		statuses := []int{http.StatusTooManyRequests, http.StatusServiceUnavailable, http.StatusNoContent}
		var calls int
		client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			code := statuses[calls]
			calls++
			return response(code, ""), nil
		})}
		s := NewSender(Options{Client: client, Resolver: publicResolver(), MaxAttempts: 3, RetryBackoff: time.Millisecond})
		res, err := s.Send(context.Background(), dst, fixedEvent())
		if err != nil || calls != 3 || res.Attempts != 3 || res.HTTPStatus != http.StatusNoContent {
			t.Fatalf("recovery send = (%+v, %v), calls = %d", res, err, calls)
		}
	})

	t.Run("no_retry_on_provider_errors_in_200", func(t *testing.T) {
		cases := []struct {
			name string
			dst  Destination
			body string
		}{
			{"feishu_invalid_json", Destination{URL: "https://open.feishu.cn/open-apis/bot/v2/hook/id", Format: FormatFeishu}, "not-json"},
			{"dingtalk_invalid_json", Destination{URL: "https://oapi.dingtalk.com/robot/send?access_token=abc", Format: FormatDingTalk}, "not-json"},
			{"dingtalk_missing_errcode", Destination{URL: "https://oapi.dingtalk.com/robot/send?access_token=abc", Format: FormatDingTalk}, `{"errmsg":"ok"}`},
		}
		for _, tc := range cases {
			var calls int
			client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				calls++
				return response(http.StatusOK, tc.body), nil
			})}
			s := NewSender(Options{Client: client, Resolver: publicResolver(), MaxAttempts: 3, RetryBackoff: time.Millisecond})
			res, err := s.Send(context.Background(), tc.dst, fixedEvent())
			if err == nil || calls != 1 || res.Attempts != 1 {
				t.Errorf("%s: calls=%d res=%+v err=%v, want 1 attempt error", tc.name, calls, res, err)
			}
		}
	})

	t.Run("ctx_cancel_during_retry_backoff", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		var calls int
		client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			calls++
			go func() {
				time.Sleep(15 * time.Millisecond)
				cancel()
			}()
			return response(http.StatusServiceUnavailable, "busy"), nil
		})}
		s := NewSender(Options{Client: client, Resolver: publicResolver(), MaxAttempts: 4, RetryBackoff: 5 * time.Second})
		start := time.Now()
		res, err := s.Send(ctx, dst, fixedEvent())
		elapsed := time.Since(start)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if calls != 1 || res.Attempts != 1 {
			t.Fatalf("calls=%d res=%+v, want 1 attempt before cancel", calls, res)
		}
		if elapsed > time.Second {
			t.Fatalf("Send did not abort promptly on ctx cancel (took %v)", elapsed)
		}
	})
}

func TestLimiterWindowResetBackwardClockAndNamespaceIsolation(t *testing.T) {
	base := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	l := newLimiter(3, time.Minute)

	// Exhaust namespace "alice".
	for i := 0; i < 3; i++ {
		ok, notice := l.allow("alice", base.Add(time.Duration(i)*time.Second))
		if !ok || notice {
			t.Fatalf("alice call %d = (%v, %v), want (true, false)", i+1, ok, notice)
		}
	}
	if ok, notice := l.allow("alice", base.Add(10*time.Second)); ok || !notice {
		t.Fatalf("alice 4th call = (%v, %v), want (false, true)", ok, notice)
	}
	if ok, notice := l.allow("alice", base.Add(time.Minute-time.Nanosecond)); ok || notice {
		t.Fatalf("alice just before window end = (%v, %v), want (false, false)", ok, notice)
	}

	// Namespace isolation: "bob" still gets its full allowance.
	for i := 0; i < 3; i++ {
		ok, notice := l.allow("bob", base.Add(20*time.Second))
		if !ok || notice {
			t.Fatalf("bob call %d = (%v, %v), want (true, false)", i+1, ok, notice)
		}
	}
	if ok, notice := l.allow("bob", base.Add(21*time.Second)); ok || !notice {
		t.Fatalf("bob 4th call = (%v, %v), want (false, true)", ok, notice)
	}

	// Window reset at exact boundary (start + window).
	resetAt := base.Add(time.Minute)
	for i := 0; i < 3; i++ {
		ok, notice := l.allow("alice", resetAt.Add(time.Duration(i)*time.Second))
		if !ok || notice {
			t.Fatalf("alice post-reset call %d = (%v, %v), want (true, false)", i+1, ok, notice)
		}
	}
	if ok, notice := l.allow("alice", resetAt.Add(10*time.Second)); ok || !notice {
		t.Fatalf("alice post-reset throttle notice = (%v, %v), want (false, true)", ok, notice)
	}

	// Backward clock jump resets the window instead of locking out the namespace.
	jumpedBack := resetAt.Add(-30 * time.Second)
	for i := 0; i < 3; i++ {
		ok, notice := l.allow("alice", jumpedBack.Add(time.Duration(i)*time.Second))
		if !ok || notice {
			t.Fatalf("alice post-backward-jump call %d = (%v, %v), want (true, false)", i+1, ok, notice)
		}
	}
	if ok, notice := l.allow("alice", jumpedBack.Add(5*time.Second)); ok || !notice {
		t.Fatalf("alice post-backward-jump 4th call = (%v, %v), want (false, true)", ok, notice)
	}

	// Concurrent safety under -race.
	cl := newLimiter(15, time.Minute)
	var wg sync.WaitGroup
	var allowedCount, noticeCount atomic.Int32
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				ok, notice := cl.allow("shared-ns", base)
				if ok {
					allowedCount.Add(1)
				}
				if notice {
					noticeCount.Add(1)
				}
			}
		}()
	}
	wg.Wait()
	if allowedCount.Load() != 15 || noticeCount.Load() != 1 {
		t.Fatalf("concurrent allow = %d, notices = %d; want 15 and 1", allowedCount.Load(), noticeCount.Load())
	}
}
