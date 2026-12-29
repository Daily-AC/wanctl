package transport

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Peer is one remembered fingerprint, on either side of the relationship.
type Peer struct {
	Fingerprint string    `json:"fingerprint"`
	Name        string    `json:"name"`
	Label       string    `json:"label,omitempty"` // controller self-description (who/why)
	Added       time.Time `json:"added"`
	LastSeen    time.Time `json:"last_seen"`
}

// Store is a JSON-backed set of trusted peers keyed by fingerprint. The server
// uses it as its client allow-list (known_clients.json); the client uses it to
// pin server identities (known_servers.json).
type Store struct {
	path string
	mu   sync.Mutex
	m    map[string]Peer
}

// NewMemStore returns a trust store that lives in memory only — never persists
// to disk. Used by the remote MCP server, where each user's known-servers set
// is per-session and we don't want sessions on the same process clobbering each
// other's known_servers.json.
func NewMemStore() *Store {
	return &Store{m: map[string]Peer{}}
}

// OpenStore loads (or initializes) the named store file inside the config dir.
func OpenStore(name string) (*Store, error) {
	dir, err := ConfigDir()
	if err != nil {
		return nil, err
	}
	s := &Store{path: filepath.Join(dir, name), m: map[string]Peer{}}
	if err := s.load(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *Store) load() error {
	data, err := os.ReadFile(s.path)
	if err != nil {
		if os.IsNotExist(err) {
			s.m = map[string]Peer{}
			return nil
		}
		return err
	}
	var peers []Peer
	if err := json.Unmarshal(data, &peers); err != nil {
		return fmt.Errorf("parse %s: %w", filepath.Base(s.path), err)
	}
	m := make(map[string]Peer, len(peers))
	for _, p := range peers {
		m[peerKey(p.Fingerprint, p.Name)] = p
	}
	s.m = m
	return nil
}

// Get returns the remembered peer for a fingerprint, if any.
func (s *Store) Get(fp string) (Peer, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.path != "" {
		_ = s.load()
	}
	return s.getByFingerprintLocked(fp)
}

func (s *Store) getByFingerprintLocked(fp string) (Peer, bool) {
	for _, p := range s.m {
		if p.Fingerprint == fp {
			return p, true
		}
	}
	return Peer{}, false
}

// Has reports whether a fingerprint is trusted.
func (s *Store) Has(fp string) bool {
	_, ok := s.Get(fp)
	return ok
}

// CurrentlyTrusted fails closed on unreadable or malformed live trust state.
// Controllers also require a match to the exact canonical device name.
func (s *Store) CurrentlyTrusted(name, fp string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.path != "" && s.load() != nil {
		return false
	}
	if name != "" {
		_, ok := s.m[peerKey(fp, name)]
		return ok
	}
	_, ok := s.getByFingerprintLocked(fp)
	return ok
}

// GetByName returns the remembered peer with the given name, if any. Used by the
// client to pin a server's identity across IP changes.
func (s *Store) GetByName(name string) (Peer, bool) {
	if name == "" {
		return Peer{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.path != "" {
		_ = s.load()
	}
	for _, p := range s.m {
		if p.Name == name {
			return p, true
		}
	}
	return Peer{}, false
}

// Add records a new trusted peer and persists the store.
func (s *Store) Add(fp, name string) error { return s.AddLabeled(fp, name, "") }

// AddLabeled records a new trusted peer with a self-described label.
func (s *Store) AddLabeled(fp, name, label string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	s.m[peerKey(fp, name)] = Peer{Fingerprint: fp, Name: name, Label: label, Added: now, LastSeen: now}
	return s.saveLocked()
}

// Pin binds a complete logical server name to one fingerprint. Existing pins
// can only be changed when replace is explicitly true.
func (s *Store) Pin(name, fp string, replace bool) error {
	if name == "" {
		return fmt.Errorf("pin name is required")
	}
	if !ValidFingerprint(fp) {
		return fmt.Errorf("invalid fingerprint %q", fp)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	for key, p := range s.m {
		if p.Name != name {
			continue
		}
		if p.Fingerprint == fp {
			p.LastSeen = now
			s.m[key] = p
			return s.saveLocked()
		}
		if !replace {
			return &MismatchError{Name: name, Stored: p.Fingerprint, Offered: fp}
		}
		delete(s.m, key)
	}
	s.m[peerKey(fp, name)] = Peer{Fingerprint: fp, Name: name, Added: now, LastSeen: now}
	return s.saveLocked()
}

func ValidFingerprint(fp string) bool {
	const prefix = "SHA256:"
	if !strings.HasPrefix(fp, prefix) {
		return false
	}
	b64 := strings.TrimPrefix(fp, prefix)
	if len(b64) != base64.StdEncoding.EncodedLen(sha256.Size) || strings.ContainsAny(b64, "\r\n") {
		return false
	}
	b, err := base64.StdEncoding.Strict().DecodeString(b64)
	return err == nil && len(b) == sha256.Size && base64.StdEncoding.EncodeToString(b) == b64
}

func peerKey(fp, name string) string { return fp + "\x00" + name }

// Touch updates LastSeen for an existing peer (best-effort; ignores unknowns).
func (s *Store) Touch(fp string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	changed := false
	for key, p := range s.m {
		if p.Fingerprint == fp {
			p.LastSeen = time.Now()
			s.m[key] = p
			changed = true
		}
	}
	if changed {
		_ = s.saveLocked()
	}
}

// List returns all trusted peers.
func (s *Store) List() []Peer {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Peer, 0, len(s.m))
	for _, p := range s.m {
		out = append(out, p)
	}
	return out
}

func (s *Store) removeWhere(match func(Peer) bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for key, p := range s.m {
		if match(p) {
			delete(s.m, key)
		}
	}
	return s.saveLocked()
}

// RemoveName forgets pins under name while leaving other names for the same fingerprint intact.
func (s *Store) RemoveName(name string) error {
	if name == "" {
		return nil
	}
	return s.removeWhere(func(p Peer) bool { return p.Name == name })
}

// Remove forgets a fingerprint across all names.
func (s *Store) Remove(fp string) error {
	return s.removeWhere(func(p Peer) bool { return p.Fingerprint == fp })
}

func (s *Store) saveLocked() error {
	if s.path == "" {
		return nil // memory-only store (see NewMemStore)
	}
	peers := make([]Peer, 0, len(s.m))
	for _, p := range s.m {
		peers = append(peers, p)
	}
	data, err := json.MarshalIndent(peers, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, "."+filepath.Base(s.path)+".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	renamed := false
	defer func() {
		if !renamed {
			_ = os.Remove(tmp)
		}
	}()
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, s.path); err != nil {
		return err
	}
	renamed = true
	return nil
}
