package protocol

import "time"

// DocGroup is one sidebar section.
type DocGroup struct {
	ID        int          `json:"id"`
	Slug      string       `json:"slug"`
	Title     string       `json:"title"`
	Position  int          `json:"position"`
	UpdatedAt time.Time    `json:"updated_at"`
	Articles  []DocArticle `json:"articles,omitempty"`
}

// DocArticle is one document. Body is markdown.
type DocArticle struct {
	ID              int       `json:"id"`
	GroupID         int       `json:"group_id"`
	GroupSlug       string    `json:"group_slug,omitempty"`
	Slug            string    `json:"slug"`
	Title           string    `json:"title"`
	Body            string    `json:"body,omitempty"`
	Position        int       `json:"position"`
	AuthorNamespace string    `json:"author_namespace,omitempty"`
	CreatedAt       time.Time `json:"created_at,omitempty"`
	UpdatedAt       time.Time `json:"updated_at,omitempty"`
}

// Friend is a friendship or pending friend request entry returned by the relay.
type Friend struct {
	Namespace string    `json:"namespace"`
	Status    string    `json:"status"`
	Direction string    `json:"direction,omitempty"`
	Since     time.Time `json:"since"`
}

// ReceivedShare describes a device share granted to the current namespace.
type ReceivedShare struct {
	Device string `json:"device"`
	Owner  string `json:"owner"`
	Perms  string `json:"perms"`
	Manage bool   `json:"manage"`
}

// Scoped command tokens: see docs/adr/0021-scoped-command-token.md.
const (
	ScopedDefaultDays = 90
	ScopedMaxDays     = 365
)

// ScopedToken is what an owner sees about a token they issued. The raw token is
// shown once, at issue, and never again.
type ScopedToken struct {
	ID        int        `json:"id"`
	Label     string     `json:"label"`
	Device    string     `json:"device"`
	Command   string     `json:"command"`
	CreatedAt time.Time  `json:"created_at"`
	ExpiresAt time.Time  `json:"expires_at"`
	RevokedAt *time.Time `json:"revoked_at,omitempty"`
}
