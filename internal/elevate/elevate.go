// Package elevate runs Android commands with elevated privilege via su (root)
// or loopback adb (shell uid 2000). See ADR 0004.
package elevate

import (
	"context"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"time"
)

// Kind identifies an elevation mechanism.
type Kind string

const (
	KindSu  Kind = "su"
	KindADB Kind = "adb"
)

// ProbeOrder tries su first because it survives reboots unattended.
var ProbeOrder = []Kind{KindSu, KindADB}

// ParseKind validates a channel name from the wire or a command line.
func ParseKind(s string) (Kind, error) {
	switch k := Kind(strings.TrimSpace(strings.ToLower(s))); k {
	case KindSu, KindADB:
		return k, nil
	case "shizuku":
		return "", fmt.Errorf("wanctl has no Shizuku channel (dropped 2026-08-14 — " +
			"it needs wireless debugging too, and then a second app on top; use --via adb)")
	case "":
		return "", fmt.Errorf("empty elevation channel")
	default:
		return "", fmt.Errorf("unknown elevation channel %q (want su or adb)", s)
	}
}

// Status is what a probe learned about one channel.
type Status struct {
	Kind      Kind      `json:"kind"`
	Available bool      `json:"available"`
	Detail    string    `json:"detail,omitempty"` // output of `id`
	Reason    string    `json:"reason,omitempty"`
	CheckedAt time.Time `json:"checked_at,omitempty"`
	Link      string    `json:"link,omitempty"` // Link* state for adb; empty otherwise
}

// Channel is one way to run a command with elevated privilege.
type Channel interface {
	Kind() Kind
	Probe(ctx context.Context) Status
	Run(ctx context.Context, command, cwd string, out io.Writer) (int, error)
	Close() error
}

// Manager probes channels, caches results, and selects one without silent downgrade.
type Manager struct {
	mu       sync.Mutex
	enabled  bool
	why      string
	channels []Channel
	cache    map[Kind]Status
	ttl      time.Duration
	now      func() time.Time
}

const DefaultProbeTTL = 60 * time.Second

func NewManager(enabled bool, why string, channels ...Channel) *Manager {
	return &Manager{
		enabled:  enabled,
		why:      why,
		channels: channels,
		cache:    map[Kind]Status{},
		ttl:      DefaultProbeTTL,
		now:      time.Now,
	}
}

func (m *Manager) Enabled() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.enabled
}

func (m *Manager) SetEnabled(on bool, why string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.enabled, m.why = on, why
	if !on {
		m.cache = map[Kind]Status{}
	}
}

func (m *Manager) disabledErr() error {
	if m.why != "" {
		return fmt.Errorf("elevation is disabled on this device: %s", m.why)
	}
	return fmt.Errorf("elevation is disabled on this device")
}

func (m *Manager) channel(kind Kind) Channel {
	for _, c := range m.channels {
		if c.Kind() == kind {
			return c
		}
	}
	return nil
}

func (m *Manager) probeAndCache(ctx context.Context, c Channel) Status {
	st := c.Probe(ctx)
	st.Kind = c.Kind()
	st.CheckedAt = m.now()
	m.mu.Lock()
	m.cache[c.Kind()] = st
	m.mu.Unlock()
	return st
}

func (m *Manager) probe(ctx context.Context, c Channel) Status {
	m.mu.Lock()
	st, ok := m.cache[c.Kind()]
	fresh := ok && m.now().Sub(st.CheckedAt) < m.ttl
	m.mu.Unlock()
	if fresh {
		return st
	}
	return m.probeAndCache(ctx, c)
}

// Fresh probes one channel now, updating the cache; a busy channel returns its
// last cached status rather than queueing behind a running command.
func (m *Manager) Fresh(ctx context.Context, kind Kind) (st Status, ok bool) {
	m.mu.Lock()
	enabled := m.enabled
	cached, seen := m.cache[kind]
	m.mu.Unlock()
	if !enabled {
		return Status{}, false
	}
	c := m.channel(kind)
	if c == nil {
		return Status{}, false
	}
	if b, isBusy := c.(interface{ Busy() bool }); isBusy && b.Busy() && seen {
		return cached, true
	}
	return m.probeAndCache(ctx, c), true
}

// Select picks an available channel (named via must succeed; empty tries ProbeOrder).
func (m *Manager) Select(ctx context.Context, via Kind) (Channel, Status, error) {
	if !m.Enabled() {
		return nil, Status{}, m.disabledErr()
	}
	if via != "" {
		c := m.channel(via)
		if c == nil {
			return nil, Status{}, fmt.Errorf("elevation channel %q is not built into this agent", via)
		}
		st := m.probe(ctx, c)
		if !st.Available {
			return nil, st, fmt.Errorf("elevation channel %q is not available: %s", via, formatReason(via, st.Reason))
		}
		return c, st, nil
	}

	var reasons []string
	for _, want := range ProbeOrder {
		c := m.channel(want)
		if c == nil {
			continue
		}
		st := m.probe(ctx, c)
		if st.Available {
			return c, st, nil
		}
		reasons = append(reasons, fmt.Sprintf("%s: %s", st.Kind, formatReason(st.Kind, st.Reason)))
	}
	if len(reasons) == 0 {
		return nil, Status{}, fmt.Errorf("no elevation channels are built into this agent")
	}
	return nil, Status{}, fmt.Errorf("no elevation channel is available (%s)", strings.Join(reasons, "; "))
}

func formatReason(kind Kind, reason string) string {
	if kind == KindADB {
		return adbAggregateReason(reason)
	}
	return reason
}

func adbAggregateReason(reason string) string {
	lower := strings.ToLower(reason)
	for _, kw := range []string{"turn on", "pair", "allow", "retry"} {
		if strings.Contains(lower, kw) {
			return reason
		}
	}
	return reason + "; retry the adb channel; if it keeps failing, turn on Wireless debugging or pair the device again"
}

func (m *Manager) Run(ctx context.Context, via Kind, command, cwd string, out io.Writer) (Kind, int, error) {
	c, _, err := m.Select(ctx, via)
	if err != nil {
		return "", -1, err
	}
	code, err := c.Run(ctx, command, cwd, out)
	return c.Kind(), code, err
}

func (m *Manager) Statuses(ctx context.Context) []Status {
	m.mu.Lock()
	enabled, why := m.enabled, m.why
	m.mu.Unlock()
	out := make([]Status, 0, len(m.channels))
	for _, c := range m.channels {
		if !enabled {
			out = append(out, Status{Kind: c.Kind(), Available: false, Reason: "elevation is switched off: " + why})
			continue
		}
		out = append(out, m.probe(ctx, c))
	}
	sort.Slice(out, func(i, j int) bool { return rank(out[i].Kind) < rank(out[j].Kind) })
	return out
}

func rank(k Kind) int {
	for i, o := range ProbeOrder {
		if o == k {
			return i
		}
	}
	return len(ProbeOrder)
}

func (m *Manager) Close() error {
	var first error
	for _, c := range m.channels {
		if err := c.Close(); err != nil && first == nil {
			first = err
		}
	}
	return first
}
