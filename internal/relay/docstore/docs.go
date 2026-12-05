// Package docstore implements the relay's documentation HTTP endpoints and
// Postgres persistence queries.
package docstore

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"wanctl/internal/protocol"
	"wanctl/internal/relay/httpkit"
)

// ErrGroupHasArticles is returned by DeleteGroup when articles still reference the group.
var ErrGroupHasArticles = errors.New("group has articles; reassign or delete them first")

// Store is the persistence surface for the docs site.
type Store interface {
	Tree() ([]protocol.DocGroup, error)
	Article(slug string) (*protocol.DocArticle, error)
	UpsertGroup(g protocol.DocGroup) (protocol.DocGroup, error)
	DeleteGroup(id int) error
	UpsertArticle(a protocol.DocArticle, author string) (protocol.DocArticle, error)
	DeleteArticle(slug string) error
}

// Config injects relay store, auth, role check, and audit callbacks.
type Config struct {
	Store        func() Store
	Auth         func(http.ResponseWriter, *http.Request) (string, bool)
	WriteAllowed func(ns string) bool
	Audit        func(author, event string)
}

// Handler serves public read and authenticated write documentation endpoints.
type Handler struct {
	cfg Config
}

// NewHandler constructs a docs Handler from cfg.
func NewHandler(cfg Config) *Handler { return &Handler{cfg: cfg} }

// Register mounts the /docs/* routes on mux.
func (h *Handler) Register(mux *http.ServeMux) {
	mux.HandleFunc("/docs/tree.json", h.HandleTree)
	mux.HandleFunc("/docs/", h.HandleArticle) // GET /docs/<slug>.json
	mux.HandleFunc("/docs/groups", h.nsHandler(h.UpsertGroup))
	mux.HandleFunc("/docs/groups/delete", h.nsHandler(h.DeleteGroup))
	mux.HandleFunc("/docs/articles", h.nsHandler(h.UpsertArticle))
	mux.HandleFunc("/docs/articles/delete", h.nsHandler(h.DeleteArticle))
}

func (h *Handler) requireStore(w http.ResponseWriter) (Store, bool) {
	var s Store
	if h.cfg.Store != nil {
		s = h.cfg.Store()
	}
	if s == nil {
		http.Error(w, "docs not configured", http.StatusServiceUnavailable)
		return nil, false
	}
	return s, true
}

func (h *Handler) audit(author, event string) {
	if h.cfg.Audit != nil {
		h.cfg.Audit(author, event)
	}
}

func (h *Handler) HandleTree(w http.ResponseWriter, _ *http.Request) {
	s, ok := h.requireStore(w)
	if !ok {
		return
	}
	groups, err := s.Tree()
	httpkit.WriteJSONOrError(w, map[string]any{"groups": groups}, err)
}

func (h *Handler) HandleArticle(w http.ResponseWriter, req *http.Request) {
	s, ok := h.requireStore(w)
	if !ok {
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
	a, err := s.Article(slug)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if a == nil {
		http.NotFound(w, req)
		return
	}
	httpkit.WriteJSON(w, a)
}

func (h *Handler) nsHandler(fn func(http.ResponseWriter, *http.Request, string)) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodPost {
			http.Error(w, "POST only", http.StatusMethodNotAllowed)
			return
		}
		ns, ok := h.cfg.Auth(w, req)
		if !ok {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if h.cfg.WriteAllowed != nil && !h.cfg.WriteAllowed(ns) {
			http.Error(w, "docs are editable by admins only", http.StatusForbidden)
			return
		}
		fn(w, req, ns)
	}
}

func (h *Handler) UpsertGroup(w http.ResponseWriter, req *http.Request, author string) {
	s, ok := h.requireStore(w)
	if !ok {
		return
	}
	var body protocol.DocGroup
	if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	if body.Slug == "" || body.Title == "" {
		http.Error(w, "slug and title required", http.StatusBadRequest)
		return
	}
	out, err := s.UpsertGroup(body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	h.audit(author, "docs:group:upsert:"+out.Slug)
	httpkit.WriteJSON(w, out)
}

func (h *Handler) DeleteGroup(w http.ResponseWriter, req *http.Request, _ string) {
	s, ok := h.requireStore(w)
	if !ok {
		return
	}
	var body struct {
		ID   int    `json:"id"`
		Slug string `json:"slug"`
	}
	_ = json.NewDecoder(req.Body).Decode(&body)
	if body.ID == 0 && body.Slug == "" {
		http.Error(w, "id or slug required", http.StatusBadRequest)
		return
	}
	if body.ID == 0 {
		groups, err := s.Tree()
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
	if err := s.DeleteGroup(body.ID); err != nil {
		if errors.Is(err, ErrGroupHasArticles) {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (h *Handler) UpsertArticle(w http.ResponseWriter, req *http.Request, author string) {
	s, ok := h.requireStore(w)
	if !ok {
		return
	}
	var body protocol.DocArticle
	if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	if body.Slug == "" || body.Title == "" {
		http.Error(w, "slug and title required", http.StatusBadRequest)
		return
	}
	out, err := s.UpsertArticle(body, author)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	h.audit(author, "docs:article:upsert:"+out.Slug)
	out.Body = "" // omit body in upsert response
	httpkit.WriteJSON(w, out)
}

func (h *Handler) DeleteArticle(w http.ResponseWriter, req *http.Request, _ string) {
	s, ok := h.requireStore(w)
	if !ok {
		return
	}
	var body struct {
		Slug string `json:"slug"`
	}
	_ = json.NewDecoder(req.Body).Decode(&body)
	if body.Slug == "" {
		http.Error(w, "slug required", http.StatusBadRequest)
		return
	}
	httpkit.WriteStatusOrError(w, http.StatusOK, s.DeleteArticle(body.Slug))
}
