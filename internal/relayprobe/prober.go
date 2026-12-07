// Package relayprobe discovers relay nodes via GET /nodes, measures /healthz
// median RTTs with bounded concurrency, and selects the best node with
// hysteresis or explicit node pinning.
package relayprobe

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"wanctl/internal/admission"
	"wanctl/internal/protocol"
	"wanctl/internal/relayhttp"
)

const (
	defaultCacheTTL       = 30 * time.Second
	defaultSampleCount    = 3
	defaultSampleTimeout  = 2 * time.Second
	defaultMaxConcurrency = 8
	hysteresisMinDelta    = 20 * time.Millisecond
	hysteresisMinPctNum   = 1 // 1/4 == 25%
	hysteresisMinPctDen   = 4
)

// Options configures a Prober. Zero values use safe defaults.
type Options struct {
	HTTPClient     *http.Client
	CacheTTL       time.Duration
	SampleCount    int
	SampleTimeout  time.Duration
	MaxConcurrency int
	Now            func() time.Time
}

// NodeProbeResult captures one node's directory entry and measured RTT.
type NodeProbeResult struct {
	Node      protocol.RelayNode
	Origin    string
	Reachable bool
	MedianRTT time.Duration
	Samples   int
}

// Selection is the outcome of Prober.Select.
type Selection struct {
	NodeID    string
	NodeURL   string
	RTT       time.Duration
	Reachable bool
	Switched  bool
	Pinned    bool
	Directory protocol.NodeDirectory
	Results   []NodeProbeResult
}

// SelectInput controls node selection.
type SelectInput struct {
	BaseRelayURL string
	Token        string
	PinNode      string
	CurrentURL   string
	ForceRefresh bool
}

type cachedProbe struct {
	baseOrigin string
	dir        protocol.NodeDirectory
	results    []NodeProbeResult
	fetchedAt  time.Time
}

// Prober caches /nodes directory lookups and bounded /healthz RTT probes.
type Prober struct {
	hc             *http.Client
	cacheTTL       time.Duration
	sampleCount    int
	sampleTimeout  time.Duration
	maxConcurrency int
	now            func() time.Time

	mu    sync.Mutex
	cache *cachedProbe
}

// NewProber constructs a Prober with safe defaults for zero fields.
func NewProber(opts Options) *Prober {
	hc := opts.HTTPClient
	if hc == nil {
		hc = &http.Client{Transport: relayhttp.Shared(), Timeout: 5 * time.Second}
	}
	ttl := opts.CacheTTL
	if ttl <= 0 {
		ttl = defaultCacheTTL
	}
	samples := opts.SampleCount
	if samples <= 0 {
		samples = defaultSampleCount
	}
	sampleTimeout := opts.SampleTimeout
	if sampleTimeout <= 0 {
		sampleTimeout = defaultSampleTimeout
	}
	maxConc := opts.MaxConcurrency
	if maxConc <= 0 {
		maxConc = defaultMaxConcurrency
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &Prober{
		hc:             hc,
		cacheTTL:       ttl,
		sampleCount:    samples,
		sampleTimeout:  sampleTimeout,
		maxConcurrency: maxConc,
		now:            nowFn,
	}
}

// Invalidate clears any cached directory/probe state so the next Select probes fresh.
func (p *Prober) Invalidate() {
	p.mu.Lock()
	p.cache = nil
	p.mu.Unlock()
}

// FetchDirectory retrieves GET /nodes from baseRelayURL. If the relay does not
// implement /nodes (HTTP 404), it synthesizes a single default node pointing at baseRelayURL.
func (p *Prober) FetchDirectory(ctx context.Context, baseRelayURL, token string) (protocol.NodeDirectory, error) {
	origin, err := relayhttp.RelayHTTPOrigin(baseRelayURL)
	if err != nil {
		return protocol.NodeDirectory{}, err
	}
	reqCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, origin+"/nodes", nil)
	if err != nil {
		return protocol.NodeDirectory{}, err
	}
	if token != "" {
		admission.SetBearer(req, token)
	}
	resp, err := p.hc.Do(req)
	if err != nil {
		return protocol.NodeDirectory{}, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		return protocol.NodeDirectory{
			DefaultNode: protocol.DefaultNodeID,
			Nodes: []protocol.RelayNode{{
				ID:      protocol.DefaultNodeID,
				URL:     origin,
				Primary: true,
				Healthy: true,
			}},
		}, nil
	}
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		return protocol.NodeDirectory{}, fmt.Errorf("fetch /nodes returned HTTP %d", resp.StatusCode)
	}
	var dir protocol.NodeDirectory
	if err := json.NewDecoder(io.LimitReader(resp.Body, 256<<10)).Decode(&dir); err != nil {
		return protocol.NodeDirectory{}, fmt.Errorf("decode /nodes: %w", err)
	}
	validNodes := make([]protocol.RelayNode, 0, len(dir.Nodes))
	seen := make(map[string]bool, len(dir.Nodes))
	for _, n := range dir.Nodes {
		n.ID = strings.TrimSpace(n.ID)
		if n.ID == "" || seen[n.ID] {
			continue
		}
		nodeOrigin, oerr := relayhttp.NodeOrigin(n.URL)
		if oerr != nil || !relayhttp.AllowsNodeScheme(nodeOrigin, origin) {
			continue
		}
		n.URL = nodeOrigin
		seen[n.ID] = true
		validNodes = append(validNodes, n)
	}
	if len(validNodes) == 0 {
		validNodes = []protocol.RelayNode{{
			ID:      protocol.DefaultNodeID,
			URL:     origin,
			Primary: true,
			Healthy: true,
		}}
		if dir.DefaultNode == "" {
			dir.DefaultNode = protocol.DefaultNodeID
		}
	}
	dir.Nodes = validNodes
	if dir.DefaultNode == "" {
		dir.DefaultNode = validNodes[0].ID
	}
	return dir, nil
}

