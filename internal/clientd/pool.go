package clientd

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"sync"

	"wanctl/internal/client"
	"wanctl/internal/localuser"
	"wanctl/internal/relayprobe"
)

// A daemon has one current generation. SessionPool retains its own more
// granular relay, token, transport, LAN, identity, pin and target keys.
type PoolKey struct {
	Profile      string
	ConfigEpoch  uint64
	Proxy        [32]byte
	NetworkEpoch string
}

type Pools struct {
	mu      sync.Mutex
	current *generation
	closed  bool
}

type generation struct {
	key    PoolKey
	pool   *client.SessionPool
	active map[*lease]context.CancelFunc
}

type lease struct {
	ctx   context.Context
	owner *Pools
	*generation
}

var ErrStale = errors.New("stale_epoch")

// refresh is called only with a daemon-side snapshot. A client's epoch is a
// precondition, never an instruction to switch the daemon back to an old key.
func (p *Pools) refresh(key PoolKey) {
	p.mu.Lock()
	old := p.current
	if p.closed || old != nil && old.key == key {
		p.mu.Unlock()
		return
	}
	p.current = &generation{key, client.NewSessionPool(), make(map[*lease]context.CancelFunc)}
	p.retire(old)
}

func (p *Pools) acquire(ctx context.Context, key PoolKey) (*lease, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || p.current == nil || p.current.key != key {
		return nil, ErrStale
	}
	ctx, cancel := context.WithCancel(ctx)
	l := &lease{ctx, p, p.current}
	p.current.active[l] = cancel
	return l, nil
}

func (l *lease) release() {
	l.owner.mu.Lock()
	if cancel := l.active[l]; cancel != nil {
		cancel()
		delete(l.active, l)
	}
	l.owner.mu.Unlock()
}

// Invalidate handles explicit logout, revocation or pin replacement even when
// the file snapshot has not changed yet.
func (p *Pools) Invalidate() {
	p.mu.Lock()
	old := p.current
	p.current = nil
	p.retire(old)
}

func (p *Pools) Close() {
	p.mu.Lock()
	p.closed = true
	old := p.current
	p.current = nil
	p.retire(old)
}

func (p *Pools) retire(old *generation) {
	if old != nil {
		for l, cancel := range old.active {
			cancel()
			delete(old.active, l)
		}
	}
	p.mu.Unlock()
	// SessionPool.Close drains idle connections and rejects late returns.
	// Active connections are interrupted via the cancelled lease contexts.
	if old != nil {
		old.pool.Close()
	}
}

var envKeys = []string{
	"WANCTL_RELAY", "WANCTL_RELAY_NODE", "WANCTL_TRANSPORT", "WANCTL_LABEL", "WANCTL_LAN_DIRECT",
	"WANCTL_HTTP3", "WANCTL_TELEMETRY", "SSL_CERT_FILE", "SSL_CERT_DIR", "REQUEST_METHOD",
	"WANCTL_PROXY", "HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "no_proxy",
}

func environment() [32]byte {
	h := sha256.New()
	for _, key := range envKeys {
		io.WriteString(h, os.Getenv(key))
		h.Write([]byte{0})
	}
	var sum [32]byte
	copy(sum[:], h.Sum(nil))
	return sum
}

// Sample before each lease and periodically while active, including when
// another process changes a pin or logs out. Never send file contents over IPC.
func (ep endpoint) snapshot() (PoolKey, error) {
	if !localuser.Ordinary() {
		return PoolKey{}, ErrAuth
	}
	if _, err := localuser.CanonicalDir(ep.config); err != nil {
		return PoolKey{}, err
	}
	key := PoolKey{Profile: ep.scope, NetworkEpoch: relayprobe.NetworkSignature(), Proxy: environment()}
	if key.NetworkEpoch == "" {
		return PoolKey{}, ErrUnavailable
	}
	h := sha256.New()
	for _, name := range []string{"token", "cert.pem", "key.pem", "known_servers.json", "relay", "relay-node", "transport", "label", "lan-direct", "proxy"} {
		path := filepath.Join(ep.config, name)
		st, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			h.Write([]byte{0})
			continue
		}
		if err != nil || !st.Mode().IsRegular() || st.Size() > 4<<20 {
			return PoolKey{}, ErrAuth
		}
		f, err := os.Open(path)
		if err != nil {
			return PoolKey{}, err
		}
		opened, err := f.Stat()
		if err != nil || !os.SameFile(st, opened) {
			f.Close()
			return PoolKey{}, ErrAuth
		}
		sum := sha256.New()
		data, err := io.ReadAll(io.LimitReader(f, st.Size()+1))
		f.Close()
		if err != nil || int64(len(data)) != st.Size() {
			return PoolKey{}, ErrStale
		}
		if name == "known_servers.json" {
			// A successful TLS handshake touches LastSeen, and the store
			// rewrites its map in arbitrary order. Hash only actual pin bindings.
			var pins []struct {
				Name        string `json:"name"`
				Fingerprint string `json:"fingerprint"`
			}
			if json.Unmarshal(data, &pins) != nil {
				return PoolKey{}, ErrAuth
			}
			sort.Slice(pins, func(i, j int) bool {
				if pins[i].Name == pins[j].Name {
					return pins[i].Fingerprint < pins[j].Fingerprint
				}
				return pins[i].Name < pins[j].Name
			})
			data, _ = json.Marshal(pins)
		}
		sum.Write(data)
		h.Write([]byte{1})
		h.Write(sum.Sum(nil))
		if name == "proxy" {
			key.Proxy = sha256.Sum256(append(key.Proxy[:], sum.Sum(nil)...))
		}
	}
	key.ConfigEpoch = binary.BigEndian.Uint64(h.Sum(nil))
	return key, nil
}
