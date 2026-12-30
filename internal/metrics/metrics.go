// Package metrics defines wanctl's privacy-safe telemetry event schemas,
// strict allowlist sanitizers, summary statistics, and observer hooks.
//
// L0 package: zero internal wanctl/* dependencies. Every metric payload uses
// fixed scalar fields and strict allowlists; command text, stdout/stderr, file
// paths, environment variables, tokens, and IP addresses are prohibited.
package metrics

import (
	"time"

	"github.com/google/uuid"
)

// Event group identifiers.
const (
	GroupSession   = "session"
	GroupTransfer  = "transfer"
	GroupLifecycle = "lifecycle"
	GroupRouting   = "routing"
)

// Role identifiers.
const (
	RoleClient = "client"
	RoleAgent  = "agent"
)

// Transport path identifiers.
const (
	PathRelayHTTP = "relay-http"
	PathRelayWS   = "relay-ws"
	PathLAN       = "lan"
)

// Transfer direction identifiers.
const (
	DirUp   = "up"
	DirDown = "down"
)

// Error stage identifiers.
const (
	ErrStageNone    = ""
	ErrStageResolve = "resolve"
	ErrStageDial    = "dial"
	ErrStageTLS     = "tls"
	ErrStageHello   = "hello"
	ErrStageRPC     = "rpc"
)

// LAN fallback reason identifiers.
const (
	LANFallbackNone           = ""
	LANFallbackTimeout200ms   = "timeout_200ms"
	LANFallbackNoCandidate    = "no_candidate"
	LANFallbackNotOwnDevice   = "not_own_device"
	LANFallbackDisabled       = "disabled"
	LANFallbackTicketRejected = "ticket_rejected"
	LANFallbackHandshakeErr   = "handshake_err"
)

// Additional LAN outcomes are carried only in the negotiated detail object.
// The original lan_fallback_reason remains readable by strict older relays.
const (
	LANCooldown           = "cooldown"
	LANCooldownIO         = "cooldown_io"
	LANTicketUnauthorized = "ticket_401"
	LANTicketForbidden    = "ticket_403"
	LANTicketOffline      = "ticket_404"
	LANTicketRateLimited  = "ticket_429"
	LANTicketUnreachable  = "ticket_502"
	LANTicketBusy         = "ticket_503"
	LANTicketHTTP         = "ticket_http"
	LANTicketIO           = "ticket_io"
	LANTicketInvalid      = "ticket_invalid"
	LANTicketTimeout      = "ticket_timeout"
	LANReadyTimeout       = "ready_timeout"
	LANOpenDenied         = "agent_open_denied"
	LANEmptyOffer         = "empty_offer"
	LANNoOverlap          = "no_overlap"
	LANTCPRefused         = "tcp_refused"
	LANBindFailed         = "bind_failed"
	LANTCPError           = "tcp_error"
	LANTicketWriteFailed  = "ticket_write_failed"
	LANTicketAckLost      = "ticket_ack_lost"
	LANCanceled           = "canceled"
)

// MaxBatchEvents bounds one /metrics/ingest upload batch.
const MaxBatchEvents = 200

// Event is one structured, privacy-safe telemetry record written to
// <config>/logs/metrics.jsonl and optionally uploaded to /metrics/ingest.
type Event struct {
	ID        string          `json:"id"`
	TS        time.Time       `json:"ts"`
	Group     string          `json:"group"`
	Role      string          `json:"role"`
	OS        string          `json:"os"`
	Arch      string          `json:"arch"`
	Ver       string          `json:"ver"`
	Session   *SessionEvent   `json:"session,omitempty"`
	Transfer  *TransferEvent  `json:"transfer,omitempty"`
	Lifecycle *LifecycleEvent `json:"lifecycle,omitempty"`
	Routing   *RoutingEvent   `json:"routing,omitempty"`
}

// SessionEvent records session dial/handshake timing and bounded failure codes.
type SessionEvent struct {
	Path        string `json:"path"`
	ProxyUsed   bool   `json:"proxy_used"`
	PoolHit     bool   `json:"pool_hit"`
	ResolveMS   int64  `json:"resolve_ms"`
	DialMS      int64  `json:"dial_ms"`
	TLSMS       int64  `json:"tls_ms"`
	FirstByteMS int64  `json:"first_byte_ms"`
	ErrStage    string `json:"err_stage,omitempty"`
	ErrCode     string `json:"err_code,omitempty"`
}

