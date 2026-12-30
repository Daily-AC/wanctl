// Package client is the controller. It dials the relay's /dial endpoint for a
// target device, completes the client-side mutual-TLS handshake (explicit pinning),
// and runs exec/file requests. Designed to be driven from a terminal or an
// agent's shell tool: streams output, propagates the remote exit code.
package client

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"wanctl/internal/admission"
	"wanctl/internal/config"
	"wanctl/internal/eventlog"
	"wanctl/internal/httpconn"
	"wanctl/internal/metrics"
	"wanctl/internal/protocol"
	"wanctl/internal/relayhttp"
	"wanctl/internal/relayprobe"
	"wanctl/internal/transport"
	"wanctl/internal/wsconn"
)

// ErrNoToken is returned by New when no token can be found in env or stored
// credentials. Callers (MCP server etc.) detect this via errors.Is to redirect
// the user to a login flow rather than printing a raw error.
var ErrNoToken = errors.New("no token: run wanctl_login (MCP) or `wanctl login` (CLI), or set WANCTL_TOKEN")

// TrustRequiredError requires the caller to confirm an unknown device identity
// out of band before any application data is sent.
type TrustRequiredError struct {
	Target      string
	Fingerprint string
}

func (e *TrustRequiredError) Error() string {
	return fmt.Sprintf("DEVICE IDENTITY CONFIRMATION REQUIRED for %q\n  fingerprint: %s\nVerify it with the device owner, then run:\n  wanctl trust server --target %q --fingerprint %q",
		e.Target, e.Fingerprint, e.Target, e.Fingerprint)
}

// RejectError is returned when a device rejects a controller's connection,
// typically because the controller fingerprint hasn't been paired yet. Callers
// (CLI / MCP / portal) inspect PairingURL to surface a one-click trust link.
type RejectError struct {
	Reason     string // device-supplied reason
	PairingURL string // empty unless this rejection is fixable by trusting
}

// Error renders the same text the CLI prints to stderr. Both fields surface so
// a human (or AI) sees both why and where to fix it.
func (e *RejectError) Error() string {
	if e.PairingURL != "" {
		return fmt.Sprintf(
			"device 未信任此控制端。请把下面这条链接发给设备主人，让 ta 在浏览器里点一次「信任」，然后重试本命令：\n\n  %s\n\n(链接 5 分钟内有效；reason: %s)",
			e.PairingURL, e.Reason,
		)
	}
	return fmt.Sprintf("device rejected this controller: %s", e.Reason)
}

// Client is the controller node.
type Client struct {
	id                 *transport.Identity
	known              *transport.Store
	relayURL           string
	token              string
	transport          string       // "ws" (default) or "http"
	label              string       // self-description sent at pairing (WANCTL_LABEL)
	name               string       // sent as the controller's name; the hostname when empty
	httpc              *http.Client // relay HTTP client
	workspaceLink      *WorkspaceLink
	pool               *SessionPool
	singleAttempt      bool
	storedToken        bool
	version            string
	recordLocalMetrics bool
	metricsStore       *eventlog.MetricsStore

	nodeMu           sync.Mutex
	nodeRouting      bool
	relayNodePin     string
	prober           *relayprobe.Prober
	selectedNodeID   string
	selectedRelayURL string
	lastNetSig       string

	lanDirect    bool
	lanDialFn    func(context.Context, string) (net.Conn, error)
	lanSubnetsFn func() []netip.Prefix
}

// SetLabel overrides the controller's self-description (who/why), shown to the
// device owner at pairing time and in audit.
func (c *Client) SetLabel(l string) { c.label = l }

// SetName replaces the hostname a device records as this controller's name, for
// a controller whose hostname means nothing to the owner (the portal's is a
// container ID).
func (c *Client) SetName(n string) { c.name = n }

// New loads identity + config from env (WANCTL_RELAY, WANCTL_TOKEN), falling
// back to the persisted relay setting.
func New() (*Client, error) {
	id, err := transport.LoadOrCreateIdentity()
	if err != nil {
		return nil, err
	}
	known, err := transport.OpenStore("known_servers.json")
	if err != nil {
		return nil, err
	}
	token := config.EnvOr("WANCTL_TOKEN", config.StoredToken())
	if token == "" {
		return nil, ErrNoToken
	}
	relayURL := os.Getenv("WANCTL_RELAY")
	tr := os.Getenv("WANCTL_TRANSPORT")
	if relayURL == "" {
		relayURL, err = config.Relay()
		if err != nil {
			return nil, err
		}
	}
	if tr == "" {
		tr = config.Transport()
	}
	c := NewWith(id, known, relayURL, token, tr)
	c.storedToken = os.Getenv("WANCTL_TOKEN") == ""
	c.label = config.EnvOr("WANCTL_LABEL", config.StoredLabel())
	c.recordLocalMetrics = true
	c.lanDirect = config.LANDirectEnabled()
	c.EnableNodeRouting(config.RelayNode())
	return c, nil
}

// RelayURL exposes the relay this client resolved to (for status output).
func (c *Client) RelayURL() string { return c.relayURL }

// NewWith builds a client from explicit config (used by the portal, which has
// its own identity/token and does not read controller env vars).
func NewWith(id *transport.Identity, known *transport.Store, relayURL, token, tr string) *Client {
	if tr == "" {
		tr = "ws"
	}
	return &Client{id: id, known: known, relayURL: strings.TrimRight(relayURL, "/"), token: token, transport: tr, httpc: &http.Client{Transport: relayhttp.Shared()}}
}

// Identity exposes this controller's fingerprint.
func (c *Client) Identity() *transport.Identity { return c.id }

// Peers lists online devices the token can see.
func (c *Client) Peers(ctx context.Context) ([]string, error) {
	info, err := c.peerInfo(ctx)
	if err != nil {
		return nil, err
	}
	return info.Devices, nil
}

