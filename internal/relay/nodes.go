package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	"wanctl/internal/delegation"
	"wanctl/internal/protocol"
	"wanctl/internal/relay/httpkit"
	"wanctl/internal/relay/upstream"
	"wanctl/internal/relayhttp"
	"wanctl/internal/sessionauth"
)

const (
	satelliteNodeTTL           = 45 * time.Second
	satelliteHeartbeatInterval = 15 * time.Second
	satellitePresenceTTL       = 60 * time.Second
	satellitePruneAfter        = 5 * time.Minute
	satelliteRPCWait           = 2 * time.Second
)

type satelliteNode struct {
	id        string
	url       string
	region    string
	load      int
	updatedAt time.Time
	expiresAt time.Time
}

type satellitePresence struct {
	nodeID      string
	inst        string
	namespace   string
	deviceID    string
	displayName string
	fp          string
	transport   string
	delegation  bool
	scopedExec  bool
	display     string
	desktop     string
	updatedAt   time.Time
	expiresAt   time.Time
}

// SetNodeInfo configures this relay's node directory identity and public URL.
// Invalid non-empty publicURL values are ignored rather than stored or clearing
// an existing valid public URL.
func (r *Relay) SetNodeInfo(id, region, publicURL string) {
	id = strings.ToLower(strings.TrimSpace(id))
	trimmedPub := strings.TrimSpace(publicURL)
	var validPub string
	updatePub := trimmedPub == ""
	if trimmedPub != "" {
		if origin, err := relayhttp.NodeOrigin(trimmedPub); err == nil {
			validPub = origin
			updatePub = true
		}
	}
	r.nodesMu.Lock()
	r.nodeID = id
	r.nodeRegion = strings.TrimSpace(region)
	if updatePub {
		r.nodePublicURL = validPub
	}
	if r.nodeInst == "" {
		r.nodeInst = newID()
	}
	r.nodesMu.Unlock()
}

// SetUpstreamStore installs an upstream.Store for satellite token, ACL,
// registration, and cross-node target resolution proxies.
func (r *Relay) SetUpstreamStore(u *upstream.Store) {
	r.upstreamStore = u
	if u != nil {
		if r.acl == nil {
			r.acl = upstreamACLAdapter{u: u}
		}
		if r.aliases == nil {
			r.aliases = &upstreamAliasAdapter{r: r, u: u}
		}
	}
}

func extractUpstreamStore(ts TokenStore) *upstream.Store {
	switch v := ts.(type) {
	case *upstream.Store:
		return v
	case upstream.Chain:
		for _, item := range v {
			if s := extractUpstreamStore(item); s != nil {
				return s
			}
		}
	}
	return nil
}

type upstreamACLAdapter struct {
	u *upstream.Store
}

func (a upstreamACLAdapter) ACLGrant(callerNS, targetNS, device string) (Grant, bool) {
	manage, ok := a.u.ACLGrant(callerNS, targetNS, device)
	return Grant{Manage: manage}, ok
}

type upstreamAliasAdapter struct {
	r *Relay
	u *upstream.Store
}

func (a *upstreamAliasAdapter) SetDeviceAlias(string, string, string) (DeviceAlias, error) {
	return DeviceAlias{}, fmt.Errorf("device aliases are managed by the primary relay")
}

func (a *upstreamAliasAdapter) ResolveDeviceTarget(namespace, target string) (string, bool) {
	if a.u == nil {
		return "", false
	}
	dev, found, err := a.u.ResolveTarget(namespace, target)
	if err != nil || !found {
		return "", false
	}
	return dev, true
}

func (a *upstreamAliasAdapter) ResolveDeviceTargetStrict(namespace, target string) (string, error) {
	if a.u == nil {
		return "", ErrDeviceNotFound
	}
	dev, found, err := a.u.ResolveTarget(namespace, target)
	if err == nil && found {
		return dev, nil
	}
	if err == nil && !found {
		// Allow local static-token devices when upstream has no PG device row.
		labels := a.r.liveLabelsLocal(namespace)
		if _, ok := labels[target]; ok {
			return target, nil
		}
		for id, label := range labels {
			if label == target {
				return id, nil
			}
		}
		return "", ErrDeviceNotFound
	}
	return "", err
}

func (a *upstreamAliasAdapter) ListDeviceAliases(namespace string) (map[string]string, error) {
	return nil, nil
}

func (r *Relay) effectiveNodeID() string {
	r.nodesMu.Lock()
	id := r.nodeID
	r.nodesMu.Unlock()
	if id != "" {
		return id
	}
	return protocol.DefaultNodeID
}

func (r *Relay) effectiveNodeInst() string {
	r.nodesMu.Lock()
	inst := r.nodeInst
	if inst == "" {
		inst = newID()
		r.nodeInst = inst
	}
	r.nodesMu.Unlock()
	return inst
}

func (r *Relay) effectivePublicURL(req *http.Request) string {
	r.nodesMu.Lock()
	pub := r.nodePublicURL
	r.nodesMu.Unlock()
	if pub != "" {
		return pub
	}
	if envPub := httpkit.PublicOrigin(); envPub != "" {
		if origin, err := relayhttp.NodeOrigin(envPub); err == nil {
			return origin
		}
	}
	if req != nil && req.Host != "" && relayhttp.IsLoopbackHost(req.Host) {
		scheme := "http"
		if req.TLS != nil {
			scheme = "https"
		}
		return scheme + "://" + req.Host
	}
	return ""
}

