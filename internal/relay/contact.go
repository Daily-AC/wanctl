package relay

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/mail"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// Contact email: one confirmed address per (provider, subject) identity.
// Confirmation happens only on POST (GET /peek mutates nothing so corporate
// mail scanners cannot confirm links). Portal supplies provider/subject from session.

const (
	emailTokenTTL        = 24 * time.Hour
	emailSendsPerDay     = 5
	emailSendWindow      = 24 * time.Hour
	emailAddressInterval = 10 * time.Minute
)

// ContactEmail is one identity's address as shown by the portal.
type ContactEmail struct {
	Address       string     `json:"address"`
	ConfirmedAt   *time.Time `json:"confirmed_at"`
	Pending       string     `json:"pending,omitempty"`
	PendingSentAt *time.Time `json:"pending_sent_at,omitempty"`
}

// Confirmed is the address mail may go to, or "".
func (c ContactEmail) Confirmed() string {
	if c.ConfirmedAt == nil {
		return ""
	}
	return c.Address
}

// EmailConfirmation is one confirmation link.
type EmailConfirmation struct {
	ID        int        `json:"id"`
	Provider  string     `json:"provider"`
	Subject   string     `json:"subject"`
	Login     string     `json:"login"`
	Address   string     `json:"address"`
	Next      string     `json:"next"`
	CreatedAt time.Time  `json:"created_at"`
	ExpiresAt time.Time  `json:"expires_at"`
	UsedAt    *time.Time `json:"used_at,omitempty"`
}

// Error tokens matched verbatim by the portal.
var (
	ErrEmailInvalid      = errors.New("email-invalid")
	ErrEmailUnchanged    = errors.New("email-unchanged")
	ErrEmailRateIdentity = errors.New("rate-identity")
	ErrEmailRateAddress  = errors.New("rate-address")
	ErrTokenUnknown      = errors.New("token-unknown")
	ErrTokenUsed         = errors.New("token-used")
	ErrTokenExpired      = errors.New("token-expired")
)

// EmailRateError is a rate-limit refusal with the moment it lifts.
type EmailRateError struct {
	Kind    error
	RetryAt time.Time
}

func (e *EmailRateError) Error() string { return e.Kind.Error() }
func (e *EmailRateError) Unwrap() error { return e.Kind }

func contactAddress(input string) (string, error) {
	// Reject controls before trimming so CR/LF cannot disappear into whitespace.
	for _, c := range input {
		if unicode.IsControl(c) {
			return "", ErrEmailInvalid
		}
	}
	email := strings.TrimSpace(input)
	if email == "" || len(email) > 254 {
		return "", ErrEmailInvalid
	}
	addr, err := mail.ParseAddress(email)
	if err != nil || addr.Address != email || addr.Name != "" {
		return "", ErrEmailInvalid
	}
	domain := email[strings.LastIndex(email, "@")+1:]
	if !strings.Contains(domain, ".") || strings.EqualFold(domain, "users.noreply.github.com") {
		return "", ErrEmailInvalid
	}
	return email, nil
}

func emailTokenHash(token string) []byte {
	sum := sha256.Sum256([]byte(token))
	return sum[:]
}

func newEmailToken() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic("relay: crypto/rand failed: " + err.Error())
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

// --- HTTP ---

func (r *Relay) registerContact(mux *http.ServeMux) {
	mux.HandleFunc("/admin/contact-email", r.adminContactEmail)
	mux.HandleFunc("/admin/contact-email/send", r.adminContactEmailSend)
	mux.HandleFunc("/admin/contact-email/sent", r.adminContactEmailSent)
	mux.HandleFunc("/admin/contact-email/failed", r.adminContactEmailFailed)
	mux.HandleFunc("/admin/contact-email/cancel", r.adminContactEmailCancel)
	mux.HandleFunc("/admin/contact-email/peek", r.adminContactEmailPeek)
	mux.HandleFunc("/admin/contact-email/confirm", r.adminContactEmailConfirm)
}

