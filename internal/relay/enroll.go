package relay

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"wanctl/internal/transport"
)

// Device enrollment: portal mints a short-lived, single-use in-memory code and
// the device exchanges it at /enroll/exchange for a freshly issued token.

const enrollCodeTTL = 5 * time.Minute

type enrollCode struct {
	namespace string
	portalFP  string
	expires   time.Time
}

// newEnrollCode returns a human-friendly XXXX-XXXX code (no 0/O/1/I/L).
func newEnrollCode() string {
	const alphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	b := make([]byte, 8)
	rand.Read(b)
	out := make([]byte, 0, 9)
	for i, c := range b {
		if i == 4 {
			out = append(out, '-')
		}
		out = append(out, alphabet[int(c)%len(alphabet)])
	}
	return string(out)
}

func parseMintBody(r io.Reader) (namespace, portalFP string, err error) {
	var body struct {
		Namespace string
		PortalFP  string `json:"portal_fp"`
	}
	json.NewDecoder(r).Decode(&body)
	if body.Namespace == "" {
		return "", "", errors.New("namespace required")
	}
	if body.PortalFP != "" && !transport.ValidFingerprint(body.PortalFP) {
		return "", "", errors.New("invalid portal_fp")
	}
	return body.Namespace, body.PortalFP, nil
}

// handleEnrollMint records a one-time code without issuing a DB token yet;
// the token is minted only on redemption at /enroll/exchange (SEC-C-04).
func (r *Relay) handleEnrollMint(w http.ResponseWriter, req *http.Request) {
	if !r.requireAdmin(w, req) {
		return
	}
	ns, portalFP, err := parseMintBody(req.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	code := newEnrollCode()
	r.enrollMu.Lock()
	r.purgeEnrollLocked()
	r.enrollCodes[code] = &enrollCode{namespace: ns, portalFP: portalFP, expires: time.Now().Add(enrollCodeTTL)}
	r.enrollMu.Unlock()
	writeJSON(w, map[string]any{"code": code, "expires_in": int(enrollCodeTTL.Seconds())})
}

// handleEnrollExchange trades a valid unused code for a newly issued token.
func (r *Relay) handleEnrollExchange(w http.ResponseWriter, req *http.Request) {
	var body struct{ Code string }
	json.NewDecoder(req.Body).Decode(&body)
	if body.Code == "" {
		http.Error(w, "code required", http.StatusBadRequest)
		return
	}
	r.enrollMu.Lock()
	r.purgeEnrollLocked()
	ec := r.enrollCodes[body.Code]
	if ec != nil {
		delete(r.enrollCodes, body.Code) // single-use
	}
	r.enrollMu.Unlock()
	if ec == nil || time.Now().After(ec.expires) {
		http.Error(w, "invalid or expired code", http.StatusUnauthorized)
		return
	}
	if r.admin == nil {
		http.Error(w, "no admin store", http.StatusServiceUnavailable)
		return
	}
	token, err := r.admin.IssueToken(ec.namespace, "device-enroll", 0)
	writeJSONOrError(w, map[string]string{"token": token, "namespace": ec.namespace, "portal_fp": ec.portalFP}, err)
}

func (r *Relay) purgeEnrollLocked() {
	now := time.Now()
	for k, v := range r.enrollCodes {
		if now.After(v.expires) {
			delete(r.enrollCodes, k)
		}
	}
}