func (r *Relay) registerNodeAdmin(mux *http.ServeMux) {
	mux.HandleFunc("/admin/nodes/register", r.adminNodesRegister)
	mux.HandleFunc("/admin/nodes/presence", r.adminNodesPresence)
	mux.HandleFunc("/admin/nodes/register-device", r.adminNodesRegisterDevice)
	mux.HandleFunc("/admin/nodes/resolve", r.adminNodesResolve)
	mux.HandleFunc("/admin/nodes/directory", r.adminNodesDirectory)
	mux.HandleFunc("/admin/nodes/peers", r.adminNodesPeers)
	mux.HandleFunc("/admin/nodes/token-disabled", r.adminNodesTokenDisabled)
	mux.HandleFunc("/admin/nodes/invalidate", r.adminNodesInvalidate)
	mux.HandleFunc("/admin/acl/check", r.adminACLCheck)
	mux.HandleFunc("/admin/devices/resolve-target", r.adminDevicesResolveTarget)
}

func (r *Relay) handleNodes(w http.ResponseWriter, req *http.Request) {
	if !requireMethod(w, req, http.MethodGet) {
		return
	}
	if _, _, ok := r.authAccess(w, req); !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if r.admin == nil && r.upstreamStore != nil {
		if dir, status, err := r.upstreamStore.FetchDirectory(); err == nil && status == http.StatusOK && len(dir.Nodes) > 0 {
			writeJSON(w, dir)
			return
		}
	}
	writeJSON(w, r.buildNodeDirectory(req))
}

func (r *Relay) adminNodesDirectory(w http.ResponseWriter, req *http.Request) {
	if !r.requireSecret(w, req) || !requireMethod(w, req, http.MethodGet) {
		return
	}
	writeJSON(w, r.buildNodeDirectory(req))
}

func (r *Relay) buildNodeDirectory(req *http.Request) protocol.NodeDirectory {
	now := r.now()
	primaryID := r.effectiveNodeID()
	primaryURL := r.effectivePublicURL(req)

	r.nodesMu.Lock()
	r.pruneExpiredSatellitePresenceLocked(now)
	region := r.nodeRegion
	var nodes []protocol.RelayNode
	if primaryURL != "" {
		nodes = append(nodes, protocol.RelayNode{
			ID:      primaryID,
			URL:     primaryURL,
			Region:  region,
			Primary: true,
			Healthy: true,
			Load:    r.localAgentCount(),
		})
	}
	for id, sat := range r.satellites {
		if now.Sub(sat.expiresAt) > satellitePruneAfter {
			delete(r.satellites, id)
			continue
		}
		nodes = append(nodes, protocol.RelayNode{
			ID:      sat.id,
			URL:     sat.url,
			Region:  sat.region,
			Primary: false,
			Healthy: !now.After(sat.expiresAt),
			Load:    sat.load,
		})
	}
	r.nodesMu.Unlock()

	sort.Slice(nodes, func(i, j int) bool {
		if nodes[i].Primary != nodes[j].Primary {
			return nodes[i].Primary
		}
		return nodes[i].ID < nodes[j].ID
	})
	return protocol.NodeDirectory{
		DefaultNode: primaryID,
		Nodes:       nodes,
	}
}

func (r *Relay) localAgentCount() int {
	seen := map[string]struct{}{}
	r.mu.Lock()
	for k := range r.agents {
		seen[k] = struct{}{}
	}
	r.mu.Unlock()
	now := r.now()
	r.hmu.Lock()
	for k, a := range r.hagents {
		if now.Sub(a.lastSeen) <= httpAgentTTL {
			seen[k] = struct{}{}
		}
	}
	r.hmu.Unlock()
	return len(seen)
}

func (r *Relay) adminNodesRegister(w http.ResponseWriter, req *http.Request) {
	if !r.requireSecret(w, req) || !requireMethod(w, req, http.MethodPost) {
		return
	}
	var body protocol.NodeRegisterRequest
	if !decodeJSON(w, req, &body) {
		return
	}
	id, ok := protocol.NormalizeNodeID(body.ID)
	if !ok {
		http.Error(w, "invalid node id", http.StatusBadRequest)
		return
	}
	if id == r.effectiveNodeID() {
		http.Error(w, "satellite id conflicts with primary node id", http.StatusConflict)
		return
	}
	origin, err := relayhttp.NodeOrigin(body.URL)
	if err != nil {
		http.Error(w, "invalid node url", http.StatusBadRequest)
		return
	}
	if primaryOrigin := r.effectivePublicURL(req); primaryOrigin != "" && !relayhttp.AllowsNodeScheme(origin, primaryOrigin) {
		http.Error(w, "satellite url must use https when primary is https", http.StatusBadRequest)
		return
	}
	now := r.now()
	r.nodesMu.Lock()
	if r.satellites == nil {
		r.satellites = map[string]*satelliteNode{}
	}
	r.satellites[id] = &satelliteNode{
		id:        id,
		url:       origin,
		region:    strings.TrimSpace(body.Region),
		load:      body.Load,
		updatedAt: now,
		expiresAt: now.Add(satelliteNodeTTL),
	}
	r.nodesMu.Unlock()
	w.WriteHeader(http.StatusOK)
}

