package client

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"wanctl/internal/admission"
	"wanctl/internal/config"
	"wanctl/internal/eventlog"
	"wanctl/internal/metrics"
	"wanctl/internal/relayhttp"
	"wanctl/internal/transport"
)

const (
	defaultDoctorProbeBytes = 1 << 20 // 1 MiB
	maxDoctorProbeBytes     = 2 << 20 // 2 MiB relay cap
)

// DoctorOptions configures a staged relay diagnostic run.
type DoctorOptions struct {
	RelayURL     string
	Token        string
	ProbeBytes   int64
	NewTransport func() http.RoundTripper // optional test hook for HTTP probes
	SkipMetrics  bool                     // optional test hook to suppress local metric writes
}

// DNSProbeResult summarizes DNS resolution timing and address family (never raw IPs).
type DNSProbeResult struct {
	OK        bool   `json:"ok"`
	ResolveMS int64  `json:"resolve_ms"`
	Family    string `json:"family,omitempty"`
	Error     string `json:"error,omitempty"`
}

// TCPProbeResult summarizes TCP connection timing.
type TCPProbeResult struct {
	OK     bool   `json:"ok"`
	DialMS int64  `json:"dial_ms"`
	Error  string `json:"error,omitempty"`
}

// TLSProbeResult summarizes TLS handshake timing, negotiated ALPN, and /healthz HTTP proto.
type TLSProbeResult struct {
	OK          bool   `json:"ok"`
	Skipped     bool   `json:"skipped,omitempty"`
	TLSMS       int64  `json:"tls_ms"`
	Version     string `json:"version,omitempty"`
	ALPN        string `json:"alpn,omitempty"`
	HTTPProto   string `json:"http_proto,omitempty"`
	FirstByteMS int64  `json:"first_byte_ms,omitempty"`
	Error       string `json:"error,omitempty"`
}

// ProxyProbeResult summarizes active proxy detection (with credentials redacted).
type ProxyProbeResult struct {
	Active bool   `json:"active"`
	Source string `json:"source,omitempty"`
	Proxy  string `json:"proxy,omitempty"`
	Error  string `json:"error,omitempty"`
}

// SpeedProbeResult summarizes one bandwidth probe stage.
type SpeedProbeResult struct {
	OK         bool    `json:"ok"`
	Skipped    bool    `json:"skipped,omitempty"`
	Bytes      int64   `json:"bytes"`
	DurationMS int64   `json:"duration_ms"`
	MBps       float64 `json:"mbps"`
	Streams    int     `json:"streams,omitempty"`
	Error      string  `json:"error,omitempty"`
}

// DoctorReport is the full output of `wanctl doctor`.
type DoctorReport struct {
	Relay          string           `json:"relay"`
	Origin         string           `json:"origin,omitempty"`
	LoggedIn       bool             `json:"logged_in"`
	DNS            DNSProbeResult   `json:"dns"`
	TCP            TCPProbeResult   `json:"tcp"`
	TLS            TLSProbeResult   `json:"tls"`
	Proxy          ProxyProbeResult `json:"proxy"`
	Upload         SpeedProbeResult `json:"upload"`
	SingleDownload SpeedProbeResult `json:"single_download"`
	MultiDownload  SpeedProbeResult `json:"multi_download"`
	Diagnosis      []string         `json:"diagnosis"`
	Healthy        bool             `json:"healthy"`
}

