package relay

import (
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestPGDocsGroupCRUDAndDeleteProtection(t *testing.T) {
	p, db, exec := pgDeviceIDStore(t)

	// Empty tree returns non-nil empty slice (marshals to [] rather than null).
	emptyTree, err := p.Tree()
	if err != nil {
		t.Fatal(err)
	}
	assertEmptyJSONArray(t, "Tree(empty)", emptyTree)

	// Insert group.
	g1, err := p.UpsertGroup(DocGroup{Slug: "getting-started", Title: "Getting Started", Position: 10})
	if err != nil {
		t.Fatalf("UpsertGroup insert: %v", err)
	}
	if g1.ID <= 0 || g1.Slug != "getting-started" || g1.Title != "Getting Started" || g1.Position != 10 || g1.UpdatedAt.IsZero() {
		t.Fatalf("inserted group = %+v", g1)
	}

	// Upsert on same slug keeps the same ID, updates mutable fields, and bumps updated_at.
	backdated := time.Date(2025, 5, 1, 0, 0, 0, 0, time.UTC)
	exec(`UPDATE doc_groups SET updated_at = $1 WHERE id = $2`, backdated, g1.ID)
	g1Updated, err := p.UpsertGroup(DocGroup{Slug: "getting-started", Title: "Quick Start", Position: 1})
	if err != nil {
		t.Fatalf("UpsertGroup update: %v", err)
	}
	if g1Updated.ID != g1.ID || g1Updated.Title != "Quick Start" || g1Updated.Position != 1 || !g1Updated.UpdatedAt.After(backdated) {
		t.Fatalf("updated group = %+v, prev ID=%d", g1Updated, g1.ID)
	}
	if n := countRows(t, p, `SELECT count(*) FROM doc_groups`); n != 1 {
		t.Fatalf("doc_groups count after upsert = %d, want 1", n)
	}

	// Direct duplicate slug triggers doc_groups_slug_key.
	_, err = db.Exec(`INSERT INTO doc_groups (slug, title) VALUES ('getting-started', 'Dup')`)
	assertPGErrorCode(t, err, "23505", "doc_groups_slug_key")

	// Empty group serializes cleanly without "articles":null (omitempty tag).
	tree, err := p.Tree()
	if err != nil || len(tree) != 1 {
		t.Fatalf("single-group Tree = (%+v, %v)", tree, err)
	}
	raw, err := json.Marshal(tree)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), `"articles":null`) {
		t.Fatalf("empty group JSON emitted null articles: %s", raw)
	}

	// DeleteGroup refuses when articles reference the group.
	if _, err := p.UpsertArticle(DocArticle{
		GroupSlug: "getting-started", Slug: "intro", Title: "Intro", Body: "hello", Position: 1,
	}, "alice"); err != nil {
		t.Fatal(err)
	}
	if err := p.DeleteGroup(g1.ID); !errors.Is(err, ErrDocsGroupHasArticles) {
		t.Fatalf("DeleteGroup(non-empty) = %v, want ErrDocsGroupHasArticles", err)
	}
	var groupCount int
	if err := db.QueryRow(`SELECT count(*) FROM doc_groups WHERE id = $1`, g1.ID).Scan(&groupCount); err != nil || groupCount != 1 {
		t.Fatalf("protected group was deleted (count=%d err=%v)", groupCount, err)
	}

	// Reassigning the article to a second group unlocks deleting the first and locks the second.
	g2, err := p.UpsertGroup(DocGroup{Slug: "archive", Title: "Archive", Position: 99})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.UpsertArticle(DocArticle{
		GroupSlug: "archive", Slug: "intro", Title: "Intro", Body: "moved", Position: 1,
	}, "bob"); err != nil {
		t.Fatal(err)
	}
	if err := p.DeleteGroup(g1.ID); err != nil {
		t.Fatalf("DeleteGroup after reassign: %v", err)
	}
	if err := p.DeleteGroup(g2.ID); !errors.Is(err, ErrDocsGroupHasArticles) {
		t.Fatalf("DeleteGroup(g2) = %v, want ErrDocsGroupHasArticles", err)
	}

	// Deleting the article allows deleting g2; deleting a nonexistent ID is a no-op.
	if err := p.DeleteArticle("intro"); err != nil {
		t.Fatal(err)
	}
	if err := p.DeleteGroup(g2.ID); err != nil {
		t.Fatalf("DeleteGroup(g2 after article delete): %v", err)
	}
	if err := p.DeleteGroup(999999); err != nil {
		t.Fatalf("DeleteGroup(nonexistent): %v", err)
	}
}

