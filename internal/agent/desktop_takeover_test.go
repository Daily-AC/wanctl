package agent

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"wanctl/internal/console"
	"wanctl/internal/desktop"
	"wanctl/internal/localuser"
	"wanctl/internal/pluginhost"
	"wanctl/internal/policy"
	"wanctl/internal/protocol"
)

type takeoverPeer struct {
	calls, closed atomic.Int32
	stopped       atomic.Bool
}

func (p *takeoverPeer) Do(context.Context, protocol.DesktopRequest) (protocol.OpenCUResult, error) {
	p.calls.Add(1)
	return protocol.OpenCUResult{Result: json.RawMessage(`{}`)}, nil
}
func (p *takeoverPeer) Close()                { p.closed.Add(1) }
func (p *takeoverPeer) StoppedByPerson() bool { return p.stopped.Load() }

func seedTakeoverPeer(t *testing.T, a *Agent) *takeoverPeer {
	t.Helper()
	peer := &takeoverPeer{}
	got := a.desktop.DoOpenCU(t.Context(), "owner", desktop.NewID(), protocol.DesktopRequest{Tool: "test"}, func(bool) bool { return true }, func(context.Context) (desktop.OpenCUConnection, error) { return peer, nil })
	if got.Status != "completed" {
		t.Fatal("failed to prime OpenCU", got.Status)
	}
	return peer
}

func checkAfterTransfer(t *testing.T, a *Agent) {
	t.Helper()
	control := a.extensions.desktop.control
	if _, _, err := control.BeginAction(t.Context(), control.Epoch(), false); !errors.Is(err, pluginhost.ErrDenied) {
		t.Fatal("old approval was reused or writer remained stopped", err)
	}
	_, release, err := control.BeginAction(t.Context(), control.Epoch(), true)
	if err != nil {
		t.Fatal("fresh native approval failed", err)
	}
	release()
}

func TestHumanTakeoverCancelsNativeApproval(t *testing.T) {
	if !localuser.Ordinary() {
		t.Skip("requires an ordinary user")
	}
	for _, kind := range []string{"legacy", "opencu", "forced-opencu"} {
		t.Run(kind, func(t *testing.T) {
			a := newOptsAgent(t, Options{Mode: policy.ModeNormal})
			a.notifyClient = &http.Client{Transport: notifyRoundTripFunc(func(*http.Request) (*http.Response, error) { return notifyHTTPResponse(http.StatusAccepted), nil })}
			bind := pendingHumanControl(t, t.Context(), a)
			_, unsub := a.console.Subscribe()
			defer unsub()
			asked := make(chan console.Pending, 1)
			a.console.SetPendingHook(func(p console.Pending) { asked <- p })
			var peer *takeoverPeer
			if kind == "forced-opencu" {
				peer = seedTakeoverPeer(t, a)
				peer.stopped.Store(true)
				a.console.SetMode(policy.ModeBypass)
			}
			req := &protocol.DesktopRequest{Tool: "test"}
			if kind == "legacy" {
				snap, err := a.desktop.Store.Put("owner", protocol.DesktopSnapshot{}, time.Now())
				if err != nil {
					t.Fatal(err)
				}
				req = &protocol.DesktopRequest{ScreenshotID: snap.ID, Actions: []protocol.DesktopAction{{Type: "key", Key: "enter"}}}
			}
			dev, client := net.Pipe()
			defer dev.Close()
			defer client.Close()
			_ = client.SetDeadline(time.Now().Add(8 * time.Second))
			m := protocol.Message{Kind: protocol.KindDesktop, Action: "act", RequestID: desktop.NewID(), Desktop: req}
			var launched atomic.Bool
			done := make(chan struct{})
			go func() {
				defer close(done)
				if kind == "legacy" {
					a.doDesktopUsing(dev, "owner", "test", m, sessionAudit{}, true, func(context.Context, desktop.Job) (protocol.DesktopResult, []byte, error) {
						launched.Store(true)
						return protocol.DesktopResult{}, nil, nil
					})
				} else {
					a.doOpenCU(dev, "owner", "test", m, sessionAudit{}, func(context.Context) (desktop.OpenCUConnection, error) {
						launched.Store(true)
						return &takeoverPeer{}, nil
					})
				}
			}()
			var prompt console.Pending
			select {
			case prompt = <-asked:
			case <-time.After(2 * time.Second):
				t.Fatal("no unanswered approval")
			}
			defer a.console.Decide(prompt.ID, "n")
			// Do not read from the peer until after the takeover. Even a
			// backpressured rejection must not hold the device's writer.
			started := time.Now()
			human, err := bind()
			if err != nil {
				t.Fatalf("human takeover after %s: %v", time.Since(started), err)
			}
			defer human.ReleaseDesktop()
			if time.Since(started) > time.Second {
				t.Fatal("waited for the unanswered approval")
			}
			if len(a.console.State().Pending) != 0 || a.console.Decide(prompt.ID, "g") {
				t.Fatal("cancelled approval still accepts a late decision")
			}
			got, err := protocol.ReadMessage(client)
			if err != nil {
				t.Fatal(err)
			}
			if kind == "legacy" {
				if got.Kind != protocol.KindReject {
					t.Fatal("legacy action not denied")
				}
			} else {
				result, _, err := protocol.ReadDesktopResultBody(client, got)
				if err != nil || result.Status != "rejected" {
					t.Fatal("OpenCU action not denied", err)
				}
				if kind == "forced-opencu" && (result.OpenCU == nil || result.OpenCU.Code != "OPENCU_STOPPED") {
					t.Fatal("forced re-approval lost its stop latch")
				}
			}
			select {
			case <-done:
			case <-time.After(time.Second):
				t.Fatal("cancelled action did not finish")
			}
			if launched.Load() || peer != nil && (peer.calls.Load() != 1 || peer.closed.Load() != 1) || len(a.engine.List()) != 0 {
				t.Fatal("late approval executed or left a rule or helper")
			}
			if err := human.ReleaseDesktop(); err != nil {
				t.Fatal(err)
			}
			checkAfterTransfer(t, a)
		})
	}
}

