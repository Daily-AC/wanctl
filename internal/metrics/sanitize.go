package metrics

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/netip"
	"net/url"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
)

var (
	idRE      = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)
	osArchRE  = regexp.MustCompile(`^[a-z0-9_-]{1,24}$`)
	verRE     = regexp.MustCompile(`^[a-zA-Z0-9.+_-]{0,48}$`)
	errCodeRE = regexp.MustCompile(`^[a-z0-9_.-]{1,48}$`)
	relayIDRE = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,31}$`)
)

var forbiddenPrefixes = []string{
	"wanctl_",
	"ghp_",
	"gho_",
	"ghu_",
	"ghs_",
	"ghr_",
	"xoxb-",
	"xoxp-",
	"sk-",
	"bearer_",
	"bearer-",
}

// HasForbiddenContent reports whether s contains control chars, whitespace,
// paths, URLs, IPv4/IPv6 literals, shell/env delimiters, or token prefixes.
func HasForbiddenContent(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < 0x20 || c == 0x7f {
			return true
		}
		switch c {
		case ' ', '\t', '\r', '\n', '/', '\\', ':', '=', '?', '&', '$', '\'', '"', '`', ';', '|', '<', '>', '(', ')', '[', ']', '{', '}':
			return true
		}
	}
	if _, err := netip.ParseAddr(s); err == nil {
		return true
	}
	if containsEmbeddedIPv4(s) {
		return true
	}
	lower := strings.ToLower(s)
	if strings.Contains(lower, "://") {
		return true
	}
	for _, p := range forbiddenPrefixes {
		if strings.HasPrefix(lower, p) {
			return true
		}
	}
	return false
}

func containsEmbeddedIPv4(s string) bool {
	for i := 0; i < len(s); {
		if !isIPv4RunByte(s[i]) {
			i++
			continue
		}
		j := i
		for j < len(s) && isIPv4RunByte(s[j]) {
			j++
		}
		run := s[i:j]
		i = j
		parts := strings.Split(run, ".")
		for k := 0; k+3 < len(parts); k++ {
			cand := parts[k] + "." + parts[k+1] + "." + parts[k+2] + "." + parts[k+3]
			if _, err := netip.ParseAddr(cand); err == nil || isValidIPv4(cand) {
				return true
			}
		}
	}
	return false
}

func isIPv4RunByte(b byte) bool {
	return (b >= '0' && b <= '9') || b == '.'
}

func isValidIPv4(s string) bool {
	parts := strings.Split(s, ".")
	if len(parts) != 4 {
		return false
	}
	for _, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 || n > 255 {
			return false
		}
	}
	return true
}

func validPath(p string) bool {
	return p == PathRelayHTTP || p == PathRelayWS || p == PathLAN
}

func validErrStage(s string) bool {
	switch s {
	case ErrStageNone, ErrStageResolve, ErrStageDial, ErrStageTLS, ErrStageHello, ErrStageRPC:
		return true
	default:
		return false
	}
}

func validLANFallbackReason(r string) bool {
	switch r {
	case LANFallbackNone, LANFallbackTimeout200ms, LANFallbackNoCandidate,
		LANFallbackNotOwnDevice, LANFallbackDisabled, LANFallbackTicketRejected, LANFallbackHandshakeErr:
		return true
	default:
		return false
	}
}

func validLANFailure(reason string) bool {
	switch reason {
	case LANCooldown, LANCooldownIO, LANTicketUnauthorized, LANTicketForbidden,
		LANTicketOffline, LANTicketRateLimited, LANTicketUnreachable, LANTicketBusy,
		LANTicketHTTP, LANTicketIO, LANTicketInvalid, LANTicketTimeout, LANReadyTimeout,
		LANOpenDenied, LANEmptyOffer, LANNoOverlap, LANTCPRefused, LANBindFailed,
		LANTCPError, LANTicketWriteFailed, LANTicketAckLost, LANCanceled:
		return true
	}
	return validLANFallbackReason(reason)
}

