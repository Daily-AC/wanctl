package metrics

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand"
	"net"
	"net/url"
	"strings"
	"syscall"
	"testing"
	"time"
)

func boolPtr(b bool) *bool { return &b }

func TestSanitizeAndValidateAllFourGroups(t *testing.T) {
	ts := time.Date(2026, 12, 7, 8, 0, 0, 0, time.FixedZone("CST", 8*3600))
	cases := []Event{
		{
			TS:    ts,
			Group: GroupSession,
			Role:  RoleClient,
			Ver:   "v0.31.1",
			Session: &SessionEvent{
				Path:        PathRelayHTTP,
				ProxyUsed:   true,
				PoolHit:     false,
				ResolveMS:   12,
				DialMS:      34,
				TLSMS:       56,
				FirstByteMS: 78,
				ErrStage:    ErrStageTLS,
				ErrCode:     "tls_handshake",
			},
		},
		{
			TS:    ts,
			Group: GroupTransfer,
			Role:  RoleAgent,
			Ver:   "v0.31.1",
			Transfer: &TransferEvent{
				Dir:        DirDown,
				Path:       PathLAN,
				BytesRaw:   8 << 20,
				BytesWire:  2 << 20,
				Compressed: true,
				DurationMS: 1000,
				ChunkMin:   256 << 10,
				ChunkMax:   1 << 20,
				ChunkCount: 8,
				P50ChunkMS: 100,
				P95ChunkMS: 180,
				MaxChunkMS: 220,
				RetryCount: 1,
				HedgeSent:  2,
				HedgeWon:   1,
				LaneResets: 0,
			},
		},
		{
			TS:    ts,
			Group: GroupLifecycle,
			Role:  RoleAgent,
			Ver:   "v0.31.1",
			Lifecycle: &LifecycleEvent{
				ReconnectReason:   "network_change",
				OfflineDurationMS: 4500,
				UpdateFrom:        "v0.31.0",
				UpdateTo:          "v0.31.1",
				UpdateOK:          boolPtr(true),
				RSSMB:             24.5,
				Goroutines:        42,
			},
		},
		{
			TS:    ts,
			Group: GroupRouting,
			Role:  RoleClient,
			Ver:   "v0.31.1",
			Routing: &RoutingEvent{
				RelayID:           "tchk",
				ProbeRTTMS:        28,
				LANAttempted:      true,
				LANOK:             false,
				LANFallbackReason: LANFallbackTimeout200ms,
				LANProbeMS:        201,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.Group, func(t *testing.T) {
			clean, err := SanitizeEvent(tc)
			if err != nil {
				t.Fatalf("SanitizeEvent: %v", err)
			}
			if clean.ID == "" {
				t.Fatal("expected generated UUID ID")
			}
			if clean.TS.Location() != time.UTC {
				t.Fatalf("expected UTC location, got %v", clean.TS.Location())
			}
			if clean.OS == "" || clean.Arch == "" {
				t.Fatalf("expected os/arch defaults, got %q/%q", clean.OS, clean.Arch)
			}
			if err := ValidateEvent(clean); err != nil {
				t.Fatalf("ValidateEvent: %v", err)
			}
		})
	}
}

func TestValidateRejectsForbiddenContentAndInvalidFields(t *testing.T) {
	base := Event{
		ID:    "ev-1",
		TS:    time.Now().UTC(),
		Group: GroupSession,
		Role:  RoleClient,
		OS:    "darwin",
		Arch:  "arm64",
		Ver:   "v0.31.1",
		Session: &SessionEvent{
			Path: PathRelayHTTP,
		},
	}

	dirtyCodes := []string{
		"192.168.1.1",
		"10.0.0.1",
		"err_172.16.0.5",
		"999.192.168.1.1",
		"300.10.0.0.1",
		"010.000.000.001",
		"::1",
		"fe80::1",
		"https://relay.example.com",
		"/etc/passwd",
		`C:\Users\alice\secret`,
		"ls -la /tmp",
		"WANCTL_TOKEN=secret",
		"wanctl_secret_123",
		"ghp_abcdef123456",
		"bearer_xyz",
		"UPPERCASE",
		"space here",
		strings.Repeat("a", 49),
	}
	for _, code := range dirtyCodes {
		ev := base
		s := *base.Session
		s.ErrCode = code
		ev.Session = &s
		if err := ValidateEvent(ev); err == nil {
			t.Errorf("ValidateEvent accepted forbidden err_code %q", code)
		}
		if _, err := SanitizeEvent(ev); err == nil {
			t.Errorf("SanitizeEvent accepted forbidden err_code %q", code)
		}
	}

	dirtyRelayIDs := []string{
		"192.168.1.1",
		"10.0.0.2",
		"::1",
		"https://tchk.example.com",
		"tchk.example.com",
		"/var/run/sock",
		"node with spaces",
		"-starts-with-dash",
		strings.Repeat("n", 33),
	}
	for _, rid := range dirtyRelayIDs {
		ev := Event{
			ID:      "ev-r",
			TS:      time.Now().UTC(),
			Group:   GroupRouting,
			Role:    RoleAgent,
			OS:      "linux",
			Arch:    "amd64",
			Ver:     "v0.31.1",
			Routing: &RoutingEvent{RelayID: rid},
		}
		if err := ValidateEvent(ev); err == nil {
			t.Errorf("ValidateEvent accepted forbidden relay_id %q", rid)
		}
		if _, err := SanitizeEvent(ev); err == nil {
			t.Errorf("SanitizeEvent accepted forbidden relay_id %q", rid)
		}
	}

	// Mismatched group pointers.
	mismatch := base
	mismatch.Transfer = &TransferEvent{Dir: DirUp, Path: PathRelayWS}
	if err := ValidateEvent(mismatch); err == nil {
		t.Fatal("ValidateEvent accepted multiple group structs")
	}

	// Invalid err_stage.
	badStage := base
	s2 := *base.Session
	s2.ErrStage = "shell"
	badStage.Session = &s2
	if err := ValidateEvent(badStage); err == nil {
		t.Fatal("ValidateEvent accepted invalid err_stage")
	}

	// Invalid lan_fallback_reason.
	badLAN := Event{
		ID:    "ev-lan",
		TS:    time.Now().UTC(),
		Group: GroupRouting,
		Role:  RoleClient,
		OS:    "darwin",
		Arch:  "arm64",
		Ver:   "v0.31.1",
		Routing: &RoutingEvent{
			RelayID:           "ls",
			LANAttempted:      true,
			LANFallbackReason: "freeform reason",
		},
	}
	if err := ValidateEvent(badLAN); err == nil {
		t.Fatal("ValidateEvent accepted non-allowlisted lan_fallback_reason")
	}

	// NaN / Inf RSSMB.
	nanEv := Event{
		ID:        "ev-nan",
		TS:        time.Now().UTC(),
		Group:     GroupLifecycle,
		Role:      RoleAgent,
		OS:        "linux",
		Arch:      "amd64",
		Ver:       "v0.31.1",
		Lifecycle: &LifecycleEvent{RSSMB: math.NaN()},
	}
	if err := ValidateEvent(nanEv); err == nil {
		t.Fatal("ValidateEvent accepted NaN rss_mb")
	}

	// Regression: overlapping/embedded IPv4 literals must be rejected across all string fields.
	for _, embeddedIP := range []string{"999.192.168.1.1", "300.10.0.0.1", "999.8.8.8.8"} {
		for _, field := range []string{"ver", "err_code", "reconnect_reason", "update_from", "update_to"} {
			ev := Event{
				ID:    "ev-emb",
				TS:    time.Now().UTC(),
				Group: GroupLifecycle,
				Role:  RoleAgent,
				OS:    "linux",
				Arch:  "amd64",
				Ver:   "v0.31.1",
				Lifecycle: &LifecycleEvent{
					UpdateFrom: "v0.31.0",
					UpdateTo:   "v0.31.1",
				},
			}
			switch field {
			case "ver":
				ev.Ver = embeddedIP
			case "err_code":
				ev.Group = GroupSession
				ev.Lifecycle = nil
				ev.Session = &SessionEvent{Path: PathRelayHTTP, ErrStage: ErrStageDial, ErrCode: embeddedIP}
			case "reconnect_reason":
				ev.Lifecycle.ReconnectReason = embeddedIP
			case "update_from":
				ev.Lifecycle.UpdateFrom = embeddedIP
			case "update_to":
				ev.Lifecycle.UpdateTo = embeddedIP
			}
			if err := ValidateEvent(ev); err == nil {
				t.Errorf("ValidateEvent accepted embedded IPv4 %q in %s", embeddedIP, field)
			}
			if _, err := SanitizeEvent(ev); err == nil {
				t.Errorf("SanitizeEvent accepted embedded IPv4 %q in %s", embeddedIP, field)
			}
			raw, _ := json.Marshal(ev)
			if _, err := DecodeStrictEvent(raw); err == nil {
				t.Errorf("DecodeStrictEvent accepted embedded IPv4 %q in %s", embeddedIP, field)
			}
		}
	}
}

func TestDecodeStrictEventRejectsUnknownFieldsAndTrailingData(t *testing.T) {
	unknown := []byte(`{"id":"1","ts":"2026-12-07T08:00:00Z","group":"session","role":"client","os":"darwin","arch":"arm64","ver":"v0.31.1","command":"rm -rf /","session":{"path":"relay-http"}}`)
	if _, err := DecodeStrictEvent(unknown); err == nil {
		t.Fatal("DecodeStrictEvent accepted unknown field 'command'")
	}

	valid := []byte(`{"id":"1","ts":"2026-12-07T08:00:00Z","group":"session","role":"client","os":"darwin","arch":"arm64","ver":"v0.31.1","session":{"path":"relay-http"}}`)
	ev, err := DecodeStrictEvent(valid)
	if err != nil {
		t.Fatalf("DecodeStrictEvent valid: %v", err)
	}
	if ev.ID != "1" || ev.Session.Path != PathRelayHTTP {
		t.Fatalf("unexpected decoded event: %+v", ev)
	}

	trailing := append(valid, []byte(` {"id":"2"}`)...)
	if _, err := DecodeStrictEvent(trailing); err == nil {
		t.Fatal("DecodeStrictEvent accepted trailing JSON object")
	}
}

func TestValidateBatchCap(t *testing.T) {
	ev := Event{
		ID:      "ev-1",
		TS:      time.Now().UTC(),
		Group:   GroupRouting,
		Role:    RoleClient,
		OS:      "darwin",
		Arch:    "arm64",
		Ver:     "v0.31.1",
		Routing: &RoutingEvent{RelayID: "tchk"},
	}
	okBatch := make([]Event, MaxBatchEvents)
	for i := range okBatch {
		okBatch[i] = ev
	}
	if err := ValidateBatch(okBatch); err != nil {
		t.Fatalf("ValidateBatch(%d): %v", MaxBatchEvents, err)
	}
	tooBig := append(okBatch, ev)
	if err := ValidateBatch(tooBig); err == nil {
		t.Fatalf("ValidateBatch(%d) succeeded, want error", len(tooBig))
	}
}

func TestClassifyErrorNeverLeaksRawError(t *testing.T) {
	secretErr := errors.New("dial tcp 192.168.10.22:443: Authorization: Bearer top-secret-token /Users/alice/id_rsa")
	stage, code := ClassifyError(secretErr)
	if !validErrStage(stage) || !validCode(code) || code == "" {
		t.Fatalf("invalid classified (%q, %q)", stage, code)
	}
	if strings.Contains(code, "192.168") || strings.Contains(code, "secret") || strings.Contains(code, "alice") {
		t.Fatalf("ClassifyError leaked raw error text: %q", code)
	}

	cases := []struct {
		name      string
		err       error
		wantStage string
		wantCode  string
	}{
		{"nil", nil, ErrStageNone, ""},
		{"deadline", context.DeadlineExceeded, ErrStageNone, "timeout"},
		{"canceled", context.Canceled, ErrStageNone, "cancelled"},
		{"eof", io.EOF, ErrStageNone, "eof"},
		{"dns", &net.DNSError{Name: "10.0.0.1", Err: "no such host"}, ErrStageResolve, "dns_fail"},
		{"refused", &net.OpError{Op: "dial", Err: syscall.ECONNREFUSED}, ErrStageDial, "conn_refused"},
		{"reset", &net.OpError{Op: "read", Err: syscall.ECONNRESET}, ErrStageRPC, "conn_reset"},
		{"url_502", &url.Error{Op: "Get", URL: "https://10.1.2.3/foo?token=xyz", Err: errors.New("HTTP 502 Bad Gateway")}, ErrStageRPC, "http_502"},
		{"http_401", errors.New("401 unauthorized token=abc"), ErrStageHello, "http_401"},
		{"device_gone", errors.New("404 device offline"), ErrStageRPC, "device_gone"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, c := ClassifyError(tc.err)
			if s != tc.wantStage || c != tc.wantCode {
				t.Fatalf("ClassifyError = (%q, %q), want (%q, %q)", s, c, tc.wantStage, tc.wantCode)
			}
		})
	}
}

