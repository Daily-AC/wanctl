package relay

import "wanctl/internal/delegation"

func displayPlatform(platform string) string {
	if platform == "windows" || platform == "darwin" {
		return platform
	}
	return ""
}

func desktopPlatform(platform string) string {
	switch platform {
	case "darwin", "linux", "windows":
		return platform
	}
	return ""
}

// Discovery is an owner-only hint, never evidence of a pin, pairing or
// consent. Share recipients, Portal and limited credentials get no hints.
// Keep this metadata off the per-device RPC path and out of durable storage.
func (r *Relay) withDesktopHints(a delegation.Access, body map[string]any, upstream, displays map[string]string) map[string]any {
	if a.Namespace == "" || a.Namespace == r.portalNS || a.Delegated || a.ExecOnly != "" || a.GrantID != "" || body["namespace"] != a.Namespace {
		return body
	}
	devices, _ := body["devices"].([]string)
	hints := make(map[string]string)
	live := make(map[string]string)
	add := func(id, platform, display string) {
		if v := displayPlatform(display); v != "" {
			live[id] = v
		} else {
			delete(live, id)
		}
		if value := desktopPlatform(platform); value != "" {
			hints[id] = value
		} else {
			delete(hints, id)
		}
	}
	for _, id := range devices {
		add(id, upstream[id], displays[id])
	}
	now := r.now()
	r.nodesMu.Lock()
	for _, id := range devices {
		if p := r.satPresence[a.Namespace+"/"+id]; p != nil && now.Before(p.expiresAt) {
			add(id, p.desktop, p.display)
		}
	}
	r.nodesMu.Unlock()
	r.hmu.Lock()
	for _, id := range devices {
		if h := r.hagents[a.Namespace+"/"+id]; h != nil && now.Sub(h.lastSeen) <= httpAgentTTL {
			add(id, h.desktop, h.display)
		}
	}
	r.hmu.Unlock()
	r.mu.Lock()
	for _, id := range devices {
		if ws := r.agents[a.Namespace+"/"+id]; ws != nil {
			add(id, ws.desktop, ws.display)
		}
	}
	r.mu.Unlock()
	if len(live) > 0 {
		body["desktop_display"] = live
	}
	if len(hints) > 0 {
		body["desktop_synthetic"] = hints
	}
	return body
}
