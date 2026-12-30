package config

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"time"

	"wanctl/internal/protocol"
)

const (
	lanCooldownFile    = "lan-cooldowns.json"
	maxCooldownEntries = 128
)

var errUnsafeCooldownFile = errors.New("unsafe LAN cooldown file")

// Both the lock and the snapshot must be private regular files. Validate the
// opened handle before reading, changing permissions or taking a lock.
func openCooldownFile(path string, flags int) (*os.File, os.FileInfo, error) {
	if info, err := os.Lstat(path); err == nil && !info.Mode().IsRegular() {
		return nil, nil, errUnsafeCooldownFile
	} else if err != nil && !os.IsNotExist(err) {
		return nil, nil, err
	}
	f, err := os.OpenFile(path, flags|cooldownOpenFlags, 0o600)
	if err != nil {
		return nil, nil, err
	}
	info, err := f.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = errUnsafeCooldownFile
	}
	if err == nil {
		err = protectCooldownFile(f, info)
	}
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	return f, info, nil
}

func sameCooldownFile(path string, opened os.FileInfo) bool {
	current, err := os.Lstat(path)
	if opened == nil {
		return os.IsNotExist(err)
	}
	return err == nil && current.Mode().IsRegular() && os.SameFile(current, opened)
}

// LANCooldown coordinates short-lived CLI processes in the same profile.
// Only digests and expiration times are persisted, never targets or credentials.
type LANCooldown struct {
	scope, device string
}

func NewLANCooldown(origin, target string, tokenHash [32]byte) LANCooldown {
	key := func(device string) string {
		h := sha256.Sum256([]byte(string(tokenHash[:]) + "\x00" + origin + "\x00" + device))
		return hex.EncodeToString(h[:])
	}
	return LANCooldown{scope: key(""), device: key(target)}
}

// Reserve prevents concurrent requests from consuming multiple single-use
// tickets. Persistent lock contention skips only the optional LAN leg.
func (c LANCooldown) Reserve(now time.Time) (bool, error) {
	return c.update(now, c.device, protocol.LANTicketDeviceCooldown, true)
}

// Backoff extends a reservation after a 429, optionally for the whole scope.
func (c LANCooldown) Backoff(now time.Time, wait time.Duration, namespace bool) {
	key := c.device
	if namespace {
		key = c.scope
	}
	if wait <= 0 {
		wait = protocol.LANTicketDeviceCooldown
	}
	_, _ = c.update(now, key, min(wait, time.Minute), false)
}

func (c LANCooldown) update(now time.Time, key string, wait time.Duration, reserve bool) (bool, error) {
	path, err := fileIn(lanCooldownFile)
	if err != nil {
		return false, err
	}
	lock, lockInfo, err := openCooldownFile(path+".lock", os.O_CREATE|os.O_RDWR)
	if err != nil {
		return false, err
	}
	defer lock.Close()
	// Another CLI may be updating a different target in this profile.
	// Bound the wait even if that process is suspended while holding the lock.
	for attempt := 0; ; attempt++ {
		err := lockAgentFile(lock)
		if err == nil {
			break
		}
		if !IsAgentLockHeld(err) {
			return false, err
		}
		if attempt == 2 {
			return false, nil
		}
		time.Sleep(time.Millisecond)
	}
	entries := make(map[string]int64)
	f, stateInfo, err := openCooldownFile(path, os.O_RDONLY)
	if err == nil {
		err = json.NewDecoder(io.LimitReader(f, 16<<10)).Decode(&entries)
		f.Close()
		if err != nil || entries == nil || len(entries) > maxCooldownEntries {
			entries = make(map[string]int64)
		}
	} else if !os.IsNotExist(err) {
		return false, err
	}
	for k, expires := range entries {
		_, keyErr := hex.DecodeString(k)
		if len(k) != sha256.Size*2 || keyErr != nil || expires <= now.UnixMilli() || expires > now.Add(time.Minute).UnixMilli() {
			delete(entries, k)
		}
	}
	if reserve && (entries[c.device] != 0 || entries[c.scope] != 0) {
		return false, nil
	}
	if len(entries) == maxCooldownEntries && entries[key] == 0 {
		// Prefer keeping long server backoffs over short local reservations.
		// Break ties by digest so flooding the cache has deterministic results.
		var earliest string
		for k, expires := range entries {
			if earliest == "" || expires < entries[earliest] || (expires == entries[earliest] && k < earliest) {
				earliest = k
			}
		}
		delete(entries, earliest)
	}
	entries[key] = max(entries[key], now.Add(wait).UnixMilli())
	raw, err := json.Marshal(entries)
	if err != nil {
		return false, err
	}
	// Publish in the exact profile directory we locked. Refuse a replaced
	// lock or state file, including a symlink installed since the read.
	if !sameCooldownFile(path+".lock", lockInfo) || !sameCooldownFile(path, stateInfo) {
		return false, errUnsafeCooldownFile
	}
	if err := writeAtomicConfigFile(path, string(raw)); err != nil {
		return false, err
	}
	return true, nil
}