func TestPBT_SanitizeAndClassifyInvariants(t *testing.T) {
	rng := rand.New(rand.NewSource(20261207))
	dirtyPool := []string{
		"192.168.1.1", "10.20.30.40", "172.16.0.1", "8.8.8.8",
		"::1", "2001:db8::1", "https://secret.internal/path?token=abc",
		"/Users/e0_7/.ssh/id_ed25519", `C:\Windows\System32\cmd.exe`,
		"WANCTL_ADMIN_SECRET=hunter2", "ghp_1234567890abcdef",
		"echo hello && rm -rf /", "line1\nline2", "\x00bad",
		"timeout", "tls_handshake", "http_502", "ok_code",
	}

	for i := 0; i < 500; i++ {
		s := dirtyPool[rng.Intn(len(dirtyPool))]
		if i%3 == 0 {
			s = fmt.Sprintf("%s_%d", s, rng.Intn(9999))
		}

		// ClassifyError must ALWAYS return valid bounded stage/code with zero forbidden strings.
		stage, code := ClassifyError(errors.New(s))
		if !validErrStage(stage) || !validCode(code) || code == "" || HasForbiddenContent(code) {
			t.Fatalf("ClassifyError(%q) produced unsafe (%q, %q)", s, stage, code)
		}

		// ValidateEvent must reject any event carrying forbidden content in ErrCode or RelayID.
		if HasForbiddenContent(s) || !errCodeRE.MatchString(s) {
			ev := Event{
				ID:    "pbt-1",
				TS:    time.Now().UTC(),
				Group: GroupSession,
				Role:  RoleClient,
				OS:    "linux",
				Arch:  "amd64",
				Ver:   "v0.31.1",
				Session: &SessionEvent{
					Path:    PathRelayHTTP,
					ErrCode: s,
				},
			}
			if err := ValidateEvent(ev); err == nil {
				t.Fatalf("ValidateEvent accepted dirty err_code %q", s)
			}
		}
	}
}

