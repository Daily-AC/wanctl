package pluginhost

import (
	"context"
	"errors"
	"testing"
	"time"
)

func desktopRequest(intent string) OpenRequest {
	r := OpenRequest{streamID: 1, RequestID: "0123456789abcdef0123456789abcdef", Plugin: "remote-desktop", Method: "view", Resource: "synthetic", Deadline: time.Now().Add(10 * time.Second)}
	if intent != "view" {
		r.Method = "control"
		r.Resource += "/" + intent
	}
	return r
}

func TestDesktopLocalEpochAndActionFence(t *testing.T) {
	ctx := t.Context()
	p := peerFixture(t)
	a := NewControl(p.device, "console", DesktopTTL, stopped)
	bind := func(intent string) OpenRequest {
		r, err := a.BindDesktop(ctx, p, desktopRequest(intent), a.Epoch())
		if err != nil || !r.DesktopAuthorized(p) {
			t.Fatalf("%s: %v", intent, err)
		}
		return r
	}
	view := bind("view")
	if view.Resource != "synthetic" || a.Epoch() != 0 {
		t.Fatal("view acquired control")
	}
	if err := view.ReleaseDesktop(); err != nil || view.DesktopAuthorized(p) {
		t.Fatal("view not released")
	}
	human := bind("human")
	if human.Resource != "synthetic/human/1" {
		t.Fatal(human.Resource)
	}
	if _, _, err := a.BeginAction(ctx, a.Epoch(), true); !errors.Is(err, ErrBusy) {
		t.Fatal("native input crossed human lock")
	}
	if _, err := a.BindDesktop(ctx, p, desktopRequest("ai"), a.Epoch()); !errors.Is(err, ErrBusy) {
		t.Fatal("AI preempted human")
	}
	if err := human.ReleaseDesktop(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := a.BeginAction(ctx, a.Epoch(), false); !errors.Is(err, ErrDenied) {
		t.Fatal("old native permission resumed input")
	}
	ai := bind("ai")
	if ai.Resource != "synthetic/ai/3" {
		t.Fatal(ai.Resource)
	}
	if _, _, err := a.BeginAction(ctx, a.Epoch(), true); !errors.Is(err, ErrBusy) {
		t.Fatal("synthetic lease enabled OS injection")
	}
	if _, err := a.BindDesktop(ctx, p, desktopRequest("human"), 0); err == nil {
		t.Fatal("stale prompt authorized takeover")
	}
	taken := make(chan OpenRequest, 1)
	go func() {
		r, _ := a.BindDesktop(ctx, p, desktopRequest("human"), a.Epoch())
		taken <- r
	}()
	select {
	case <-ai.desktop.ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("takeover did not cancel AI")
	}
	select {
	case <-taken:
		t.Fatal("did not drain old child")
	default:
	}
	_ = ai.ReleaseDesktop()
	human = <-taken
	if human.Resource != "synthetic/human/5" || !human.DesktopAuthorized(p) || ai.DesktopAuthorized(p) {
		t.Fatal("invalid handoff")
	}
	_ = ai.ReleaseDesktop()
	if !human.DesktopAuthorized(p) {
		t.Fatal("late release killed new holder")
	}
	if err := human.ReleaseDesktop(); err != nil {
		t.Fatal(err)
	}
}

func TestDesktopTakeoverDrainsActionAndEscapeStopsTransfer(t *testing.T) {
	p := peerFixture(t)
	a := NewControl(p.device, "console", DesktopTTL, stopped)
	ctx, release, err := a.BeginAction(t.Context(), 0, false)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	claimed := make(chan error, 1)
	go func() { _, err := a.BindDesktop(t.Context(), p, desktopRequest("human"), 0); claimed <- err }()
	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("action not interrupted")
	}
	a.Revoke(Escape)
	release()
	if err := <-claimed; !errors.Is(err, ErrStopped) {
		t.Fatal("Esc restored a writer", err)
	}
	if _, _, err := a.BeginAction(t.Context(), a.Epoch(), false); !errors.Is(err, ErrDenied) {
		t.Fatal("automatically restored AI")
	}
}

func TestDesktopIntentRejectsWireAuthority(t *testing.T) {
	p := peerFixture(t)
	a := NewControl(p.device, "console", DesktopTTL, stopped)
	for _, change := range []func(*OpenRequest){
		func(r *OpenRequest) { r.Resource = "synthetic/human/1" },
		func(r *OpenRequest) { r.Resource = "display" },
		func(r *OpenRequest) { r.Resource = "synthetic" },
		func(r *OpenRequest) { r.Method = "view" },
		func(r *OpenRequest) { r.Deadline = time.Now().Add(56 * time.Second) },
		func(r *OpenRequest) { r.RequestID = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA" },
		func(r *OpenRequest) { r.RequestID = "a" },
		func(r *OpenRequest) { r.Forward.Mode = "-L" },
		func(r *OpenRequest) { r.Plugin = "opencu" },
		func(r *OpenRequest) { r.streamID = 0 },
	} {
		r := desktopRequest("human")
		change(&r)
		if _, err := a.BindDesktop(context.Background(), p, r, 0); !errors.Is(err, ErrDenied) {
			t.Fatal("accepted caller-supplied authority")
		}
	}
	if a.Epoch() != 0 {
		t.Fatal("invalid requests affected state")
	}
}

func TestSignedChildEmergencyStopCancelsLeaseBeforeFIN(t *testing.T) {
	p := peerFixture(t)
	a := NewControl(p.device, "console", DesktopTTL, stopped)
	r, err := a.BindDesktop(t.Context(), p, desktopRequest("ai"), 0)
	if err != nil {
		t.Fatal(err)
	}
	b := r.desktop
	defer r.ReleaseDesktop()
	if !b.inputStopped() || b.inputStopped() {
		t.Fatal("stop notification was not single use")
	}
	select {
	case <-b.lease.Done():
	default:
		t.Fatal("AI retained its writer after child stopped")
	}
	if a.Epoch() != 2 || a.Observed(b.lease) == nil || b.ctx.Err() != nil {
		t.Fatal("did not separate writer revocation from cleanup")
	}
	if _, _, err := a.BeginAction(t.Context(), a.Epoch(), true); err == nil {
		t.Fatal("native write slipped into closing interval")
	}
	if err := r.ReleaseDesktop(); err != nil {
		t.Fatal(err)
	}
	if b.ctx.Err() == nil || a.Controls() {
		t.Fatal("cleanup left a reserved writer")
	}
}

func TestNetworkCannotSendLocalInputStopped(t *testing.T) {
	a, b := muxPair(t)
	_, remote := openPair(t, t.Context(), a, b)
	b.mu.Lock()
	err := b.receiveLocked(envelope{V: 1, SID: remote.id, Op: "input_stopped"})
	b.mu.Unlock()
	if !errors.Is(err, ErrProtocol) {
		t.Fatal("network accepted child-only notice")
	}
}
