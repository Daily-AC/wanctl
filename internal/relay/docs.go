package relay

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"wanctl/internal/protocol"
)

// DocGroup is one sidebar section.
type DocGroup = protocol.DocGroup

// DocArticle is one document. Body is markdown.
type DocArticle = protocol.DocArticle

// DocsStore is the persistence surface for the docs site.
type DocsStore interface {
	Tree() ([]DocGroup, error)
	Article(slug string) (*DocArticle, error)
	UpsertGroup(g DocGroup) (DocGroup, error)
	DeleteGroup(id int) error
	UpsertArticle(a DocArticle, author string) (DocArticle, error)
	DeleteArticle(slug string) error
}

// SetDocs installs the docs store.
func (r *Relay) SetDocs(d DocsStore) { r.docs = d }

func (r *Relay) registerDocs(mux *http.ServeMux) {
	mux.HandleFunc("/docs/tree.json", r.handleDocsTree)
	mux.HandleFunc("/docs/", r.handleDocsArticle) // GET /docs/<slug>.json
	mux.HandleFunc("/docs/groups", r.docsNSHandler(r.docsUpsertGroup))
	mux.HandleFunc("/docs/groups/delete", r.docsNSHandler(r.docsDeleteGroup))
	mux.HandleFunc("/docs/articles", r.docsNSHandler(r.docsUpsertArticle))
	mux.HandleFunc("/docs/articles/delete", r.docsNSHandler(r.docsDeleteArticle))
}

func (r *Relay) requireDocs(w http.ResponseWriter) bool {
	if r.docs == nil {
		http.Error(w, "docs not configured", http.StatusServiceUnavailable)
		return false
	}
	return true
}

// --- public read ---

func (r *Relay) handleDocsTree(w http.ResponseWriter, req *http.Request) {
	if !r.requireDocs(w) {
		return
	}
	groups, err := r.docs.Tree()
	writeJSONOrError(w, map[string]any{"groups": groups}, err)
}

func (r *Relay) handleDocsArticle(w http.ResponseWriter, req *http.Request) {
	if !r.requireDocs(w) {
		return
	}
	rest := strings.TrimPrefix(req.URL.Path, "/docs/")
	if rest == "" || rest == "tree.json" {
		http.NotFound(w, req)
		return
	}
	slug, ok := strings.CutSuffix(rest, ".json")
	if !ok {
		http.NotFound(w, req)
		return
	}
	a, err := r.docs.Article(slug)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if a == nil {
		http.NotFound(w, req)
		return
	}
	writeJSON(w, a)
}

// docsWriteAllowed restricts namespace-token docs edits to admins when an
// admission store is configured; without one, any valid namespace token may edit.
func (r *Relay) docsWriteAllowed(ns string) bool {
	if r.admin == nil {
		return true
	}
	role, err := r.admin.RoleForNamespace(ns)
	return err == nil && role == "admin"
}

func (r *Relay) docsNSHandler(fn func(http.ResponseWriter, *http.Request, string)) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodPost {
			http.Error(w, "POST only", http.StatusMethodNotAllowed)
			return
		}
		ns, ok := r.auth(w, req)
		if !ok {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if !r.docsWriteAllowed(ns) {
			http.Error(w, "docs are editable by admins only", http.StatusForbidden)
			return
		}
		fn(w, req, ns)
	}
}

// --- shared upsert/delete helpers (used by both NS and admin-secret paths) ---

func (r *Relay) docsUpsertGroup(w http.ResponseWriter, req *http.Request, author string) {
	if !r.requireDocs(w) {
		return
	}
	var body DocGroup
	if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	if body.Slug == "" || body.Title == "" {
		http.Error(w, "slug and title required", http.StatusBadRequest)
		return
	}
	out, err := r.docs.UpsertGroup(body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if r.audit != nil {
		r.audit.Audit(author, "", "docs:group:upsert:"+out.Slug)
	}
	writeJSON(w, out)
}

func (r *Relay) docsDeleteGroup(w http.ResponseWriter, req *http.Request, _ string) {
	if !r.requireDocs(w) {
		return
	}
	var body struct {
		ID   int    `json:"id"`
		Slug string `json:"slug"`
	}
	json.NewDecoder(req.Body).Decode(&body)
	if body.ID == 0 && body.Slug == "" {
		http.Error(w, "id or slug required", http.StatusBadRequest)
		return
	}
	if body.ID == 0 {
		groups, err := r.docs.Tree()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		for _, g := range groups {
			if g.Slug == body.Slug {
				body.ID = g.ID
				break
			}
		}
	}
	if body.ID == 0 {
		http.NotFound(w, req)
		return
	}
	if err := r.docs.DeleteGroup(body.ID); err != nil {
		if errors.Is(err, ErrDocsGroupHasArticles) {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (r *Relay) docsUpsertArticle(w http.ResponseWriter, req *http.Request, author string) {
	if !r.requireDocs(w) {
		return
	}
	var body DocArticle
	if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	if body.Slug == "" || body.Title == "" {
		http.Error(w, "slug and title required", http.StatusBadRequest)
		return
	}
	out, err := r.docs.UpsertArticle(body, author)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if r.audit != nil {
		r.audit.Audit(author, "", "docs:article:upsert:"+out.Slug)
	}
	out.Body = "" // omit body in upsert response
	writeJSON(w, out)
}

func (r *Relay) docsDeleteArticle(w http.ResponseWriter, req *http.Request, _ string) {
	if !r.requireDocs(w) {
		return
	}
	var body struct {
		Slug string `json:"slug"`
	}
	json.NewDecoder(req.Body).Decode(&body)
	if body.Slug == "" {
		http.Error(w, "slug required", http.StatusBadRequest)
		return
	}
	writeStatusOrError(w, http.StatusOK, r.docs.DeleteArticle(body.Slug))
}

// ErrDocsGroupHasArticles is returned by DeleteGroup when articles still reference the group.
var ErrDocsGroupHasArticles = errors.New("group has articles; reassign or delete them first")
