package relay

import (
	"net/http"

	"wanctl/internal/protocol"
	"wanctl/internal/relay/docstore"
)

// DocGroup is one sidebar section.
type DocGroup = protocol.DocGroup

// DocArticle is one document. Body is markdown.
type DocArticle = protocol.DocArticle

// DocsStore is the persistence surface for the docs site.
type DocsStore = docstore.Store

// ErrDocsGroupHasArticles is returned by DeleteGroup when articles still reference the group.
var ErrDocsGroupHasArticles = docstore.ErrGroupHasArticles

// SetDocs installs the docs store.
func (r *Relay) SetDocs(d DocsStore) { r.docs = d }

func (r *Relay) docsHandler() *docstore.Handler {
	return docstore.NewHandler(docstore.Config{
		Store:        func() DocsStore { return r.docs },
		Auth:         r.auth,
		WriteAllowed: r.docsWriteAllowed,
		Audit: func(author, event string) {
			if r.audit != nil {
				r.audit.Audit(author, "", event)
			}
		},
	})
}

func (r *Relay) registerDocs(mux *http.ServeMux) { r.docsHandler().Register(mux) }

// docsWriteAllowed restricts namespace-token docs edits to admins when an
// admission store is configured; without one, any valid namespace token may edit.
func (r *Relay) docsWriteAllowed(ns string) bool {
	if r.admin == nil {
		return true
	}
	role, err := r.admin.RoleForNamespace(ns)
	return err == nil && role == "admin"
}

func (r *Relay) docsUpsertGroup(w http.ResponseWriter, req *http.Request, author string) {
	r.docsHandler().UpsertGroup(w, req, author)
}
func (r *Relay) docsDeleteGroup(w http.ResponseWriter, req *http.Request, author string) {
	r.docsHandler().DeleteGroup(w, req, author)
}
func (r *Relay) docsUpsertArticle(w http.ResponseWriter, req *http.Request, author string) {
	r.docsHandler().UpsertArticle(w, req, author)
}
func (r *Relay) docsDeleteArticle(w http.ResponseWriter, req *http.Request, author string) {
	r.docsHandler().DeleteArticle(w, req, author)
}