func TestPGDocsArticleCRUDAuthorImmutabilityAndGroupResolution(t *testing.T) {
	p, db, exec := pgDeviceIDStore(t)

	// Missing article returns (nil, nil).
	if a, err := p.Article("missing"); err != nil || a != nil {
		t.Fatalf("Article(missing) = (%+v, %v), want (nil, nil)", a, err)
	}

	// Unknown GroupSlug fails with sql.ErrNoRows and inserts nothing.
	if _, err := p.UpsertArticle(DocArticle{
		GroupSlug: "no-such-group", Slug: "bad", Title: "Bad", Body: "body",
	}, "alice"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("UpsertArticle(unknown GroupSlug) err = %v, want sql.ErrNoRows", err)
	}
	if n := countRows(t, p, `SELECT count(*) FROM docs`); n != 0 {
		t.Fatalf("failed UpsertArticle left %d rows", n)
	}

	g1, err := p.UpsertGroup(DocGroup{Slug: "guides", Title: "Guides", Position: 1})
	if err != nil {
		t.Fatal(err)
	}
	g2, err := p.UpsertGroup(DocGroup{Slug: "reference", Title: "Reference", Position: 2})
	if err != nil {
		t.Fatal(err)
	}

	created, err := p.UpsertArticle(DocArticle{
		GroupSlug: "guides", Slug: "install", Title: "Install", Body: "# Install\nv1", Position: 3,
	}, "alice")
	if err != nil {
		t.Fatalf("UpsertArticle create: %v", err)
	}
	if created.ID <= 0 || created.GroupID != g1.ID || created.AuthorNamespace != "alice" ||
		created.CreatedAt.IsZero() || created.UpdatedAt.IsZero() {
		t.Fatalf("created article = %+v", created)
	}

	fetched, err := p.Article("install")
	if err != nil || fetched == nil {
		t.Fatalf("Article(install) = (%+v, %v)", fetched, err)
	}
	if fetched.ID != created.ID || fetched.GroupID != g1.ID || fetched.GroupSlug != "guides" ||
		fetched.Title != "Install" || fetched.Body != "# Install\nv1" || fetched.Position != 3 ||
		fetched.AuthorNamespace != "alice" {
		t.Fatalf("fetched article = %+v", fetched)
	}

	// Updating with zero GroupID/GroupSlug preserves group_id, author_namespace, and created_at,
	// while updating title, body, position, and bumping updated_at.
	oldCreated := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	oldUpdated := time.Date(2025, 1, 2, 0, 0, 0, 0, time.UTC)
	exec(`UPDATE docs SET created_at = $1, updated_at = $2 WHERE id = $3`, oldCreated, oldUpdated, created.ID)

	updated, err := p.UpsertArticle(DocArticle{
		Slug: "install", Title: "Install Guide", Body: "# Install\nv2", Position: 7,
	}, "bob")
	if err != nil {
		t.Fatalf("UpsertArticle update: %v", err)
	}
	if updated.ID != created.ID || updated.GroupID != g1.ID || updated.AuthorNamespace != "alice" ||
		!updated.CreatedAt.Equal(oldCreated) || !updated.UpdatedAt.After(oldUpdated) ||
		updated.Title != "Install Guide" || updated.Position != 7 {
		t.Fatalf("updated article = %+v", updated)
	}
	fetched, err = p.Article("install")
	if err != nil || fetched == nil || fetched.Body != "# Install\nv2" || fetched.GroupSlug != "guides" || fetched.AuthorNamespace != "alice" {
		t.Fatalf("fetched after update = (%+v, %v)", fetched, err)
	}

	// Explicit GroupID moves the article to g2.
	if _, err := p.UpsertArticle(DocArticle{
		GroupID: g2.ID, Slug: "install", Title: "Install Ref", Body: "v3", Position: 1,
	}, "carol"); err != nil {
		t.Fatalf("move by GroupID: %v", err)
	}
	fetched, err = p.Article("install")
	if err != nil || fetched == nil || fetched.GroupID != g2.ID || fetched.GroupSlug != "reference" || fetched.AuthorNamespace != "alice" {
		t.Fatalf("fetched after move = (%+v, %v)", fetched, err)
	}

	// Ungrouped article with empty author stores SQL NULLs and is omitted from Tree() but readable via Article().
	if _, err := p.UpsertArticle(DocArticle{
		Slug: "orphan", Title: "Orphan", Body: "standalone body", Position: 0,
	}, ""); err != nil {
		t.Fatalf("orphan create: %v", err)
	}
	var nullGID sql.NullInt32
	var nullAuthor sql.NullString
	if err := db.QueryRow(`SELECT group_id, author_namespace FROM docs WHERE slug = 'orphan'`).Scan(&nullGID, &nullAuthor); err != nil || nullGID.Valid || nullAuthor.Valid {
		t.Fatalf("orphan SQL nulls = (gid=%+v, author=%+v, err=%v)", nullGID, nullAuthor, err)
	}
	orphan, err := p.Article("orphan")
	if err != nil || orphan == nil || orphan.GroupID != 0 || orphan.GroupSlug != "" || orphan.AuthorNamespace != "" || orphan.Body != "standalone body" {
		t.Fatalf("Article(orphan) = (%+v, %v)", orphan, err)
	}
	tree, err := p.Tree()
	if err != nil {
		t.Fatal(err)
	}
	for _, g := range tree {
		for _, a := range g.Articles {
			if a.Slug == "orphan" {
				t.Fatalf("ungrouped article leaked into Tree: %+v", g)
			}
		}
	}

	// Direct duplicate slug violates docs_slug_key.
	_, err = db.Exec(`INSERT INTO docs (slug, title, body) VALUES ('install', 'Dup', 'x')`)
	assertPGErrorCode(t, err, "23505", "docs_slug_key")

	// DeleteArticle deletes only the named slug and is idempotent on missing slugs.
	if err := p.DeleteArticle("install"); err != nil {
		t.Fatal(err)
	}
	if a, err := p.Article("install"); err != nil || a != nil {
		t.Fatalf("deleted article still present: (%+v, %v)", a, err)
	}
	if a, err := p.Article("orphan"); err != nil || a == nil {
		t.Fatalf("sibling orphan affected: (%+v, %v)", a, err)
	}
	if err := p.DeleteArticle("does-not-exist"); err != nil {
		t.Fatalf("DeleteArticle(missing): %v", err)
	}
}