func (r *Relay) adminNodesPresence(w http.ResponseWriter, req *http.Request) {
	if !r.requireSecret(w, req) || !requireMethod(w, req, http.MethodPost) {
		return
	}
	var ev protocol.NodePresenceEvent
	if !decodeJSON(w, req, &ev) {
		return
	}
	nodeID, ok := protocol.NormalizeNodeID(ev.NodeID)
	if !ok || strings.TrimSpace(ev.Namespace) == "" || strings.TrimSpace(ev.DeviceID) == "" {
		http.Error(w, "node_id, namespace, and device_id are required", http.StatusBadRequest)
		return
	}
	ev.NodeID = nodeID
	ev.Namespace = strings.TrimSpace(ev.Namespace)
	ev.DeviceID = strings.TrimSpace(ev.DeviceID)
	key := ev.Namespace + "/" + ev.DeviceID
	now := r.now()

	if !ev.Online {
		removed := false
		r.nodesMu.Lock()
		r.pruneExpiredSatellitePresenceLocked(now)
		if cur := r.satPresence[key]; cur != nil && cur.nodeID == ev.NodeID && (cur.inst == "" || ev.Inst == cur.inst) {
			delete(r.satPresence, key)
			removed = true
		}
		r.nodesMu.Unlock()
		if removed {
			r.pruneDeviceVersions(ev.Namespace, ev.DeviceID)
			if !r.deviceLive(ev.Namespace, ev.DeviceID) {
				r.emitDeviceEvent(ev.Namespace, ev.DeviceID, offlineEvent(ev.DeviceID))
			}
		}
		writeJSON(w, protocol.NodePresenceResponse{})
		return
	}

	if r.deviceLiveLocal(ev.Namespace, ev.DeviceID) && ev.Heartbeat {
		writeJSON(w, protocol.NodePresenceResponse{Replaced: true})
		return
	}

	r.nodesMu.Lock()
	r.pruneExpiredSatellitePresenceLocked(now)
	cur := r.satPresence[key]
	if ev.Heartbeat && cur != nil && !now.After(cur.expiresAt) {
		sameOwner := cur.nodeID == ev.NodeID && (cur.inst == "" || ev.Inst == cur.inst)
		if !sameOwner {
			r.nodesMu.Unlock()
			writeJSON(w, protocol.NodePresenceResponse{Replaced: true})
			return
		}
	}
	r.nodesMu.Unlock()

	wasLive := r.deviceLive(ev.Namespace, ev.DeviceID)
	r.nodesMu.Lock()
	if r.satPresence == nil {
		r.satPresence = map[string]*satellitePresence{}
	}
	r.satPresence[key] = &satellitePresence{
		nodeID:      ev.NodeID,
		inst:        ev.Inst,
		namespace:   ev.Namespace,
		deviceID:    ev.DeviceID,
		displayName: ev.DisplayName,
		fp:          ev.FP,
		transport:   ev.Transport,
		delegation:  ev.Delegation,
		scopedExec:  ev.ScopedExec,
		desktop:     desktopPlatform(ev.DesktopSynthetic),
		display:     displayPlatform(ev.DesktopDisplay),
		updatedAt:   now,
		expiresAt:   now.Add(satellitePresenceTTL),
	}
	r.nodesMu.Unlock()

	if ev.WanctlVersion != "" || ev.OpenCUVersion != "" {
		r.queueDeviceVersions(ev.Namespace, ev.DeviceID, ev.Inst, ev.WanctlVersion, ev.OpenCUVersion, true)()
	}
	if !wasLive {
		r.emitDeviceEvent(ev.Namespace, ev.DeviceID, onlineEvent(ev.DeviceID))
	}
	writeJSON(w, protocol.NodePresenceResponse{})
}

func (r *Relay) adminNodesRegisterDevice(w http.ResponseWriter, req *http.Request) {
	if !r.requireSecret(w, req) || !requireMethod(w, req, http.MethodPost) {
		return
	}
	var body protocol.NodeRegisterDeviceRequest
	if !decodeJSON(w, req, &body) {
		return
	}
	body.Namespace = strings.TrimSpace(body.Namespace)
	body.Device = strings.TrimSpace(body.Device)
	body.DeviceID = strings.TrimSpace(body.DeviceID)
	if body.Namespace == "" || body.Device == "" {
		http.Error(w, "namespace and device are required", http.StatusBadRequest)
		return
	}
	var (
		created bool
		err     error
	)
	if body.Legacy || body.DeviceID == "" {
		if err = r.allowLegacyRegistration(body.Namespace, body.Device); err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		if body.Name != "" && !validDeviceName(body.Name) {
			http.Error(w, "invalid device name", http.StatusConflict)
			return
		}
		created = r.recordDeviceRegistration(body.Namespace, body.Device, body.Fingerprint)
	} else {
		if body.Device != body.DeviceID {
			http.Error(w, "device ID mismatch", http.StatusBadRequest)
			return
		}
		created, err = r.registerDeviceID(body.Namespace, body.DeviceID, body.Name, body.Fingerprint)
		if err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
	}
	if body.HasVersions {
		r.queueDeviceVersions(body.Namespace, body.Device, "", body.WanctlVersion, body.OpenCUVersion, true)()
	}
	if created {
		r.emitAccountEvent(body.Namespace, enrollEvent(body.Device))
	}
	writeJSON(w, protocol.NodeRegisterDeviceResponse{Created: created})
}

