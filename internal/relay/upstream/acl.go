package upstream

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"wanctl/internal/protocol"
)

const (
	aclCacheTTL      = 15 * time.Second
	disabledCacheTTL = 15 * time.Second
)

func (u *Store) doAdminJSON(method, path string, in any, out any) (int, string, error) {
	var bodyReader io.Reader
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return 0, "", err
		}
		bodyReader = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, u.url+path, bodyReader)
	if err != nil {
		return 0, "", err
	}
	req.Header.Set("X-Admin-Secret", u.secret)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := u.hc.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()

	rawBody, err := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
	if err != nil {
		return resp.StatusCode, "", err
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 && out != nil && len(bytes.TrimSpace(rawBody)) > 0 {
		if err := json.Unmarshal(rawBody, out); err != nil {
			return resp.StatusCode, strings.TrimSpace(string(rawBody)), err
		}
	}
	return resp.StatusCode, strings.TrimSpace(string(rawBody)), nil
}

// Invalidate drops cached token, disabled-account, and ACL entries matching
// namespace and/or tokenHash. Empty args clear all cached entries.
func (u *Store) Invalidate(namespace, tokenHash string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.gen++
	if namespace == "" && tokenHash == "" {
		clear(u.cache)
		clear(u.disabledCache)
		clear(u.aclCache)
		return
	}
	for tok, e := range u.cache {
		if (namespace != "" && e.ns == namespace) || (tokenHash != "" && HashToken(tok) == tokenHash) {
			delete(u.cache, tok)
		}
	}
	if namespace != "" {
		delete(u.disabledCache, namespace)
		for k := range u.aclCache {
			if k.callerNS == namespace || k.targetNS == namespace {
				delete(u.aclCache, k)
			}
		}
	}
}

// AccountDisabled queries upstream GET /admin/users/disable?namespace=... with
// a short TTL cache (invalidated immediately via Invalidate).
func (u *Store) AccountDisabled(namespace string) (*time.Time, bool, error) {
	namespace = strings.TrimSpace(namespace)
	if namespace == "" {
		return nil, false, nil
	}
	for attempt := range 2 {
		u.mu.Lock()
		if e, ok := u.disabledCache[namespace]; ok && time.Now().Before(e.expiry) {
			u.mu.Unlock()
			return e.at, e.found, nil
		}
		gen := u.gen
		u.mu.Unlock()

		path := "/admin/users/disable?namespace=" + url.QueryEscape(namespace)
		var out struct {
			Disabled   *bool      `json:"disabled"`
			DisabledAt *time.Time `json:"disabled_at"`
		}
		status, msg, err := u.doAdminJSON(http.MethodGet, path, nil, &out)
		if err != nil {
			return nil, false, err
		}
		if status == http.StatusNotFound ||
			(status == http.StatusServiceUnavailable &&
				(msg == "Postgres admin store is not configured" ||
					msg == "this admin store cannot disable accounts")) {
			u.mu.Lock()
			sameGen := u.gen == gen
			if sameGen {
				u.disabledCache[namespace] = disabledEntry{at: nil, found: false, expiry: time.Now().Add(disabledCacheTTL)}
			}
			u.mu.Unlock()
			if !sameGen {
				if attempt == 0 {
					continue
				}
				return nil, false, fmt.Errorf("upstream account-disabled invalidated during lookup")
			}
			return nil, false, nil
		}
		if status != http.StatusOK {
			return nil, false, fmt.Errorf("upstream account-disabled (%d): %s", status, msg)
		}
		if out.Disabled == nil {
			return nil, false, fmt.Errorf("upstream account-disabled: missing disabled boolean in 200 response")
		}
		var at *time.Time
		if *out.Disabled {
			if out.DisabledAt != nil {
				t := *out.DisabledAt
				at = &t
			} else {
				t := time.Now().UTC()
				at = &t
			}
		}
		u.mu.Lock()
		sameGen := u.gen == gen
		if sameGen {
			u.disabledCache[namespace] = disabledEntry{at: at, found: true, expiry: time.Now().Add(disabledCacheTTL)}
		}
		u.mu.Unlock()
		if !sameGen && at == nil {
			if attempt == 0 {
				continue
			}
			return nil, false, fmt.Errorf("upstream account-disabled invalidated during lookup")
		}
		return at, true, nil
	}
	return nil, false, fmt.Errorf("upstream account-disabled invalidated during lookup")
}

