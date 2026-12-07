package agent

import (
	"context"
	"net/http"
	"strings"
	"time"

	"wanctl/internal/config"
	"wanctl/internal/metrics"
	"wanctl/internal/relayhttp"
	"wanctl/internal/relayprobe"
)

const (
	defaultNodeProbeInterval = 5 * time.Minute
	defaultNetCheckInterval  = 15 * time.Second
)

func (a *Agent) relayNodePin() string {
	if p := strings.TrimSpace(a.opts.RelayNode); p != "" {
		return strings.ToLower(p)
	}
	return config.RelayNode()
}

func (a *Agent) ensureProber() *relayprobe.Prober {
	a.relayMu.Lock()
	defer a.relayMu.Unlock()
	if a.prober == nil {
		a.prober = relayprobe.NewProber(relayprobe.Options{
			HTTPClient: &http.Client{Transport: relayhttp.Shared(), Timeout: 5 * time.Second},
		})
	}
	return a.prober
}

func (a *Agent) currentRelayURL() string {
	a.relayMu.RLock()
	u := a.activeRelayURL
	a.relayMu.RUnlock()
	if u != "" {
		return u
	}
	return a.opts.RelayURL
}

func (a *Agent) selectRelayNode(ctx context.Context, forceRefresh bool) (switched bool, err error) {
	if a.opts.RelayURL == "" {
		return false, nil
	}
	pin := a.relayNodePin()
	curURL := a.currentRelayURL()
	prober := a.ensureProber()

	sel, err := prober.Select(ctx, relayprobe.SelectInput{
		BaseRelayURL: a.opts.RelayURL,
		Token:        a.opts.Token,
		PinNode:      pin,
		CurrentURL:   curURL,
		ForceRefresh: forceRefresh,
	})
	if err != nil {
		// Explicit pin errors fail rather than silently routing elsewhere.
		if pin != "" && pin != config.DefaultRelayNode {
			return false, err
		}
		return false, nil
	}

	netSig := relayprobe.NetworkSignature()
	a.relayMu.Lock()
	prevURL := a.activeRelayURL
	a.activeRelayURL = sel.NodeURL
	a.activeNodeID = sel.NodeID
	a.lastNetSig = netSig
	a.relayMu.Unlock()

	if prevURL == "" || sel.Switched {
		a.RecordRouting(metrics.RoutingEvent{
			RelayID:    sel.NodeID,
			ProbeRTTMS: sel.RTT.Milliseconds(),
		})
	}
	return sel.Switched, nil
}

// RecordRouting appends a sanitized routing event to <config>/logs/metrics.jsonl.
func (a *Agent) RecordRouting(ev metrics.RoutingEvent) {
	a.recordMetric(metrics.Event{
		Group:   metrics.GroupRouting,
		Role:    metrics.RoleAgent,
		Ver:     a.telemetryVersion(),
		Routing: &ev,
	})
}

func (a *Agent) watchNodeRouting(ctx context.Context, onSwitch func()) {
	netCheck := a.nodeNetCheckInterval
	if netCheck <= 0 {
		netCheck = defaultNetCheckInterval
	}
	probeInterval := a.nodeProbeInterval
	if probeInterval <= 0 {
		probeInterval = defaultNodeProbeInterval
	}

	ticker := time.NewTicker(netCheck)
	defer ticker.Stop()
	lastProbe := time.Now()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			sig := relayprobe.NetworkSignature()
			a.relayMu.RLock()
			prevSig := a.lastNetSig
			a.relayMu.RUnlock()

			netChanged := prevSig != "" && sig != prevSig
			idleDue := time.Since(lastProbe) >= probeInterval && !a.Busy()
			if !netChanged && !idleDue {
				continue
			}
			switched, err := a.selectRelayNode(ctx, true)
			lastProbe = time.Now()
			if err != nil {
				continue
			}
			if switched && onSwitch != nil {
				onSwitch()
			}
		}
	}
}
