package console

import (
	"context"
	"testing"
	"time"

	"wanctl/internal/policy"
)

func TestCancelledConsoleApprovalWithdrawsDecision(t *testing.T) {
	s := newSvc(t)
	changes, unsub := s.Subscribe()
	defer unsub()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	req := policy.Request{Kind: policy.KindExec, Cmd: "act"}
	done := make(chan policy.Decision, 1)
	go func() { done <- s.AskContext(ctx, req) }()
	select {
	case <-changes:
	case <-time.After(time.Second):
		t.Fatal("missing approval")
	}
	pending := s.State().Pending
	if len(pending) != 1 {
		t.Fatal("expected one approval")
	}
	cancel()
	if s.Decide(pending[0].ID, "g") {
		t.Fatal("accepted a decision after cancellation")
	}
	select {
	case got := <-done:
		if got.Allow || got.Remember {
			t.Fatal("cancelled approval granted access")
		}
	case <-time.After(time.Second):
		t.Fatal("prompt survived context cancellation")
	}
	if len(s.State().Pending) != 0 {
		t.Fatal("approval still visible after cancellation")
	}
	if s.AskContext(ctx, req).Allow || len(s.State().Pending) != 0 {
		t.Fatal("cancelled request was re-enqueued")
	}
}
