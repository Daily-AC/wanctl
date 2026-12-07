package main

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"time"

	"wanctl/internal/config"
	wanrelease "wanctl/internal/release"
)

const (
	autoUpdateFirstDelay = time.Minute
	autoUpdateInterval   = 6 * time.Hour
	autoUpdateMaxJitter  = 30 * time.Minute
	autoUpdateBusyRetry  = 5 * time.Minute
)

type autoUpdateAction int

const (
	autoUpdateSkip autoUpdateAction = iota
	autoUpdateCurrent
	autoUpdateFailed
	autoUpdateBlocked
	autoUpdateBusy
	autoUpdateReady
)

type autoUpdateResult struct {
	action  autoUpdateAction
	version string
	err     error
}

type autoUpdateProbe struct {
	enabled  func() bool
	version  string
	self     string
	isAPK    func(self string) bool
	offered  func(ctx context.Context) (string, error)
	writable func(dir string) bool
	busy     func() bool
}

// decideAutoUpdate checks local eligibility first, then the signed manifest,
// then writability (so blocked hosts log the missed version), and finally busyness.
func decideAutoUpdate(ctx context.Context, p autoUpdateProbe) autoUpdateResult {
	if !p.enabled() || p.version == "" || p.version == "dev" || p.isAPK(p.self) {
		return autoUpdateResult{action: autoUpdateSkip}
	}
	version, err := p.offered(ctx)
	if errors.Is(err, wanrelease.ErrUpToDate) {
		return autoUpdateResult{action: autoUpdateCurrent}
	}
	if err != nil {
		return autoUpdateResult{action: autoUpdateFailed, err: err}
	}
	if !p.writable(filepath.Dir(p.self)) {
		return autoUpdateResult{action: autoUpdateBlocked, version: version}
	}
	if p.busy() {
		return autoUpdateResult{action: autoUpdateBusy, version: version}
	}
	return autoUpdateResult{action: autoUpdateReady, version: version}
}

type autoUpdater struct {
	probe autoUpdateProbe

	first     time.Duration
	interval  time.Duration
	maxJitter time.Duration
	busyRetry time.Duration
	jitter    func(max time.Duration) time.Duration
	after     func(d time.Duration) <-chan time.Time

	install func(ctx context.Context) (string, error)
	restart func()
	logf    func(format string, args ...any)

	lastErr    string
	warnedFor  string
	handedOver atomic.Bool
	deferred   int
}

func newAutoUpdater(self, version string, busy func() bool, restart func()) *autoUpdater {
	u := &autoUpdater{
		probe: autoUpdateProbe{
			enabled:  config.AutoUpdateEnabled,
			version:  version,
			self:     self,
			isAPK:    runningFromAPK,
			writable: canWriteDir,
			busy:     busy,
		},
		first:     autoUpdateFirstDelay,
		interval:  autoUpdateInterval,
		maxJitter: autoUpdateMaxJitter,
		busyRetry: autoUpdateBusyRetry,
		jitter:    func(max time.Duration) time.Duration { return time.Duration(rand.Int64N(int64(max) + 1)) },
		after:     time.After,
		restart:   restart,
		logf:      func(format string, args ...any) { fmt.Fprintf(os.Stderr, format+"\n", args...) },
	}
	u.probe.offered = u.offered
	u.install = u.installLatest
	return u
}

// startAutoUpdate runs the background self-update loop (disabled on Android, where
// neither APK nor Termux binaries can self-restart in place).
func startAutoUpdate(ctx context.Context, version string, busy func() bool, restart func(), transaction ...func(context.Context, func(context.Context, string) (string, error)) (string, error)) *autoUpdater {
	if runtime.GOOS == "android" {
		return nil
	}
	self, err := resolvedSelfPath()
	if err != nil {
		return nil
	}
	removeReplacedBinaries(self)
	u := newAutoUpdater(self, version, busy, restart)
	if len(transaction) > 0 {
		u.install = func(ctx context.Context) (string, error) {
			return transaction[0](ctx, func(ctx context.Context, current string) (string, error) {
				u.probe.version = current
				return u.installLatest(ctx)
			})
		}
	}
	go u.run(ctx)
	return u
}

