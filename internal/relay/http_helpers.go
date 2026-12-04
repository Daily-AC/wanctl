package relay

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
)

func methodNotAllowed(w http.ResponseWriter, allow ...string) {
	if len(allow) > 0 {
		w.Header().Set("Allow", strings.Join(allow, ", "))
	}
	http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
}

func requireMethod(w http.ResponseWriter, req *http.Request, methods ...string) bool {
	if slices.Contains(methods, req.Method) {
		return true
	}
	methodNotAllowed(w, methods...)
	return false
}

func (r *Relay) requireSecret(w http.ResponseWriter, req *http.Request) bool {
	if !r.secretOK(req) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return false
	}
	return true
}

func (r *Relay) requireAdmin(w http.ResponseWriter, req *http.Request) bool {
	if !r.adminOK(req) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return false
	}
	return true
}

func (r *Relay) requireAdminStore(w http.ResponseWriter, req *http.Request) bool {
	if !r.requireSecret(w, req) {
		return false
	}
	if r.admin == nil {
		http.Error(w, "Postgres admin store is not configured", http.StatusServiceUnavailable)
		return false
	}
	return true
}

func requireStore[T any](w http.ResponseWriter, store any, msg string) (T, bool) {
	s, ok := store.(T)
	if !ok {
		http.Error(w, msg, http.StatusServiceUnavailable)
	}
	return s, ok
}

func decodeJSON(w http.ResponseWriter, req *http.Request, dst any) bool {
	if err := json.NewDecoder(req.Body).Decode(dst); err != nil {
		http.Error(w, "invalid JSON body", http.StatusBadRequest)
		return false
	}
	return true
}

func decodeJSONLimited(w http.ResponseWriter, req *http.Request, maxBytes int64, dst any) error {
	var body io.Reader = req.Body
	if maxBytes > 0 {
		body = http.MaxBytesReader(w, req.Body, maxBytes)
	}
	return json.NewDecoder(body).Decode(dst)
}

func peekJSONBody(req *http.Request, dst any) error {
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

func decodeNamespace(w http.ResponseWriter, req *http.Request) (string, bool) {
	var body struct {
		Namespace string `json:"namespace"`
	}
	if err := json.NewDecoder(req.Body).Decode(&body); err != nil || strings.TrimSpace(body.Namespace) == "" {
		http.Error(w, "invalid JSON body", http.StatusBadRequest)
		return "", false
	}
	return strings.TrimSpace(body.Namespace), true
}

func requireQueryParam(w http.ResponseWriter, req *http.Request, name string) (string, bool) {
	v := strings.TrimSpace(req.URL.Query().Get(name))
	if v == "" {
		http.Error(w, name+" required", http.StatusBadRequest)
		return "", false
	}
	return v, true
}

func writeErrorToken(w http.ResponseWriter, status int, token string) {
	w.WriteHeader(status)
	_, _ = io.WriteString(w, token)
}

func writeJSONNoStore(w http.ResponseWriter, v any) {
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, v)
}

func writeJSONOrError(w http.ResponseWriter, v any, err error) {
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, v)
}

func writeStatusOrError(w http.ResponseWriter, status int, err error) {
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.WriteHeader(status)
}
