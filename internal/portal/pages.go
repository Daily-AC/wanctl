package portal

import (
	"bytes"
	"html/template"
	"net/http"
	"net/url"
)

var pages = template.Must(template.ParseFS(assets, "web/login.html", "web/pending.html", "web/email.html", "web/email-confirm.html", "web/enroll.html", "web/delegation.html", "web/delegation-error.html", "web/webfetch-connect.html", "web/webfetch-help.html", "web/oauth.html"))

// render buffers the rendered template before writing so mid-template errors
// return 500 instead of truncated 200 HTML.
func (s *Server) render(w http.ResponseWriter, name string, data map[string]any) {
	s.renderStatus(w, http.StatusOK, name, data)
}

func (s *Server) renderStatus(w http.ResponseWriter, status int, name string, data map[string]any) {
	if data == nil {
		data = map[string]any{}
	}
	data["V"] = assetVersion
	var buf bytes.Buffer
	if err := pages.ExecuteTemplate(&buf, name, data); err != nil {
		http.Error(w, "page template error: "+err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	w.Write(buf.Bytes())
}

func (s *Server) publicHost(r *http.Request) string {
	return urlHost(s.requestOrigin(r), r.Host)
}

// validMobileState checks the UUID nonce binding a returned enrollment code to
// a login initiated on that phone (fixed wanctl://enroll scheme only).
func validMobileState(state string) bool {
	if len(state) != 36 {
		return false
	}
	for i, c := range state {
		if i == 8 || i == 13 || i == 18 || i == 23 {
			if c != '-' {
				return false
			}
			continue
		}
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

func mobileReturnURL(state, code string) template.URL {
	if !validMobileState(state) || code == "" {
		return ""
	}
	q := url.Values{"state": {state}, "code": {code}}
	return template.URL("wanctl://enroll?" + q.Encode())
}
