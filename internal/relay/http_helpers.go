package relay

import (
	"net/http"

	"wanctl/internal/relay/httpkit"
)

func methodNotAllowed(w http.ResponseWriter, allow ...string) { httpkit.MethodNotAllowed(w, allow...) }
func requireMethod(w http.ResponseWriter, req *http.Request, methods ...string) bool {
	return httpkit.RequireMethod(w, req, methods...)
}
func (r *Relay) requireSecret(w http.ResponseWriter, req *http.Request) bool {
	return httpkit.RequireSecret(w, req, r.adminSecret)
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
	return httpkit.RequireStore[T](w, store, msg)
}
func decodeJSON(w http.ResponseWriter, req *http.Request, dst any) bool {
	return httpkit.DecodeJSON(w, req, dst)
}
func decodeJSONLimited(w http.ResponseWriter, req *http.Request, maxBytes int64, dst any) error {
	return httpkit.DecodeJSONLimited(w, req, maxBytes, dst)
}
func peekJSONBody(req *http.Request, dst any) error { return httpkit.PeekJSONBody(req, dst) }
func decodeNamespace(w http.ResponseWriter, req *http.Request) (string, bool) {
	return httpkit.DecodeNamespace(w, req)
}
func requireQueryParam(w http.ResponseWriter, req *http.Request, name string) (string, bool) {
	return httpkit.RequireQueryParam(w, req, name)
}
func writeErrorToken(w http.ResponseWriter, status int, token string) {
	httpkit.WriteErrorToken(w, status, token)
}
func writeJSON(w http.ResponseWriter, v any)        { httpkit.WriteJSON(w, v) }
func writeJSONNoStore(w http.ResponseWriter, v any) { httpkit.WriteJSONNoStore(w, v) }
func writeJSONOrError(w http.ResponseWriter, v any, err error) {
	httpkit.WriteJSONOrError(w, v, err)
}
func writeStatusOrError(w http.ResponseWriter, status int, err error) {
	httpkit.WriteStatusOrError(w, status, err)
}
func publicOrigin() string                           { return httpkit.PublicOrigin() }
func queryParam(rawQuery, key string) (string, bool) { return httpkit.QueryParam(rawQuery, key) }