// PeersWithAliases lists canonical device IDs and their display labels. Legacy
// devices retain their name as the route until upgraded.
func (c *Client) PeersWithAliases(ctx context.Context) ([]string, map[string]string, error) {
	info, err := c.peerInfo(ctx)
	if err != nil {
		return nil, nil, err
	}
	if info.Aliases == nil {
		info.Aliases = map[string]string{}
	}
	return info.Devices, info.Aliases, nil
}

// Peers is everything the relay will say about the devices one token can
// reach. Namespace is part of it because a bare device ID is only half a
// target: pins, shares and logs are all keyed by the canonical
// "namespace/device", and the caller cannot build that on its own.
type Peers struct {
	Namespace string
	Devices   []string
	Aliases   map[string]string
	Shared    []SharedDevice
}

// PeersAndShared is PeersWithAliases plus the namespace and the devices other
// namespaces have shared with this token. Older relays omit the shared list
// entirely.
func (c *Client) PeersAndShared(ctx context.Context) (Peers, error) {
	info, err := c.peerInfo(ctx)
	if err != nil {
		return Peers{}, err
	}
	if info.Aliases == nil {
		info.Aliases = map[string]string{}
	}
	return Peers{Namespace: info.Namespace, Devices: info.Devices, Aliases: info.Aliases, Shared: info.Shared}, nil
}

// PeerAliases lists IDs and unambiguous display labels for target completion,
// both short and namespace-qualified.
func (c *Client) PeerAliases(ctx context.Context) ([]string, error) {
	info, err := c.peerInfo(ctx)
	if err != nil {
		return nil, err
	}
	counts := map[string]int{}
	for _, label := range info.Aliases {
		counts[strings.ToLower(label)]++
	}
	aliases := make([]string, 0, len(info.Devices)*4)
	for _, device := range info.Devices {
		aliases = append(aliases, device, info.Namespace+"/"+device)
		if alias := info.Aliases[device]; alias != "" && counts[strings.ToLower(alias)] == 1 {
			aliases = append(aliases, alias, info.Namespace+"/"+alias)
		}
	}
	for _, shared := range info.Shared {
		aliases = append(aliases, shared.Target)
		if shared.Label != "" && !strings.ContainsAny(shared.Label, " /") {
			aliases = append(aliases, shared.Owner+"/"+shared.Label)
		}
	}
	return aliases, nil
}

// SharedDevice is a device another namespace granted this token access to. Its
// Target is namespace-qualified and can be passed to --target verbatim.
type SharedDevice struct {
	Owner  string `json:"owner"`
	Device string `json:"device"`
	Label  string `json:"label"`
	Target string `json:"target"`
	Online bool   `json:"online"`
}

type peerInfo struct {
	Namespace string            `json:"namespace"`
	Devices   []string          `json:"devices"`
	Aliases   map[string]string `json:"aliases"`
	Shared    []SharedDevice    `json:"shared"`
	Desktop   map[string]string `json:"desktop_synthetic"`
	Display   map[string]string `json:"desktop_display"`
}

func (c *Client) relayGet(ctx context.Context, path string) (*http.Response, error) {
	relayURL, err := c.activeRelayURL(ctx)
	if err != nil {
		return nil, err
	}
	return c.relayGetAt(ctx, relayURL, path)
}

func (c *Client) relayGetAt(ctx context.Context, relayURL, path string) (*http.Response, error) {
	base, err := config.RelayHTTPOrigin(relayURL)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, "GET", base+path, nil)
	if err != nil {
		return nil, err
	}
	admission.SetBearer(req, c.token)
	return c.httpc.Do(req)
}

func dialRelayError(resp *http.Response, target string) error {
	if detail := relayExplanation(resp); detail != "" {
		return fmt.Errorf("dial relay (%d): %s", resp.StatusCode, detail)
	}
	return fmt.Errorf("dial relay (%d): is %q online?", resp.StatusCode, target)
}

func splitOwnerDevice(s string) (owner, device string, ok bool) {
	owner, device, ok = strings.Cut(s, "/")
	return owner, device, ok && owner != "" && device != "" && !strings.Contains(device, "/")
}

func (c *Client) peerInfo(ctx context.Context) (peerInfo, error) {
	if c.pool != nil {
		if cached, ok := c.pool.getPeerInfo(c.peerKey()); ok {
			return cached, nil
		}
	}
	path := "/peers"
	if c.transport == "http" {
		path = "/h/peers"
	}
	resp, err := c.relayGet(ctx, path)
	if err != nil {
		return peerInfo{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		if c.pool != nil && (resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden) {
			c.pool.invalidateScope(c.peerKey())
		}
		return peerInfo{}, fmt.Errorf("peers: relay returned %d", resp.StatusCode)
	}
	var out peerInfo
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return peerInfo{}, err
	}
	if out.Namespace == "" {
		return peerInfo{}, fmt.Errorf("peers: relay omitted token namespace")
	}
	// Never cache empty peer lists so callers polling for a device to come online observe it immediately.
	if c.pool != nil && (len(out.Devices) > 0 || len(out.Shared) > 0) {
		c.pool.putPeerInfo(c.peerKey(), out)
	}
	return out, nil
}

// pinName is the canonical owner namespace plus device ID.
func pinName(target string) string { return strings.TrimSpace(target) }

func (c *Client) resolveLegacy(ctx context.Context, target string) (string, error) {
	target = strings.TrimSpace(target)
	if strings.Contains(target, "/") {
		if _, _, ok := splitOwnerDevice(target); !ok {
			return "", fmt.Errorf("invalid target %q: expected owner/device", target)
		}
		return target, nil
	}
	info, err := c.peerInfo(ctx)
	if err != nil {
		return "", err
	}
	if target != "" {
		return info.Namespace + "/" + canonicalDevice(info, target), nil
	}
	if len(info.Devices) == 1 {
		return info.Namespace + "/" + info.Devices[0], nil
	}
	if len(info.Devices) == 0 {
		return "", fmt.Errorf("no devices online for this token")
	}
	return "", fmt.Errorf("multiple devices online; pass --target: %s", strings.Join(info.Devices, ", "))
}