// RunDoctor executes staged DNS, TCP, TLS/HTTP, proxy, upload, and single- vs
// 4-lane download probes against the active or specified relay, emits sanitized
// session/routing telemetry locally, and flushes if effective telemetry is on.
func RunDoctor(ctx context.Context, opts DoctorOptions) (DoctorReport, error) {
	relayRaw := strings.TrimSpace(opts.RelayURL)
	if relayRaw == "" {
		var err error
		relayRaw, err = config.Relay()
		if err != nil {
			return DoctorReport{}, err
		}
	}
	origin, err := config.RelayHTTPOrigin(relayRaw)
	if err != nil {
		return DoctorReport{}, err
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		return DoctorReport{}, fmt.Errorf("invalid relay URL %q", relayRaw)
	}
	token := strings.TrimSpace(opts.Token)
	if token == "" {
		token = config.EnvOr("WANCTL_TOKEN", config.StoredToken())
	}

	probeBytes := opts.ProbeBytes
	if probeBytes <= 0 {
		probeBytes = defaultDoctorProbeBytes
	}
	if probeBytes > maxDoctorProbeBytes {
		probeBytes = maxDoctorProbeBytes
	}

	report := DoctorReport{
		Relay:    sanitizeDisplayURL(relayRaw),
		Origin:   sanitizeDisplayURL(origin),
		LoggedIn: token != "",
	}

	// Stage 4: Proxy status check (run early so TCP/TLS probes understand proxy path).
	report.Proxy = probeProxy(u)

	// Stage 1: DNS resolution (address family only; never store raw IPs).
	host := u.Hostname()
	report.DNS = probeDNS(ctx, host)

	// Stage 2: TCP connect.
	port := u.Port()
	if port == "" {
		if u.Scheme == "https" {
			port = "443"
		} else {
			port = "80"
		}
	}
	var directConn net.Conn
	report.TCP, directConn = probeTCP(ctx, host, port, report.Proxy)

	// Stage 3: TLS handshake + /healthz HTTP probe.
	newRT := opts.NewTransport
	sharedRT := http.RoundTripper(relayhttp.Shared())
	if newRT != nil {
		sharedRT = newRT()
	}
	report.TLS = probeTLSAndHealthz(ctx, u, host, directConn, sharedRT, report.Proxy.Active)

	// Stage 5 & 6: Authenticated upload + single-stream vs 4-lane parallel download.
	if !report.LoggedIn {
		msg := "not logged in; run `wanctl login` to run upload/download speed probes"
		report.Upload = SpeedProbeResult{Skipped: true, Error: msg}
		report.SingleDownload = SpeedProbeResult{Skipped: true, Error: msg}
		report.MultiDownload = SpeedProbeResult{Skipped: true, Streams: 4, Error: msg}
	} else if !report.TCP.OK && !report.TLS.OK {
		msg := "skipped because relay TCP/TLS connection failed"
		report.Upload = SpeedProbeResult{Skipped: true, Error: msg}
		report.SingleDownload = SpeedProbeResult{Skipped: true, Error: msg}
		report.MultiDownload = SpeedProbeResult{Skipped: true, Streams: 4, Error: msg}
	} else {
		upClient := &http.Client{Transport: sharedRT, Timeout: 30 * time.Second}
		report.Upload = probeUpload(ctx, upClient, origin, token, probeBytes)

		downClient := &http.Client{Transport: sharedRT, Timeout: 30 * time.Second}
		report.SingleDownload = probeSingleDownload(ctx, downClient, origin, token, probeBytes)

		laneFactory := newRT
		if laneFactory == nil {
			laneFactory = func() http.RoundTripper { return relayhttp.New(nil) }
		}
		report.MultiDownload = probeMultiDownload(ctx, laneFactory, origin, token, probeBytes, 4)
	}

	report.Diagnosis, report.Healthy = diagnoseDoctorReport(&report)

	if !opts.SkipMetrics {
		recordDoctorMetrics(ctx, sharedRT, relayRaw, token, &report)
	}

	return report, nil
}

func sanitizeDisplayURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	u.User = nil
	return u.String()
}

func probeProxy(target *url.URL) ProxyProbeResult {
	val, cfgSrc := config.ProxySetting()
	req := &http.Request{URL: target}
	pu, err := config.ProxyFunc()(req)
	if err != nil {
		return ProxyProbeResult{Active: true, Source: cfgSrc, Error: err.Error()}
	}
	if pu == nil {
		if val == config.ProxyNone {
			return ProxyProbeResult{Active: false, Source: cfgSrc + " (none)"}
		}
		return ProxyProbeResult{Active: false}
	}
	sanitized := *pu
	sanitized.User = nil
	src := cfgSrc
	if src == "" {
		src = "env"
		for _, k := range []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "ALL_PROXY", "all_proxy"} {
			if os.Getenv(k) != "" {
				src = "env " + k
				break
			}
		}
	}
	return ProxyProbeResult{
		Active: true,
		Source: src,
		Proxy:  sanitized.String(),
	}
}

func probeDNS(ctx context.Context, host string) DNSProbeResult {
	if addr, err := netip.ParseAddr(host); err == nil {
		fam := "ipv4"
		if addr.Is6() {
			fam = "ipv6"
		}
		return DNSProbeResult{OK: true, ResolveMS: 0, Family: fam}
	}
	dnsCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	t0 := time.Now()
	addrs, err := net.DefaultResolver.LookupIPAddr(dnsCtx, host)
	ms := time.Since(t0).Milliseconds()
	if err != nil {
		return DNSProbeResult{OK: false, ResolveMS: ms, Error: err.Error()}
	}
	var hasV4, hasV6 bool
	for _, a := range addrs {
		if a.IP.To4() != nil {
			hasV4 = true
		} else if a.IP.To16() != nil {
			hasV6 = true
		}
	}
	fam := "unknown"
	switch {
	case hasV4 && hasV6:
		fam = "ipv4+ipv6"
	case hasV4:
		fam = "ipv4"
	case hasV6:
		fam = "ipv6"
	}
	return DNSProbeResult{OK: true, ResolveMS: ms, Family: fam}
}

