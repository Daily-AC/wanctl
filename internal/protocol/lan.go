package protocol

import "time"

const (
	// LANAcceptTimeout bounds how long an ephemeral :0 LAN listener stays open
	// waiting for a single incoming connection before closing.
	LANAcceptTimeout = 2 * time.Second

	// LANTicketTTL bounds the lifetime of a relay-issued single-use LAN ticket.
	LANTicketTTL = 10 * time.Second

	// LANNegotiationTimeout bounds ticket acquisition, including the agent's
	// ready round trip. Older clients retain their 200 ms ready timeout.
	LANNegotiationTimeout = 500 * time.Millisecond
	LANNegotiationHeader  = "X-Wanctl-LAN-Negotiation"
	LANRateScopeHeader    = "X-Wanctl-LAN-Rate-Scope"

	// LANRaceTimeout bounds TCP + TLS + ticket ACK, and independently caps
	// the additional wait once the relay leg is ready.
	LANRaceTimeout = 200 * time.Millisecond

	// MaxLANCandidates caps the number of private LAN addresses advertised per offer.
	MaxLANCandidates = 8

	// LANTicketDeviceCooldown enforces at most one LAN ticket per (ns, device) in 5s.
	LANTicketDeviceCooldown = 5 * time.Second

	// LANTicketNSMaxPerMin caps LAN ticket requests per namespace per minute.
	LANTicketNSMaxPerMin = 5
)

// LANTicketRequest is sent by a controller to POST /lan/ticket on the relay.
type LANTicketRequest struct {
	Target string `json:"target"`
}

// LANTicketResponse is returned by POST /lan/ticket with the one-time ticket and
// validated private LAN candidate addresses published by the target agent.
type LANTicketResponse struct {
	RequestID string    `json:"request_id"`
	Ticket    string    `json:"ticket,omitempty"`
	Target    string    `json:"target"`
	DeviceID  string    `json:"device_id,omitempty"`
	Addrs     []string  `json:"addrs,omitempty"`
	Reason    string    `json:"reason,omitempty"`
	ExpiresAt time.Time `json:"expires_at,omitempty"`
}

// LANReadyRequest is sent by an agent to POST /lan/ready after binding its
// ephemeral :0 LAN listener(s) in response to a relay-authenticated lan_open.
type LANReadyRequest struct {
	RequestID string   `json:"request_id"`
	DeviceID  string   `json:"device_id,omitempty"`
	Inst      string   `json:"inst,omitempty"`
	Addrs     []string `json:"addrs,omitempty"`
	Reason    string   `json:"reason,omitempty"`
}