func (c *Client) migrateLegacyPin(canonical, legacyTarget string) error {
	if legacyTarget == "" || c.known == nil {
		return nil
	}
	owner, _, ok := splitOwnerDevice(canonical)
	if !ok {
		return fmt.Errorf("relay returned invalid device target")
	}
	legacyOwner, _, ok := splitOwnerDevice(legacyTarget)
	if !ok || legacyOwner != owner {
		return fmt.Errorf("relay returned invalid legacy device target")
	}
	if _, exists := c.known.GetByName(canonical); !exists {
		if old, exists := c.known.GetByName(legacyTarget); exists {
			// Copy the stored pin, never a relay-offered fingerprint.
			if err := c.known.Pin(canonical, old.Fingerprint, false); err != nil {
				return err
			}
		}
	}
	return nil
}

// resolve canonicalizes targets before pinning; only a 404 falls back to peers-based resolution.
func (c *Client) resolve(ctx context.Context, target string) (string, error) {
	res, err := c.resolveInfo(ctx, target)
	if err != nil {
		return "", err
	}
	return res.target, nil
}

func (c *Client) resolveInfo(ctx context.Context, target string) (resolvedTarget, error) {
	raw := strings.TrimSpace(target)
	baseRelay, err := c.activeRelayURL(ctx)
	if err != nil {
		return resolvedTarget{}, err
	}
	if c.pool != nil {
		if entry, ok := c.pool.getResolved(c.resolveKeyFor(baseRelay, raw)); ok {
			if err := c.migrateLegacyPin(entry.target, entry.legacyTarget); err != nil {
				return resolvedTarget{}, err
			}
			return resolvedTarget{
				target:       entry.target,
				legacyTarget: entry.legacyTarget,
				nodeID:       entry.nodeID,
				nodeURL:      entry.nodeURL,
			}, nil
		}
	}
	res, err := c.resolveUncachedAt(ctx, baseRelay, raw)
	if err != nil {
		return resolvedTarget{}, err
	}
	if c.pool != nil {
		c.pool.putResolved(c.resolveKeyFor(baseRelay, raw), res)
		if res.target != raw {
			c.pool.putResolved(c.resolveKeyFor(baseRelay, res.target), resolvedTarget{
				target:  res.target,
				nodeID:  res.nodeID,
				nodeURL: res.nodeURL,
			})
		}
	}
	return res, nil
}

func (c *Client) resolveUncached(ctx context.Context, target string) (canonical, legacyTarget string, err error) {
	baseRelay, err := c.activeRelayURL(ctx)
	if err != nil {
		return "", "", err
	}
	res, err := c.resolveUncachedAt(ctx, baseRelay, target)
	if err != nil {
		return "", "", err
	}
	return res.target, res.legacyTarget, nil
}

func (c *Client) resolveUncachedAt(ctx context.Context, baseRelay, target string) (resolvedTarget, error) {
	target = strings.TrimSpace(target)
	if target == "" {
		var err error
		if target, err = c.resolveLegacy(ctx, target); err != nil {
			return resolvedTarget{}, err
		}
	}
	if strings.Contains(target, "/") {
		if _, _, ok := splitOwnerDevice(target); !ok {
			return resolvedTarget{}, fmt.Errorf("invalid target %q: expected owner/device", target)
		}
	}
	resp, err := c.relayGetAt(ctx, baseRelay, "/resolve?"+url.Values{"target": {target}}.Encode())
	if err != nil {
		return resolvedTarget{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		resolved, err := c.resolveLegacy(ctx, target)
		return resolvedTarget{target: resolved}, err
	}
	if resp.StatusCode != 200 {
		if c.pool != nil && (resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden) {
			c.pool.invalidateScope(c.peerKeyFor(baseRelay))
		}
		if detail := relayExplanation(resp); detail != "" {
			return resolvedTarget{}, fmt.Errorf("%s", detail)
		}
		return resolvedTarget{}, fmt.Errorf("cannot resolve device (%d); for duplicate names use a device ID", resp.StatusCode)
	}
	var out protocol.NodeResolveResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return resolvedTarget{}, err
	}
	if _, _, ok := splitOwnerDevice(out.Target); !ok {
		return resolvedTarget{}, fmt.Errorf("relay returned invalid device target")
	}
	if err := c.migrateLegacyPin(out.Target, out.LegacyTarget); err != nil {
		return resolvedTarget{}, err
	}
	return resolvedTarget{
		target:       out.Target,
		legacyTarget: out.LegacyTarget,
		nodeID:       out.NodeID,
		nodeURL:      normalizeNodeURL(out.NodeURL, baseRelay),
	}, nil
}

// canonicalDevice maps an alias back to the device's real name (exact name wins).
func canonicalDevice(info peerInfo, target string) string {
	for _, device := range info.Devices {
		if device == target {
			return target
		}
	}
	for device, alias := range info.Aliases {
		if strings.EqualFold(alias, target) {
			return device
		}
	}
	return target
}

// Pinned reports the locally pinned identity for a canonical "namespace/device" name.
func (c *Client) Pinned(name string) (transport.Peer, bool) {
	if c.known == nil {
		return transport.Peer{}, false
	}
	return c.known.GetByName(name)
}

// PinServer records an explicitly verified fingerprint for a canonical target.
func (c *Client) PinServer(ctx context.Context, target, fingerprint string, replace bool) (string, error) {
	if strings.TrimSpace(target) == "" {
		return "", fmt.Errorf("target is required")
	}
	canonical, _, err := c.resolveUncached(ctx, target)
	if err != nil {
		return "", err
	}
	if err := c.known.Pin(canonical, fingerprint, replace); err != nil {
		return "", err
	}
	return canonical, nil
}