func probeTCP(ctx context.Context, host, port string, proxy ProxyProbeResult) (TCPProbeResult, net.Conn) {
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	addr := net.JoinHostPort(host, port)
	t0 := time.Now()
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	ms := time.Since(t0).Milliseconds()
	if err == nil {
		return TCPProbeResult{OK: true, DialMS: ms}, conn
	}
	if proxy.Active && proxy.Proxy != "" {
		if pu, perr := url.Parse(proxy.Proxy); perr == nil && pu.Host != "" {
			pt0 := time.Now()
			pconn, perr2 := dialer.DialContext(ctx, "tcp", pu.Host)
			pms := time.Since(pt0).Milliseconds()
			if perr2 == nil {
				_ = pconn.Close()
				return TCPProbeResult{OK: true, DialMS: pms}, nil
			}
		}
	}
	return TCPProbeResult{OK: false, DialMS: ms, Error: err.Error()}, nil
}

func probeTLSAndHealthz(ctx context.Context, origin *url.URL, host string, directConn net.Conn, rt http.RoundTripper, proxyActive bool) TLSProbeResult {
	var res TLSProbeResult
	if origin.Scheme != "https" {
		res.Skipped = true
		if directConn != nil {
			_ = directConn.Close()
		}
	} else if directConn != nil {
		defer directConn.Close()
		tlsCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		t0 := time.Now()
		tlsConn := tls.Client(directConn, &tls.Config{
			ServerName: host,
			NextProtos: []string{"h2", "http/1.1"},
		})
		err := tlsConn.HandshakeContext(tlsCtx)
		cancel()
		res.TLSMS = time.Since(t0).Milliseconds()
		if err != nil {
			res.Error = err.Error()
		} else {
			st := tlsConn.ConnectionState()
			res.OK = true
			res.Version = tlsVersionLabel(st.Version)
			res.ALPN = st.NegotiatedProtocol
		}
	} else if !proxyActive {
		res.Error = "skipped: TCP connect failed"
	}

	// Probe /healthz over the HTTP transport to record first-byte latency & HTTP protocol.
	hCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(hCtx, http.MethodGet, origin.String()+"/healthz", nil)
	if err == nil {
		t0 := time.Now()
		resp, err := (&http.Client{Transport: rt, Timeout: 5 * time.Second}).Do(req)
		res.FirstByteMS = time.Since(t0).Milliseconds()
		if err == nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
			resp.Body.Close()
			res.HTTPProto = resp.Proto
			if origin.Scheme == "https" && !res.OK {
				res.OK = true
			}
		} else if res.Error == "" && (origin.Scheme != "https" || proxyActive) {
			res.Error = err.Error()
		}
	}
	return res
}

func tlsVersionLabel(v uint16) string {
	switch v {
	case tls.VersionTLS13:
		return "TLS 1.3"
	case tls.VersionTLS12:
		return "TLS 1.2"
	case tls.VersionTLS11:
		return "TLS 1.1"
	case tls.VersionTLS10:
		return "TLS 1.0"
	default:
		return fmt.Sprintf("0x%04x", v)
	}
}

func probeUpload(ctx context.Context, hc *http.Client, origin, token string, size int64) SpeedProbeResult {
	payload := make([]byte, size)
	reqCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, origin+"/diag/up", bytes.NewReader(payload))
	if err != nil {
		return SpeedProbeResult{Bytes: size, Streams: 1, Error: err.Error()}
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	admission.SetBearer(req, token)

	t0 := time.Now()
	resp, err := hc.Do(req)
	dur := time.Since(t0)
	if err != nil {
		return SpeedProbeResult{Bytes: size, DurationMS: dur.Milliseconds(), Streams: 1, Error: err.Error()}
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 16<<10))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return SpeedProbeResult{
			Bytes:      size,
			DurationMS: dur.Milliseconds(),
			Streams:    1,
			Error:      fmt.Sprintf("HTTP %d", resp.StatusCode),
		}
	}
	return SpeedProbeResult{
		OK:         true,
		Bytes:      size,
		DurationMS: dur.Milliseconds(),
		MBps:       computeMBps(size, dur),
		Streams:    1,
	}
}