func validCode(s string) bool {
	if s == "" {
		return true
	}
	if HasForbiddenContent(s) {
		return false
	}
	return errCodeRE.MatchString(s)
}

func validVersion(s string) bool {
	if s == "" {
		return true
	}
	if HasForbiddenContent(s) {
		return false
	}
	return verRE.MatchString(s)
}

// ValidateRelayID checks that relayID is a logical node name (never an IP or URL).
func ValidateRelayID(relayID string) error {
	if relayID == "" {
		return errors.New("metrics: relay_id is required")
	}
	if HasForbiddenContent(relayID) {
		return fmt.Errorf("metrics: relay_id %q contains forbidden content", relayID)
	}
	if !relayIDRE.MatchString(relayID) {
		return fmt.Errorf("metrics: invalid relay_id %q", relayID)
	}
	return nil
}

// ValidateEvent strictly validates all allowlists and privacy invariants on e.
func ValidateEvent(e Event) error {
	if !idRE.MatchString(e.ID) || HasForbiddenContent(e.ID) {
		return fmt.Errorf("metrics: invalid id %q", e.ID)
	}
	if e.TS.IsZero() {
		return errors.New("metrics: ts is required")
	}
	if e.Role != RoleClient && e.Role != RoleAgent {
		return fmt.Errorf("metrics: invalid role %q", e.Role)
	}
	if !osArchRE.MatchString(e.OS) || HasForbiddenContent(e.OS) {
		return fmt.Errorf("metrics: invalid os %q", e.OS)
	}
	if !osArchRE.MatchString(e.Arch) || HasForbiddenContent(e.Arch) {
		return fmt.Errorf("metrics: invalid arch %q", e.Arch)
	}
	if !validVersion(e.Ver) {
		return fmt.Errorf("metrics: invalid ver %q", e.Ver)
	}

	nonNil := 0
	if e.Session != nil {
		nonNil++
	}
	if e.Transfer != nil {
		nonNil++
	}
	if e.Lifecycle != nil {
		nonNil++
	}
	if e.Routing != nil {
		nonNil++
	}
	if nonNil != 1 {
		return fmt.Errorf("metrics: exactly one group payload must be non-nil (got %d)", nonNil)
	}

	switch e.Group {
	case GroupSession:
		if e.Session == nil {
			return errors.New("metrics: session payload missing")
		}
		if !validPath(e.Session.Path) {
			return fmt.Errorf("metrics: invalid session path %q", e.Session.Path)
		}
		if e.Session.ResolveMS < 0 || e.Session.DialMS < 0 || e.Session.TLSMS < 0 || e.Session.FirstByteMS < 0 {
			return errors.New("metrics: negative session duration")
		}
		if !validErrStage(e.Session.ErrStage) {
			return fmt.Errorf("metrics: invalid err_stage %q", e.Session.ErrStage)
		}
		if !validCode(e.Session.ErrCode) {
			return fmt.Errorf("metrics: invalid err_code %q", e.Session.ErrCode)
		}

	case GroupTransfer:
		if e.Transfer == nil {
			return errors.New("metrics: transfer payload missing")
		}
		if e.Transfer.Dir != DirUp && e.Transfer.Dir != DirDown {
			return fmt.Errorf("metrics: invalid transfer dir %q", e.Transfer.Dir)
		}
		if !validPath(e.Transfer.Path) {
			return fmt.Errorf("metrics: invalid transfer path %q", e.Transfer.Path)
		}
		if e.Transfer.BytesRaw < 0 || e.Transfer.BytesWire < 0 || e.Transfer.DurationMS < 0 ||
			e.Transfer.ChunkMin < 0 || e.Transfer.ChunkMax < 0 || e.Transfer.ChunkCount < 0 ||
			e.Transfer.P50ChunkMS < 0 || e.Transfer.P95ChunkMS < 0 || e.Transfer.MaxChunkMS < 0 ||
			e.Transfer.RetryCount < 0 || e.Transfer.HedgeSent < 0 || e.Transfer.HedgeWon < 0 || e.Transfer.LaneResets < 0 {
			return errors.New("metrics: negative transfer counter or duration")
		}

	case GroupLifecycle:
		if e.Lifecycle == nil {
			return errors.New("metrics: lifecycle payload missing")
		}
		if !validCode(e.Lifecycle.ReconnectReason) {
			return fmt.Errorf("metrics: invalid reconnect_reason %q", e.Lifecycle.ReconnectReason)
		}
		if e.Lifecycle.OfflineDurationMS < 0 || e.Lifecycle.Goroutines < 0 {
			return errors.New("metrics: negative lifecycle metric")
		}
		if math.IsNaN(e.Lifecycle.RSSMB) || math.IsInf(e.Lifecycle.RSSMB, 0) || e.Lifecycle.RSSMB < 0 {
			return errors.New("metrics: invalid rss_mb")
		}
		if !validVersion(e.Lifecycle.UpdateFrom) || !validVersion(e.Lifecycle.UpdateTo) {
			return errors.New("metrics: invalid update version string")
		}

	case GroupRouting:
		if e.Routing == nil {
			return errors.New("metrics: routing payload missing")
		}
		if err := ValidateRelayID(e.Routing.RelayID); err != nil {
			return err
		}
		if e.Routing.ProbeRTTMS < 0 || e.Routing.LANProbeMS < 0 {
			return errors.New("metrics: negative routing duration")
		}
		if !validLANFallbackReason(e.Routing.LANFallbackReason) {
			return errors.New("metrics: invalid lan_fallback_reason")
		}
		if d := e.Routing.LANDetail; d != nil {
			if !validLANFailure(d.Failure) {
				return errors.New("metrics: invalid LAN failure")
			}
			// At most eight candidates can be advertised in one offer.
			if d.TicketMS < 0 || d.DirectMS < 0 || d.DialAttempts < 0 || d.DialAttempts > 8 ||
				d.TCPFailures < 0 || d.TCPFailures > d.DialAttempts ||
				d.TLSFailures < 0 || d.TLSFailures > d.DialAttempts-d.TCPFailures ||
				d.AckFailures < 0 || d.AckFailures > d.DialAttempts-d.TCPFailures-d.TLSFailures {
				return errors.New("metrics: invalid LAN timing or attempt counters")
			}
		}

	default:
		return fmt.Errorf("metrics: invalid group %q", e.Group)
	}
	return nil
}