func (c *Client) connect(ctx context.Context, target string) (*tls.Conn, error) {
	return c.connectKind(ctx, target, protocol.KindHello)
}

func (c *Client) connectKind(ctx context.Context, target, helloKind string) (*tls.Conn, error) {
	nc, target, err := c.dialTarget(ctx, target)
	if err != nil {
		return nil, err
	}
	defer wsconn.CloseOnCancel(ctx, nc)()
	return c.finishHandshake(ctx, nc, target, helloKind)
}

type dialTiming struct {
	dialMS       int64
	resolveMS    int64
	tlsMS        int64
	proxyUsed    bool
	path         string
	dialRelayURL string
}

type timedConn struct {
	net.Conn
	timing       dialTiming
	preAuthedTLS *tls.Conn
}

func (c *Client) relayProxyUsed() bool {
	return config.ProxyActiveFor(c.relayURL)
}

func extractDialTiming(nc net.Conn, c *Client) dialTiming {
	if tc, ok := nc.(*timedConn); ok {
		return tc.timing
	}
	return dialTiming{
		proxyUsed: c.relayProxyUsed(),
		path:      c.telemetryPath(),
	}
}

func unwrapTimedConn(nc net.Conn) net.Conn {
	if tc, ok := nc.(*timedConn); ok {
		return tc.Conn
	}
	return nc
}

func classifySessionError(defaultStage string, err error) (string, string) {
	stage, code := metrics.ClassifyError(err)
	if stage == metrics.ErrStageNone {
		stage = defaultStage
	}
	return stage, code
}

func (c *Client) dialTarget(ctx context.Context, target string) (net.Conn, string, error) {
	nc, canonical, _, err := c.dialTargetWithRelay(ctx, target)
	return nc, canonical, err
}

func (c *Client) dialTargetWithRelay(ctx context.Context, target string) (net.Conn, string, string, error) {
	raw := strings.TrimSpace(target)
	baseRelay, err := c.activeRelayURL(ctx)
	if err != nil {
		return nil, "", "", err
	}
	proxyUsed := config.ProxyActiveFor(baseRelay)
	path := c.telemetryPath()
	recordDialFail := func(dialStart time.Time, resolveMS int64, err error) {
		stage, code := classifySessionError(metrics.ErrStageDial, err)
		c.RecordSession(metrics.SessionEvent{
			Path:      path,
			ProxyUsed: proxyUsed,
			PoolHit:   false,
			ResolveMS: resolveMS,
			DialMS:    time.Since(dialStart).Milliseconds(),
			ErrStage:  stage,
			ErrCode:   code,
		})
	}
	if c.pool != nil {
		if entry, ok := c.pool.getResolved(c.resolveKeyFor(baseRelay, raw)); ok {
			if err := c.migrateLegacyPin(entry.target, entry.legacyTarget); err != nil {
				return nil, "", "", err
			}
			dialURL := entry.dialRelay(baseRelay)
			dialStart := time.Now()
			tc, derr := c.raceRelayAndLAN(ctx, dialURL, entry.target, entry.nodeID, 0, func() (net.Conn, int64, error) {
				nc, err := c.dialAt(ctx, dialURL, entry.target)
				return nc, time.Since(dialStart).Milliseconds(), err
			})
			if derr == nil {
				return tc, entry.target, dialURL, nil
			}
			c.invalidateOnDialError(ctx, raw, entry.target, derr)
			if ctx.Err() != nil || isAuthDialError(derr) || (raw == entry.target && entry.nodeURL == "") {
				recordDialFail(dialStart, 0, derr)
				return nil, "", "", derr
			}
		}
	}
	var (
		resolveMS int64
		res       resolvedTarget
		dialURL   = baseRelay
	)
	dialStart := time.Now()
	if raw == "" {
		resStart := time.Now()
		res, err = c.resolveInfo(ctx, target)
		if err != nil {
			recordDialFail(dialStart, time.Since(resStart).Milliseconds(), err)
			return nil, "", "", err
		}
		resolveMS = time.Since(resStart).Milliseconds()
		dialURL = res.dialRelay(baseRelay)
		tc, err := c.raceRelayAndLAN(ctx, dialURL, res.target, res.nodeID, resolveMS, func() (net.Conn, int64, error) {
			dStart := time.Now()
			nc, derr := c.dialAt(ctx, dialURL, res.target)
			return nc, time.Since(dStart).Milliseconds(), derr
		})
		if err != nil {
			c.invalidateOnDialError(ctx, raw, res.target, err)
			recordDialFail(dialStart, resolveMS, err)
			return nil, "", "", err
		}
		return tc, res.target, dialURL, nil
	}

	// Dial and /resolve in parallel to save a round trip; handshake still enforces the resolved pin.
	type resolved struct {
		res       resolvedTarget
		resolveMS int64
		err       error
	}
	type dialed struct {
		nc  net.Conn
		err error
	}
	rc := make(chan resolved, 1)
	dc := make(chan dialed, 1)
	go func() {
		resStart := time.Now()
		r, err := c.resolveInfo(ctx, target)
		rc <- resolved{r, time.Since(resStart).Milliseconds(), err}
	}()
	go func() {
		nc, err := c.dialAt(ctx, baseRelay, raw)
		dc <- dialed{nc, err}
	}()
	r := <-rc
	resolveMS = r.resolveMS
	if r.err != nil {
		go func() {
			if d := <-dc; d.nc != nil {
				_ = d.nc.Close()
			}
		}()
		recordDialFail(dialStart, resolveMS, r.err)
		return nil, "", "", r.err
	}
	res = r.res
	dialURL = res.dialRelay(baseRelay)
	crossNode := res.nodeURL != "" && !sameRelayOrigin(res.nodeURL, baseRelay)
	tc, err := c.raceRelayAndLAN(ctx, dialURL, res.target, res.nodeID, resolveMS, func() (net.Conn, int64, error) {
		if crossNode {
			go func() {
				if d := <-dc; d.nc != nil {
					_ = d.nc.Close()
				}
			}()
			dStart := time.Now()
			nc, derr := c.dialAt(ctx, dialURL, res.target)
			return nc, time.Since(dStart).Milliseconds(), derr
		}
		d := <-dc
		if d.err != nil && res.target != raw {
			nc, derr := c.dialAt(ctx, dialURL, res.target)
			return nc, time.Since(dialStart).Milliseconds(), derr
		}
		return d.nc, time.Since(dialStart).Milliseconds(), d.err
	})
	if err != nil {
		c.invalidateOnDialError(ctx, raw, res.target, err)
		recordDialFail(dialStart, resolveMS, err)
		return nil, "", "", err
	}
	return tc, res.target, dialURL, nil
}

