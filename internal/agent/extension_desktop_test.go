package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"wanctl/internal/client"
	"wanctl/internal/desktop"
	"wanctl/internal/localuser"
	"wanctl/internal/pluginhost"
	"wanctl/internal/policy"
	"wanctl/internal/protocol"
	"wanctl/internal/sessionauth"
	"wanctl/internal/transport"
)

func TestDesktopConsentNeverUsesSavedOrRemoteDecisions(t *testing.T) {
	a := extensionAgent(t)
	a.setApprover(policy.AllowApprover{})
	d := &a.extensions.desktop
	d.prompts = nil
	if d.confirm(t.Context(), "test", "test") {
		t.Fatal("headless agent approved input")
	}
	if !localuser.Ordinary() {
		if _, ok := d.host.(pluginhost.DisabledHost); !ok || d.control != nil {
			t.Fatal("privileged desktop enabled")
		}
	}
	for _, line := range []string{"y", "a", "g", "yes", "\n", ""} {
		reply := make(chan bool, 1)
		p := desktopPrompt{t.Context(), "test", "test", reply}
		p.ask(strings.NewReader(line+"\n"), io.Discard)
		if <-reply {
			t.Fatal("generic approval accepted")
		}
	}
}

func TestAgentDesktopWriterFencesLegacyAndOpenCU(t *testing.T) {
	if !localuser.Ordinary() {
		t.Skip("requires an ordinary user")
	}
	a := extensionAgent(t)
	d := &a.extensions.desktop
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	p, err := pluginhost.AuthenticatedPeer(sessionauth.Open{
		Op: "open", ExtensionSource: "controller", Session: "test", Device: a.DeviceID(),
		CallerNamespace: "lab", OwnerNamespace: "lab", Capabilities: sessionauth.FullCapabilities,
	}, a.DeviceID(), "test", "test-controller", "controller")
	if err != nil {
		t.Fatal(err)
	}
	r, w := net.Pipe()
	defer r.Close()
	defer w.Close()
	accepted := make(chan *pluginhost.Mux, 1)
	go func() {
		_, hello, _ := protocol.ReadBoundedFrame(r)
		m, _ := pluginhost.AcceptMux(ctx, r, hello, p)
		accepted <- m
	}()
	c, err := pluginhost.NewMux(ctx, w, true)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	m := <-accepted
	if m == nil {
		t.Fatal("negotiation failed")
	}
	defer m.Close()
	go func() {
		_, _ = c.Open(ctx, pluginhost.OpenRequest{RequestID: desktop.NewID(), Plugin: "remote-desktop", Method: "control", Resource: "synthetic/human", Deadline: time.Now().Add(8 * time.Second)})
	}()
	req, s, err := m.Pending(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	snap, err := a.desktop.Store.Put("owner", protocol.DesktopSnapshot{}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	bound, err := d.control.BindDesktop(s.Context(), p, req, d.control.Epoch())
	if err != nil {
		t.Fatal(err)
	}
	defer bound.ReleaseDesktop()
	reply := desktopExchange(t, a, protocol.Message{
		Kind: protocol.KindDesktop, Action: "act", RequestID: desktop.NewID(),
		Desktop: &protocol.DesktopRequest{ScreenshotID: snap.ID, Actions: []protocol.DesktopAction{{Type: "key", Key: "enter"}}},
	}, true, func(context.Context, desktop.Job) (protocol.DesktopResult, []byte, error) {
		t.Error("act reached native helper during human control")
		return protocol.DesktopResult{}, nil, nil
	})
	data, _ := json.Marshal(reply)
	if !bytes.Contains(data, []byte(writerBusy)) {
		t.Fatal("legacy act did not report writer conflict")
	}
	res := openCUExchange(t, a, "owner", protocol.DesktopRequest{Tool: "test", Arguments: json.RawMessage("{}")}, func(context.Context) (desktop.OpenCUConnection, error) {
		t.Error("OpenCU started while human held the writer")
		return nil, errors.New("unexpected start")
	})
	if res.Status != "rejected" || res.Error != writerBusy {
		t.Fatal("OpenCU did not report writer conflict")
	}
	if err := bound.ReleaseDesktop(); err != nil {
		t.Fatal(err)
	}
	if _, err := a.desktop.Store.Get("owner", snap.ID, true, time.Now()); err == nil {
		t.Fatal("old observation survived transfer")
	}
	if _, _, err := a.beginDesktopAction(ctx, "owner"); err == nil {
		t.Fatal("bypass restored native control")
	}
}

func TestDisabledHostRejectsDesktopBeforeAnyStream(t *testing.T) {
	for _, mode := range []string{"ws", "http"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
			t.Setenv("WANCTL_TELEMETRY", "off")
			t.Setenv("WANCTL_LAN_DIRECT", "off")
			p := prepareDelegationAgent(t, mode, policy.ModeBypass, true)
			// Select the actual inert host on ordinary CI machines. Never elevate
			// the test process or introduce a privilege override in production.
			p.a.extensions.host = pluginhost.DisabledHost{}
			p.a.extensions.desktop.host = pluginhost.DisabledHost{}
			f := p.start(t, mode, time.Minute)
			if err := f.a.known.Add(f.c.Identity().Fingerprint, "test-controller"); err != nil {
				t.Fatal(err)
			}
			pins := transport.NewMemStore()
			if err := pins.Pin(f.target, f.a.id.Fingerprint, false); err != nil {
				t.Fatal(err)
			}
			c := client.NewWith(f.c.Identity(), pins, p.base, "owner", mode)
			conn, err := c.DialExtension(f.ctx, f.target)
			if err != nil {
				t.Fatal(err)
			}
			m, err := pluginhost.NewMux(f.ctx, conn, true)
			if m != nil {
				m.Close()
			}
			if !errors.Is(err, pluginhost.ErrPrivilegedHostDisabled) || len(f.a.extensions.slots) != 0 {
				t.Fatal("privileged session reached desktop admission", err)
			}
		})
	}
}