// SanitizeEvent fills safe defaults (UUIDv4 id, UTC timestamp, runtime os/arch,
// default relay_id), clamps negative counters/durations, and rejects any
// invalid enum or forbidden content.
func SanitizeEvent(e Event) (Event, error) {
	if e.ID == "" {
		e.ID = NewID()
	}
	if e.TS.IsZero() {
		e.TS = time.Now().UTC()
	} else {
		e.TS = e.TS.UTC()
	}
	if e.OS == "" {
		e.OS = runtime.GOOS
	}
	if e.Arch == "" {
		e.Arch = runtime.GOARCH
	}

	switch e.Group {
	case GroupSession:
		if e.Session != nil {
			cp := *e.Session
			cp.ResolveMS = clampNonNeg64(cp.ResolveMS)
			cp.DialMS = clampNonNeg64(cp.DialMS)
			cp.TLSMS = clampNonNeg64(cp.TLSMS)
			cp.FirstByteMS = clampNonNeg64(cp.FirstByteMS)
			e.Session = &cp
		}
	case GroupTransfer:
		if e.Transfer != nil {
			cp := *e.Transfer
			cp.BytesRaw = clampNonNeg64(cp.BytesRaw)
			cp.BytesWire = clampNonNeg64(cp.BytesWire)
			cp.DurationMS = clampNonNeg64(cp.DurationMS)
			cp.ChunkMin = clampNonNegInt(cp.ChunkMin)
			cp.ChunkMax = clampNonNegInt(cp.ChunkMax)
			cp.ChunkCount = clampNonNegInt(cp.ChunkCount)
			cp.P50ChunkMS = clampNonNeg64(cp.P50ChunkMS)
			cp.P95ChunkMS = clampNonNeg64(cp.P95ChunkMS)
			cp.MaxChunkMS = clampNonNeg64(cp.MaxChunkMS)
			cp.RetryCount = clampNonNegInt(cp.RetryCount)
			cp.HedgeSent = clampNonNegInt(cp.HedgeSent)
			cp.HedgeWon = clampNonNegInt(cp.HedgeWon)
			if cp.HedgeWon > cp.HedgeSent {
				cp.HedgeWon = cp.HedgeSent
			}
			cp.LaneResets = clampNonNegInt(cp.LaneResets)
			e.Transfer = &cp
		}
	case GroupLifecycle:
		if e.Lifecycle != nil {
			cp := *e.Lifecycle
			cp.OfflineDurationMS = clampNonNeg64(cp.OfflineDurationMS)
			cp.Goroutines = clampNonNegInt(cp.Goroutines)
			if math.IsNaN(cp.RSSMB) || math.IsInf(cp.RSSMB, 0) || cp.RSSMB < 0 {
				cp.RSSMB = 0
			}
			e.Lifecycle = &cp
		}
	case GroupRouting:
		if e.Routing != nil {
			cp := *e.Routing
			if cp.RelayID == "" {
				cp.RelayID = "default"
			}
			cp.ProbeRTTMS = clampNonNeg64(cp.ProbeRTTMS)
			cp.LANProbeMS = clampNonNeg64(cp.LANProbeMS)
			if cp.LANDetail != nil {
				d := *cp.LANDetail
				d.TicketMS = clampNonNeg64(d.TicketMS)
				d.DirectMS = clampNonNeg64(d.DirectMS)
				d.DialAttempts = clampNonNegInt(d.DialAttempts)
				d.TCPFailures = clampNonNegInt(d.TCPFailures)
				d.TLSFailures = clampNonNegInt(d.TLSFailures)
				d.AckFailures = clampNonNegInt(d.AckFailures)
				cp.LANDetail = &d
			}
			e.Routing = &cp
		}
	}

	if err := ValidateEvent(e); err != nil {
		return Event{}, err
	}
	return e, nil
}

