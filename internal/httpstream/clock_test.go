package httpstream

import (
	"testing"
	"time"
)

func TestSimClockAdvancesDeterministically(t *testing.T) {
	t0 := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)
	clk := NewSimClock(t0)

	c1 := clk.After(10 * time.Second)
	c2 := clk.After(40 * time.Second)
	if clk.Waiters() != 2 {
		t.Fatalf("waiters = %d, want 2", clk.Waiters())
	}

	clk.Advance(9 * time.Second)
	select {
	case <-c1:
		t.Fatal("10s timer fired early at 9s")
	default:
	}

	clk.Advance(1 * time.Second)
	select {
	case got := <-c1:
		if !got.Equal(t0.Add(10 * time.Second)) {
			t.Fatalf("fired at %v, want %v", got, t0.Add(10*time.Second))
		}
	default:
		t.Fatal("10s timer did not fire at 10s")
	}
	if clk.Waiters() != 1 {
		t.Fatalf("waiters = %d, want 1", clk.Waiters())
	}

	clk.Advance(30 * time.Second)
	select {
	case got := <-c2:
		if !got.Equal(t0.Add(40 * time.Second)) {
			t.Fatalf("fired at %v, want %v", got, t0.Add(40*time.Second))
		}
	default:
		t.Fatal("40s timer did not fire at 40s")
	}
	if clk.Waiters() != 0 {
		t.Fatalf("waiters = %d, want 0", clk.Waiters())
	}
}
