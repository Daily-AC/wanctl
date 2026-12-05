package relay

import (
	"database/sql"
	"errors"
	"log"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgconn"

	"wanctl/internal/notify"
)

// Access requests let uninvited users request admission; approval writes a
// standard login-bound invite in the same transaction.

const (
	accessNoteMax    = 200
	accessRetryAfter = 7 * 24 * time.Hour

	accessPending  = "pending"
	accessApproved = "approved"
	accessDeclined = "declined"
)

// AccessRequest is one admission application. Subject is the immutable provider
// ID; Login is what an approved invite binds to.
type AccessRequest struct {
	ID        int        `json:"id"`
	Provider  string     `json:"provider"`
	Subject   string     `json:"subject"`
	Login     string     `json:"login"`
	Email     string     `json:"email"`
	Note      string     `json:"note"`
	Status    string     `json:"status"`
	CreatedAt time.Time  `json:"created_at"`
	DecidedAt *time.Time `json:"decided_at"`
	DecidedBy string     `json:"decided_by"`
}

// Error tokens matched verbatim by the portal.
var (
	ErrAccessRequestOpen     = errors.New("request-open")
	ErrAccessRequestCooldown = errors.New("request-cooldown")
	ErrAccessRequestSettled  = errors.New("request-approved")
)

// accessRequestGate is the shared admission rule for both write (CreateAccessRequest)
// and read (status can_apply) paths.
func accessRequestGate(latest AccessRequest, found bool, now time.Time) error {
	if !found {
		return nil
	}
	switch latest.Status {
	case accessPending:
		return ErrAccessRequestOpen
	case accessApproved:
		return ErrAccessRequestSettled
	case accessDeclined:
		if latest.DecidedAt != nil && now.Before(latest.DecidedAt.Add(accessRetryAfter)) {
			return ErrAccessRequestCooldown
		}
	}
	return nil
}

func accessRetryAt(latest AccessRequest, found bool, now time.Time) time.Time {
	if !found || latest.Status != accessDeclined || latest.DecidedAt == nil {
		return time.Time{}
	}
	if at := latest.DecidedAt.Add(accessRetryAfter); now.Before(at) {
		return at
	}
	return time.Time{}
}

func normalizeAccessNote(note string) string {
	note = strings.TrimSpace(note)
	note = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, note)
	note = strings.Join(strings.Fields(note), " ")
	if runes := []rune(note); len(runes) > accessNoteMax {
		note = string(runes[:accessNoteMax])
	}
	return note
}

// --- HTTP ---

func (r *Relay) registerAccess(mux *http.ServeMux) {
	mux.HandleFunc("/admin/access-requests", r.adminAccessRequests)
	mux.HandleFunc("/admin/access-requests/status", r.adminAccessRequestStatus)
	mux.HandleFunc("/admin/access-requests/decide", r.adminAccessRequestDecide)
}

func accessError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrAccessRequestOpen), errors.Is(err, ErrAccessRequestSettled):
		writeErrorToken(w, http.StatusConflict, err.Error())
	case errors.Is(err, ErrAccessRequestCooldown):
		writeErrorToken(w, http.StatusTooManyRequests, err.Error())
	default:
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

func (r *Relay) adminAccessRequests(w http.ResponseWriter, req *http.Request) {
	if !r.requireAdminStore(w, req) {
		return
	}
	switch req.Method {
	case http.MethodGet:
		list, err := r.admin.ListAccessRequests()
		writeJSONOrError(w, map[string]any{"requests": list}, err)
	case http.MethodPost:
		var body struct {
			Provider string `json:"provider"`
			Subject  string `json:"subject"`
			Login    string `json:"login"`
			Note     string `json:"note"`
		}
		if !decodeJSON(w, req, &body) {
			return
		}
		provider, subject, ok := identityParams(body.Provider, body.Subject)
		login := strings.ToLower(strings.TrimSpace(body.Login))
		if !ok || login == "" {
			http.Error(w, "provider, subject and login required", http.StatusBadRequest)
			return
		}
		out, err := r.admin.CreateAccessRequest(provider, subject, login, normalizeAccessNote(body.Note))
		if err != nil {
			accessError(w, err)
			return
		}
		r.emitAccessRequested(out)
		writeJSON(w, out)
	default:
		methodNotAllowed(w, http.MethodGet, http.MethodPost)
	}
}