// ProbeNodeRTT measures median RTT over SampleCount /healthz requests to nodeURL.
func (p *Prober) ProbeNodeRTT(ctx context.Context, nodeURL string) (time.Duration, bool) {
	origin, err := relayhttp.RelayHTTPOrigin(nodeURL)
	if err != nil {
		return 0, false
	}
	samples := make([]time.Duration, 0, p.sampleCount)
	healthURL := origin + "/healthz"
	for i := 0; i < p.sampleCount; i++ {
		if ctx.Err() != nil {
			break
		}
		reqCtx, cancel := context.WithTimeout(ctx, p.sampleTimeout)
		req, rerr := http.NewRequestWithContext(reqCtx, http.MethodGet, healthURL, nil)
		if rerr != nil {
			cancel()
			continue
		}
		start := p.now()
		resp, doErr := p.hc.Do(req)
		rtt := p.now().Sub(start)
		if rtt < 0 {
			rtt = 0
		}
		if doErr == nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
			resp.Body.Close()
			if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				samples = append(samples, rtt)
			}
		}
		cancel()
	}
	if len(samples) == 0 {
		return 0, false
	}
	slices.Sort(samples)
	return samples[len(samples)/2], true
}

// ProbeDirectory probes all healthy nodes in dir with bounded concurrency and
// returns results ordered by reachability and lowest median RTT.
func (p *Prober) ProbeDirectory(ctx context.Context, dir protocol.NodeDirectory) []NodeProbeResult {
	results := make([]NodeProbeResult, len(dir.Nodes))
	sem := make(chan struct{}, p.maxConcurrency)
	var wg sync.WaitGroup

	for i, node := range dir.Nodes {
		origin, err := relayhttp.RelayHTTPOrigin(node.URL)
		if err != nil {
			origin = node.URL
		}
		results[i] = NodeProbeResult{Node: node, Origin: origin}
		if !node.Healthy || err != nil {
			continue
		}
		wg.Add(1)
		go func(idx int, target string) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				return
			}
			rtt, ok := p.ProbeNodeRTT(ctx, target)
			results[idx].Reachable = ok
			results[idx].MedianRTT = rtt
			if ok {
				results[idx].Samples = p.sampleCount
			}
		}(i, origin)
	}
	wg.Wait()

	sort.SliceStable(results, func(i, j int) bool {
		if results[i].Reachable != results[j].Reachable {
			return results[i].Reachable
		}
		if results[i].Node.Healthy != results[j].Node.Healthy {
			return results[i].Node.Healthy
		}
		if results[i].Reachable && results[i].MedianRTT != results[j].MedianRTT {
			return results[i].MedianRTT < results[j].MedianRTT
		}
		if results[i].Node.Primary != results[j].Node.Primary {
			return results[i].Node.Primary
		}
		return results[i].Node.ID < results[j].Node.ID
	})
	return results
}

