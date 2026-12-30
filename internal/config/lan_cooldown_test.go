package config

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestLANCooldownScopeAndExpiry(t *testing.T) {
	t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
	now := time.Unix(1700000000, 0)
	token := sha256.Sum256([]byte("synthetic-token"))
	const origin = "https://relay.invalid"
	one := NewLANCooldown(origin, "private-owner/box", token)
	two := NewLANCooldown(origin, "private-owner/other-box", token)
	check := func(c LANCooldown, after time.Duration, want bool) {
		t.Helper()
		got, err := c.Reserve(now.Add(after))
		if err != nil || got != want {
			t.Fatalf("reserve at %v = %v, %v, want %v", after, got, err, want)
		}
	}
	check(one, 0, true)
	check(one, 4*time.Second, false)
	check(two, 4*time.Second, true)
	check(one, 5*time.Second, true)
	one.Backoff(now.Add(5*time.Second), 30*time.Second, false)
	check(one, 15*time.Second, false)
	check(two, 15*time.Second, true)
	one.Backoff(now.Add(15*time.Second), time.Hour, true)
	check(one, 35*time.Second, false)
	check(two, 35*time.Second, false)
	check(NewLANCooldown("https://other.invalid", "private-owner/box", token), 35*time.Second, true)
	check(NewLANCooldown(origin, "private-owner/box", sha256.Sum256([]byte("other"))), 35*time.Second, true)

	path, err := fileIn(lanCooldownFile)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"private-owner", "box", "synthetic-token", "relay.invalid", "other.invalid"} {
		if strings.Contains(string(raw), s) {
			t.Fatal("cooldown persisted a raw identifier")
		}
	}
	t.Setenv("WANCTL_PROFILE", "separate")
	check(one, 40*time.Second, true)
	t.Setenv("WANCTL_PROFILE", "default")
	check(one, 74*time.Second, false)
	check(one, 75*time.Second, true)
	check(two, 75*time.Second, true)
}

func TestLANCooldownConcurrentReservation(t *testing.T) {
	t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
	now := time.Now()
	var grants atomic.Int32
	var wg sync.WaitGroup
	for range 32 {
		wg.Go(func() {
			c := NewLANCooldown("https://relay.invalid", "owner/box", [32]byte{})
			ok, err := c.Reserve(now)
			if err != nil {
				t.Error(err)
			}
			if ok {
				grants.Add(1)
			}
		})
	}
	wg.Wait()
	if grants.Load() != 1 {
		t.Fatalf("granted %d simultaneous reservations", grants.Load())
	}
}

func TestLANCooldownRejectsSymlinks(t *testing.T) {
	for _, file := range []string{lanCooldownFile, lanCooldownFile + ".lock"} {
		for _, dangling := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/dangling=%t", file, dangling), func(t *testing.T) {
				dir := t.TempDir()
				t.Setenv("WANCTL_CONFIG_DIR", dir)
				path := filepath.Join(dir, file)
				target := filepath.Join(t.TempDir(), "unrelated")
				const marker = "untouched"
				if !dangling {
					if err := os.WriteFile(target, []byte(marker), 0o644); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.Symlink(target, path); err != nil {
					if runtime.GOOS == "windows" {
						t.Skip("test requires local symlink support")
					}
					t.Fatal(err)
				}
				c := NewLANCooldown("https://relay.invalid", "owner/box", [32]byte{})
				now := time.Now()
				if ok, err := c.Reserve(now); ok || err == nil {
					t.Error("unsafe path accepted during reservation")
				}
				c.Backoff(now, 30*time.Second, true)
				if link, err := os.Readlink(path); err != nil || link != target {
					t.Error("cooldown update replaced a symlink")
				}
				if dangling {
					if _, err := os.Lstat(target); !os.IsNotExist(err) {
						t.Error("cooldown created the symlink target")
					}
				} else if contents, err := os.ReadFile(target); err != nil || string(contents) != marker {
					t.Error("cooldown modified an unrelated target")
				}
				if file != lanCooldownFile {
					if _, err := os.Stat(filepath.Join(dir, lanCooldownFile)); !os.IsNotExist(err) {
						t.Error("wrote cooldown using a symlinked lock")
					}
				}
			})
		}
	}
}

