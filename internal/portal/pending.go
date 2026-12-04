package portal

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"sort"
	"sync"
	"time"
)

// waitingItem is one pending approval (ID set) or pairing (FP set) across devices.
type waitingItem struct {
	Device string `json:"device"`

	ID   string `json:"id,omitempty"`
	Kind string `json:"kind,omitempty"`
	Cmd  string `json:"cmd,omitempty"`
	Path string `json:"path,omitempty"`
	Cwd  string `json:"cwd,omitempty"`
	Peer string `json:"peer,omitempty"`

	FP    string `json:"fp,omitempty"`
	Name  string `json:"name,omitempty"`
	Label string `json:"label,omitempty"`

	Created time.Time `json:"created"`
}

const (
	perDeviceWait  = 4 * time.Second
	waitingWorkers = 16
)

type waitingCall struct {
	done  chan struct{}
	items []waitingItem
	err   *waitingErr
}

type waitingErr struct {
	msg  string
	code int
}

// handleWaiting fans out over the caller's own online devices (excluding shared
// devices) and returns all pending approvals/pairings, uncached and coalesced
// per namespace while in flight.
func (s *Server) handleWaiting(w http.ResponseWriter, r *http.Request) {
	ns, ok := s.requireNS(w, r)
	if !ok {
		return
	}

	s.waitMu.Lock()
	call := s.waitCalls[ns]
	if call == nil {
		call = &waitingCall{done: make(chan struct{})}
		if s.waitCalls == nil {
			s.waitCalls = map[string]*waitingCall{}
		}
		s.waitCalls[ns] = call
		go func() {
			call.items, call.err = s.collectWaiting(ns)
			s.waitMu.Lock()
			delete(s.waitCalls, ns)
			s.waitMu.Unlock()
			close(call.done)
		}()
	}
	s.waitMu.Unlock()

	select {
	case <-call.done:
	case <-r.Context().Done():
		return
	}
	if call.err != nil {
		http.Error(w, call.err.msg, call.err.code)
		return
	}
	writeJSON(w, struct {
		Items []waitingItem `json:"items"`
	}{call.items})
}

func (s *Server) collectWaiting(ns string) ([]waitingItem, *waitingErr) {
	resp, err := s.adminReq(http.MethodGet, "/admin/devices", url.Values{"namespace": {ns}}, nil)
	if err != nil {
		return nil, &waitingErr{"relay unreachable", http.StatusBadGateway}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, &waitingErr{"relay admin error", resp.StatusCode}
	}
	var list struct {
		Devices []relayDevice `json:"devices"`
	}
	json.NewDecoder(resp.Body).Decode(&list)

	var names []string
	seen := map[string]bool{}
	for _, d := range list.Devices {
		if !d.Online || !d.ownedBy(ns) || seen[d.Name] {
			continue
		}
		seen[d.Name] = true
		names = append(names, d.Name)
	}

	var (
		mu    sync.Mutex
		items = []waitingItem{}
		wg    sync.WaitGroup
		slots = make(chan struct{}, waitingWorkers)
	)
	for _, name := range names {
		wg.Add(1)
		slots <- struct{}{}
		go func(device string) {
			defer wg.Done()
			defer func() { <-slots }()
			ctx, cancel := context.WithTimeout(context.Background(), perDeviceWait)
			defer cancel()
			d, err := s.deviceConnFor(ctx, ns, device)
			if err != nil {
				return
			}
			st, err := d.stateIfIdle(perDeviceWait)
			if errors.Is(err, errDeviceBusy) {
				return
			}
			if err != nil {
				s.dropConn(ns, device)
				return
			}
			mu.Lock()
			defer mu.Unlock()
			for _, p := range st.Pending {
				items = append(items, waitingItem{
					Device: device, ID: p.ID, Kind: p.Kind, Cmd: p.Cmd,
					Path: p.Path, Cwd: p.Cwd, Peer: p.Peer, Created: p.Created,
				})
			}
			for _, p := range st.PendingPairings {
				items = append(items, waitingItem{
					Device: device, FP: p.FP, Name: p.Name, Label: p.Label, Created: p.Created,
				})
			}
		}(name)
	}
	wg.Wait()

	sort.SliceStable(items, func(i, j int) bool { return items[i].Created.Before(items[j].Created) })
	return items, nil
}
