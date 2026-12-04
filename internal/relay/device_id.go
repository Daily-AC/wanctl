package relay

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"time"

	"wanctl/internal/transport"
)

// DeviceRegistrationStore atomically promotes legacy name-based device records
// and their associations.
type DeviceRegistrationStore interface {
	RegisterDevice(namespace, id, name, fingerprint string) (bool, error)
}

func (r *Relay) registerDeviceID(ns, id, name, fp string) (bool, error) {
	if !transport.ValidDeviceID(id) || !validDeviceName(name) || !transport.ValidFingerprint(fp) {
		return false, fmt.Errorf("invalid device registration")
	}
	if store, ok := r.admin.(DeviceRegistrationStore); ok {
		return store.RegisterDevice(ns, id, name, fp)
	}
	return false, nil
}

func (p *PGStore) RegisterDevice(ns, id, name, fp string) (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return withTxValueContext(ctx, p, func(tx *sql.Tx) (bool, error) {
		if _, err := tx.Exec(`SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, "device-id:"+ns); err != nil {
			return false, err
		}
		var exists bool
		if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM devices WHERE owner_namespace=$1 AND device_id=$2)`, ns, id).Scan(&exists); err != nil {
			return false, err
		}
		if !exists {
			// Promote legacy rows by certificate fingerprint only (name breaks ties),
			// never by name alone so a hostname collision cannot inherit grants.
			var old string
			err := tx.QueryRow(`SELECT device_id FROM devices
 WHERE owner_namespace=$1 AND fingerprint=$3 AND NOT uses_device_id
 ORDER BY CASE WHEN device_id=$2 THEN 0 ELSE 1 END, device_id
 LIMIT 1 FOR UPDATE`, ns, name, fp).Scan(&old)
			if err != nil && err != sql.ErrNoRows {
				return false, err
			}
			if err == nil {
				if _, err = tx.Exec(`UPDATE devices SET device_id=$3, legacy_name=$2, uses_device_id=true WHERE owner_namespace=$1 AND device_id=$2`, ns, old, id); err != nil {
					return false, err
				}
				for _, q := range []string{
					`UPDATE acl SET device=$3 WHERE owner_namespace=$1 AND device=$2`,
					`UPDATE audit SET device=$3 WHERE namespace=$1 AND device=$2`,
					`UPDATE device_lark_approval SET device=$3 WHERE namespace=$1 AND device=$2`,
					`UPDATE device_notify SET device=$3 WHERE namespace=$1 AND device=$2`,
					`UPDATE notify_health SET device=$3 WHERE namespace=$1 AND device=$2`,
				} {
					if _, err = tx.Exec(q, ns, old, id); err != nil {
						return false, err
					}
				}
				exists = true
			}
		}
		result, err := tx.Exec(`INSERT INTO devices (owner_namespace,device_id,display_name,fingerprint,last_seen,uses_device_id)
 VALUES ($1,$2,$3,$4,now(),true)
 ON CONFLICT (owner_namespace,device_id) DO UPDATE SET display_name=EXCLUDED.display_name,
 fingerprint=EXCLUDED.fingerprint,last_seen=now()
 WHERE devices.uses_device_id`, ns, id, name, fp)
		if err != nil {
			return false, err
		}
		if n, err := result.RowsAffected(); err != nil || n != 1 {
			return false, fmt.Errorf("device ID conflicts with a legacy record")
		}
		return !exists, nil
	})
}

func (r *Relay) liveLabels(ns string) map[string]string {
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
	r.hmu.Lock()
	for _, a := range r.hagents {
		if a.ns == ns && time.Since(a.lastSeen) <= httpAgentTTL {
			add(a.device, a.name)
		}
	}
	r.hmu.Unlock()
	return labels
}

func (r *Relay) resolveLiveLabel(ns, target string) (string, bool) {
	labels := r.liveLabels(ns)
	if _, ok := labels[target]; ok && transport.ValidDeviceID(target) {
		return target, true
	}
	found := ""
	for id, label := range labels {
		if label == target {
			if found != "" {
				return "", false
			}
			found = id
		}
	}
	if found != "" {
		return found, true
	}
	return target, true
}

// handleResolve resolves a target to its canonical route after applying the
// same owner/ACL checks used for dialing.
func (r *Relay) handleResolve(w http.ResponseWriter, req *http.Request) {
	access, _, ok := r.authAccess(w, req)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	key, auth, reason, ok := r.dialAccessAllowed(access, req.URL.Query().Get("target"))
	if !ok {
		if reason == "" {
			reason = "device unavailable or ambiguous; use its device ID"
		}
		http.Error(w, reason, http.StatusConflict)
		return
	}
	out := map[string]string{"target": key}
	if r.admin != nil {
		rows, err := r.admin.ListDevices(auth.OwnerNamespace)
		if err != nil {
			http.Error(w, "device lookup failed", http.StatusServiceUnavailable)
			return
		}
		for _, row := range rows {
			if row["name"] != auth.Device || row["owner"] != auth.OwnerNamespace {
				continue
			}
			if legacy, _ := row["legacy_name"].(string); legacy != "" {
				out["legacy_target"] = auth.OwnerNamespace + "/" + legacy
			}
			break
		}
	}
	writeJSON(w, out)
}

// Legacy agents cannot claim a UUID route or resurrect a migrated hostname.
func (r *Relay) allowLegacyRegistration(ns, device string) error {
	if !validDeviceName(device) || transport.ValidDeviceID(device) {
		return fmt.Errorf("device ID registration required")
	}
	if p, ok := r.admin.(*PGStore); ok {
		var promoted bool
		err := p.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM devices WHERE owner_namespace=$1 AND uses_device_id AND legacy_name=$2)`, ns, device).Scan(&promoted)
		if err != nil {
			return err
		}
		if promoted {
			return fmt.Errorf("device already upgraded; use an agent with device ID support")
		}
	}
	return nil
}