func (r *Relay) adminACLCheck(w http.ResponseWriter, req *http.Request) {
	if !r.requireSecret(w, req) || !requireMethod(w, req, http.MethodPost) {
		return
	}
	var body protocol.NodeACLCheckRequest
	if !decodeJSON(w, req, &body) {
		return
	}
	if body.CallerNamespace == "" || body.TargetNamespace == "" || body.Device == "" {
		http.Error(w, "caller_namespace, target_namespace, and device are required", http.StatusBadRequest)
		return
	}
	if r.portalNS != "" && body.CallerNamespace == r.portalNS {
		writeJSON(w, protocol.NodeACLCheckResponse{Allowed: true, Manage: true})
		return
	}
	if body.CallerNamespace == body.TargetNamespace {
		writeJSON(w, protocol.NodeACLCheckResponse{Allowed: true, Manage: true})
		return
	}
	if r.acl == nil {
		writeJSON(w, protocol.NodeACLCheckResponse{Allowed: false, Manage: false})
		return
	}
	grant, ok := r.acl.ACLGrant(body.CallerNamespace, body.TargetNamespace, body.Device)
	writeJSON(w, protocol.NodeACLCheckResponse{Allowed: ok, Manage: grant.Manage})
}

func (r *Relay) adminDevicesResolveTarget(w http.ResponseWriter, req *http.Request) {
	if !r.requireSecret(w, req) || !requireMethod(w, req, http.MethodPost) {
		return
	}
	var body protocol.NodeResolveTargetRequest
	if !decodeJSON(w, req, &body) {
		return
	}
	if body.Namespace == "" || body.Target == "" {
		http.Error(w, "namespace and target are required", http.StatusBadRequest)
		return
	}
	if strict, yes := r.aliases.(interface {
		ResolveDeviceTargetStrict(string, string) (string, error)
	}); yes {
		dev, err := strict.ResolveDeviceTargetStrict(body.Namespace, body.Target)
		if err != nil {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		writeJSON(w, protocol.NodeResolveTargetResponse{Device: dev, Found: true})
		return
	}
	if r.aliases != nil {
		if dev, ok := r.aliases.ResolveDeviceTarget(body.Namespace, body.Target); ok {
			writeJSON(w, protocol.NodeResolveTargetResponse{Device: dev, Found: true})
			return
		}
	}
	http.Error(w, "device not found", http.StatusNotFound)
}

func (r *Relay) adminNodesResolve(w http.ResponseWriter, req *http.Request) {
	if !r.requireSecret(w, req) || !requireMethod(w, req, http.MethodPost) {
		return
	}
	var body protocol.NodeResolveRequest
	if !decodeJSON(w, req, &body) {
		return
	}
	access := delegation.Access{
		Namespace: body.CallerNamespace,
		Delegated: body.Delegated,
	}
	for _, t := range body.AllowedTargets {
		if owner, dev, ok := strings.Cut(t, "/"); ok && owner != "" && dev != "" {
			access.Devices = append(access.Devices, delegation.Device{Namespace: owner, ID: dev})
		}
	}
	resp, status, errMsg := r.resolveForAccess(access, body.Target, req)
	if status != http.StatusOK {
		http.Error(w, errMsg, status)
		return
	}
	writeJSON(w, resp)
}

func (r *Relay) adminNodesPeers(w http.ResponseWriter, req *http.Request) {
	if !r.requireSecret(w, req) || !requireMethod(w, req, http.MethodGet) {
		return
	}
	ns, ok := requireQueryParam(w, req, "namespace")
	if !ok {
		return
	}
	devices, aliases := r.livePeers(ns)
	shared := r.sharedPeers(ns)
	writeJSON(w, r.withDesktopHints(delegation.Access{Namespace: ns}, peersBody(ns, devices, aliases, shared), nil, nil))
}

func (r *Relay) adminNodesTokenDisabled(w http.ResponseWriter, req *http.Request) {
	if !r.requireSecret(w, req) || !requireMethod(w, req, http.MethodPost) {
		return
	}
	var body struct {
		Token string `json:"token"`
	}
	if !decodeJSON(w, req, &body) || body.Token == "" {
		http.Error(w, "token required", http.StatusBadRequest)
		return
	}
	disabled := false
	if store, ok := r.ts.(interface{ TokenAccountDisabled(string) bool }); ok {
		disabled = store.TokenAccountDisabled(body.Token)
	}
	writeJSON(w, map[string]bool{"disabled": disabled})
}

func (r *Relay) recordInvalidateEvent(eventID string) bool {
	if eventID == "" {
		return true
	}
	now := r.now()
	r.nodesMu.Lock()
	defer r.nodesMu.Unlock()
	if r.seenInvalidate == nil {
		r.seenInvalidate = map[string]time.Time{}
	}
	for id, exp := range r.seenInvalidate {
		if now.After(exp) {
			delete(r.seenInvalidate, id)
		}
	}
	if _, dup := r.seenInvalidate[eventID]; dup {
		return false
	}
	r.seenInvalidate[eventID] = now.Add(5 * time.Minute)
	return true
}

func (r *Relay) adminNodesInvalidate(w http.ResponseWriter, req *http.Request) {
	if !r.requireSecret(w, req) || !requireMethod(w, req, http.MethodPost) {
		return
	}
	var body protocol.NodeInvalidateRequest
	if !decodeJSON(w, req, &body) {
		return
	}
	if !r.recordInvalidateEvent(body.EventID) {
		w.WriteHeader(http.StatusOK)
		return
	}
	if r.upstreamStore != nil {
		r.upstreamStore.Invalidate(body.Namespace, body.TokenHash)
	}
	if body.Namespace != "" && (body.Reason == "share_revoked" || body.Reason == "acl_changed" || body.Reason == "device_removed") {
		r.closeRevokedShares(body.Namespace)
	}
	switch {
	case body.Namespace != "" && body.Device != "" && body.Reason == "device_removed":
		r.clearLANTicketsForDevice(body.Namespace, body.Device)
		msg := sessionauth.Open{
			Op:              "lan_revoke",
			CallerNamespace: body.Namespace,
			OwnerNamespace:  body.Namespace,
			Device:          body.Device,
			Capabilities:    sessionauth.FullCapabilities,
			LANRequestID:    "*",
			LANReason:       body.Reason,
		}
		key := body.Namespace + "/" + body.Device
		r.mu.Lock()
		wsAgent := r.agents[key]
		if wsAgent != nil {
			delete(r.agents, key)
		}
		r.mu.Unlock()
		if wsAgent != nil {
			go func(c *agentConn) {
				_ = c.send(msg)
				if c.kick != nil {
					c.kick()
				}
			}(wsAgent)
		}
		r.evictHTTPAgentWithLANRevoke(body.Namespace, body.Device, body.Reason)
		r.pruneDeviceVersions(body.Namespace, body.Device)
		var held []*accessLease
		r.leaseMu.Lock()
		for _, l := range r.leases {
			if l.target == key {
				held = append(held, l)
			}
		}
		r.leaseMu.Unlock()
		for _, l := range held {
			l.close()
		}
	case body.Reason == "share_revoked" || body.Reason == "acl_changed":
		// Share/ACL updates never affect owner-only LAN-direct sessions.
	case body.Namespace != "" && body.Device != "":
		r.revokeLANTicketsForDevice(body.Namespace, body.Device, body.Reason)
	case body.Namespace != "":
		r.revokeLANTicketsForNamespace(body.Namespace, body.Reason)
	}
	if body.Namespace != "" && body.Reason == "account_disabled" {
		// Re-check live upstream status after clearing cache so a delayed retry
		// arriving after account re-enable does not disconnect recovered sessions.
		if !r.accountsEnabled(body.Namespace) {
			r.disconnectNamespace(body.Namespace)
		}
	}
	if body.TokenHash != "" {
		r.closeLeasesByTokenHash(body.TokenHash)
	} else if body.Namespace != "" && body.Reason == "token_revoked" {
		r.closeRevokedTokenLeases(body.Namespace)
	}
	w.WriteHeader(http.StatusOK)
}

// evictHTTPAgentWithLANRevoke removes an HTTP agent registration while ensuring
// lan_revoke is delivered whether a poll is parked (even with a full queue),
// no poll is parked yet, or the agent reconnects concurrently.
func (r *Relay) evictHTTPAgentWithLANRevoke(ns, device, reason string) {
	key := ns + "/" + device
	r.hmu.Lock()
	if r.pendingDeviceLANRevoke == nil {
		r.pendingDeviceLANRevoke = map[pendingLANRevokeKey]string{}
	}
	if ha := r.hagents[key]; ha != nil {
		r.pendingDeviceLANRevoke[pendingLANRevokeKey{key: key, inst: ha.inst}] = reason
		ha.pendingLANRevoke = true
		ha.pendingLANReason = reason
		delete(r.hagents, key)
		close(ha.changed)
		ha.changed = make(chan struct{})
	} else {
		r.pendingDeviceLANRevoke[pendingLANRevokeKey{key: key}] = reason
	}
	r.hmu.Unlock()
}

func (r *Relay) resolveForAccess(access delegation.Access, target string, req *http.Request) (protocol.NodeResolveResponse, int, string) {
	key, auth, reason, ok := r.dialAccessAllowed(access, target)
	if !ok {
		if reason == "" {
			reason = "device unavailable or ambiguous; use its device ID"
		}
		return protocol.NodeResolveResponse{}, http.StatusConflict, reason
	}
	out := protocol.NodeResolveResponse{Target: key}
	if r.admin != nil {
		rows, err := r.admin.ListDevices(auth.OwnerNamespace)
		if err != nil {
			return protocol.NodeResolveResponse{}, http.StatusServiceUnavailable, "device lookup failed"
		}
		for _, row := range rows {
			if row["name"] != auth.Device || row["owner"] != auth.OwnerNamespace {
				continue
			}
			if legacy, _ := row["legacy_name"].(string); legacy != "" {
				out.LegacyTarget = auth.OwnerNamespace + "/" + legacy
			}
			break
		}
	}
	if nodeID, nodeURL, live := r.routeForDevice(auth.OwnerNamespace, auth.Device, req); live {
		out.NodeID = nodeID
		out.NodeURL = nodeURL
	}
	return out, http.StatusOK, ""
}

func (r *Relay) routeForDevice(ns, device string, req *http.Request) (nodeID, nodeURL string, live bool) {
	if r.deviceLiveLocal(ns, device) {
		return r.effectiveNodeID(), r.effectivePublicURL(req), true
	}
	return r.satelliteRoute(ns, device)
}

func (r *Relay) satelliteRoute(ns, device string) (nodeID, nodeURL string, live bool) {
	now := r.now()
	key := ns + "/" + device
	r.nodesMu.Lock()
	defer r.nodesMu.Unlock()
	p := r.satPresence[key]
	if p == nil || now.After(p.expiresAt) {
		return "", "", false
	}
	sat := r.satellites[p.nodeID]
	if sat == nil {
		return p.nodeID, "", true
	}
	if now.After(sat.expiresAt) {
		return "", "", false
	}
	return sat.id, sat.url, true
}

func (r *Relay) satelliteDeviceLive(ns, device string) bool {
	now := r.now()
	key := ns + "/" + device
	r.nodesMu.Lock()
	defer r.nodesMu.Unlock()
	p := r.satPresence[key]
	if p == nil || now.After(p.expiresAt) {
		return false
	}
	if sat, hasSat := r.satellites[p.nodeID]; hasSat && now.After(sat.expiresAt) {
		return false
	}
	return true
}

func (r *Relay) satelliteAgentInstanceLive(ns, device, inst string) bool {
	if inst == "" {
		return false
	}
	now := r.now()
	key := ns + "/" + device
	r.nodesMu.Lock()
	defer r.nodesMu.Unlock()
	p := r.satPresence[key]
	if p == nil || now.After(p.expiresAt) || p.inst != inst {
		return false
	}
	if sat, hasSat := r.satellites[p.nodeID]; hasSat && now.After(sat.expiresAt) {
		return false
	}
	return true
}

func (r *Relay) pruneExpiredSatellitePresenceLocked(now time.Time) {
	for key, p := range r.satPresence {
		if now.After(p.expiresAt) {
			delete(r.satPresence, key)
		}
	}
}

func (r *Relay) clearSatellitePresence(ns, device string) {
	key := ns + "/" + device
	r.nodesMu.Lock()
	delete(r.satPresence, key)
	r.nodesMu.Unlock()
}

func (r *Relay) clearNamespaceSatellitePresence(ns string) {
	now := r.now()
	r.nodesMu.Lock()
	r.pruneExpiredSatellitePresenceLocked(now)
	for key, p := range r.satPresence {
		if p.namespace == ns {
			delete(r.satPresence, key)
		}
	}
	r.nodesMu.Unlock()
}

func (r *Relay) satelliteLiveDevices(ns string) []string {
	now := r.now()
	r.nodesMu.Lock()
	defer r.nodesMu.Unlock()
	r.pruneExpiredSatellitePresenceLocked(now)
	var out []string
	for _, p := range r.satPresence {
		if p.namespace != ns || now.After(p.expiresAt) {
			continue
		}
		if sat, hasSat := r.satellites[p.nodeID]; hasSat && now.After(sat.expiresAt) {
			continue
		}
		out = append(out, p.deviceID)
	}
	return out
}

func (r *Relay) satelliteLiveLabels(ns string) map[string]string {
	now := r.now()
	r.nodesMu.Lock()
	defer r.nodesMu.Unlock()
	r.pruneExpiredSatellitePresenceLocked(now)
	labels := map[string]string{}
	for _, p := range r.satPresence {
		if p.namespace != ns || now.After(p.expiresAt) {
			continue
		}
		if sat, hasSat := r.satellites[p.nodeID]; hasSat && now.After(sat.expiresAt) {
			continue
		}
		name := p.displayName
		if name == "" {
			name = p.deviceID
		}
		labels[p.deviceID] = name
	}
	return labels
}

func (r *Relay) deviceLiveLocal(ns, device string) bool {
	key := ns + "/" + device
	r.hmu.Lock()
	if a := r.hagents[key]; a != nil && r.now().Sub(a.lastSeen) <= httpAgentTTL {
		r.hmu.Unlock()
		return true
	}
	r.hmu.Unlock()
	return r.wsDeviceLive(key)
}

func (r *Relay) liveLabelsLocal(ns string) map[string]string {
	labels := map[string]string{}
	add := func(device, name string) {
		if name == "" {
			name = device
		}
		labels[device] = name
	}
	r.mu.Lock()
	for _, a := range r.agents {
		if a.ns == ns {
			add(a.device, a.name)
		}
	}
	r.mu.Unlock()
	now := r.now()
	r.hmu.Lock()
	for _, a := range r.hagents {
		if a.ns == ns && now.Sub(a.lastSeen) <= httpAgentTTL {
			add(a.device, a.name)
		}
	}
	r.hmu.Unlock()
	return labels
}

// StartSatellite registers this relay as a satellite node with its upstream
// primary hub and starts the periodic registration/presence heartbeat loop.
func (r *Relay) StartSatellite() {
	r.satStartOnce.Do(func() {
		r.nodesMu.Lock()
		if r.satStop == nil {
			r.satStop = make(chan struct{})
		}
		stopCh := r.satStop
		nodeID := r.nodeID
		pubURL := r.nodePublicURL
		r.nodesMu.Unlock()
		if nodeID == "" || pubURL == "" {
			return
		}
		upURL, _ := r.upstreamTarget()
		if upURL == "" {
			return
		}
		_ = r.registerWithUpstream()
		r.syncAllPresenceToUpstream()
		go func() {
			t := time.NewTicker(satelliteHeartbeatInterval)
			defer t.Stop()
			for {
				select {
				case <-stopCh:
					return
				case <-t.C:
					_ = r.registerWithUpstream()
					r.syncAllPresenceToUpstream()
				}
			}
		}()
	})
}

// StopSatellite stops the satellite registration and heartbeat goroutine.
func (r *Relay) StopSatellite() {
	r.satStopOnce.Do(func() {
		r.nodesMu.Lock()
		ch := r.satStop
		r.nodesMu.Unlock()
		if ch != nil {
			close(ch)
		}
	})
}

func (r *Relay) postUpstreamAdminJSON(path string, body any, out any) error {
	upURL, secret := r.upstreamTarget()
	if upURL == "" || secret == "" {
		return nil
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), satelliteRPCWait)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, upURL+path, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Admin-Secret", secret)
	resp, err := r.upstreamHTTPClient().Do(req)
	if err != nil {
		return err
	}
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<10))
	resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("upstream %s returned HTTP %d", path, resp.StatusCode)
	}
	if out != nil && len(bytes.TrimSpace(respBody)) > 0 {
		_ = json.Unmarshal(respBody, out)
	}
	return nil
}