func TestComputeStatsAndCompareStats(t *testing.T) {
	base := time.Date(2026, 12, 7, 8, 0, 0, 0, time.UTC)
	events := []Event{
		// Out of window (before since) — ignored.
		{
			ID: "old", TS: base.Add(-time.Hour), Group: GroupSession, Role: RoleClient, OS: "darwin", Arch: "arm64", Ver: "v0.31.1",
			Session: &SessionEvent{Path: PathRelayHTTP, DialMS: 9999, TLSMS: 9999, FirstByteMS: 9999},
		},
		{
			ID: "s1", TS: base.Add(1 * time.Minute), Group: GroupSession, Role: RoleClient, OS: "darwin", Arch: "arm64", Ver: "v0.31.1",
			Session: &SessionEvent{Path: PathRelayHTTP, DialMS: 10, TLSMS: 20, FirstByteMS: 40},
		},
		{
			ID: "s2", TS: base.Add(2 * time.Minute), Group: GroupSession, Role: RoleClient, OS: "darwin", Arch: "arm64", Ver: "v0.31.1",
			Session: &SessionEvent{Path: PathRelayHTTP, DialMS: 30, TLSMS: 60, FirstByteMS: 100},
		},
		{
			ID: "s3", TS: base.Add(3 * time.Minute), Group: GroupSession, Role: RoleClient, OS: "darwin", Arch: "arm64", Ver: "v0.31.1",
			Session: &SessionEvent{Path: PathRelayWS, PoolHit: true, DialMS: 0, TLSMS: 0, FirstByteMS: 25},
		},
		{
			ID: "s4", TS: base.Add(4 * time.Minute), Group: GroupSession, Role: RoleClient, OS: "darwin", Arch: "arm64", Ver: "v0.31.1",
			Session: &SessionEvent{Path: PathRelayHTTP, DialMS: 50, TLSMS: 0, FirstByteMS: 0, ErrStage: ErrStageTLS, ErrCode: "tls_handshake"},
		},
		{
			ID: "t1", TS: base.Add(5 * time.Minute), Group: GroupTransfer, Role: RoleClient, OS: "darwin", Arch: "arm64", Ver: "v0.31.1",
			Transfer: &TransferEvent{
				Dir: DirDown, Path: PathRelayHTTP,
				BytesRaw: 8_000_000, BytesWire: 2_000_000, Compressed: true, DurationMS: 2000,
				ChunkCount: 16, P50ChunkMS: 120, P95ChunkMS: 240, MaxChunkMS: 300,
				RetryCount: 1, HedgeSent: 4, HedgeWon: 2, LaneResets: 1,
			},
		},
		{
			ID: "l1", TS: base.Add(6 * time.Minute), Group: GroupLifecycle, Role: RoleAgent, OS: "linux", Arch: "amd64", Ver: "v0.31.1",
			Lifecycle: &LifecycleEvent{ReconnectReason: "eof", OfflineDurationMS: 1500},
		},
		{
			ID: "l2", TS: base.Add(7 * time.Minute), Group: GroupLifecycle, Role: RoleAgent, OS: "linux", Arch: "amd64", Ver: "v0.31.1",
			Lifecycle: &LifecycleEvent{ReconnectReason: "eof", OfflineDurationMS: 800},
		},
		{
			ID: "r1", TS: base.Add(8 * time.Minute), Group: GroupRouting, Role: RoleClient, OS: "darwin", Arch: "arm64", Ver: "v0.31.1",
			Routing: &RoutingEvent{RelayID: "tchk", ProbeRTTMS: 30, LANAttempted: true, LANOK: true, LANProbeMS: 4},
		},
		{
			ID: "r2", TS: base.Add(9 * time.Minute), Group: GroupRouting, Role: RoleClient, OS: "darwin", Arch: "arm64", Ver: "v0.31.1",
			Routing: &RoutingEvent{RelayID: "tchk", ProbeRTTMS: 32, LANAttempted: true, LANOK: false, LANFallbackReason: LANFallbackTimeout200ms, LANProbeMS: 200},
		},
	}

	now := base.Add(10 * time.Minute)
	sum := ComputeStats(events, base, now)
	if sum.TotalEvents != 9 {
		t.Fatalf("TotalEvents = %d, want 9", sum.TotalEvents)
	}
	if sum.SessionCount != 4 || sum.SessionOK != 3 || sum.SessionErr != 1 {
		t.Fatalf("sessions = (%d, ok=%d, err=%d)", sum.SessionCount, sum.SessionOK, sum.SessionErr)
	}
	if sum.ErrorBreakdown["tls_handshake"] != 1 {
		t.Fatalf("ErrorBreakdown = %v", sum.ErrorBreakdown)
	}
	if sum.DialMS.Count != 3 || sum.DialMS.P50MS != 30 || sum.DialMS.MaxMS != 50 {
		t.Fatalf("DialMS = %+v", sum.DialMS)
	}
	if sum.ThroughputMBps != 4.0 {
		t.Fatalf("ThroughputMBps = %v, want 4.0", sum.ThroughputMBps)
	}
	if sum.CompressionSavingsPct != 75.0 {
		t.Fatalf("CompressionSavingsPct = %v, want 75.0", sum.CompressionSavingsPct)
	}
	if sum.HedgeSent != 4 || sum.HedgeWon != 2 || sum.HedgeWinRatePct != 50.0 {
		t.Fatalf("hedge = sent:%d won:%d rate:%v", sum.HedgeSent, sum.HedgeWon, sum.HedgeWinRatePct)
	}
	if sum.TotalReconnects != 2 || sum.ReconnectCounts["eof"] != 2 {
		t.Fatalf("reconnects = %d %v", sum.TotalReconnects, sum.ReconnectCounts)
	}
	if sum.LANAttempted != 2 || sum.LANOK != 1 || sum.LANSuccessRatePct != 50.0 {
		t.Fatalf("LAN = %d/%d rate=%v", sum.LANOK, sum.LANAttempted, sum.LANSuccessRatePct)
	}

	// Compare against an improved current summary.
	improved := sum
	improved.ThroughputMBps = 10.0
	improved.DialMS.P50MS = 15
	improved.SessionErr = 0
	cmp := CompareStats(sum, improved)
	if cmp.ThroughputDeltaMBps != 6.0 || cmp.ThroughputSpeedupPct != 150.0 {
		t.Fatalf("unexpected throughput comparison: %+v", cmp)
	}
	if cmp.DialP50DeltaMS != -15 || cmp.SessionErrDelta != -1 {
		t.Fatalf("unexpected latency/err comparison: %+v", cmp)
	}
}