func contactError(w http.ResponseWriter, err error) {
	var rate *EmailRateError
	switch {
	case errors.As(err, &rate):
		if secs := int(time.Until(rate.RetryAt).Seconds()) + 1; secs > 0 {
			w.Header().Set("Retry-After", strconv.Itoa(secs))
		}
		writeErrorToken(w, http.StatusTooManyRequests, rate.Kind.Error())
	case errors.Is(err, ErrAccountDisabled):
		writeErrorToken(w, http.StatusForbidden, err.Error())
	case errors.Is(err, ErrEmailInvalid):
		writeErrorToken(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, ErrEmailUnchanged):
		writeErrorToken(w, http.StatusConflict, err.Error())
	case errors.Is(err, ErrTokenUnknown):
		writeErrorToken(w, http.StatusNotFound, err.Error())
	case errors.Is(err, ErrTokenUsed), errors.Is(err, ErrTokenExpired):
		writeErrorToken(w, http.StatusGone, err.Error())
	default:
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

func identityParams(provider, subject string) (string, string, bool) {
	provider = strings.ToLower(strings.TrimSpace(provider))
	subject = strings.TrimSpace(subject)
	return provider, subject, provider != "" && subject != ""
}

func requireIdentityParams(w http.ResponseWriter, provider, subject string) (string, string, bool) {
	p, s, ok := identityParams(provider, subject)
	if !ok {
		http.Error(w, "provider and subject required", http.StatusBadRequest)
		return "", "", false
	}
	return p, s, true
}

func (r *Relay) adminContactEmail(w http.ResponseWriter, req *http.Request) {
	if !r.requireAdminStore(w, req) || !requireMethod(w, req, http.MethodGet) {
		return
	}
	provider, subject, ok := requireIdentityParams(w, req.URL.Query().Get("provider"), req.URL.Query().Get("subject"))
	if !ok {
		return
	}
	out, err := r.admin.ContactEmail(provider, subject)
	if err != nil {
		contactError(w, err)
		return
	}
	writeJSON(w, out)
}

func (r *Relay) adminContactEmailSend(w http.ResponseWriter, req *http.Request) {
	if !r.requireAdminStore(w, req) || !requireMethod(w, req, http.MethodPost) {
		return
	}
	var body struct {
		Provider string `json:"provider"`
		Subject  string `json:"subject"`
		Login    string `json:"login"`
		Address  string `json:"address"`
		Next     string `json:"next"`
	}
	if !decodeJSON(w, req, &body) {
		return
	}
	provider, subject, ok := requireIdentityParams(w, body.Provider, body.Subject)
	if !ok {
		return
	}
	address, err := contactAddress(body.Address)
	if err != nil {
		contactError(w, err)
		return
	}
	next := body.Next
	if next == "" {
		next = "/"
	}
	sent, token, err := r.admin.IssueEmailConfirmation(provider, subject, strings.TrimSpace(body.Login), address, next)
	if err != nil {
		contactError(w, err)
		return
	}
	writeJSON(w, map[string]any{"id": sent.ID, "token": token, "address": sent.Address, "expires_at": sent.ExpiresAt})
}

func linkID(w http.ResponseWriter, req *http.Request) (int, bool) {
	var body struct {
		ID int `json:"id"`
	}
	if err := json.NewDecoder(req.Body).Decode(&body); err != nil || body.ID <= 0 {
		http.Error(w, "id required", http.StatusBadRequest)
		return 0, false
	}
	return body.ID, true
}

func (r *Relay) adminContactEmailSent(w http.ResponseWriter, req *http.Request) {
	if !r.requireAdminStore(w, req) || !requireMethod(w, req, http.MethodPost) {
		return
	}
	id, ok := linkID(w, req)
	if !ok {
		return
	}
	writeStatusOrError(w, http.StatusNoContent, r.admin.MarkEmailConfirmationSent(id))
}

func (r *Relay) adminContactEmailFailed(w http.ResponseWriter, req *http.Request) {
	if !r.requireAdminStore(w, req) || !requireMethod(w, req, http.MethodPost) {
		return
	}
	id, ok := linkID(w, req)
	if !ok {
		return
	}
	writeStatusOrError(w, http.StatusNoContent, r.admin.FailEmailConfirmation(id))
}

func (r *Relay) adminContactEmailCancel(w http.ResponseWriter, req *http.Request) {
	if !r.requireAdminStore(w, req) || !requireMethod(w, req, http.MethodPost) {
		return
	}
	var body struct {
		Provider string `json:"provider"`
		Subject  string `json:"subject"`
	}
	if !decodeJSON(w, req, &body) {
		return
	}
	provider, subject, ok := requireIdentityParams(w, body.Provider, body.Subject)
	if !ok {
		return
	}
	if err := r.admin.CancelEmailConfirmations(provider, subject); err != nil {
		contactError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func tokenBody(w http.ResponseWriter, req *http.Request) (string, bool) {
	var body struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(req.Body).Decode(&body); err != nil || strings.TrimSpace(body.Token) == "" {
		http.Error(w, "token required", http.StatusBadRequest)
		return "", false
	}
	return strings.TrimSpace(body.Token), true
}

// adminContactEmailPeek inspects a link without spending it (POST keeps the token out of URLs).
func (r *Relay) adminContactEmailPeek(w http.ResponseWriter, req *http.Request) {
	if !r.requireAdminStore(w, req) || !requireMethod(w, req, http.MethodPost) {
		return
	}
	token, ok := tokenBody(w, req)
	if !ok {
		return
	}
	link, err := r.admin.PeekEmailConfirmation(token)
	state := "live"
	switch {
	case errors.Is(err, ErrTokenUsed):
		state = "used"
	case errors.Is(err, ErrTokenExpired):
		state = "expired"
	case err != nil:
		contactError(w, err)
		return
	}
	writeJSON(w, map[string]any{"state": state, "login": link.Login, "address": link.Address})
}

func (r *Relay) adminContactEmailConfirm(w http.ResponseWriter, req *http.Request) {
	if !r.requireAdminStore(w, req) || !requireMethod(w, req, http.MethodPost) {
		return
	}
	token, ok := tokenBody(w, req)
	if !ok {
		return
	}
	link, err := r.admin.ConfirmEmail(token)
	if err != nil {
		contactError(w, err)
		return
	}
	writeJSON(w, map[string]any{
		"provider": link.Provider, "subject": link.Subject,
		"login": link.Login, "address": link.Address, "next": link.Next,
	})
}

// --- PGStore ---

func (p *PGStore) ContactEmail(provider, subject string) (ContactEmail, error) {
	if err := contactAccountEnabled(p.db, provider, subject, false); err != nil {
		return ContactEmail{}, err
	}
	var out ContactEmail
	var address, pending sql.NullString
	var confirmedAt, sentAt sql.NullTime
	err := p.db.QueryRow(
		`SELECT c.address, c.confirmed_at, l.address, l.created_at
		   FROM (SELECT $1::text AS provider, $2::text AS subject) k
		   LEFT JOIN contact_emails c ON c.provider = k.provider AND c.subject = k.subject
		   LEFT JOIN LATERAL (
		        SELECT e.address, e.created_at FROM email_confirmations e
		         WHERE e.provider = k.provider AND e.subject = k.subject
		           AND e.used_at IS NULL AND e.expires_at > now()
		         ORDER BY e.id DESC LIMIT 1) l ON true`,
		provider, subject,
	).Scan(&address, &confirmedAt, &pending, &sentAt)
	if err != nil {
		return out, err
	}
	out.Address = address.String
	out.ConfirmedAt = nullTimePtr(confirmedAt)
	if pending.Valid {
		out.Pending = pending.String
		out.PendingSentAt = nullTimePtr(sentAt)
	}
	return out, nil
}

const emailConfirmationColumns = `id, provider, subject, login, address, next, created_at, expires_at, used_at`

func scanEmailConfirmation(row rowScanner) (EmailConfirmation, error) {
	var out EmailConfirmation
	var usedAt sql.NullTime
	err := row.Scan(&out.ID, &out.Provider, &out.Subject, &out.Login, &out.Address, &out.Next,
		&out.CreatedAt, &out.ExpiresAt, &usedAt)
	out.UsedAt = nullTimePtr(usedAt)
	return out, err
}

// IssueEmailConfirmation mints a link under an advisory lock so concurrent
// sends cannot race past the daily identity cap or per-mailbox cooldown.
func (p *PGStore) IssueEmailConfirmation(provider, subject, login, address, next string) (EmailConfirmation, string, error) {
	var out EmailConfirmation
	var token string
	err := p.withTx(func(tx *sql.Tx) error {
		if err := contactAccountEnabled(tx, provider, subject, true); err != nil {
			return err
		}
		if _, err := tx.Exec(`SELECT pg_advisory_xact_lock(hashtext('wanctl_contact_email'))`); err != nil {
			return err
		}
		var current string
		err := tx.QueryRow(
			`SELECT address FROM contact_emails
			  WHERE provider = $1 AND subject = $2 AND confirmed_at IS NOT NULL`, provider, subject,
		).Scan(&current)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if current != "" && strings.EqualFold(current, address) {
			return ErrEmailUnchanged
		}

		var sends int
		var oldest sql.NullTime
		if err := tx.QueryRow(
			`SELECT count(*), min(created_at) FROM email_confirmations
			  WHERE provider = $1 AND subject = $2 AND created_at > now() - make_interval(secs => $3)`,
			provider, subject, emailSendWindow.Seconds(),
		).Scan(&sends, &oldest); err != nil {
			return err
		}
		if sends >= emailSendsPerDay {
			return &EmailRateError{Kind: ErrEmailRateIdentity, RetryAt: oldest.Time.Add(emailSendWindow)}
		}
		var last sql.NullTime
		if err := tx.QueryRow(
			`SELECT max(created_at) FROM email_confirmations
			  WHERE lower(address) = lower($1) AND failed_at IS NULL
			    AND created_at > now() - make_interval(secs => $2)`,
			address, emailAddressInterval.Seconds(),
		).Scan(&last); err != nil {
			return err
		}
		if last.Valid {
			return &EmailRateError{Kind: ErrEmailRateAddress, RetryAt: last.Time.Add(emailAddressInterval)}
		}

		token = newEmailToken()
		out, err = scanEmailConfirmation(tx.QueryRow(
			`INSERT INTO email_confirmations (token_hash, provider, subject, login, address, next, expires_at)
			 VALUES ($1, $2, $3, $4, $5, $6, now() + make_interval(secs => $7))
			 RETURNING `+emailConfirmationColumns,
			emailTokenHash(token), provider, subject, login, address, next, emailTokenTTL.Seconds(),
		))
		return err
	})
	if err != nil {
		return EmailConfirmation{}, "", err
	}
	return out, token, nil
}

// MarkEmailConfirmationSent supersedes older live links only after SMTP accepts delivery.
func (p *PGStore) MarkEmailConfirmationSent(id int) error {
	_, err := p.db.Exec(
		`UPDATE email_confirmations o SET expires_at = now()
		   FROM email_confirmations n
		  WHERE n.id = $1 AND o.provider = n.provider AND o.subject = n.subject
		    AND o.id <> n.id AND o.used_at IS NULL AND o.expires_at > now()`, id)
	return err
}

// FailEmailConfirmation expires a failed send while retaining the row for daily rate accounting.
func (p *PGStore) FailEmailConfirmation(id int) error {
	_, err := p.db.Exec(
		`UPDATE email_confirmations SET failed_at = now(), expires_at = LEAST(expires_at, now())
		  WHERE id = $1 AND used_at IS NULL`, id)
	return err
}

func (p *PGStore) CancelEmailConfirmations(provider, subject string) error {
	return p.withTx(func(tx *sql.Tx) error {
		if err := contactAccountEnabled(tx, provider, subject, true); err != nil {
			return err
		}
		_, err := tx.Exec(`UPDATE email_confirmations SET expires_at = now()
 WHERE provider = $1 AND subject = $2 AND used_at IS NULL AND expires_at > now()`, provider, subject)
		return err
	})
}

func emailConfirmationState(q sqlQuerier, token string, lock bool) (EmailConfirmation, error) {
	query := `SELECT ` + emailConfirmationColumns + `, expires_at <= now()
	            FROM email_confirmations WHERE token_hash = $1`
	if lock {
		query += " FOR UPDATE"
	}
	var out EmailConfirmation
	var usedAt sql.NullTime
	var expired bool
	err := q.QueryRow(query, emailTokenHash(token)).Scan(&out.ID, &out.Provider, &out.Subject, &out.Login,
		&out.Address, &out.Next, &out.CreatedAt, &out.ExpiresAt, &usedAt, &expired)
	if errors.Is(err, sql.ErrNoRows) {
		return EmailConfirmation{}, ErrTokenUnknown
	}
	if err != nil {
		return EmailConfirmation{}, err
	}
	if usedAt.Valid {
		out.UsedAt = nullTimePtr(usedAt)
		return out, ErrTokenUsed
	}
	if expired {
		return out, ErrTokenExpired
	}
	return out, nil
}

func (p *PGStore) PeekEmailConfirmation(token string) (EmailConfirmation, error) {
	return emailConfirmationState(p.db, token, false)
}

// ConfirmEmail spends a link, updates the identity's confirmed address, and
// expires any other live links for that identity.
func (p *PGStore) ConfirmEmail(token string) (EmailConfirmation, error) {
	return withTxValue(p, func(tx *sql.Tx) (EmailConfirmation, error) {
		link, err := emailConfirmationState(tx, token, true)
		if err != nil {
			return EmailConfirmation{}, err
		}
		if _, err := tx.Exec(`UPDATE email_confirmations SET used_at = now() WHERE id = $1`, link.ID); err != nil {
			return EmailConfirmation{}, err
		}
		if _, err := tx.Exec(
			`INSERT INTO contact_emails (provider, subject, address, confirmed_at)
			 VALUES ($1, $2, $3, now())
			 ON CONFLICT (provider, subject) DO UPDATE
			   SET address = EXCLUDED.address, confirmed_at = EXCLUDED.confirmed_at`,
			link.Provider, link.Subject, link.Address,
		); err != nil {
			return EmailConfirmation{}, err
		}
		if _, err := tx.Exec(
			`UPDATE email_confirmations SET expires_at = now()
			  WHERE provider = $1 AND subject = $2 AND used_at IS NULL AND expires_at > now()`,
			link.Provider, link.Subject,
		); err != nil {
			return EmailConfirmation{}, err
		}
		return link, nil
	})
}

// Lock admitted users through mutations so disabling cannot finish before a
// previously checked mutation commits. Missing users are applicants.
func contactAccountEnabled(q sqlQuerier, provider, subject string, lock bool) error {
	query := `SELECT disabled_at FROM users WHERE provider=$1 AND provider_subject=$2`
	if lock {
		query += " FOR SHARE"
	}
	var at sql.NullTime
	err := q.QueryRow(query, provider, subject).Scan(&at)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if at.Valid {
		return ErrAccountDisabled
	}
	return nil
}