func (r *Relay) postUpstreamAdmin(path string, body any) error {
	return r.postUpstreamAdminJSON(path, body, nil)
}

func (r *Relay) registerWithUpstream() error {
	r.nodesMu.Lock()
	id := r.nodeID
	pub := r.nodePublicURL
	region := r.nodeRegion
	r.nodesMu.Unlock()
	if id == "" || pub == "" {
		return nil
	}
	return r.postUpstreamAdmin("/admin/nodes/register", protocol.NodeRegisterRequest{
		ID:     id,
		URL:    pub,
		Region: region,
		Load:   r.localAgentCount(),
	})
}

func (r *Relay) reportSatellitePresence(ev protocol.NodePresenceEvent) {
	upURL, _ := r.upstreamTarget()
	if upURL == "" {
		return
	}
	r.nodesMu.Lock()
	id := r.nodeID
	r.nodesMu.Unlock()
	if id == "" {
		return
	}
	ev.NodeID = id
	if ev.Inst == "" {
		ev.Inst = r.effectiveNodeInst()
	}
	_ = r.postUpstreamAdmin("/admin/nodes/presence", ev)
}

func (r *Relay) syncAllPresenceToUpstream() {
	upURL, _ := r.upstreamTarget()
	if upURL == "" {
		return
	}
	r.nodesMu.Lock()
	id := r.nodeID
	r.nodesMu.Unlock()
	if id == "" {
		return
	}
	nodeInst := r.effectiveNodeInst()
	var events []protocol.NodePresenceEvent
	r.mu.Lock()
	for _, a := range r.agents {
		inst := a.inst
		if inst == "" {
			inst = nodeInst
		}
		events = append(events, protocol.NodePresenceEvent{
			NodeID:           id,
			Inst:             inst,
			Namespace:        a.ns,
			DeviceID:         a.device,
			DisplayName:      a.name,
			Online:           true,
			Heartbeat:        true,
			Transport:        "ws",
			Delegation:       a.delegation,
			ScopedExec:       a.scopedExec,
			DesktopSynthetic: a.desktop,
			DesktopDisplay:   a.display,
		})
	}
	r.mu.Unlock()
	now := r.now()
	r.hmu.Lock()
	for _, a := range r.hagents {
		if now.Sub(a.lastSeen) <= httpAgentTTL {
			inst := a.inst
			if inst == "" {
				inst = nodeInst
			}
			events = append(events, protocol.NodePresenceEvent{
				NodeID:           id,
				Inst:             inst,
				Namespace:        a.ns,
				DeviceID:         a.device,
				DisplayName:      a.name,
				Online:           true,
				Heartbeat:        true,
				Transport:        "http",
				Delegation:       a.delegation,
				ScopedExec:       a.scopedExec,
				DesktopSynthetic: a.desktop,
				DesktopDisplay:   a.display,
			})
		}
	}
	r.hmu.Unlock()
	for _, ev := range events {
		var resp protocol.NodePresenceResponse
		if err := r.postUpstreamAdminJSON("/admin/nodes/presence", ev, &resp); err == nil && resp.Replaced {
			r.evictReplacedHTTPPresence(ev.Namespace, ev.DeviceID, ev.Inst, nodeInst)
		}
	}
}

