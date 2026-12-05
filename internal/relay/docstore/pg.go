package docstore

import (
	"database/sql"
	"errors"

	"github.com/jackc/pgx/v5/pgconn"

	"wanctl/internal/protocol"
	"wanctl/internal/relay/pgutil"
)

// Tree returns all groups (ordered by position) with their articles (bodies omitted).
func Tree(db *sql.DB) ([]protocol.DocGroup, error) {
	groups, err := pgutil.ScanRows(db, func(r pgutil.RowScanner) (protocol.DocGroup, error) {
		var g protocol.DocGroup
		err := r.Scan(&g.ID, &g.Slug, &g.Title, &g.Position, &g.UpdatedAt)
		return g, err
	}, `SELECT id, slug, title, position, updated_at FROM doc_groups ORDER BY position, id`)
	if err != nil {
		return nil, err
	}
	gByID := make(map[int]int, len(groups))
	for i, g := range groups {
		gByID[g.ID] = i
	}
	articles, err := pgutil.ScanRows(db, func(r pgutil.RowScanner) (protocol.DocArticle, error) {
		var a protocol.DocArticle
		err := r.Scan(&a.ID, &a.GroupID, &a.Slug, &a.Title, &a.Position, &a.AuthorNamespace, &a.CreatedAt, &a.UpdatedAt)
		return a, err
	}, `SELECT id, COALESCE(group_id,0), slug, title, position, COALESCE(author_namespace,''), created_at, updated_at
		   FROM docs ORDER BY position, id`)
	if err != nil {
		return nil, err
	}
	for _, a := range articles {
		if idx, ok := gByID[a.GroupID]; ok {
			a.GroupSlug = groups[idx].Slug
			groups[idx].Articles = append(groups[idx].Articles, a)
		}
	}
	return groups, nil
}

// Article returns one article (with body) by slug, or nil if not found.
func Article(db *sql.DB, slug string) (*protocol.DocArticle, error) {
	var a protocol.DocArticle
	var groupID sql.NullInt32
	var author sql.NullString
	found, err := pgutil.OptionalRow(db.QueryRow(
		`SELECT d.id, d.group_id, d.slug, d.title, d.body, d.position,
		        d.author_namespace, d.created_at, d.updated_at, COALESCE(g.slug,'')
		   FROM docs d LEFT JOIN doc_groups g ON g.id = d.group_id
		  WHERE d.slug = $1`, slug,
	).Scan(&a.ID, &groupID, &a.Slug, &a.Title, &a.Body, &a.Position,
		&author, &a.CreatedAt, &a.UpdatedAt, &a.GroupSlug))
	if !found || err != nil {
		return nil, err
	}
	if groupID.Valid {
		a.GroupID = int(groupID.Int32)
	}
	a.AuthorNamespace = author.String
	return &a, nil
}

// UpsertGroup creates or updates a group by slug and returns the persisted row.
func UpsertGroup(db *sql.DB, g protocol.DocGroup) (protocol.DocGroup, error) {
	err := db.QueryRow(
		`INSERT INTO doc_groups (slug, title, position) VALUES ($1,$2,$3)
		   ON CONFLICT (slug) DO UPDATE
		     SET title = EXCLUDED.title,
		         position = EXCLUDED.position,
		         updated_at = now()
		 RETURNING id, slug, title, position, updated_at`,
		g.Slug, g.Title, g.Position,
	).Scan(&g.ID, &g.Slug, &g.Title, &g.Position, &g.UpdatedAt)
	return g, err
}

// DeleteGroup removes a group, returning ErrGroupHasArticles if non-empty.
func DeleteGroup(db *sql.DB, id int) error {
	return pgutil.WithTx(db, func(tx *sql.Tx) error {
		var exists int
		found, err := pgutil.OptionalRow(tx.QueryRow(`SELECT 1 FROM doc_groups WHERE id = $1 FOR UPDATE`, id).Scan(&exists))
		if err != nil || !found {
			return err
		}
		var n int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM docs WHERE group_id = $1`, id).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			return ErrGroupHasArticles
		}
		if _, err := tx.Exec(`DELETE FROM doc_groups WHERE id = $1`, id); err != nil {
			var pgErr *pgconn.PgError
			if errors.As(err, &pgErr) && pgErr.Code == "23503" {
				return ErrGroupHasArticles
			}
			return err
		}
		return nil
	})
}

// UpsertArticle creates or updates an article by slug, resolving GroupSlug when
// GroupID is zero. Author is recorded on create only.
func UpsertArticle(db *sql.DB, a protocol.DocArticle, author string) (protocol.DocArticle, error) {
	gid := a.GroupID
	if gid == 0 && a.GroupSlug != "" {
		if err := db.QueryRow(`SELECT id FROM doc_groups WHERE slug = $1`, a.GroupSlug).Scan(&gid); err != nil {
			return protocol.DocArticle{}, err
		}
	}
	var groupID any
	if gid != 0 {
		groupID = gid
	}
	err := db.QueryRow(
		`INSERT INTO docs (group_id, slug, title, body, position, author_namespace)
		   VALUES ($1,$2,$3,$4,$5,NULLIF($6,''))
		   ON CONFLICT (slug) DO UPDATE
		     SET group_id   = COALESCE(EXCLUDED.group_id, docs.group_id),
		         title      = EXCLUDED.title,
		         body       = EXCLUDED.body,
		         position   = EXCLUDED.position,
		         updated_at = now()
		 RETURNING id, COALESCE(group_id,0), slug, title, position,
		           COALESCE(author_namespace,''), created_at, updated_at`,
		groupID, a.Slug, a.Title, a.Body, a.Position, author,
	).Scan(&a.ID, &a.GroupID, &a.Slug, &a.Title, &a.Position,
		&a.AuthorNamespace, &a.CreatedAt, &a.UpdatedAt)
	return a, err
}

// DeleteArticle removes an article by slug.
func DeleteArticle(db *sql.DB, slug string) error {
	_, err := db.Exec(`DELETE FROM docs WHERE slug = $1`, slug)
	return err
}