func clampNonNeg64(v int64) int64 {
	if v < 0 {
		return 0
	}
	return v
}

func clampNonNegInt(v int) int {
	if v < 0 {
		return 0
	}
	return v
}

// DecodeStrictEvent decodes a single JSON event, rejecting any unknown fields
// and validating against the strict allowlist.
func DecodeStrictEvent(raw []byte) (Event, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var ev Event
	if err := dec.Decode(&ev); err != nil {
		return Event{}, err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return Event{}, errors.New("metrics: trailing JSON tokens")
	}
	ev.TS = ev.TS.UTC()
	if err := ValidateEvent(ev); err != nil {
		return Event{}, err
	}
	return ev, nil
}

// ValidateBatch checks batch size <= MaxBatchEvents and validates each event.
func ValidateBatch(events []Event) error {
	if len(events) > MaxBatchEvents {
		return fmt.Errorf("metrics: batch exceeds %d events (%d)", MaxBatchEvents, len(events))
	}
	for i, ev := range events {
		if err := ValidateEvent(ev); err != nil {
			return fmt.Errorf("event[%d]: %w", i, err)
		}
	}
	return nil
}

// ClassifyError maps an error into a bounded (err_stage, err_code) pair.
// Raw err.Error() text is never copied into the returned strings.
func ClassifyError(err error) (stage, code string) {
	if err == nil {
		return ErrStageNone, ""
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return ErrStageNone, "timeout"
	}
	if errors.Is(err, context.Canceled) {
		return ErrStageNone, "cancelled"
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return ErrStageNone, "eof"
	}

	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		if dnsErr.Timeout() {
			return ErrStageResolve, "timeout"
		}
		return ErrStageResolve, "dns_fail"
	}

	var tlsRecErr tls.RecordHeaderError
	var certInvalidErr x509.CertificateInvalidError
	var unknownAuthErr x509.UnknownAuthorityError
	var hostErr x509.HostnameError
	if errors.As(err, &certInvalidErr) || errors.As(err, &unknownAuthErr) || errors.As(err, &hostErr) {
		return ErrStageTLS, "tls_cert"
	}
	if errors.As(err, &tlsRecErr) {
		return ErrStageTLS, "tls_handshake"
	}

	var opErr *net.OpError
	if errors.As(err, &opErr) {
		switch opErr.Op {
		case "dial":
			stage = ErrStageDial
		case "read", "write":
			stage = ErrStageRPC
		}
		if opErr.Timeout() {
			return stage, "timeout"
		}
		switch {
		case errors.Is(opErr.Err, syscall.ECONNREFUSED):
			return stage, "conn_refused"
		case errors.Is(opErr.Err, syscall.ECONNRESET):
			return stage, "conn_reset"
		case errors.Is(opErr.Err, syscall.EHOSTUNREACH), errors.Is(opErr.Err, syscall.ENETUNREACH):
			return stage, "net_unreachable"
		case errors.Is(opErr.Err, syscall.EPIPE):
			return stage, "broken_pipe"
		case errors.Is(opErr.Err, syscall.ETIMEDOUT):
			return stage, "timeout"
		}
		if opErr.Op == "dial" {
			return ErrStageDial, "dial_fail"
		}
	}

	var urlErr *url.Error
	if errors.As(err, &urlErr) && urlErr.Err != nil {
		if s, c := ClassifyError(urlErr.Err); c != "unknown" && c != "" {
			return s, c
		}
		if urlErr.Timeout() {
			return ErrStageNone, "timeout"
		}
	}

	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return ErrStageNone, "timeout"
	}

	msg := strings.ToLower(err.Error())
	switch {
	case strings.Contains(msg, "no such host"), strings.Contains(msg, "lookup "):
		return ErrStageResolve, "dns_fail"
	case strings.Contains(msg, "x509"), strings.Contains(msg, "certificate"):
		return ErrStageTLS, "tls_cert"
	case strings.Contains(msg, "tls"):
		return ErrStageTLS, "tls_handshake"
	case strings.Contains(msg, "connection refused"):
		return ErrStageDial, "conn_refused"
	case strings.Contains(msg, "connection reset"):
		return ErrStageRPC, "conn_reset"
	case strings.Contains(msg, "timeout"), strings.Contains(msg, "timed out"), strings.Contains(msg, "deadline exceeded"):
		return ErrStageNone, "timeout"
	case strings.Contains(msg, "canceled"), strings.Contains(msg, "cancelled"):
		return ErrStageNone, "cancelled"
	case strings.Contains(msg, "eof"):
		return ErrStageNone, "eof"
	case strings.Contains(msg, "401"), strings.Contains(msg, "unauthorized"):
		return ErrStageHello, "http_401"
	case strings.Contains(msg, "403"), strings.Contains(msg, "forbidden"), strings.Contains(msg, "account disabled"):
		return ErrStageHello, "http_403"
	case strings.Contains(msg, "404"), strings.Contains(msg, "offline"), strings.Contains(msg, "device gone"):
		return ErrStageRPC, "device_gone"
	case strings.Contains(msg, "409"):
		return ErrStageHello, "http_409"
	case strings.Contains(msg, "429"):
		return ErrStageRPC, "http_429"
	case strings.Contains(msg, "502"):
		return ErrStageRPC, "http_502"
	case strings.Contains(msg, "503"):
		return ErrStageRPC, "http_503"
	case strings.Contains(msg, "504"):
		return ErrStageRPC, "http_504"
	case strings.Contains(msg, "rejected"):
		return ErrStageHello, "rejected"
	default:
		return ErrStageNone, "unknown"
	}
}