func probeSingleDownload(ctx context.Context, hc *http.Client, origin, token string, size int64) SpeedProbeResult {
	reqCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	targetURL := fmt.Sprintf("%s/diag/down?bytes=%d", origin, size)
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, targetURL, nil)
	if err != nil {
		return SpeedProbeResult{Bytes: size, Streams: 1, Error: err.Error()}
	}
	admission.SetBearer(req, token)

	t0 := time.Now()
	resp, err := hc.Do(req)
	if err != nil {
		return SpeedProbeResult{DurationMS: time.Since(t0).Milliseconds(), Streams: 1, Error: err.Error()}
	}
	n, readErr := io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	dur := time.Since(t0)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return SpeedProbeResult{
			Bytes:      n,
			DurationMS: dur.Milliseconds(),
			Streams:    1,
			Error:      fmt.Sprintf("HTTP %d", resp.StatusCode),
		}
	}
	if readErr != nil {
		return SpeedProbeResult{Bytes: n, DurationMS: dur.Milliseconds(), Streams: 1, Error: readErr.Error()}
	}
	return SpeedProbeResult{
		OK:         true,
		Bytes:      n,
		DurationMS: dur.Milliseconds(),
		MBps:       computeMBps(n, dur),
		Streams:    1,
	}
}

func probeMultiDownload(ctx context.Context, newRT func() http.RoundTripper, origin, token string, totalBytes int64, lanes int) SpeedProbeResult {
	perLane := totalBytes / int64(lanes)
	if perLane < 1 {
		perLane = 1
	}
	reqCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		gotTotal int64
		firstErr error
	)
	t0 := time.Now()
	for i := 0; i < lanes; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			hc := &http.Client{Transport: newRT(), Timeout: 30 * time.Second}
			targetURL := fmt.Sprintf("%s/diag/down?bytes=%d", origin, perLane)
			req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, targetURL, nil)
			if err != nil {
				mu.Lock()
				if firstErr == nil {
					firstErr = err
				}
				mu.Unlock()
				return
			}
			admission.SetBearer(req, token)
			resp, err := hc.Do(req)
			if err != nil {
				mu.Lock()
				if firstErr == nil {
					firstErr = err
				}
				mu.Unlock()
				return
			}
			n, rerr := io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			mu.Lock()
			gotTotal += n
			if resp.StatusCode < 200 || resp.StatusCode >= 300 {
				if firstErr == nil {
					firstErr = fmt.Errorf("HTTP %d", resp.StatusCode)
				}
			} else if rerr != nil && firstErr == nil {
				firstErr = rerr
			}
			mu.Unlock()
		}()
	}
	wg.Wait()
	dur := time.Since(t0)
	if firstErr != nil {
		return SpeedProbeResult{
			Bytes:      gotTotal,
			DurationMS: dur.Milliseconds(),
			Streams:    lanes,
			Error:      firstErr.Error(),
		}
	}
	return SpeedProbeResult{
		OK:         true,
		Bytes:      gotTotal,
		DurationMS: dur.Milliseconds(),
		MBps:       computeMBps(gotTotal, dur),
		Streams:    lanes,
	}
}

func computeMBps(bytes int64, dur time.Duration) float64 {
	if bytes <= 0 {
		return 0
	}
	if dur <= 0 {
		dur = time.Microsecond
	}
	return float64(bytes) / (1e6 * dur.Seconds())
}

