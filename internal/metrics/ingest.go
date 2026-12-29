package metrics

import (
	"encoding/json"
	"fmt"
	"slices"
)

// IngestRequest is shared by local uploads and satellite forwarding.
// Namespace is set only for authenticated inter-relay requests.
type IngestRequest struct {
	Namespace string  `json:"namespace,omitempty"`
	DeviceID  string  `json:"device_id,omitempty"`
	Events    []Event `json:"events"`
}

// MarshalFitted shortens a local batch to fit the ingest limit. Its Events
// are exactly the records to retry or mark uploaded, even after a downgrade.
func (b *IngestRequest) MarshalFitted(limit int64) ([]byte, error) {
	for {
		raw, err := json.Marshal(b)
		if err != nil {
			return nil, err
		}
		if int64(len(raw)) <= limit {
			return raw, nil
		}
		if len(b.Events) <= 1 {
			return nil, fmt.Errorf("single metric event exceeds %d bytes", limit)
		}
		b.Events = b.Events[:len(b.Events)/2]
	}
}

// LegacyJSON re-encodes the same fitted batch with only LAN details removed.
func (b IngestRequest) LegacyJSON() ([]byte, error) {
	b.Events = ForIngest(b.Events, func() bool { return false })
	return json.Marshal(b)
}

// ForIngest preserves the local record and projects a batch onto the original
// schema unless this exact destination opted into LAN details.
func ForIngest(events []Event, supportsDetail func() bool) []Event {
	first := slices.IndexFunc(events, func(e Event) bool {
		return e.Routing != nil && e.Routing.LANDetail != nil
	})
	if first < 0 || supportsDetail() {
		return events
	}
	wire := slices.Clone(events)
	for i := first; i < len(wire); i++ {
		if r := wire[i].Routing; r != nil && r.LANDetail != nil {
			cp := *r
			cp.LANDetail = nil
			wire[i].Routing = &cp
		}
	}
	return wire
}