func (c *Client) dial(ctx context.Context, target string) (net.Conn, error) {
	baseRelay, err := c.activeRelayURL(ctx)
	if err != nil {
		return nil, err
	}
	return c.dialAt(ctx, baseRelay, target)
}

func (c *Client) dialAt(ctx context.Context, relayURL, target string) (net.Conn, error) {
	if c.transport == "http" {
		return c.dialHTTPAt(ctx, relayURL, target)
	}
	return c.dialWSAt(ctx, relayURL, target)
}

func (c *Client) dialWSAt(ctx context.Context, relayURL, target string) (net.Conn, error) {
	wsBase, err := wsRelayURL(relayURL)
	if err != nil {
		wsBase = strings.TrimRight(relayURL, "/")
	}
	dialURL := wsBase + "/dial?" + url.Values{"target": {target}}.Encode()
	nc, resp, err := wsconn.Dial(ctx, dialURL, admission.Header(c.token))
	if err != nil {
		if resp != nil {
			return nil, dialRelayError(resp, target)
		}
		return nil, err
	}
	return nc, nil
}

func (c *Client) dialHTTPAt(ctx context.Context, relayURL, target string) (net.Conn, error) {
	base, err := config.RelayHTTPOrigin(relayURL)
	if err != nil {
		return nil, err
	}
	resp, err := c.relayGetAt(ctx, base, "/h/dial?"+url.Values{"target": {target}}.Encode())
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, dialRelayError(resp, target)
	}
	var out struct{ Session string }
	if err := httpconn.DecodeControl(resp.Body, 16<<10, &out); err != nil {
		return nil, fmt.Errorf("decode relay dial response: %w", err)
	}
	if out.Session == "" {
		return nil, fmt.Errorf("relay did not assign a session")
	}
	nc, err := httpconn.Dial(ctx, base, out.Session, "client", c.token)
	if err == nil && resp.Header.Get(httpconn.UpSeqCapabilityHeader) == "1" {
		httpconn.MarkOrdered(nc)
	}
	if err == nil && resp.Header.Get(httpconn.DownWindowCapabilityHeader) == "4" {
		httpconn.MarkWindow(nc)
	}
	return nc, err
}

func (c *Client) finishHandshake(ctx context.Context, nc net.Conn, target, helloKind string) (*tls.Conn, error) {
	timing := extractDialTiming(nc, c)
	tlsStart := time.Now()
	conn, err := c.sendHello(ctx, nc, target, helloKind)
	if err != nil {
		return nil, err
	}
	tlsMS := timing.tlsMS
	if tc, ok := nc.(*timedConn); !ok || tc.preAuthedTLS == nil {
		tlsMS = time.Since(tlsStart).Milliseconds()
	}
	fbStart := time.Now()
	if err := checkHelloReply(conn, helloKind); err != nil {
		conn.Close()
		stage, code := classifySessionError(metrics.ErrStageHello, err)
		c.RecordSession(metrics.SessionEvent{
			Path:        timing.path,
			ProxyUsed:   timing.proxyUsed,
			PoolHit:     false,
			ResolveMS:   timing.resolveMS,
			DialMS:      timing.dialMS,
			TLSMS:       tlsMS,
			FirstByteMS: time.Since(fbStart).Milliseconds(),
			ErrStage:    stage,
			ErrCode:     code,
		})
		return nil, err
	}
	c.RecordSession(metrics.SessionEvent{
		Path:        timing.path,
		ProxyUsed:   timing.proxyUsed,
		PoolHit:     false,
		ResolveMS:   timing.resolveMS,
		DialMS:      timing.dialMS,
		TLSMS:       tlsMS,
		FirstByteMS: time.Since(fbStart).Milliseconds(),
	})
	return conn, nil
}

var deviceHandshakeTimeout = 60 * time.Second

