package relay

import "wanctl/internal/relay/docstore"

func (p *PGStore) Tree() ([]DocGroup, error)                { return docstore.Tree(p.db) }
func (p *PGStore) Article(slug string) (*DocArticle, error) { return docstore.Article(p.db, slug) }
func (p *PGStore) UpsertGroup(g DocGroup) (DocGroup, error) { return docstore.UpsertGroup(p.db, g) }
func (p *PGStore) DeleteGroup(id int) error                 { return docstore.DeleteGroup(p.db, id) }
func (p *PGStore) UpsertArticle(a DocArticle, author string) (DocArticle, error) {
	return docstore.UpsertArticle(p.db, a, author)
}
func (p *PGStore) DeleteArticle(slug string) error { return docstore.DeleteArticle(p.db, slug) }