func TestObserverContextAndFuncs(t *testing.T) {
	if _, ok := ObserverFromContext(context.Background()).(NopObserver); !ok {
		t.Fatal("expected NopObserver from empty context")
	}
	var gotSession, gotTransfer, gotLifecycle, gotRouting int
	obs := ObserverFuncs{
		OnSession:   func(SessionEvent) { gotSession++ },
		OnTransfer:  func(TransferEvent) { gotTransfer++ },
		OnLifecycle: func(LifecycleEvent) { gotLifecycle++ },
		OnRouting:   func(RoutingEvent) { gotRouting++ },
	}
	ctx := ContextWithObserver(context.Background(), obs)
	got := ObserverFromContext(ctx)
	got.RecordSession(SessionEvent{Path: PathRelayHTTP})
	got.RecordTransfer(TransferEvent{Dir: DirUp, Path: PathRelayHTTP})
	got.RecordLifecycle(LifecycleEvent{ReconnectReason: "eof"})
	got.RecordRouting(RoutingEvent{RelayID: "tchk"})
	if gotSession != 1 || gotTransfer != 1 || gotLifecycle != 1 || gotRouting != 1 {
		t.Fatalf("observer counts = %d,%d,%d,%d", gotSession, gotTransfer, gotLifecycle, gotRouting)
	}
}

