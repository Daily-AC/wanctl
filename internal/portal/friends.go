package portal

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
)

// friendAction forwards a friendship mutation ({namespace: peer} -> {namespace, peer}).
func (s *Server) friendAction(action string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ns, ok := s.requireNS(w, r)
		if !ok {
			return
		}
		var in struct {
			Namespace string `json:"namespace"`
		}
		json.NewDecoder(r.Body).Decode(&in)
		peer := strings.TrimSpace(in.Namespace)
		if peer == "" {
			http.Error(w, "empty namespace", http.StatusBadRequest)
			return
		}
		s.proxyAdmin(w, http.MethodPost, "/admin/friends/"+action, nil,
			map[string]string{"namespace": ns, "peer": peer})
	}
}

func (s *Server) handleUserLookup(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireNS(w, r); !ok {
		return
	}
	target := strings.TrimSpace(r.URL.Query().Get("namespace"))
	if target == "" {
		http.Error(w, "empty namespace", http.StatusBadRequest)
		return
	}
	s.proxyAdmin(w, http.MethodGet, "/admin/users/lookup", url.Values{"namespace": {target}}, nil)
}