func TestLANCooldownPrivateFiles(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows uses inherited ACLs instead of POSIX permission bits")
	}
	dir := t.TempDir()
	t.Setenv("WANCTL_CONFIG_DIR", dir)
	c := NewLANCooldown("https://relay.invalid", "owner/box", [32]byte{})
	now := time.Now()
	check := func() {
		t.Helper()
		for _, name := range []string{lanCooldownFile, lanCooldownFile + ".lock"} {
			info, err := os.Lstat(filepath.Join(dir, name))
			if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
				t.Fatalf("%s is not a private regular file", name)
			}
		}
	}
	if ok, err := c.Reserve(now); !ok || err != nil {
		t.Fatal("initial reservation failed")
	}
	check()
	for _, name := range []string{lanCooldownFile, lanCooldownFile + ".lock"} {
		if err := os.Chmod(filepath.Join(dir, name), 0o666); err != nil {
			t.Fatal(err)
		}
	}
	if ok, err := c.Reserve(now); ok || err != nil {
		t.Fatal("lost reservation while tightening permissions")
	}
	check()
	c.Backoff(now, time.Minute, true)
	check()
}

func TestLANCooldownEvictsEarliestDeadline(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("WANCTL_CONFIG_DIR", dir)
	now := time.Unix(1700000000, 0)
	device := func(i int) LANCooldown {
		return NewLANCooldown("https://relay.invalid", fmt.Sprintf("owner/box-%d", i), [32]byte{})
	}
	long := device(-1)
	long.Backoff(now, time.Minute, false)
	for i := range 256 {
		if ok, err := device(i).Reserve(now.Add(time.Duration(i) * time.Millisecond)); !ok || err != nil {
			t.Fatalf("new target blocked by full cache at entry %d", i)
		}
	}
	read := func() map[string]int64 {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join(dir, lanCooldownFile))
		var entries map[string]int64
		if err != nil || len(raw) > 16<<10 || json.Unmarshal(raw, &entries) != nil {
			t.Fatal("invalid or oversized cooldown cache")
		}
		return entries
	}
	entries := read()
	if len(entries) != 128 || entries[long.device] == 0 || entries[device(0).device] != 0 || entries[device(255).device] == 0 {
		t.Fatalf("unexpected eviction, count=%d", len(entries))
	}
	if ok, err := device(256).Reserve(now.Add(61 * time.Second)); !ok || err != nil || len(read()) != 1 {
		t.Fatal("expired entries not pruned")
	}
}

func TestLANCooldownContendedLockSkipsPromptly(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("WANCTL_CONFIG_DIR", dir)
	lock, err := os.OpenFile(filepath.Join(dir, lanCooldownFile+".lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := lockAgentFile(lock); err != nil {
		t.Fatal(err)
	}
	c := NewLANCooldown("https://relay.invalid", "owner/box", [32]byte{})
	done := make(chan bool, 1)
	go func() {
		ok, err := c.Reserve(time.Now())
		c.Backoff(time.Now(), time.Minute, true)
		done <- !ok && err == nil
	}()
	select {
	case skipped := <-done:
		if !skipped {
			t.Fatal("contended reservation did not gracefully skip")
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("contended lock blocked LAN fallback")
	}
	if _, err := os.Lstat(filepath.Join(dir, lanCooldownFile)); !os.IsNotExist(err) {
		t.Fatal("wrote without the lock")
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	if ok, err := c.Reserve(time.Now()); !ok || err != nil {
		t.Fatal("lock release did not restore admission")
	}
}

func TestLANCooldownRejectsHardLinks(t *testing.T) {
	for _, file := range []string{lanCooldownFile, lanCooldownFile + ".lock"} {
		t.Run(file, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("WANCTL_CONFIG_DIR", dir)
			unrelated := filepath.Join(dir, "unrelated")
			if err := os.WriteFile(unrelated, []byte("unrelated"), 0o644); err != nil {
				t.Fatal(err)
			}
			info, err := os.Stat(unrelated)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Link(unrelated, filepath.Join(dir, file)); err != nil {
				t.Skip("hard links unavailable on test filesystem")
			}
			c := NewLANCooldown("https://relay.invalid", "owner/box", [32]byte{})
			if ok, err := c.Reserve(time.Now()); ok || err == nil {
				t.Fatal("accepted hard link")
			}
			c.Backoff(time.Now(), 30*time.Second, false)
			after, err := os.Stat(unrelated)
			if err != nil || after.Mode() != info.Mode() {
				t.Fatal("changed permissions on unrelated file")
			}
			if link, err := os.Lstat(filepath.Join(dir, file)); err != nil || !os.SameFile(info, link) {
				t.Fatal("replaced unrelated file link")
			}
		})
	}
}
