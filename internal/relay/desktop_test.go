package relay

import (
	"reflect"
	"testing"
	"time"

	"wanctl/internal/delegation"
)

func TestDesktopHintsOnlyForLiveOwnerAgents(t *testing.T) {
	r := New(EnvTokenStore(""))
	defer r.Close()
	r.portalNS = "portal"
	r.agents["lab/ws"] = &agentConn{ns: "lab", device: "ws", desktop: "darwin", display: "darwin"}
	r.agents["other/ws"] = &agentConn{ns: "other", device: "ws", desktop: "linux"}
	r.hagents["lab/http"] = &httpAgent{ns: "lab", device: "http", desktop: "windows", lastSeen: r.now()}
	r.hagents["lab/old"] = &httpAgent{ns: "lab", device: "old", desktop: "linux", lastSeen: r.now().Add(-time.Hour)}
	r.agents["lab/invalid"] = &agentConn{ns: "lab", device: "invalid", desktop: "display"}
	r.agents["portal/ws"] = &agentConn{ns: "portal", device: "ws", desktop: "linux"}
	got := r.accessPeers(delegation.Access{Namespace: "lab"})
	if !reflect.DeepEqual(got["desktop_display"], map[string]string{"ws": "darwin"}) {
		t.Fatal("display hint mismatch")
	}
	if !reflect.DeepEqual(got["desktop_synthetic"], map[string]string{"ws": "darwin", "http": "windows"}) {
		t.Fatal("wrong discovery hints")
	}
	for _, a := range []delegation.Access{{Namespace: "portal"}, {Namespace: "lab", Delegated: true}, {Namespace: "lab", ExecOnly: "test"}, {Namespace: "lab", GrantID: "test"}} {
		if r.accessPeers(a)["desktop_synthetic"] != nil || r.accessPeers(a)["desktop_display"] != nil {
			t.Fatal("limited token received desktop hints")
		}
	}
}