func (c *Client) sendHello(ctx context.Context, nc net.Conn, target, helloKind string) (*tls.Conn, error) {
	timing := extractDialTiming(nc, c)
	if tc, ok := nc.(*timedConn); ok && tc.preAuthedTLS != nil {
		tlsConn := tc.preAuthedTLS
		host := c.name
		if host == "" {
			host, _ = os.Hostname()
		}
		if err := protocol.WriteMessage(tlsConn, protocol.Message{Kind: helloKind, Role: "client", Name: host, Label: c.label, Version: "1"}); err != nil {
			tlsConn.Close()
			stage, code := classifySessionError(metrics.ErrStageHello, err)
			c.RecordSession(metrics.SessionEvent{
				Path:      timing.path,
				ProxyUsed: timing.proxyUsed,
				PoolHit:   false,
				ResolveMS: timing.resolveMS,
				DialMS:    timing.dialMS,
				TLSMS:     timing.tlsMS,
				ErrStage:  stage,
				ErrCode:   code,
			})
			return nil, err
		}
		return tlsConn, nil
	}
	hctx, cancel := context.WithTimeout(ctx, deviceHandshakeTimeout)
	defer cancel()
	tlsStart := time.Now()
	dr, err := transport.ClientHandshake(hctx, nc, pinName(target), c.id, c.known)
	if err != nil {
		stage, code := classifySessionError(metrics.ErrStageTLS, err)
		c.RecordSession(metrics.SessionEvent{
			Path:      timing.path,
			ProxyUsed: timing.proxyUsed,
			PoolHit:   false,
			ResolveMS: timing.resolveMS,
			DialMS:    timing.dialMS,
			TLSMS:     time.Since(tlsStart).Milliseconds(),
			ErrStage:  stage,
			ErrCode:   code,
		})
		if ctx.Err() == nil && hctx.Err() != nil {
			return nil, fmt.Errorf("device %s did not answer the handshake within %s; it may be restarting, try again", target, deviceHandshakeTimeout)
		}
		return nil, err
	}
	tlsMS := time.Since(tlsStart).Milliseconds()
	if tc, ok := nc.(*timedConn); ok {
		tc.timing.tlsMS = tlsMS
	}
	if dr.FirstSeen {
		dr.Conn.Close()
		c.RecordSession(metrics.SessionEvent{
			Path:      timing.path,
			ProxyUsed: timing.proxyUsed,
			PoolHit:   false,
			ResolveMS: timing.resolveMS,
			DialMS:    timing.dialMS,
			TLSMS:     tlsMS,
			ErrStage:  metrics.ErrStageTLS,
			ErrCode:   "trust_required",
		})
		return nil, &TrustRequiredError{Target: target, Fingerprint: dr.PeerFP}
	}
	host := c.name
	if host == "" {
		host, _ = os.Hostname()
	}
	if err := protocol.WriteMessage(dr.Conn, protocol.Message{Kind: helloKind, Role: "client", Name: host, Label: c.label, Version: "1"}); err != nil {
		dr.Conn.Close()
		stage, code := classifySessionError(metrics.ErrStageHello, err)
		c.RecordSession(metrics.SessionEvent{
			Path:      timing.path,
			ProxyUsed: timing.proxyUsed,
			PoolHit:   false,
			ResolveMS: timing.resolveMS,
			DialMS:    timing.dialMS,
			TLSMS:     tlsMS,
			ErrStage:  stage,
			ErrCode:   code,
		})
		return nil, err
	}
	return dr.Conn, nil
}

func checkHelloReply(conn io.Reader, helloKind string) error {
	reply, err := protocol.ReadMessage(conn)
	if err != nil {
		return err
	}
	if reply.Kind == protocol.KindReject {
		return rejectError(reply)
	}
	if reply.Kind != protocol.KindOK {
		return fmt.Errorf("unexpected device reply: %s", reply.Kind)
	}
	if helloKind == protocol.KindWorkspaceHello && !reply.WorkspaceReuse {
		return fmt.Errorf("device did not negotiate reusable workspace authorization")
	}
	return nil
}

// helloConn pipelines the first request behind hello and checks the hello reply on first Read.
type helloConn struct {
	*tls.Conn
	checked bool
	err     error
	onCheck func(firstByteMS int64, err error)
	startAt time.Time
}

func (h *helloConn) Read(p []byte) (int, error) {
	if !h.checked {
		h.checked = true
		h.err = checkHelloReply(h.Conn, protocol.KindHello)
		if h.onCheck != nil {
			var fbMS int64
			if !h.startAt.IsZero() {
				fbMS = time.Since(h.startAt).Milliseconds()
			}
			h.onCheck(fbMS, h.err)
		}
	}
	if h.err != nil {
		return 0, h.err
	}
	return h.Conn.Read(p)
}

// connectPipelined must only be used when the caller surfaces the first read error verbatim.
func (c *Client) connectPipelined(ctx context.Context, target string) (net.Conn, error) {
	nc, target, err := c.dialTarget(ctx, target)
	if err != nil {
		return nil, err
	}
	timing := extractDialTiming(nc, c)
	defer wsconn.CloseOnCancel(ctx, nc)()
	tlsStart := time.Now()
	conn, err := c.sendHello(ctx, nc, target, protocol.KindHello)
	if err != nil {
		return nil, err
	}
	tlsMS := timing.tlsMS
	if tc, ok := nc.(*timedConn); !ok || tc.preAuthedTLS == nil {
		tlsMS = time.Since(tlsStart).Milliseconds()
	}
	return &helloConn{
		Conn:    conn,
		startAt: time.Now(),
		onCheck: func(fbMS int64, checkErr error) {
			ev := metrics.SessionEvent{
				Path:        timing.path,
				ProxyUsed:   timing.proxyUsed,
				PoolHit:     false,
				ResolveMS:   timing.resolveMS,
				DialMS:      timing.dialMS,
				TLSMS:       tlsMS,
				FirstByteMS: fbMS,
			}
			if checkErr != nil {
				ev.ErrStage, ev.ErrCode = classifySessionError(metrics.ErrStageHello, checkErr)
			}
			c.RecordSession(ev)
		},
	}, nil
}

func rejectError(m protocol.Message) error {
	return &RejectError{Reason: m.Reason, PairingURL: m.PairingURL}
}

func readReply(r io.Reader, wantKind, errPrefix string) (protocol.Message, error) {
	m, err := protocol.ReadMessage(r)
	if err != nil {
		return protocol.Message{}, err
	}
	switch m.Kind {
	case wantKind:
		return m, nil
	case protocol.KindReject:
		return protocol.Message{}, rejectError(m)
	case protocol.KindError:
		return protocol.Message{}, &remoteProtocolError{msg: fmt.Sprintf("%s: %s", errPrefix, m.Reason)}
	default:
		return protocol.Message{}, &remoteProtocolError{msg: fmt.Sprintf("unexpected reply: %s", m.Kind)}
	}
}