func (r *Relay) adminAccessRequestStatus(w http.ResponseWriter, req *http.Request) {
	if !r.requireAdminStore(w, req) || !requireMethod(w, req, http.MethodGet) {
		return
	}
	provider, subject, ok := requireIdentityParams(w, req.URL.Query().Get("provider"), req.URL.Query().Get("subject"))
	if !ok {
		return
	}
	latest, found, err := r.admin.LatestAccessRequest(provider, subject)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	now := time.Now().UTC()
	out := map[string]any{
		"status":    "none",
		"can_apply": accessRequestGate(latest, found, now) == nil,
	}
	if found {
		out["status"] = latest.Status
		out["id"] = latest.ID
		out["note"] = latest.Note
		if hint := maskEmail(latest.Email); hint != "" {
			out["email_hint"] = hint
		}
		out["created_at"] = latest.CreatedAt
		if latest.DecidedAt != nil {
			out["decided_at"] = latest.DecidedAt
		}
	}
	if at := accessRetryAt(latest, found, now); !at.IsZero() {
		out["retry_at"] = at
	}
	writeJSON(w, out)
}

func (r *Relay) adminAccessRequestDecide(w http.ResponseWriter, req *http.Request) {
	if !r.requireAdminStore(w, req) || !requireMethod(w, req, http.MethodPost) {
		return
	}
	var body struct {
		ID        int    `json:"id"`
		Decision  string `json:"decision"`
		DecidedBy string `json:"decided_by"`
	}
	if !decodeJSON(w, req, &body) {
		return
	}
	body.Decision = strings.ToLower(strings.TrimSpace(body.Decision))
	if body.ID <= 0 || (body.Decision != accessApproved && body.Decision != accessDeclined) {
		http.Error(w, `id and decision ("approved" or "declined") required`, http.StatusBadRequest)
		return
	}
	out, ok, err := r.admin.DecideAccessRequest(body.ID, body.Decision, strings.TrimSpace(body.DecidedBy))
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if !ok {
		writeErrorToken(w, http.StatusNotFound, "not-found")
		return
	}
	writeJSON(w, out)
}

func (r *Relay) emitAccessRequested(request AccessRequest) {
	if r.notifyStore == nil || r.notifySend == nil || r.admin == nil {
		return
	}
	admins, err := r.admin.ListAdminNamespaces()
	if err != nil {
		log.Printf("relay: list admins for access.requested: %v", err)
		return
	}
	message := request.Login + " is asking for access to this instance"
	for _, ns := range admins {
		r.emitAccountEvent(ns, notify.Event{
			Event: "access.requested", Peer: request.Login,
			Message: message, Detail: request.Note,
		})
	}
}

// --- PGStore ---

const accessRequestColumns = `id, provider, subject, login, note,
	COALESCE((SELECT c.address FROM contact_emails c
	           WHERE c.provider = access_requests.provider AND c.subject = access_requests.subject
	             AND c.confirmed_at IS NOT NULL), ''),
	status, created_at, decided_at, COALESCE(decided_by, '')`

func scanAccessRequest(row rowScanner) (AccessRequest, error) {
	var out AccessRequest
	var decidedAt sql.NullTime
	err := row.Scan(&out.ID, &out.Provider, &out.Subject, &out.Login, &out.Note, &out.Email,
		&out.Status, &out.CreatedAt, &decidedAt, &out.DecidedBy)
	out.DecidedAt = nullTimePtr(decidedAt)
	return out, err
}