func TestLANDetailStrictValidationAndLegacyProjection(t *testing.T) {
	// This is the original v0.35.1 routing wire schema. A single unknown field
	// or reason makes a legacy relay reject every event in the same batch.
	type legacyRouting struct {
		RelayID           string `json:"relay_id"`
		ProbeRTTMS        int64  `json:"probe_rtt_ms"`
		LANAttempted      bool   `json:"lan_attempted"`
		LANOK             bool   `json:"lan_ok"`
		LANFallbackReason string `json:"lan_fallback_reason"`
		LANProbeMS        int64  `json:"lan_probe_ms"`
	}
	for _, reason := range []string{
		"", "timeout_200ms", "no_candidate", "not_own_device", "disabled", "ticket_rejected", "handshake_err",
		"cooldown", "cooldown_io", "ticket_401", "ticket_403", "ticket_404", "ticket_429", "ticket_502", "ticket_503",
		"ticket_http", "ticket_io", "ticket_invalid", "ticket_timeout", "ready_timeout", "agent_open_denied",
		"empty_offer", "no_overlap", "tcp_refused", "bind_failed", "tcp_error", "ticket_write_failed", "ticket_ack_lost", "canceled",
	} {
		ev, err := SanitizeEvent(Event{Role: RoleClient, Group: GroupRouting, Routing: &RoutingEvent{
			RelayID: "node", LANAttempted: true, LANFallbackReason: LegacyLANReason(reason),
			LANDetail: &LANDetail{Failure: reason, TicketMS: 5},
		}})
		if err != nil {
			t.Fatalf("sanitize %s: %v", reason, err)
		}
		batch := []Event{ev}
		raw, err := json.Marshal(ForIngest(batch, func() bool { return true })[0])
		if err != nil {
			t.Fatal(err)
		}
		got, err := DecodeStrictEvent(raw)
		if err != nil || got.Routing.LANDetail == nil || got.Routing.LANDetail.Failure != reason {
			t.Fatalf("new decoder lost %s", reason)
		}
		legacy := ForIngest(batch, func() bool { return false })
		raw, err = json.Marshal(legacy[0].Routing)
		if err != nil {
			t.Fatal(err)
		}
		dec := json.NewDecoder(strings.NewReader(string(raw)))
		dec.DisallowUnknownFields()
		var lr legacyRouting
		if err := dec.Decode(&lr); err != nil {
			t.Fatal(err)
		}
		switch lr.LANFallbackReason {
		case "", "timeout_200ms", "no_candidate", "not_own_device", "disabled", "ticket_rejected", "handshake_err":
		default:
			t.Fatalf("unsupported legacy reason for %s", reason)
		}
		if legacy[0].ID != ev.ID || batch[0].Routing.LANDetail == nil || !lr.LANAttempted {
			t.Fatal("projection changed event identity or local detail")
		}
		raw, _ = json.Marshal(legacy[0])
		if _, err := DecodeStrictEvent(raw); err != nil {
			t.Fatalf("legacy input rejected: %v", err)
		}
	}
}