func (r *Relay) evictReplacedHTTPPresence(ns, device, evInst, nodeInst string) {
	key := ns + "/" + device
	r.hmu.Lock()
	if a := r.hagents[key]; a != nil {
		if a.inst == evInst || (a.inst == "" && evInst == nodeInst) {
			delete(r.hagents, key)
			close(a.changed)
			a.changed = make(chan struct{})
		}
	}
	r.hmu.Unlock()
}

func (r *Relay) notifySatellitesInvalidate(ns, tokenHash, reason string) {
	r.notifySatellitesInvalidateReq(protocol.NodeInvalidateRequest{
		Namespace: ns,
		TokenHash: tokenHash,
		Reason:    reason,
	})
}

func (r *Relay) notifySatellitesInvalidateDevice(ns, device, reason string) {
	r.notifySatellitesInvalidateReq(protocol.NodeInvalidateRequest{
		Namespace: ns,
		Device:    device,
		Reason:    reason,
	})
}

func (r *Relay) notifySatellitesInvalidateReq(reqBody protocol.NodeInvalidateRequest) {
	if r.adminSecret == "" {
		return
	}
	now := r.now()
	r.nodesMu.Lock()
	var urls []string
	for _, sat := range r.satellites {
		if !now.After(sat.expiresAt) && sat.url != "" {
			urls = append(urls, sat.url)
		}
	}
	r.nodesMu.Unlock()
	if len(urls) == 0 {
		return
	}
	if reqBody.EventID == "" {
		reqBody.EventID = newID()
	}
	payload, err := json.Marshal(reqBody)
	if err != nil {
		return
	}
	secret := r.adminSecret
	hc := r.upstreamHTTPClient()
	backoffs := []time.Duration{0, 250 * time.Millisecond, 1 * time.Second}
	for _, base := range urls {
		go func(targetBase string) {
			var lastErr error
			var lastStatus int
			for _, wait := range backoffs {
				if wait > 0 {
					time.Sleep(wait)
				}
				ctx, cancel := context.WithTimeout(context.Background(), satelliteRPCWait)
				req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetBase+"/admin/nodes/invalidate", bytes.NewReader(payload))
				if err != nil {
					cancel()
					lastErr = err
					continue
				}
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("X-Admin-Secret", secret)
				resp, err := hc.Do(req)
				cancel()
				if err != nil {
					lastErr = err
					lastStatus = 0
					continue
				}
				_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
				resp.Body.Close()
				if resp.StatusCode >= 200 && resp.StatusCode < 300 {
					return
				}
				lastStatus = resp.StatusCode
				lastErr = nil
			}
			log.Printf("relay: satellite invalidate %s reason=%s failed after retries (status=%d err=%v)", targetBase, reqBody.Reason, lastStatus, lastErr)
		}(base)
	}
}