func diagnoseDoctorReport(r *DoctorReport) ([]string, bool) {
	var notes []string
	healthy := true

	if !r.DNS.OK {
		healthy = false
		notes = append(notes, "DNS resolution failed: verify relay hostname and local DNS settings")
	}
	if !r.TCP.OK {
		healthy = false
		notes = append(notes, "TCP connection failed: verify relay reachability, firewall, or proxy configuration")
	}
	if !r.TLS.Skipped && !r.TLS.OK {
		healthy = false
		notes = append(notes, "TLS handshake failed: check certificate trust, system clock, or TLS-intercepting proxy")
	}
	if r.Proxy.Active {
		if r.Proxy.Error != "" {
			healthy = false
			notes = append(notes, "Proxy configuration error: "+r.Proxy.Error)
		} else {
			notes = append(notes, fmt.Sprintf("Proxy active (%s): HTTP/3 is bypassed automatically and traffic uses HTTP/2", r.Proxy.Source))
		}
	}

	if r.LoggedIn && r.TCP.OK && (r.TLS.OK || r.TLS.Skipped) {
		if !r.Upload.OK && !r.Upload.Skipped {
			healthy = false
			notes = append(notes, "Upload probe (/diag/up) failed: "+r.Upload.Error)
		}
		if !r.SingleDownload.OK && !r.SingleDownload.Skipped {
			healthy = false
			notes = append(notes, "Single-stream download probe (/diag/down) failed: "+r.SingleDownload.Error)
		}
		if !r.MultiDownload.OK && !r.MultiDownload.Skipped {
			healthy = false
			notes = append(notes, "4-lane parallel download probe (/diag/down) failed: "+r.MultiDownload.Error)
		}
		if r.SingleDownload.OK && r.MultiDownload.OK && r.SingleDownload.MBps > 0 {
			ratio := r.MultiDownload.MBps / r.SingleDownload.MBps
			if ratio >= 1.8 && r.SingleDownload.MBps < 5.0 {
				notes = append(notes, fmt.Sprintf(
					"Single-stream download is throttled or experiencing packet loss (4-lane parallel is %.1fx faster: %.2f vs %.2f MB/s); keep transport=http enabled",
					ratio, r.MultiDownload.MBps, r.SingleDownload.MBps,
				))
			} else if r.Upload.OK && r.Upload.MBps > 0 && r.SingleDownload.MBps < r.Upload.MBps*0.4 {
				notes = append(notes, fmt.Sprintf(
					"Single-stream download (%.2f MB/s) is much slower than upload (%.2f MB/s); check downlink shaping or proxy buffering",
					r.SingleDownload.MBps, r.Upload.MBps,
				))
			}
		}
	}

	if len(notes) == 0 {
		notes = append(notes, "Relay connectivity and transfer path look healthy.")
	} else if healthy {
		notes = append(notes, "Relay connectivity is healthy.")
	}
	return notes, healthy
}

func recordDoctorMetrics(ctx context.Context, rt http.RoundTripper, relayURL, token string, r *DoctorReport) {
	store, err := eventlog.OpenMetrics()
	if err != nil {
		return
	}
	ver := getDefaultVersion()
	path := metrics.PathRelayWS
	if config.Transport() == "http" {
		path = metrics.PathRelayHTTP
	}

	var errStage, errCode string
	switch {
	case !r.DNS.OK:
		errStage, errCode = metrics.ClassifyError(errors.New(r.DNS.Error))
		if errStage == metrics.ErrStageNone {
			errStage = metrics.ErrStageResolve
		}
	case !r.TCP.OK:
		errStage, errCode = metrics.ClassifyError(errors.New(r.TCP.Error))
		if errStage == metrics.ErrStageNone {
			errStage = metrics.ErrStageDial
		}
	case !r.TLS.Skipped && !r.TLS.OK:
		errStage, errCode = metrics.ClassifyError(errors.New(r.TLS.Error))
		if errStage == metrics.ErrStageNone {
			errStage = metrics.ErrStageTLS
		}
	}

	_ = store.AppendMetric(metrics.Event{
		Group: metrics.GroupSession,
		Role:  metrics.RoleClient,
		Ver:   ver,
		Session: &metrics.SessionEvent{
			Path:        path,
			ProxyUsed:   r.Proxy.Active,
			PoolHit:     false,
			ResolveMS:   r.DNS.ResolveMS,
			DialMS:      r.TCP.DialMS,
			TLSMS:       r.TLS.TLSMS,
			FirstByteMS: r.TLS.FirstByteMS,
			ErrStage:    errStage,
			ErrCode:     errCode,
		},
	})

	rttMS := r.TLS.FirstByteMS
	if rttMS <= 0 {
		rttMS = r.TCP.DialMS
	}
	_ = store.AppendMetric(metrics.Event{
		Group: metrics.GroupRouting,
		Role:  metrics.RoleClient,
		Ver:   ver,
		Routing: &metrics.RoutingEvent{
			RelayID:    "default",
			ProbeRTTMS: rttMS,
		},
	})

	if token == "" {
		return
	}
	if env := os.Getenv("WANCTL_TELEMETRY"); env != "" && env != "on" {
		return
	}
	deviceID, _ := transport.LoadOrCreateDeviceID()
	hc := &http.Client{Transport: rt, Timeout: 5 * time.Second}
	_, _ = flushMetricsWithStore(ctx, hc, relayURL, token, deviceID, store)
}