func TestControlReleaseDrainsScreenshot(t *testing.T) {
	if !localuser.Ordinary() {
		t.Skip("requires an ordinary user")
	}
	a := extensionAgent(t)
	peer := seedTakeoverPeer(t, a)
	stale, err := a.desktop.Store.Put("owner", protocol.DesktopSnapshot{}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	human, err := pendingHumanControl(t, t.Context(), a)()
	if err != nil {
		t.Fatal(err)
	}
	entered, cancelled, allowExit := make(chan struct{}), make(chan struct{}), make(chan struct{})
	defer func() {
		select {
		case <-allowExit:
		default:
			close(allowExit)
		}
	}()
	shot := make(chan protocol.DesktopResult, 1)
	go func() {
		res, data := a.desktop.Do(t.Context(), "owner", "test", "screenshot", desktop.NewID(), &protocol.DesktopRequest{}, func(ctx context.Context, _ desktop.Job) (protocol.DesktopResult, []byte, error) {
			close(entered)
			select {
			case <-ctx.Done():
				close(cancelled)
				<-allowExit
			case <-allowExit:
			}
			// A helper may finish successfully after noticing cancellation.
			return protocol.DesktopResult{Status: "completed", Snapshot: &protocol.DesktopSnapshot{}}, []byte("stale"), nil
		})
		if len(data) != 0 {
			t.Error("stale screenshot bytes returned")
		}
		shot <- res
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("screenshot did not start")
	}
	released := make(chan error, 1)
	go func() { released <- human.ReleaseDesktop() }()
	select {
	case <-cancelled:
	case err := <-released:
		t.Fatalf("release skipped screenshot cancellation: %v", err)
	case <-time.After(time.Second):
		t.Fatal("screenshot was not cancelled")
	}
	select {
	case <-released:
		t.Fatal("release confirmed while capture still running")
	default:
	}
	blocked, _ := a.desktop.Do(t.Context(), "other", "test", "screenshot", desktop.NewID(), &protocol.DesktopRequest{}, func(context.Context, desktop.Job) (protocol.DesktopResult, []byte, error) {
		t.Fatal("another read started during quiesce")
		return protocol.DesktopResult{}, nil, nil
	})
	if blocked.Status != "rejected" {
		t.Fatal("new read not refused")
	}
	close(allowExit)
	select {
	case err := <-released:
		if err != nil {
			t.Fatal("handoff latched on a cancellable read", err)
		}
	case <-time.After(time.Second):
		t.Fatal("quiesce did not finish")
	}
	res := <-shot
	if res.Snapshot != nil || res.ImageBytes != 0 || res.Status == "completed" {
		t.Fatal("returned a stale observation")
	}
	if _, err := a.desktop.Store.Get("owner", stale.ID, false, time.Now()); err == nil || peer.closed.Load() != 1 {
		t.Fatal("cleanup skipped old observations or an idle OpenCU peer")
	}
	checkAfterTransfer(t, a)
	fresh, err := pendingHumanControl(t, t.Context(), a)()
	if err != nil {
		t.Fatal("fresh human control failed", err)
	}
	if err := fresh.ReleaseDesktop(); err != nil {
		t.Fatal(err)
	}
}

func TestControlReleaseWithdrawsScreenshotApproval(t *testing.T) {
	if !localuser.Ordinary() {
		t.Skip("requires an ordinary user")
	}
	a := newOptsAgent(t, Options{Mode: policy.ModeNormal})
	a.notifyClient = &http.Client{Transport: notifyRoundTripFunc(func(*http.Request) (*http.Response, error) { return notifyHTTPResponse(http.StatusAccepted), nil })}
	human, err := pendingHumanControl(t, t.Context(), a)()
	if err != nil {
		t.Fatal(err)
	}
	_, unsub := a.console.Subscribe()
	defer unsub()
	asked := make(chan console.Pending, 1)
	a.console.SetPendingHook(func(p console.Pending) { asked <- p })
	dev, client := net.Pipe()
	defer dev.Close()
	defer client.Close()
	_ = client.SetDeadline(time.Now().Add(5 * time.Second))
	done := make(chan struct{})
	go func() {
		defer close(done)
		m := protocol.Message{Kind: protocol.KindDesktop, Action: "screenshot", RequestID: desktop.NewID(), Desktop: &protocol.DesktopRequest{}}
		a.doDesktopUsing(dev, "owner", "test", m, sessionAudit{}, true, func(context.Context, desktop.Job) (protocol.DesktopResult, []byte, error) {
			t.Error("late screenshot approval executed")
			return protocol.DesktopResult{}, nil, nil
		})
	}()
	var id string
	select {
	case p := <-asked:
		id = p.ID
	case <-time.After(time.Second):
		t.Fatal("no pending screenshot approval")
	}
	defer a.console.Decide(id, "n")
	if err := human.ReleaseDesktop(); err != nil {
		t.Fatal(err)
	}
	if len(a.console.State().Pending) != 0 || a.console.Decide(id, "y") {
		t.Fatal("stale screenshot approval survived release")
	}
	result, err := protocol.ReadMessage(client)
	if err != nil || result.Kind != protocol.KindReject {
		t.Fatal("screenshot was not denied", err)
	}
	<-done
	checkAfterTransfer(t, a)
}

func TestPhysicalInterruptCancelsNativeAndInvalidatesObservations(t *testing.T) {
	if !localuser.Ordinary() {
		t.Skip("ordinary user only")
	}
	a := extensionAgent(t)
	peer := seedTakeoverPeer(t, a)
	snap, err := a.desktop.Store.Put("owner", protocol.DesktopSnapshot{}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	control := a.extensions.desktop.control
	ctx, release, err := control.BeginAction(t.Context(), control.Epoch(), true)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	done := make(chan struct{})
	go func() { control.Revoke(pluginhost.PhysicalInput); close(done) }()
	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("native action not cancelled")
	}
	release()
	<-done
	if _, err := a.desktop.Store.Get("owner", snap.ID, false, time.Now()); err == nil || peer.closed.Load() != 1 || !control.CoolingDown() {
		t.Fatal("OpenCU session or observation survived physical stop")
	}
}
