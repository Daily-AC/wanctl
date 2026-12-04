package relay

import (
	"fmt"
	"sort"
	"strings"
)

// SharedPeer is a device another namespace has granted this caller access to.
type SharedPeer struct {
	Owner  string `json:"owner"`
	Device string `json:"device"`
	Label  string `json:"label"`
	Target string `json:"target"`
	Online bool   `json:"online"`
}

func (r *Relay) sharedPeers(ns string) []SharedPeer {
	if r.admin == nil || ns == "" {
		return nil
	}
	rows, err := r.admin.ListDevices(ns)
	if err != nil {
		return nil
	}
	var out []SharedPeer
	for _, row := range rows {
		if shared, _ := row["shared"].(bool); !shared {
			continue
		}
		owner, _ := row["owner"].(string)
		device, _ := row["name"].(string)
		if owner == "" || owner == ns || device == "" {
			continue
		}
		out = append(out, SharedPeer{
			Owner:  owner,
			Device: device,
			Label:  sharedPeerLabel(row),
			Target: owner + "/" + device,
			Online: r.deviceLive(owner, device),
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Owner != out[j].Owner {
			return out[i].Owner < out[j].Owner
		}
		return out[i].Device < out[j].Device
	})
	return out
}

func sharedPeerLabel(row map[string]any) string {
	for _, key := range []string{"alias", "display_name", "legacy_name", "name"} {
		if v, _ := row[key].(string); v != "" {
			return v
		}
	}
	return ""
}

// resolveShared matches a bare target against devices shared with callerNS,
// refusing ambiguous labels across namespaces.
func (r *Relay) resolveShared(callerNS, target string) (SharedPeer, string, bool) {
	if target == "" {
		return SharedPeer{}, "", false
	}
	var matches []SharedPeer
	for _, peer := range r.sharedPeers(callerNS) {
		if peer.Device == target || strings.EqualFold(peer.Label, target) {
			matches = append(matches, peer)
		}
	}
	switch len(matches) {
	case 1:
		return matches[0], "", true
	case 0:
		return SharedPeer{}, noSuchDeviceReason(callerNS, target), false
	default:
		owners := make([]string, 0, len(matches))
		for _, m := range matches {
			owners = append(owners, m.Target)
		}
		return SharedPeer{}, fmt.Sprintf("device %q is shared with you by more than one namespace (%s); address it as owner/device",
			target, strings.Join(owners, ", ")), false
	}
}

func noSuchDeviceReason(callerNS, target string) string {
	return fmt.Sprintf("no device %q in namespace %q; a device shared with you is addressed as owner/device — run `wanctl peers` to list both", target, callerNS)
}

func peersBody(ns string, devices []string, aliases map[string]string, shared []SharedPeer) map[string]any {
	out := map[string]any{"namespace": ns, "devices": devices, "aliases": aliases}
	if len(shared) > 0 {
		out["shared"] = shared
	}
	return out
}

func dialRefusal(reason string) string {
	if reason == "" {
		return "forbidden"
	}
	return reason
}