func (c *Client) unaryRPC(ctx context.Context, target string, req protocol.Message) (protocol.Message, error) {
	for attempt := range 2 {
		lease, err := c.acquire(ctx, target, false, attempt > 0)
		if err != nil {
			return protocol.Message{}, err
		}
		rpcStart := time.Now()
		lease.armCancel(ctx)
		var reply protocol.Message
		if err = protocol.WriteMessage(lease.conn, req); err == nil {
			reply, err = protocol.ReadMessage(lease.conn)
		}
		c.recordLeaseSession(lease, rpcStart, err)
		if err != nil {
			lease.release(false)
			if c.singleAttempt {
				return protocol.Message{}, ErrOutcomeUnknown
			}
			if lease.reused && attempt == 0 && ctx.Err() == nil && isRetryableStaleErr(err) {
				c.onStaleRetry(err)
				continue
			}
			return protocol.Message{}, err
		}
		lease.release(reply.Kind != protocol.KindReject && reply.Kind != protocol.KindError)
		return reply, nil
	}
	return protocol.Message{}, io.EOF
}

func readStdoutStream(r io.Reader, out io.Writer) (protocol.Message, error) {
	for {
		ft, payload, err := protocol.ReadFrame(r)
		if err != nil {
			return protocol.Message{}, err
		}
		switch ft {
		case protocol.FrameStdout:
			out.Write(payload)
		case protocol.FrameJSON:
			m, err := protocol.DecodeMessage(payload)
			if err != nil {
				return protocol.Message{}, err
			}
			switch m.Kind {
			case protocol.KindExit:
				return m, nil
			case protocol.KindError:
				return protocol.Message{}, &remoteProtocolError{msg: fmt.Sprintf("remote error: %s", m.Reason)}
			case protocol.KindReject:
				return protocol.Message{}, rejectError(m)
			}
		}
	}
}

// OpenConsole opens an authenticated control-plane console session to target.
func (c *Client) OpenConsole(ctx context.Context, target string) (*tls.Conn, error) {
	return c.connectKind(ctx, target, protocol.KindConsoleHello)
}

// Pair checks whether target trusts this controller, returning a pairing URL when unpaired.
func (c *Client) Pair(ctx context.Context, target string) (trusted bool, pairingURL string, err error) {
	// Always dial fresh so Pair genuinely re-verifies current device trust;
	// on success the authenticated session enters the pool for subsequent RPCs.
	lease, err := c.acquire(withSkipLANDirect(ctx), target, false, true)
	if err != nil {
		var rej *RejectError
		if errors.As(err, &rej) && rej.PairingURL != "" {
			return false, rej.PairingURL, nil
		}
		return false, "", err
	}
	lease.release(true)
	return true, "", nil
}

// Logs streams matching event-log JSON lines to stdout.
func (c *Client) Logs(ctx context.Context, target, logType, grep, since string, limit int) error {
	return c.LogsTo(ctx, target, logType, grep, since, limit, os.Stdout)
}

// LogsTo streams matching event-log JSON lines to out.
func (c *Client) LogsTo(ctx context.Context, target, logType, grep, since string, limit int, out io.Writer) error {
	msg := protocol.Message{
		Kind: protocol.KindLogs, LogType: logType, Grep: grep, Since: since, Limit: limit,
	}
	for attempt := range 2 {
		lease, err := c.acquire(ctx, target, true, attempt > 0)
		if err != nil {
			return err
		}
		rpcStart := time.Now()
		lease.armCancel(ctx)
		if err := protocol.WriteMessage(lease.conn, msg); err != nil {
			lease.release(false)
			c.recordLeaseSession(lease, rpcStart, err)
			if lease.reused && attempt == 0 && ctx.Err() == nil && isRetryableStaleErr(err) {
				c.onStaleRetry(err)
				continue
			}
			return err
		}
		wrote := false
		_, err = readStdoutStream(lease.conn, trackingWriter{w: out, wrote: &wrote})
		if err == nil {
			c.recordLeaseSession(lease, rpcStart, nil)
			lease.release(true)
			return nil
		}
		lease.release(false)
		c.recordLeaseSession(lease, rpcStart, err)
		if lease.reused && attempt == 0 && !wrote && ctx.Err() == nil && isRetryableStaleErr(err) {
			c.onStaleRetry(err)
			continue
		}
		return err
	}
	return io.EOF
}

func (c *Client) recordLeaseSession(lease *connLease, rpcStart time.Time, err error) {
	if lease == nil || (!lease.reused && lease.hc == nil) {
		return
	}
	ev := metrics.SessionEvent{
		Path:        lease.effectivePath(c),
		ProxyUsed:   lease.proxyUsed(c),
		PoolHit:     lease.reused,
		FirstByteMS: time.Since(rpcStart).Milliseconds(),
	}
	if !lease.reused {
		timing := lease.timing
		if timing.path == "" && lease.tlsConn != nil {
			timing = extractDialTiming(lease.tlsConn.NetConn(), c)
		}
		if timing.path != "" {
			ev.Path = timing.path
			ev.ProxyUsed = timing.proxyUsed
			ev.ResolveMS = timing.resolveMS
			ev.DialMS = timing.dialMS
			ev.TLSMS = timing.tlsMS
		}
	}
	if err != nil {
		ev.ErrStage, ev.ErrCode = classifySessionError(metrics.ErrStageRPC, err)
	}
	c.RecordSession(ev)
}

const cancelGrace = 2 * time.Second

// ExecRequest describes a command to run on a target device.
type ExecRequest struct {
	Target          string
	Command         string
	OneShot         bool
	Cwd             string
	Elevate         bool
	Via             string
	ElevateOptional bool // allows non-elevated execution (used for desktop screenshot)
	SpillAfter      int64
}

// ExecOutcome reports exit status and optional device-side spill metadata.
type ExecOutcome struct {
	Executed   bool // a terminal exit arrived, even if requested elevation was missing
	Code       int
	SpillPath  string
	SpillBytes int64
	SpillKept  int64
}

