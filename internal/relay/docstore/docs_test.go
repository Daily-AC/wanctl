package docstore

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"wanctl/internal/protocol"
)

type memStore struct {
	groups   []protocol.DocGroup
	articles map[string]protocol.DocArticle
}

func (m *memStore) Tree() ([]protocol.DocGroup, error) { return m.groups, nil }
func (m *memStore) Article(slug string) (*protocol.DocArticle, error) {
	a, ok := m.articles[slug]
	if !ok {
		return nil, nil
	}
	return &a, nil
}
func (m *memStore) UpsertGroup(g protocol.DocGroup) (protocol.DocGroup, error) {
	g.ID = len(m.groups) + 1
	m.groups = append(m.groups, g)
	return g, nil
}
func (m *memStore) DeleteGroup(id int) error {
	for _, a := range m.articles {
		if a.GroupID == id {
			return ErrGroupHasArticles
		}
	}
	return nil
}
func (m *memStore) UpsertArticle(a protocol.DocArticle, author string) (protocol.DocArticle, error) {
	a.AuthorNamespace = author
	m.articles[a.Slug] = a
	return a, nil
}
func (m *memStore) DeleteArticle(slug string) error {
	delete(m.articles, slug)
	return nil
}

func TestHandlerCRUDAndAuth(t *testing.T) {
	st := &memStore{articles: map[string]protocol.DocArticle{}}
	var events []string
	mux := http.NewServeMux()
	h := NewHandler(Config{
		Store: func() Store { return st },
		Auth: func(_ http.ResponseWriter, r *http.Request) (string, bool) {
			ns := r.Header.Get("X-NS")
			return ns, ns != ""
		},
		WriteAllowed: func(ns string) bool { return ns == "admin" },
		Audit:        func(author, ev string) { events = append(events, author+":"+ev) },
	})
	h.Register(mux)

	// Non-admin refused.
	req := httptest.NewRequest(http.MethodPost, "/docs/groups", strings.NewReader(`{"slug":"g","title":"G"}`))
	req.Header.Set("X-NS", "bob")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("non-admin = %d, want 403", rec.Code)
	}

	// Admin upserts group and article; body is omitted in upsert response.
	req = httptest.NewRequest(http.MethodPost, "/docs/groups", strings.NewReader(`{"slug":"g","title":"G"}`))
	req.Header.Set("X-NS", "admin")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("upsert group = %d", rec.Code)
	}

	req = httptest.NewRequest(http.MethodPost, "/docs/articles", strings.NewReader(`{"group_id":1,"slug":"intro","title":"Intro","body":"secret-md"}`))
	req.Header.Set("X-NS", "admin")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "secret-md") {
		t.Fatalf("upsert article = %d %q", rec.Code, rec.Body.String())
	}

	// Non-empty group returns 409 Conflict.
	req = httptest.NewRequest(http.MethodPost, "/docs/groups/delete", strings.NewReader(`{"slug":"g"}`))
	req.Header.Set("X-NS", "admin")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("delete non-empty group = %d, want 409", rec.Code)
	}

	// Public article read includes body.
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/docs/intro.json", nil))
	var got protocol.DocArticle
	_ = json.NewDecoder(rec.Body).Decode(&got)
	if rec.Code != http.StatusOK || got.Body != "secret-md" || len(events) != 2 {
		t.Fatalf("read = %d %+v events=%v", rec.Code, got, events)
	}
}
