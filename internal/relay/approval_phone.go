package relay

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"time"
)

// ApprovalPhone is a namespace's designated approval phone (ADR 0015).
type ApprovalPhone struct {
	Namespace string    `json:"namespace,omitempty"`
	Device    string    `json:"device"`
	UpdatedAt time.Time `json:"updated_at"`
}

// ApprovalPhoneStore persists the designation (optional like DeviceAliasStore).
type ApprovalPhoneStore interface {
	ApprovalPhone(namespace string) (ApprovalPhone, error)
	ListApprovalPhones() ([]ApprovalPhone, error)
	SetApprovalPhone(namespace, device string) (ApprovalPhone, error)
}

func (p *PGStore) ApprovalPhone(namespace string) (ApprovalPhone, error) {
	out := ApprovalPhone{Namespace: namespace}
	found, err := optionalRow(p.db.QueryRow(
		`SELECT device, updated_at FROM approval_phone WHERE namespace = $1`, namespace,
	).Scan(&out.Device, &out.UpdatedAt))
	if !found || err != nil {
		return ApprovalPhone{}, err
	}
	return out, nil
}

func (p *PGStore) ListApprovalPhones() ([]ApprovalPhone, error) {
	return scanRows(p.db, func(r rowScanner) (ApprovalPhone, error) {
		var ph ApprovalPhone
		return ph, r.Scan(&ph.Namespace, &ph.Device, &ph.UpdatedAt)
	}, `SELECT namespace, device, updated_at FROM approval_phone ORDER BY namespace`)
}

// SetApprovalPhone designates an owned device, or clears when device is empty.
func (p *PGStore) SetApprovalPhone(namespace, device string) (ApprovalPhone, error) {
	if device == "" {
		_, err := p.db.Exec(`DELETE FROM approval_phone WHERE namespace = $1`, namespace)
		return ApprovalPhone{}, err
	}
	out := ApprovalPhone{Namespace: namespace}
	err := p.db.QueryRow(
		`INSERT INTO approval_phone (namespace, device)
		 SELECT owner_namespace, device_id FROM devices
		  WHERE owner_namespace = $1 AND device_id = $2
		 ON CONFLICT (namespace) DO UPDATE
		   SET device = EXCLUDED.device, updated_at = now()
		 RETURNING device, updated_at`, namespace, device,
	).Scan(&out.Device, &out.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return ApprovalPhone{}, ErrDeviceNotFound
	}
	return out, err
}

func (r *Relay) adminApprovalPhone(w http.ResponseWriter, req *http.Request) {
	if !r.requireAdmin(w, req) {
		return
	}
	store, ok := requireStore[ApprovalPhoneStore](w, r.admin, "approval phones are not supported by the admin store")
	if !ok {
		return
	}
	switch req.Method {
	case http.MethodGet:
		if ns := req.URL.Query().Get("namespace"); ns == "" {
			out, err := store.ListApprovalPhones()
			writeJSONOrError(w, map[string]any{"phones": out}, err)
		} else {
			out, err := store.ApprovalPhone(ns)
			writeJSONOrError(w, out, err)
		}
	case http.MethodPost:
		var body struct {
			Namespace string `json:"namespace"`
			Device    string `json:"device"`
		}
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil || body.Namespace == "" {
			http.Error(w, "namespace required", http.StatusBadRequest)
			return
		}
		out, err := store.SetApprovalPhone(body.Namespace, body.Device)
		switch {
		case errors.Is(err, ErrDeviceNotFound):
			writeErrorToken(w, http.StatusNotFound, ErrDeviceNotFound.Error())
		default:
			writeJSONOrError(w, out, err)
		}
	default:
		methodNotAllowed(w, http.MethodGet, http.MethodPost)
	}
}