// TransferEvent records bulk data-plane transfer volume, compression, chunks, and hedges.
type TransferEvent struct {
	Dir        string `json:"dir"`
	Path       string `json:"path"`
	BytesRaw   int64  `json:"bytes_raw"`
	BytesWire  int64  `json:"bytes_wire"`
	Compressed bool   `json:"compressed"`
	DurationMS int64  `json:"duration_ms"`
	ChunkMin   int    `json:"chunk_min"`
	ChunkMax   int    `json:"chunk_max"`
	ChunkCount int    `json:"chunk_count"`
	P50ChunkMS int64  `json:"p50_chunk_ms"`
	P95ChunkMS int64  `json:"p95_chunk_ms"`
	MaxChunkMS int64  `json:"max_chunk_ms"`
	RetryCount int    `json:"retry_count"`
	HedgeSent  int    `json:"hedge_sent"`
	HedgeWon   int    `json:"hedge_won"`
	LaneResets int    `json:"lane_resets"`
}

// LifecycleEvent records reconnects, self-updates, and low-frequency heartbeats.
type LifecycleEvent struct {
	ReconnectReason   string  `json:"reconnect_reason,omitempty"`
	OfflineDurationMS int64   `json:"offline_duration_ms"`
	UpdateFrom        string  `json:"update_from,omitempty"`
	UpdateTo          string  `json:"update_to,omitempty"`
	UpdateOK          *bool   `json:"update_ok,omitempty"`
	RSSMB             float64 `json:"rss_mb,omitempty"`
	Goroutines        int     `json:"goroutines,omitempty"`
}

// RoutingEvent records relay node selection and on-demand LAN direct attempts.
type RoutingEvent struct {
	RelayID           string     `json:"relay_id"`
	ProbeRTTMS        int64      `json:"probe_rtt_ms"`
	LANAttempted      bool       `json:"lan_attempted"`
	LANOK             bool       `json:"lan_ok"`
	LANFallbackReason string     `json:"lan_fallback_reason,omitempty"`
	LANProbeMS        int64      `json:"lan_probe_ms"`
	LANDetail         *LANDetail `json:"lan_detail,omitempty"`
}

// LANDetail separates ticket negotiation from the concurrent candidate race.
// DialAttempts counts TCP starts. AckOK is independent of relay admission:
// even an acknowledged LAN connection is discarded if relay admission fails.
type LANDetail struct {
	Failure      string `json:"failure,omitempty"`
	TicketMS     int64  `json:"ticket_ms"`
	DirectMS     int64  `json:"direct_ms"`
	DialAttempts int    `json:"dial_attempts"`
	TCPFailures  int    `json:"tcp_failures,omitempty"`
	TLSFailures  int    `json:"tls_failures,omitempty"`
	AckFailures  int    `json:"ack_failures,omitempty"`
	AckOK        bool   `json:"ack_ok,omitempty"`
	RelayFailed  bool   `json:"relay_failed,omitempty"`
}

// LegacyLANReason returns only truthful, original wire values. An omitted
// reason is preferable to reporting a spurious rejection or timeout.
func LegacyLANReason(reason string) string {
	switch reason {
	case LANOpenDenied:
		return LANFallbackTicketRejected
	case LANEmptyOffer, LANNoOverlap:
		return LANFallbackNoCandidate
	}
	if validLANFallbackReason(reason) {
		return reason
	}
	return ""
}

// NewID generates a fresh UUIDv4 identifier for an Event.
func NewID() string {
	return uuid.NewString()
}

// Path returns the transport path associated with the event, if any.
func (e Event) Path() string {
	switch e.Group {
	case GroupSession:
		if e.Session != nil {
			return e.Session.Path
		}
	case GroupTransfer:
		if e.Transfer != nil {
			return e.Transfer.Path
		}
	}
	return ""
}

// Dir returns the transfer direction ("up" or "down"), if any.
func (e Event) Dir() string {
	if e.Group == GroupTransfer && e.Transfer != nil {
		return e.Transfer.Dir
	}
	return ""
}

// RelayID returns the logical relay node ID for routing events, if any.
func (e Event) RelayID() string {
	if e.Group == GroupRouting && e.Routing != nil {
		return e.Routing.RelayID
	}
	return ""
}

// ErrStage returns the error stage for session events, if any.
func (e Event) ErrStage() string {
	if e.Group == GroupSession && e.Session != nil {
		return e.Session.ErrStage
	}
	return ""
}

// ErrCode returns the error code for session events, if any.
func (e Event) ErrCode() string {
	if e.Group == GroupSession && e.Session != nil {
		return e.Session.ErrCode
	}
	return ""
}

// IsOK reports whether the event represents a successful outcome.
func (e Event) IsOK() bool {
	switch e.Group {
	case GroupSession:
		return e.Session != nil && e.Session.ErrStage == "" && e.Session.ErrCode == ""
	case GroupTransfer:
		return e.Transfer != nil
	case GroupLifecycle:
		if e.Lifecycle == nil {
			return false
		}
		if e.Lifecycle.UpdateOK != nil {
			return *e.Lifecycle.UpdateOK
		}
		return e.Lifecycle.ReconnectReason == ""
	case GroupRouting:
		if e.Routing == nil {
			return false
		}
		return !e.Routing.LANAttempted || e.Routing.LANOK
	default:
		return false
	}
}