func (r *Relay) resolveUpstreamShared(callerNS, target string) (SharedPeer, string, bool) {
	if r.upstreamStore == nil || target == "" {
		return SharedPeer{}, "", false
	}
	raw, status, err := r.upstreamStore.FetchPeers(callerNS)
	if err != nil || status != http.StatusOK {
		return SharedPeer{}, "", false
	}
	var body struct {
		Shared []SharedPeer `json:"shared"`
	}
	if json.Unmarshal(raw, &body) != nil {
		return SharedPeer{}, "", false
	}
	var matches []SharedPeer
	for _, peer := range body.Shared {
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

func (r *Relay) accessPeersWithUpstream(a delegation.Access) map[string]any {
	if r.admin == nil && r.upstreamStore != nil {
		if raw, status, err := r.upstreamStore.FetchPeers(a.Namespace); err == nil && status == http.StatusOK {
			var body struct {
				Namespace string            `json:"namespace"`
				Devices   []string          `json:"devices"`
				Aliases   map[string]string `json:"aliases"`
				Shared    []SharedPeer      `json:"shared"`
				Desktop   map[string]string `json:"desktop_synthetic"`
				Display   map[string]string `json:"desktop_display"`
			}
			if json.Unmarshal(raw, &body) == nil && body.Namespace != "" {
				devices := body.Devices
				aliases := body.Aliases
				if aliases == nil {
					aliases = map[string]string{}
				}
				shared := body.Shared
				// Merge any locally connected devices not yet reflected in upstream snapshot.
				localDevs, localAliases := r.livePeers(a.Namespace)
				seen := make(map[string]bool, len(devices))
				for _, d := range devices {
					seen[d] = true
				}
				for _, d := range localDevs {
					if !seen[d] {
						devices = append(devices, d)
						seen[d] = true
					}
				}
				for k, v := range localAliases {
					if _, exists := aliases[k]; !exists {
						aliases[k] = v
					}
				}
				sort.Strings(devices)
				if a.Delegated {
					filtered := make([]string, 0, len(devices))
					for _, d := range devices {
						if a.Allows(a.Namespace + "/" + d) {
							filtered = append(filtered, d)
						}
					}
					devices = filtered
					for d := range aliases {
						if !a.Allows(a.Namespace + "/" + d) {
							delete(aliases, d)
						}
					}
					filteredShared := make([]SharedPeer, 0, len(shared))
					for _, s := range shared {
						if a.Allows(s.Target) {
							filteredShared = append(filteredShared, s)
						}
					}
					shared = filteredShared
				}
				return r.withDesktopHints(a, peersBody(body.Namespace, devices, aliases, shared), body.Desktop, body.Display)
			}
		}
	}
	return r.accessPeers(a)
}

func (r *Relay) handleSatelliteResolve(w http.ResponseWriter, req *http.Request, access delegation.Access, target string) bool {
	if r.admin != nil || r.upstreamStore == nil {
		return false
	}
	var allowed []string
	if access.Delegated {
		for _, d := range access.Devices {
			allowed = append(allowed, d.Namespace+"/"+d.ID)
		}
	}
	out, status, errMsg, err := r.upstreamStore.ResolveNode(protocol.NodeResolveRequest{
		CallerNamespace: access.Namespace,
		Delegated:       access.Delegated,
		AllowedTargets:  allowed,
		Target:          target,
	})
	if err != nil || status == http.StatusNotFound {
		return false
	}
	if status != http.StatusOK {
		if errMsg == "" {
			errMsg = "device unavailable or ambiguous; use its device ID"
		}
		http.Error(w, errMsg, status)
		return true
	}
	// If target is locally live on this satellite, prefer this satellite's own
	// route even if upstream still had an older node_url.
	if owner, dev, ok := strings.Cut(out.Target, "/"); ok && r.deviceLiveLocal(owner, dev) {
		out.NodeID = r.effectiveNodeID()
		if pub := r.effectivePublicURL(req); pub != "" {
			out.NodeURL = pub
		}
	}
	// Also verify delegated scope locally as defense-in-depth.
	if access.Delegated && !slices.Contains(allowed, out.Target) && !access.Allows(out.Target) {
		http.Error(w, "device unavailable or ambiguous; use its device ID", http.StatusConflict)
		return true
	}
	writeJSON(w, out)
	return true
}