// Select chooses a relay node based on PinNode ("auto" or specific node ID),
// cached or freshly probed RTTs, and switching hysteresis.
func (p *Prober) Select(ctx context.Context, in SelectInput) (Selection, error) {
	baseOrigin, err := relayhttp.RelayHTTPOrigin(in.BaseRelayURL)
	if err != nil {
		return Selection{}, err
	}

	dir, results, err := p.loadOrProbe(ctx, baseOrigin, in.Token, in.ForceRefresh)
	if err != nil {
		return Selection{}, err
	}

	pin := strings.ToLower(strings.TrimSpace(in.PinNode))
	if pin != "" && pin != "auto" {
		for _, r := range results {
			if strings.EqualFold(r.Node.ID, pin) {
				if !r.Node.Healthy {
					return Selection{}, fmt.Errorf("relay node %q is marked unhealthy", r.Node.ID)
				}
				return Selection{
					NodeID:    r.Node.ID,
					NodeURL:   r.Origin,
					RTT:       r.MedianRTT,
					Reachable: r.Reachable,
					Switched:  sameOrigin(in.CurrentURL, r.Origin) == false && in.CurrentURL != "",
					Pinned:    true,
					Directory: dir,
					Results:   results,
				}, nil
			}
		}
		return Selection{}, fmt.Errorf("relay node %q not found in directory", pin)
	}

	var best *NodeProbeResult
	for i := range results {
		if results[i].Node.Healthy && results[i].Reachable {
			best = &results[i]
			break
		}
	}

	if best == nil {
		// All probes failed; fall back to default/primary/baseOrigin so transient
		// healthz timeouts do not block dial attempts.
		fallbackID := dir.DefaultNode
		fallbackURL := baseOrigin
		for _, r := range results {
			if r.Node.ID == dir.DefaultNode && r.Node.Healthy {
				fallbackID = r.Node.ID
				fallbackURL = r.Origin
				break
			}
			if r.Node.Primary && r.Node.Healthy {
				fallbackID = r.Node.ID
				fallbackURL = r.Origin
			}
		}
		return Selection{
			NodeID:    fallbackID,
			NodeURL:   fallbackURL,
			Reachable: false,
			Switched:  in.CurrentURL != "" && !sameOrigin(in.CurrentURL, fallbackURL),
			Directory: dir,
			Results:   results,
		}, nil
	}

	chosen := best
	curOrigin, curErr := relayhttp.RelayHTTPOrigin(in.CurrentURL)
	if curErr == nil && curOrigin != "" {
		for i := range results {
			r := &results[i]
			if r.Origin == curOrigin && r.Node.Healthy && r.Reachable {
				if r.Origin != best.Origin && !shouldSwitchRTT(r.MedianRTT, best.MedianRTT) {
					chosen = r
				}
				break
			}
		}
	}

	return Selection{
		NodeID:    chosen.Node.ID,
		NodeURL:   chosen.Origin,
		RTT:       chosen.MedianRTT,
		Reachable: chosen.Reachable,
		Switched:  in.CurrentURL != "" && !sameOrigin(in.CurrentURL, chosen.Origin),
		Directory: dir,
		Results:   results,
	}, nil
}

func (p *Prober) loadOrProbe(ctx context.Context, baseOrigin, token string, force bool) (protocol.NodeDirectory, []NodeProbeResult, error) {
	now := p.now()
	if !force {
		p.mu.Lock()
		c := p.cache
		if c != nil && c.baseOrigin == baseOrigin && now.Sub(c.fetchedAt) < p.cacheTTL {
			dir := c.dir
			res := slices.Clone(c.results)
			p.mu.Unlock()
			return dir, res, nil
		}
		p.mu.Unlock()
	}

	dir, err := p.FetchDirectory(ctx, baseOrigin, token)
	if err != nil {
		return protocol.NodeDirectory{}, nil, err
	}
	var results []NodeProbeResult
	if len(dir.Nodes) == 1 {
		n := dir.Nodes[0]
		origin, oerr := relayhttp.RelayHTTPOrigin(n.URL)
		if oerr != nil {
			origin = n.URL
		}
		results = []NodeProbeResult{{
			Node:      n,
			Origin:    origin,
			Reachable: n.Healthy && oerr == nil,
		}}
	} else {
		results = p.ProbeDirectory(ctx, dir)
	}
	p.mu.Lock()
	p.cache = &cachedProbe{
		baseOrigin: baseOrigin,
		dir:        dir,
		results:    slices.Clone(results),
		fetchedAt:  p.now(),
	}
	p.mu.Unlock()
	return dir, results, nil
}

// shouldSwitchRTT enforces hysteresis: switch only when candidate RTT improves
// by >= 25% AND >= 20ms compared to currentRTT.
func shouldSwitchRTT(currentRTT, candidateRTT time.Duration) bool {
	if candidateRTT >= currentRTT {
		return false
	}
	delta := currentRTT - candidateRTT
	return delta >= hysteresisMinDelta && delta*hysteresisMinPctDen >= currentRTT*hysteresisMinPctNum
}

func sameOrigin(a, b string) bool {
	oa, ea := relayhttp.RelayHTTPOrigin(a)
	ob, eb := relayhttp.RelayHTTPOrigin(b)
	return ea == nil && eb == nil && oa == ob
}

// NetworkSignature returns a deterministic digest of active non-loopback
// interface addresses so callers can detect network changes and re-probe.
func NetworkSignature() string {
	ifaces, err := net.Interfaces()
	if err != nil {
		return ""
	}
	var lines []string
	for _, ifc := range ifaces {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := ifc.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			lines = append(lines, ifc.Name+"="+a.String())
		}
	}
	sort.Strings(lines)
	sum := sha256.Sum256([]byte(strings.Join(lines, "\n")))
	return hex.EncodeToString(sum[:])
}
