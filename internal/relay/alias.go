package relay

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"wanctl/internal/transport"
)

var (
	ErrAliasInvalid       = errors.New("alias_invalid")
	ErrAliasTaken         = errors.New("alias_taken")
	ErrAliasShadowsDevice = errors.New("alias_shadows_device")
	ErrDeviceNotFound     = errors.New("device_not_found")
)

type DeviceAlias struct {
	Name  string `json:"name"`
	Alias string `json:"alias"`
}

// DeviceAliasStore is optional so static-token relays stay database-free.
type DeviceAliasStore interface {
	SetDeviceAlias(namespace, device, alias string) (DeviceAlias, error)
	ResolveDeviceTarget(namespace, target string) (string, bool)
	ListDeviceAliases(namespace string) (map[string]string, error)
}

func normalizeDeviceAlias(alias string) (string, error) {
	alias = strings.TrimSpace(alias)
	if alias == "" {
		return "", nil
	}
	if !cleanLabel(alias) || utf8.RuneCountInString(alias) > 40 {
		return "", ErrAliasInvalid
	}
	return alias, nil
}

// cleanLabel accepts valid UTF-8 with no '/' separator and no control characters.
func cleanLabel(s string) bool {
	if !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if r == '/' || unicode.IsControl(r) {
			return false
		}
	}
	return true
}

func validDeviceName(name string) bool {
	return name != "" && len(name) <= 255 && cleanLabel(name)
}

func (p *PGStore) SetDeviceAlias(namespace, device, alias string) (DeviceAlias, error) {
	alias, err := normalizeDeviceAlias(alias)
	if err != nil {
		return DeviceAlias{}, err
	}
	var row *sql.Row
	if alias == "" {
		row = p.db.QueryRow(
			`UPDATE devices SET alias = NULL
			  WHERE owner_namespace = $1 AND device_id = $2
			  RETURNING device_id, COALESCE(alias,'')`, namespace, device)
	} else {
		row = p.db.QueryRow(
			`UPDATE devices SET alias = $3
			  WHERE owner_namespace = $1 AND device_id = $2
			  RETURNING device_id, alias`, namespace, device, alias)
	}
	var out DeviceAlias
	err = row.Scan(&out.Name, &out.Alias)
	if errors.Is(err, sql.ErrNoRows) {
		return DeviceAlias{}, ErrDeviceNotFound
	}
	return out, err
}

func (p *PGStore) ResolveDeviceTarget(namespace, target string) (string, bool) {
	id, err := p.ResolveDeviceTargetStrict(namespace, target)
	return id, err == nil
}

// ResolveDeviceTargetStrict prefers the immutable device_id, then a unique
// display name or case-insensitive alias (including offline devices).
func (p *PGStore) ResolveDeviceTargetStrict(namespace, target string) (string, error) {
	matches, err := scanRows(p.db, scanString, `SELECT device_id FROM devices WHERE owner_namespace=$1
 AND (device_id=$2 OR display_name=$2 OR lower(alias)=lower($2))
 ORDER BY CASE WHEN device_id=$2 THEN 0 ELSE 1 END`, namespace, target)
	if err != nil {
		return "", err
	}
	if len(matches) > 0 && matches[0] == target && transport.ValidDeviceID(target) {
		return target, nil
	}
	if len(matches) > 1 {
		return "", fmt.Errorf("ambiguous device name; use a device ID")
	}
	if len(matches) == 1 {
		return matches[0], nil
	}
	return "", ErrDeviceNotFound
}

func (p *PGStore) ListDeviceAliases(namespace string) (map[string]string, error) {
	pairs, err := scanRows(p.db, func(r rowScanner) (DeviceAlias, error) {
		var a DeviceAlias
		return a, r.Scan(&a.Name, &a.Alias)
	}, `SELECT device_id, COALESCE(alias, NULLIF(display_name,''), device_id) FROM devices
		  WHERE owner_namespace = $1`, namespace)
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(pairs))
	for _, a := range pairs {
		out[a.Name] = a.Alias
	}
	return out, nil
}