// TokenAccountDisabled reports whether token belongs to a disabled account via
// /admin/tokens/inspect (403 account-disabled) or /admin/nodes/token-disabled.
func (u *Store) TokenAccountDisabled(token string) bool {
	if token == "" || RestrictedToken(token) {
		return false
	}
	resp, err := u.postAdmin("/admin/tokens/inspect", token)
	if err != nil {
		return false
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
	resp.Body.Close()
	if resp.StatusCode == http.StatusForbidden {
		if strings.Contains(string(body), "account-disabled") {
			u.cacheDelete(token)
			return true
		}
		return false
	}
	if resp.StatusCode == http.StatusOK {
		var a struct {
			Namespace string `json:"namespace"`
		}
		if json.Unmarshal(body, &a) == nil && a.Namespace != "" {
			at, _, err := u.AccountDisabled(a.Namespace)
			return err == nil && at != nil
		}
		return false
	}
	if resp.StatusCode == http.StatusNotFound {
		var out struct {
			Disabled bool `json:"disabled"`
		}
		status, _, err := u.doAdminJSON(http.MethodPost, "/admin/nodes/token-disabled", map[string]string{"token": token}, &out)
		if err == nil && status == http.StatusOK {
			if out.Disabled {
				u.cacheDelete(token)
			}
			return out.Disabled
		}
	}
	return false
}

// ACLGrant checks whether callerNS holds a live share grant for targetNS/device
// via upstream POST /admin/acl/check. Fails closed on error.
func (u *Store) ACLGrant(callerNS, targetNS, device string) (manage bool, ok bool) {
	key := aclCacheKey{callerNS: callerNS, targetNS: targetNS, device: device}
	for attempt := range 2 {
		u.mu.Lock()
		if e, hit := u.aclCache[key]; hit && time.Now().Before(e.expiry) {
			u.mu.Unlock()
			return e.manage, e.allowed
		}
		gen := u.gen
		u.mu.Unlock()

		var out protocol.NodeACLCheckResponse
		status, _, err := u.doAdminJSON(http.MethodPost, "/admin/acl/check", protocol.NodeACLCheckRequest{
			CallerNamespace: callerNS,
			TargetNamespace: targetNS,
			Device:          device,
		}, &out)
		if err != nil || status != http.StatusOK {
			return false, false
		}
		u.mu.Lock()
		sameGen := u.gen == gen
		if sameGen {
			u.aclCache[key] = aclEntry{allowed: out.Allowed, manage: out.Manage, expiry: time.Now().Add(aclCacheTTL)}
		}
		u.mu.Unlock()
		if !sameGen && out.Allowed {
			if attempt == 0 {
				continue
			}
			return false, false
		}
		return out.Manage, out.Allowed
	}
	return false, false
}

// RegisterDevice proxies device registration and legacy promotion checks to
// upstream POST /admin/nodes/register-device.
func (u *Store) RegisterDevice(req protocol.NodeRegisterDeviceRequest) (bool, error) {
	var out protocol.NodeRegisterDeviceResponse
	status, msg, err := u.doAdminJSON(http.MethodPost, "/admin/nodes/register-device", req, &out)
	if err != nil {
		return false, err
	}
	if status != http.StatusOK {
		if msg == "" {
			msg = fmt.Sprintf("device registration failed (%d)", status)
		}
		return false, fmt.Errorf("%s", msg)
	}
	return out.Created, nil
}

// ResolveTarget proxies device alias/target resolution to upstream
// POST /admin/devices/resolve-target.
func (u *Store) ResolveTarget(namespace, target string) (string, bool, error) {
	var out protocol.NodeResolveTargetResponse
	status, msg, err := u.doAdminJSON(http.MethodPost, "/admin/devices/resolve-target", protocol.NodeResolveTargetRequest{
		Namespace: namespace,
		Target:    target,
	}, &out)
	if err != nil {
		return "", false, err
	}
	if status == http.StatusNotFound {
		return "", false, nil
	}
	if status != http.StatusOK {
		if msg == "" {
			msg = fmt.Sprintf("resolve target failed (%d)", status)
		}
		return "", false, fmt.Errorf("%s", msg)
	}
	return out.Device, out.Found, nil
}

// ResolveNode delegates cross-node /resolve to upstream POST /admin/nodes/resolve.
func (u *Store) ResolveNode(req protocol.NodeResolveRequest) (protocol.NodeResolveResponse, int, string, error) {
	var out protocol.NodeResolveResponse
	status, msg, err := u.doAdminJSON(http.MethodPost, "/admin/nodes/resolve", req, &out)
	if err != nil {
		return protocol.NodeResolveResponse{}, 0, "", err
	}
	return out, status, msg, nil
}

// FetchDirectory fetches the node directory from upstream GET /admin/nodes/directory.
func (u *Store) FetchDirectory() (protocol.NodeDirectory, int, error) {
	var out protocol.NodeDirectory
	status, _, err := u.doAdminJSON(http.MethodGet, "/admin/nodes/directory", nil, &out)
	return out, status, err
}

// FetchPeers fetches merged fleet peers/aliases/shared devices for namespace from
// upstream GET /admin/nodes/peers.
func (u *Store) FetchPeers(namespace string) (json.RawMessage, int, error) {
	req, err := http.NewRequest(http.MethodGet, u.url+"/admin/nodes/peers?namespace="+url.QueryEscape(namespace), nil)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("X-Admin-Secret", u.secret)
	resp, err := u.hc.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 512<<10))
	if err != nil {
		return nil, resp.StatusCode, err
	}
	return json.RawMessage(raw), resp.StatusCode, nil
}