// CreateAccessRequest files one application under a per-identity advisory lock
// and row lock so concurrent submits cannot both slip past accessRequestGate.
func (p *PGStore) CreateAccessRequest(provider, subject, login, note string) (AccessRequest, error) {
	login = strings.ToLower(strings.TrimSpace(login))
	return withTxValue(p, func(tx *sql.Tx) (AccessRequest, error) {
		if _, err := tx.Exec(
			`SELECT pg_advisory_xact_lock(hashtextextended('wanctl_access_req:' || $1::text || ':' || $2::text, 0))`,
			provider, subject,
		); err != nil {
			return AccessRequest{}, err
		}
		latest, found, err := latestAccessRequest(tx, provider, subject, true)
		if err != nil {
			return AccessRequest{}, err
		}
		if err := accessRequestGate(latest, found, time.Now().UTC()); err != nil {
			return AccessRequest{}, err
		}
		out, err := scanAccessRequest(tx.QueryRow(
			`INSERT INTO access_requests (provider, subject, login, note)
			 VALUES ($1, $2, $3, $4)
			 RETURNING `+accessRequestColumns, provider, subject, login, note))
		if err != nil {
			var pgErr *pgconn.PgError
			if errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == "access_requests_open_key" {
				return AccessRequest{}, ErrAccessRequestOpen
			}
			return AccessRequest{}, err
		}
		return out, nil
	})
}

func latestAccessRequest(q sqlQuerier, provider, subject string, lock bool) (AccessRequest, bool, error) {
	query := `SELECT ` + accessRequestColumns + `
		    FROM access_requests
		   WHERE provider = $1 AND subject = $2
		   ORDER BY id DESC LIMIT 1`
	if lock {
		query += " FOR UPDATE"
	}
	out, err := scanAccessRequest(q.QueryRow(query, provider, subject))
	found, err := optionalRow(err)
	if !found || err != nil {
		return AccessRequest{}, false, err
	}
	return out, true, nil
}

// LatestAccessRequest returns the most recent application by one account.
func (p *PGStore) LatestAccessRequest(provider, subject string) (AccessRequest, bool, error) {
	return latestAccessRequest(p.db, provider, subject, false)
}

// ListAccessRequests returns pending applications first, newest first within each group.
func (p *PGStore) ListAccessRequests() ([]AccessRequest, error) {
	return scanRows(p.db, scanAccessRequest, `SELECT `+accessRequestColumns+`
		  FROM access_requests
		 ORDER BY (status = 'pending') DESC, id DESC`)
}

// DecideAccessRequest records a verdict on a waiting application and, on
// approval, atomically inserts a login-bound invite (tolerating pre-existing ones).
func (p *PGStore) DecideAccessRequest(id int, status, decidedBy string) (AccessRequest, bool, error) {
	if status != accessApproved && status != accessDeclined {
		return AccessRequest{}, false, errors.New("invalid decision")
	}
	var out AccessRequest
	var found bool
	err := p.withTx(func(tx *sql.Tx) error {
		var err error
		out, err = scanAccessRequest(tx.QueryRow(
			`UPDATE access_requests
			    SET status = $2, decided_at = now(), decided_by = $3
			  WHERE id = $1 AND status = 'pending'
			  RETURNING `+accessRequestColumns, id, status, decidedBy))
		found, err = optionalRow(err)
		if !found || err != nil {
			return err
		}
		if status == accessApproved {
			_, err = tx.Exec(
				`INSERT INTO invites (github_login, invited_by) VALUES (lower(btrim($1)), NULLIF($2, ''))
				 ON CONFLICT (lower(github_login)) WHERE used_at IS NULL DO NOTHING`,
				out.Login, decidedBy,
			)
		}
		return err
	})
	if err != nil || !found {
		return AccessRequest{}, false, err
	}
	return out, true, nil
}

// ListAdminNamespaces returns namespaces with admin role for access notifications.
func (p *PGStore) ListAdminNamespaces() ([]string, error) {
	return scanRows(p.db, scanString,
		`SELECT namespace FROM users WHERE role = 'admin' AND namespace <> '' ORDER BY namespace`)
}

func maskEmail(addr string) string {
	at := strings.LastIndex(addr, "@")
	if at < 1 || at == len(addr)-1 {
		return ""
	}
	first, _ := utf8.DecodeRuneInString(addr)
	return string(first) + "•••" + addr[at:]
}
