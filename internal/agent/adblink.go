package agent

import (
	"context"
	"encoding/json"
	"runtime"
	"sync"
	"time"

	"wanctl/internal/console"
	"wanctl/internal/elevate"
)

// adbLinkLinePrefix starts the stdout line reporting Android ADB link state to
// the app. Like approvalLinePrefix, controller text cannot forge this prefix.
const adbLinkLinePrefix = "wanctl-adb "

const (
	adbLinkPoll       = 5 * time.Second
	adbLinkEvery      = 60 * time.Second
	adbLinkErrorEvery = 5 * time.Minute // back off while adbd waits for key confirmation or errors
)

type adbLinkState struct {
	mu   sync.Mutex
	cur  *console.ADBLink
	kick chan struct{}
}

// adbLink is the last state, for the console snapshot; nil off Android.
func (a *Agent) adbLink() *console.ADBLink {
	a.adb.mu.Lock()
	defer a.adb.mu.Unlock()
	if a.adb.cur == nil {
		return nil
	}
	l := *a.adb.cur
	return &l
}

// kickADBLink asks for a probe now, e.g. after a pairing.
func (a *Agent) kickADBLink() {
	select {
	case a.adb.kick <- struct{}{}:
	default:
	}
}

func (a *Agent) watchADBLink(ctx context.Context) {
	if runtime.GOOS != "android" || a.elevator == nil {
		return
	}
	tick := time.NewTicker(adbLinkPoll)
	defer tick.Stop()
	lastPort, lastOn, kicked := -1, false, true
	var lastProbe time.Time
	every := adbLinkEvery
	for {
		port, on := elevate.DiscoveredPort(), a.elevator.Enabled()
		if kicked || port != lastPort || on != lastOn || time.Since(lastProbe) >= every {
			link := console.ADBLink{State: "off"}
			if st, ok := a.elevator.Fresh(ctx, elevate.KindADB); ok {
				link = console.ADBLink{State: st.Link, Reason: st.Reason}
			}
			a.setADBLink(link)
			lastPort, lastOn, kicked, lastProbe = port, on, false, time.Now()
			every = adbLinkEvery
			if link.State == elevate.LinkConfirm || link.State == elevate.LinkError {
				every = adbLinkErrorEvery
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case <-a.adb.kick:
			kicked = true
		}
	}
}

// setADBLink records a state and, when it changed, tells the app.
func (a *Agent) setADBLink(l console.ADBLink) {
	a.adb.mu.Lock()
	changed := a.adb.cur == nil || *a.adb.cur != l
	a.adb.cur = &l
	a.adb.mu.Unlock()
	if !changed || a.phone == nil {
		return
	}
	// The app shows a sentence per state; the reason stays in the portal.
	b, _ := json.Marshal(map[string]string{"state": l.State})
	a.phone.writeLine(append(append([]byte(adbLinkLinePrefix), b...), '\n'))
}
