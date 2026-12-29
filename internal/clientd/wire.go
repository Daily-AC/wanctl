package clientd

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"math"
	"strings"
	"time"
	"unicode"

	"wanctl/internal/protocol"
)

const (
	// Older daemons cap exec at five minutes and lose completed warnings.
	// Reject a version mismatch during authentication, before start.
	version          = 3
	maxControlBudget = 5 * time.Minute
	handshakeTimeout = 3 * time.Second
)

var (
	ErrOutcomeUnknown = errors.New("outcome_unknown")
	ErrProtocol       = errors.New("invalid_clientd_request")
)

type Start struct {
	ID          string          `json:"id"`
	Target      string          `json:"target,omitempty"`
	Op          string          `json:"op"`
	ConfigEpoch uint64          `json:"config_epoch"`
	BudgetMS    uint32          `json:"budget_ms"` // zero means no deadline for exec only
	Args        json.RawMessage `json:"args,omitempty"`
}

func (s Start) valid() bool {
	if s.ID == "" || len(s.ID) > 128 || strings.IndexFunc(s.ID, unicode.IsControl) >= 0 ||
		len(s.Target) > 512 || strings.TrimSpace(s.Target) != s.Target || strings.IndexFunc(s.Target, unicode.IsControl) >= 0 {
		return false
	}
	if s.Op == "remote-desktop" {
		_, err := s.desktopRequest()
		return err == nil
	}
	if s.Op == "exec" {
		_, err := s.execRequest()
		return err == nil
	}
	if s.BudgetMS == 0 || time.Duration(s.BudgetMS)*time.Millisecond > maxControlBudget {
		return false
	}
	if len(s.Args) > 0 && protocol.DecodeStrict(s.Args, &struct{}{}) != nil {
		return false
	}
	switch s.Op {
	case "ping", "invalidate":
		return s.Target == ""
	case "status":
		return s.Target != ""
	}
	return false
}

type startFrame struct {
	Kind    string `json:"kind"`
	Request Start  `json:"request"`
}

type control struct {
	Kind   string          `json:"kind"`
	ID     string          `json:"id"`
	Code   string          `json:"code,omitempty"`
	Detail string          `json:"detail,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
}

type hello struct {
	Kind    string `json:"kind"`
	Version uint32 `json:"version"`
	Scope   string `json:"scope"`
	Nonce   []byte `json:"nonce"`
	Env     []byte `json:"env"`
	MAC     []byte `json:"mac,omitempty"`
}

func writeJSON(w io.Writer, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return protocol.WriteBoundedFrame(w, protocol.FrameJSON, b)
}

func readJSON(r io.Reader, v any) error {
	t, b, err := protocol.ReadBoundedFrame(r)
	if err != nil {
		return err
	}
	if t != protocol.FrameJSON {
		return ErrProtocol
	}
	return protocol.DecodeStrict(b, v)
}

func challenge(kind, scope string) hello {
	env := environment()
	h := hello{Kind: kind, Version: version, Scope: scope, Nonce: make([]byte, 32), Env: env[:]}
	rand.Read(h.Nonce)
	return h
}

// Fixed-width nonces and environment digests, plus direction and both
// versions, prevent reflections, replay across launches, and silent downgrade.
func proof(secret []byte, role string, client, server hello) []byte {
	h := hmac.New(sha256.New, secret)
	io.WriteString(h, "wanctl/clientd/"+role+"\x00"+client.Scope+"\x00")
	h.Write(binary.BigEndian.AppendUint32(nil, client.Version))
	h.Write(binary.BigEndian.AppendUint32(nil, server.Version))
	h.Write(client.Nonce)
	h.Write(server.Nonce)
	h.Write(client.Env)
	h.Write(server.Env)
	return h.Sum(nil)
}

func (h hello) valid(kind, scope string) bool {
	return h.Kind == kind && h.Scope == scope && h.Version != 0 && len(h.Nonce) == 32 && len(h.Env) == 32
}

func clientHello(c connection, scope string, loadSecret func() ([]byte, error)) error {
	req := challenge("hello", scope)
	if err := writeJSON(c, req); err != nil {
		return ErrUnavailable
	}
	var reply hello
	if readJSON(c, &reply) != nil || !reply.valid("challenge", scope) {
		return ErrAuth
	}
	// The listener may already exist while a concurrent launch atomically
	// rotates its key. It cannot answer a challenge until publication.
	secret, err := loadSecret()
	if err != nil || len(secret) != 32 || !hmac.Equal(reply.MAC, proof(secret, "server", req, reply)) {
		return ErrAuth
	}
	if reply.Version != version || !hmac.Equal(req.Env, reply.Env) {
		return ErrUnavailable
	}
	req.Kind = "proof"
	req.MAC = proof(secret, "client", req, reply)
	if err := writeJSON(c, req); err != nil {
		return ErrUnavailable
	}
	var ack control
	if readJSON(c, &ack) != nil || ack.Kind != "ready" || ack.ID != "" || ack.Code != "" || ack.Detail != "" || len(ack.Result) != 0 {
		return ErrAuth
	}
	return nil
}

func serverHello(c connection, scope string, secret []byte) error {
	var req hello
	if readJSON(c, &req) != nil || !req.valid("hello", scope) || len(req.MAC) != 0 {
		return ErrAuth
	}
	reply := challenge("challenge", scope)
	reply.MAC = proof(secret, "server", req, reply)
	if err := writeJSON(c, reply); err != nil {
		return err
	}
	if req.Version != version || !hmac.Equal(req.Env, reply.Env) {
		return ErrUnavailable
	}
	var auth hello
	if readJSON(c, &auth) != nil || !auth.valid("proof", scope) || auth.Version != req.Version ||
		!hmac.Equal(auth.Nonce, req.Nonce) || !hmac.Equal(auth.Env, req.Env) ||
		!hmac.Equal(auth.MAC, proof(secret, "client", req, reply)) {
		return ErrAuth
	}
	return writeJSON(c, control{Kind: "ready"})
}

func capDeadline(deadline time.Time, limit time.Duration) time.Time {
	end := time.Now().Add(limit)
	if !deadline.IsZero() && deadline.Before(end) {
		return deadline
	}
	return end
}

// A zero time clears the IPC deadline after authentication. Only ordinary
// control requests have a default wall-clock limit.
func (s Start) deadline(ctx context.Context) time.Time {
	end, _ := ctx.Deadline()
	d := time.Duration(s.BudgetMS) * time.Millisecond
	if s.Op != "exec" && (d == 0 || d > maxControlBudget) {
		d = maxControlBudget
	}
	if d == 0 {
		return end
	}
	return capDeadline(end, d)
}

func (s *Start) setRemaining(end time.Time) error {
	s.BudgetMS = 0
	if end.IsZero() {
		return nil
	}
	ms := time.Until(end).Milliseconds()
	if ms < 1 {
		return context.DeadlineExceeded
	}
	// A caller deadline beyond the wire range remains enforced locally.
	// Never wrap it into an earlier timeout on the daemon.
	if ms <= math.MaxUint32 {
		s.BudgetMS = uint32(ms)
	}
	return nil
}
