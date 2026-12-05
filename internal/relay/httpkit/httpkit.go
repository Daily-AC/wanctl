// Package httpkit provides shared control-plane HTTP helpers and a zero-alloc
// query parameter extractor for the relay packages.
package httpkit

import (
	"bytes"
	"crypto/subtle"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
)

// MethodNotAllowed writes HTTP 405 with an optional Allow header.
func MethodNotAllowed(w http.ResponseWriter, allow ...string) {
	if len(allow) > 0 {
		w.Header().Set("Allow", strings.Join(allow, ", "))
	}
	http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
}

// RequireMethod verifies req.Method is in methods or responds with 405.
func RequireMethod(w http.ResponseWriter, req *http.Request, methods ...string) bool {
	if slices.Contains(methods, req.Method) {
		return true
	}
	MethodNotAllowed(w, methods...)
	return false
}

// SecretOK performs a constant-time check of the X-Admin-Secret header.
func SecretOK(req *http.Request, secret string) bool {
	if secret == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(req.Header.Get("X-Admin-Secret")), []byte(secret)) == 1
}

// RequireSecret checks X-Admin-Secret against secret or writes 403 forbidden.
func RequireSecret(w http.ResponseWriter, req *http.Request, secret string) bool {
	if !SecretOK(req, secret) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return false
	}
	return true
}

// RequireStore asserts store implements T or writes HTTP 503 with msg.
func RequireStore[T any](w http.ResponseWriter, store any, msg string) (T, bool) {
	s, ok := store.(T)
	if !ok {
		http.Error(w, msg, http.StatusServiceUnavailable)
	}
	return s, ok
}

// DecodeJSON decodes req.Body into dst or writes HTTP 400.
func DecodeJSON(w http.ResponseWriter, req *http.Request, dst any) bool {
	if err := json.NewDecoder(req.Body).Decode(dst); err != nil {
		http.Error(w, "invalid JSON body", http.StatusBadRequest)
		return false
	}
	return true
}

// DecodeJSONLimited decodes req.Body into dst capped at maxBytes when positive.
func DecodeJSONLimited(w http.ResponseWriter, req *http.Request, maxBytes int64, dst any) error {
	var body io.Reader = req.Body
	if maxBytes > 0 {
		body = http.MaxBytesReader(w, req.Body, maxBytes)
	}
	return json.NewDecoder(body).Decode(dst)
}

// PeekJSONBody decodes req.Body into dst and restores req.Body for later readers.
func PeekJSONBody(req *http.Request, dst any) error {
	if req.Body == nil {
		return io.EOF
	}
	data, err := io.ReadAll(req.Body)
	if err != nil {
		return err
	}
	req.Body = io.NopCloser(bytes.NewReader(data))
	return json.Unmarshal(data, dst)
}

// DecodeNamespace decodes a non-empty JSON {"namespace": "..."} body or writes 400.
func DecodeNamespace(w http.ResponseWriter, req *http.Request) (string, bool) {
	var body struct {
		Namespace string `json:"namespace"`
	}
	if err := json.NewDecoder(req.Body).Decode(&body); err != nil || strings.TrimSpace(body.Namespace) == "" {
		http.Error(w, "invalid JSON body", http.StatusBadRequest)
		return "", false
	}
	return strings.TrimSpace(body.Namespace), true
}

// RequireQueryParam extracts a trimmed non-empty query parameter or writes 400.
func RequireQueryParam(w http.ResponseWriter, req *http.Request, name string) (string, bool) {
	v := strings.TrimSpace(req.URL.Query().Get(name))
	if v == "" {
		http.Error(w, name+" required", http.StatusBadRequest)
		return "", false
	}
	return v, true
}

// WriteErrorToken writes status with a raw token string body (no trailing newline).
func WriteErrorToken(w http.ResponseWriter, status int, token string) {
	w.WriteHeader(status)
	_, _ = io.WriteString(w, token)
}

// WriteJSON encodes v as application/json.
func WriteJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// WriteJSONNoStore encodes v as JSON with Cache-Control: no-store.
func WriteJSONNoStore(w http.ResponseWriter, v any) {
	w.Header().Set("Cache-Control", "no-store")
	WriteJSON(w, v)
}

// WriteJSONOrError writes HTTP 500 on err or encodes v as JSON.
func WriteJSONOrError(w http.ResponseWriter, v any, err error) {
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	WriteJSON(w, v)
}

// WriteStatusOrError writes HTTP 500 on err or writes status.
func WriteStatusOrError(w http.ResponseWriter, status int, err error) {
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.WriteHeader(status)
}

// PublicOrigin returns the configured WANCTL_PUBLIC_ORIGIN (never derived from
// untrusted request headers) when it is a plain http(s) origin.
func PublicOrigin() string {
	origin := strings.TrimRight(os.Getenv("WANCTL_PUBLIC_ORIGIN"), "/")
	if origin == "" {
		return ""
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return ""
	}
	return origin
}

func needsQueryUnescape(s string) bool {
	return strings.IndexByte(s, '%') >= 0 || strings.IndexByte(s, '+') >= 0
}

// QueryParam returns the first valid value for key in rawQuery and whether key
// was present, matching url.ParseQuery semantics with zero allocations on
// unescaped hot-path parameters.
func QueryParam(rawQuery, key string) (string, bool) {
	for rawQuery != "" {
		var seg string
		if i := strings.IndexByte(rawQuery, '&'); i >= 0 {
			seg = rawQuery[:i]
			rawQuery = rawQuery[i+1:]
		} else {
			seg = rawQuery
			rawQuery = ""
		}
		if seg == "" || strings.IndexByte(seg, ';') >= 0 {
			continue
		}
		k, v := seg, ""
		if eq := strings.IndexByte(seg, '='); eq >= 0 {
			k = seg[:eq]
			v = seg[eq+1:]
		}
		if needsQueryUnescape(k) {
			uk, err := url.QueryUnescape(k)
			if err != nil || uk != key {
				continue
			}
		} else if k != key {
			continue
		}
		if needsQueryUnescape(v) {
			uv, err := url.QueryUnescape(v)
			if err != nil {
				continue
			}
			return uv, true
		}
		return v, true
	}
	return "", false
}