func TestLANDetailRejectsFreeTextAndInvalidCounts(t *testing.T) {
	for _, detail := range []string{
		`{"failure":"192.168.0.1"}`, `{"failure":"en0"}`, `{"failure":"synthetic-ticket"}`,
		`{"failure":"connection refused"}`, `{"command":"sensitive"}`, `{"direct_ms":-1}`,
		`{"dial_attempts":9}`, `{"dial_attempts":1,"tcp_failures":1,"tls_failures":1}`,
		`{"dial_attempts":1,"ack_failures":2}`, `{"ticket_ms":-1}`,
	} {
		raw := `{"id":"test","ts":"2026-12-07T08:00:00Z","group":"routing","role":"client","os":"linux","arch":"amd64","routing":{"relay_id":"node","lan_detail":` + detail + `}}`
		if _, err := DecodeStrictEvent([]byte(raw)); err == nil {
			t.Fatal("accepted invalid LAN detail")
		}
	}
}

func TestIngestLegacyPreservesFittedIDs(t *testing.T) {
	var events []Event
	for i := 0; i < 4; i++ {
		ev, err := SanitizeEvent(Event{ID: fmt.Sprintf("route-%d", i), Role: RoleClient, Group: GroupRouting,
			Routing: &RoutingEvent{RelayID: "node", LANAttempted: true, LANDetail: &LANDetail{Failure: LANTicketRateLimited}},
		})
		if err != nil {
			t.Fatal(err)
		}
		events = append(events, ev)
	}
	req := IngestRequest{DeviceID: "box", Events: events}
	two, err := json.Marshal(IngestRequest{DeviceID: "box", Events: events[:2]})
	if err != nil {
		t.Fatal(err)
	}
	first, err := req.MarshalFitted(int64(len(two)))
	if err != nil || string(first) != string(two) || len(req.Events) != 2 {
		t.Fatal("incorrect initial batch limit")
	}
	raw, err := req.LegacyJSON()
	if err != nil {
		t.Fatal(err)
	}
	var legacy IngestRequest
	if err := json.Unmarshal(raw, &legacy); err != nil || len(legacy.Events) != 2 || legacy.DeviceID != "box" {
		t.Fatal("incorrect legacy batch")
	}
	for i, ev := range legacy.Events {
		if ev.ID != events[i].ID || ev.Routing.LANDetail != nil || events[i].Routing.LANDetail == nil {
			t.Fatal("retry lost event identity or mutated source")
		}
	}
}
