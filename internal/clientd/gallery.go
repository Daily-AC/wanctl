package clientd

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	"wanctl/internal/client"
	"wanctl/internal/config"
	"wanctl/internal/protocol"
)

type galleryDevice struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Platform  string `json:"platform"`
	Online    bool   `json:"online"`
	View      bool   `json:"view"`
	Control   bool   `json:"control"`
	Synthetic bool   `json:"synthetic"`
	Display   bool   `json:"display,omitempty"`
}

type gallery struct {
	Scope       string          `json:"scope"`
	ConfigEpoch uint64          `json:"config_epoch"`
	Devices     []galleryDevice `json:"devices"`
}

type pingResult struct {
	OK      bool     `json:"ok"`
	Gallery *gallery `json:"gallery,omitempty"`
}

// A probe must not create a new identity or start a first-time pairing.
// Discovery may share the warm peer metadata cache, never a device socket.
func (ep endpoint) desktopClient(ctx context.Context, pool *client.SessionPool) (*client.Client, []client.DesktopDevice, error) {
	if config.StoredToken() == "" {
		return nil, nil, ErrUnavailable
	}
	for _, name := range []string{"cert.pem", "key.pem", "known_servers.json"} {
		if st, err := os.Lstat(filepath.Join(ep.config, name)); err != nil || !st.Mode().IsRegular() {
			return nil, nil, ErrUnavailable
		}
	}
	c, err := client.New()
	if err != nil {
		return nil, nil, err
	}
	if pool != nil {
		c.UseSingleAttemptPool(pool)
	}
	lookup, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	devices, err := c.DesktopDevices(lookup)
	return c, devices, err
}

func (ep endpoint) ping(ctx context.Context, pool *client.SessionPool, s Start) (json.RawMessage, error) {
	_, devices, err := ep.desktopClient(ctx, pool)
	if err != nil {
		// No counts or devices are known when the relay/profile is unavailable.
		return json.Marshal(pingResult{OK: true})
	}
	key, err := ep.snapshot()
	if err != nil || key.ConfigEpoch != s.ConfigEpoch {
		return nil, ErrStale
	}
	return galleryResult(s.ID, key, devices)
}

func galleryResult(id string, key PoolKey, devices []client.DesktopDevice) (json.RawMessage, error) {
	g := &gallery{Scope: key.Profile, ConfigEpoch: key.ConfigEpoch, Devices: []galleryDevice{}}
	reply := pingResult{OK: true, Gallery: g}
	// Account for JSON escaping (including the caller's ID) and the entire
	// terminal envelope, not just the sum of display string lengths.
	empty, _ := json.Marshal(reply)
	frame, err := json.Marshal(control{Kind: "result", ID: id, Result: empty})
	if err != nil || len(frame) > protocol.MaxControl {
		return nil, ErrProtocol
	}
	left := protocol.MaxControl - len(frame)
	for _, d := range devices {
		row := galleryDevice{ID: d.Target, Name: d.Name, Platform: d.Platform, Online: true, View: true, Control: true, Synthetic: d.Synthetic, Display: d.Display}
		encoded, err := json.Marshal(row)
		if err != nil {
			return nil, err
		}
		if len(g.Devices) > 0 {
			left--
		}
		if len(g.Devices) >= 256 || len(encoded) > left {
			break
		}
		g.Devices = append(g.Devices, row)
		left -= len(encoded)
	}
	return json.Marshal(reply)
}