func TestPGDocsTreeOrderingAndBodyOmission(t *testing.T) {
	p, _, _ := pgDeviceIDStore(t)

	// Insert groups with negative, out-of-order, and tied positions to verify ORDER BY position, id.
	for _, g := range []DocGroup{
		{Slug: "late", Title: "Late", Position: 20},
		{Slug: "tie-first", Title: "Tie First", Position: 5},
		{Slug: "neg", Title: "Negative", Position: -1},
		{Slug: "tie-second", Title: "Tie Second", Position: 5},
	} {
		if _, err := p.UpsertGroup(g); err != nil {
			t.Fatal(err)
		}
	}

	for _, a := range []DocArticle{
		{GroupSlug: "tie-first", Slug: "a-late", Title: "Late", Body: "secret-late", Position: 10},
		{GroupSlug: "tie-first", Slug: "a-tie-1", Title: "Tie 1", Body: "secret-tie-1", Position: 2},
		{GroupSlug: "tie-first", Slug: "a-first", Title: "First", Body: "secret-first", Position: 0},
		{GroupSlug: "tie-first", Slug: "a-tie-2", Title: "Tie 2", Body: "secret-tie-2", Position: 2},
	} {
		if _, err := p.UpsertArticle(a, "alice"); err != nil {
			t.Fatal(err)
		}
	}

	tree, err := p.Tree()
	if err != nil {
		t.Fatal(err)
	}
	wantGroups := []string{"neg", "tie-first", "tie-second", "late"}
	if len(tree) != len(wantGroups) {
		t.Fatalf("group count = %d, want %d", len(tree), len(wantGroups))
	}
	for i, slug := range wantGroups {
		if tree[i].Slug != slug {
			t.Fatalf("tree[%d].Slug = %q, want %q", i, tree[i].Slug, slug)
		}
	}

	wantArticles := []string{"a-first", "a-tie-1", "a-tie-2", "a-late"}
	arts := tree[1].Articles
	if len(arts) != len(wantArticles) {
		t.Fatalf("articles count = %d, want %d", len(arts), len(wantArticles))
	}
	for i, slug := range wantArticles {
		if arts[i].Slug != slug {
			t.Fatalf("arts[%d].Slug = %q, want %q", i, arts[i].Slug, slug)
		}
		if arts[i].Body != "" {
			t.Fatalf("Tree leaked body for %s: %q", slug, arts[i].Body)
		}
		if arts[i].GroupSlug != "tie-first" {
			t.Fatalf("arts[%d].GroupSlug = %q, want tie-first", i, arts[i].GroupSlug)
		}
		full, err := p.Article(slug)
		if err != nil || full == nil || full.Body == "" {
			t.Fatalf("Article(%s) missing persisted body: (%+v, %v)", slug, full, err)
		}
	}
}