// UnelevatedExitError accompanies a confirmed exit. The command already ran,
// so callers must keep its exit code and must not retry it as a failed RPC.
type UnelevatedExitError struct {
	Target string
	Code   int
}

func (e *UnelevatedExitError) Error() string {
	target := e.Target
	if target == "" {
		target = "<device>"
	}
	return fmt.Sprintf(
		"device did not elevate this command: it ran with the agent's own privileges (exit %d).\n"+
			"That agent predates elevation support. Check the command's effects before running it again.\n"+
			"  wanctl status --target %s", e.Code, target)
}

func elevationHonoured(req ExecRequest, m protocol.Message) error {
	if !req.Elevate || req.ElevateOptional || m.ElevatedVia != "" {
		return nil
	}
	return &UnelevatedExitError{Target: req.Target, Code: m.Code}
}

// Exec runs a command on target, streaming output to os.Stdout/Stderr.
func (c *Client) Exec(ctx context.Context, req ExecRequest) (int, error) {
	return c.ExecTo(ctx, req, os.Stdout, os.Stderr)
}

// ExecTo runs a command on target, writing output to stdout and stderr.
func (c *Client) ExecTo(ctx context.Context, req ExecRequest, stdout, stderr io.Writer) (int, error) {
	out, err := c.ExecOut(ctx, req, stdout, stderr)
	return out.Code, err
}

// ExecOut runs a command on target and returns exit status plus spill metadata.
func (c *Client) ExecOut(ctx context.Context, req ExecRequest, stdout, stderr io.Writer) (ExecOutcome, error) {
	failed := ExecOutcome{Code: -1}
	msg := protocol.Message{
		Kind: protocol.KindExec, Command: req.Command, OneShot: req.OneShot, Cwd: req.Cwd,
		Elevate: req.Elevate, Via: req.Via, SpillAfter: req.SpillAfter,
	}
	for attempt := range 2 {
		lease, err := c.acquire(ctx, req.Target, true, attempt > 0)
		if err != nil {
			return failed, err
		}
		rpcStart := time.Now()
		// The IPC caller may disconnect while a stale carrier is blocked
		// writing the initial request, before the normal cancel path exists.
		stopWrite := watchNetConnCancel(ctx, lease.tlsConn.NetConn())
		err = protocol.WriteMessage(lease.conn, msg)
		if stopWrite() {
			err = ctx.Err()
		}
		if err != nil {
			lease.release(false)
			c.recordLeaseSession(lease, rpcStart, err)
			if c.singleAttempt {
				return failed, ErrOutcomeUnknown
			}
			if lease.reused && attempt == 0 && ctx.Err() == nil && isWriteUndelivered(err) {
				c.onStaleRetry(err)
				continue
			}
			return failed, err
		}
		cancelDone := make(chan struct{})
		stopCancel := context.AfterFunc(ctx, func() {
			time.AfterFunc(cancelGrace, func() { closeTLSConn(lease.tlsConn) })
			_ = protocol.WriteMessage(lease.conn, protocol.Message{Kind: protocol.KindCancel})
			close(cancelDone)
		})
		out, err := execOver(ctx, lease.conn, req, stdout, stderr)
		cancelled := !stopCancel()
		if cancelled {
			<-cancelDone
		}
		if out.Executed {
			c.recordLeaseSession(lease, rpcStart, nil)
			lease.release(!cancelled && ctx.Err() == nil)
			return out, err
		}
		closeErr := lease.release(false)
		recErr := err
		if recErr == nil {
			recErr = closeErr
		}
		c.recordLeaseSession(lease, rpcStart, recErr)
		if c.singleAttempt {
			if isRetryableStaleErr(err) {
				return failed, ErrOutcomeUnknown
			}
			return out, err
		}
		if lease.reused && attempt == 0 && !cancelled && ctx.Err() == nil && (isHTTPUpRefused(err) || isHTTPUpRefused(closeErr)) {
			c.onStaleRetry(err, closeErr)
			continue
		}
		return out, err
	}
	return failed, io.EOF
}

func execOver(ctx context.Context, rw io.ReadWriter, req ExecRequest, stdout, stderr io.Writer) (ExecOutcome, error) {
	failed := ExecOutcome{Code: -1}
	for {
		ft, payload, err := protocol.ReadFrame(rw)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return failed, ctxErr
			}
			return failed, err
		}
		switch ft {
		case protocol.FrameStdout:
			if _, err := stdout.Write(payload); err != nil {
				return failed, err
			}
		case protocol.FrameStderr:
			if _, err := stderr.Write(payload); err != nil {
				return failed, err
			}
		case protocol.FrameJSON:
			m, perr := protocol.DecodeMessage(payload)
			if perr != nil {
				return failed, perr
			}
			switch m.Kind {
			case protocol.KindExit:
				return ExecOutcome{
					Executed: true, Code: m.Code, SpillPath: m.Path, SpillBytes: m.Size, SpillKept: m.SpillKept,
				}, elevationHonoured(req, m)
			case protocol.KindError:
				lost := ExecOutcome{Code: -1, SpillPath: m.Path, SpillBytes: m.Size, SpillKept: m.SpillKept}
				if ctxErr := ctx.Err(); ctxErr != nil {
					return lost, ctxErr
				}
				return lost, &remoteProtocolError{msg: "remote error: " + m.Reason}
			case protocol.KindReject:
				return failed, rejectError(m)
			}
		}
	}
}

// relayExplanation extracts a short plain-text error line from a relay HTTP response.
func relayExplanation(resp *http.Response) string {
	if resp == nil || resp.Body == nil {
		return ""
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
	text := strings.TrimSpace(string(raw))
	if text == "" || len(text) > 400 || strings.HasPrefix(text, "<") || !utf8.ValidString(text) {
		return ""
	}
	for _, r := range text {
		if r != '\n' && r != '\t' && unicode.IsControl(r) {
			return ""
		}
	}
	return strings.Join(strings.Fields(text), " ")
}