func (u *autoUpdater) offered(ctx context.Context) (string, error) {
	bases, err := updateSources()
	if err != nil {
		return "", err
	}
	got, err := overSources(bases, func(base string) (updateFetch, error) {
		version, err := checkSignedUpdate(ctx, base, runtime.GOOS, runtime.GOARCH, u.probe.version)
		return updateFetch{version: version}, err
	})
	return got.version, err
}

func (u *autoUpdater) installLatest(ctx context.Context) (string, error) {
	dir := filepath.Dir(u.probe.self)
	bases, err := updateSources()
	if err != nil {
		return "", err
	}
	got, err := overSources(bases, func(base string) (updateFetch, error) {
		path, version, err := downloadSignedUpdate(ctx, base, dir, runtime.GOOS, runtime.GOARCH, u.probe.version)
		return updateFetch{path: path, version: version}, err
	})
	if err != nil {
		return "", err
	}
	defer os.Remove(got.path)
	if err := installBinary(got.path, u.probe.self); err != nil {
		return "", err
	}
	return got.version, nil
}

func (u *autoUpdater) updated() bool      { return u.handedOver.Load() }
func (u *autoUpdater) binaryPath() string { return u.probe.self }

// successorArgs strips program name and the "agent" subcommand for Windows
// respawn, preserving any flags (such as --profile) placed before or after "agent".
func successorArgs(osArgs []string) []string {
	if len(osArgs) < 2 {
		return nil
	}
	var pre []string
	for i := 1; i < len(osArgs); i++ {
		arg := osArgs[i]
		if arg == "--profile" || arg == "-profile" {
			pre = append(pre, arg)
			if i+1 < len(osArgs) {
				pre = append(pre, osArgs[i+1])
				i++
			}
			continue
		}
		if strings.HasPrefix(arg, "--profile=") || strings.HasPrefix(arg, "-profile=") {
			pre = append(pre, arg)
			continue
		}
		if arg == "agent" {
			out := make([]string, 0, len(pre)+len(osArgs[i+1:]))
			out = append(out, pre...)
			out = append(out, osArgs[i+1:]...)
			if len(out) == 0 {
				return nil
			}
			return out
		}
		pre = append(pre, arg)
	}
	if len(osArgs) == 2 {
		return nil
	}
	return osArgs[2:]
}

func (u *autoUpdater) logOnceErr(err error) {
	if msg := err.Error(); msg != u.lastErr {
		u.lastErr = msg
		u.logf("wanctl: 自动更新检查失败: %s", msg)
	}
}

func (u *autoUpdater) tick(ctx context.Context) (time.Duration, bool) {
	res := decideAutoUpdate(ctx, u.probe)
	if res.action != autoUpdateFailed {
		u.lastErr = ""
	}
	if res.action != autoUpdateBusy {
		u.deferred = 0
	}
	switch res.action {
	case autoUpdateFailed:
		u.logOnceErr(res.err)
	case autoUpdateBlocked:
		if u.warnedFor != res.version {
			u.warnedFor = res.version
			u.logf("wanctl: 新版本 %s 可用，但 %s 不可写，自动更新无法进行；请手动运行 sudo wanctl update",
				res.version, filepath.Dir(u.probe.self))
		}
	case autoUpdateBusy:
		u.deferred++
		if u.deferred == 1 || u.deferred%12 == 0 {
			u.logf("wanctl: 新版本 %s 可用，agent 正忙（有命令或后台任务在跑，或有请求在等审批），推迟自动更新（第 %d 次）",
				res.version, u.deferred)
		}
		return u.busyRetry, false
	case autoUpdateReady:
		installed, err := u.install(ctx)
		if err != nil {
			u.logOnceErr(err)
			break
		}
		u.logf("wanctl: 自动更新 %s → %s，已验签，正在重启 agent", u.probe.version, installed)
		u.handedOver.Store(true)
		u.restart()
		return 0, true
	}
	return u.interval + u.jitter(u.maxJitter), false
}

func (u *autoUpdater) run(ctx context.Context) {
	wait := u.first
	for {
		select {
		case <-ctx.Done():
			return
		case <-u.after(wait):
		}
		if ctx.Err() != nil {
			return
		}
		next, done := u.tick(ctx)
		if done || ctx.Err() != nil {
			return
		}
		wait = next
	}
}
