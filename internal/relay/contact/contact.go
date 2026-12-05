// Package contact implements contact-email validation, rate-limited confirmation
// link issuance/redemption, admin HTTP routes, and Postgres persistence.
package contact

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/mail"
	"strconv"
	"strings"
	"time"
	"unicode"

	"wanctl/internal/relay/httpkit"
)

const (
	TokenTTL        = 24 * time.Hour
	SendsPerDay     = 5
	SendWindow      = 24 * time.Hour
	AddressInterval = 10 * time.Minute
)

// Email is one identity's address as shown by the portal.
type Email struct {
	Address       string     `json:"address"`
	ConfirmedAt   *time.Time `json:"confirmed_at"`
	Pending       string     `json:"pending,omitempty"`
	PendingSentAt *time.Time `json:"pending_sent_at,omitempty"`
}

// Confirmed returns the address mail may go to, or "".
func (c Email) Confirmed() string {
	if c.ConfirmedAt == nil {
		return ""
	}
	return c.Address
}

// Confirmation is one email confirmation link.
type Confirmation struct {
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

// RateError is a rate-limit refusal with the moment it lifts.
type RateError struct {
	Kind    error
	RetryAt time.Time
}

func (e *RateError) Error() string { return e.Kind.Error() }
func (e *RateError) Unwrap() error { return e.Kind }

// ValidateAddress validates and trims an email address, rejecting control chars
// and GitHub noreply addresses.
func ValidateAddress(input string) (string, error) {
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

// IdentityParams normalizes (provider, subject) and reports whether both are non-empty.
func IdentityParams(provider, subject string) (string, string, bool) {
	provider = strings.ToLower(strings.TrimSpace(provider))
	subject = strings.TrimSpace(subject)
	return provider, subject, provider != "" && subject != ""
}

// RequireIdentityParams normalizes (provider, subject) or writes HTTP 400.
func RequireIdentityParams(w http.ResponseWriter, provider, subject string) (string, string, bool) {
	p, s, ok := IdentityParams(provider, subject)
	if !ok {
		http.Error(w, "provider and subject required", http.StatusBadRequest)
		return "", "", false
	}
	return p, s, true
}

func tokenHash(token string) []byte {
	sum := sha256.Sum256([]byte(token))
	return sum[:]
}

func newToken() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic("relay: crypto/rand failed: " + err.Error())
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

// Store is the persistence subset required by the contact-email admin endpoints.
type Store interface {
	ContactEmail(provider, subject string) (Email, error)
	IssueEmailConfirmation(provider, subject, login, address, next string) (Confirmation, string, error)
	MarkEmailConfirmationSent(id int) error
	FailEmailConfirmation(id int) error
	CancelEmailConfirmations(provider, subject string) error
	PeekEmailConfirmation(token string) (Confirmation, error)
	ConfirmEmail(token string) (Confirmation, error)
}

// Handler serves /admin/contact-email* routes. Confirmation happens only on
// POST so corporate mail scanners performing GET cannot confirm links.
type Handler struct {
	RequireAdmin func(http.ResponseWriter, *http.Request) bool
	Store        func() Store
	ErrDisabled  error
}

// Register mounts /admin/contact-email* on mux.
func (h *Handler) Register(mux *http.ServeMux) {
	mux.HandleFunc("/admin/contact-email", h.handleGet)
	mux.HandleFunc("/admin/contact-email/send", h.handleSend)
	mux.HandleFunc("/admin/contact-email/sent", h.handleMark(func(s Store, id int) error { return s.MarkEmailConfirmationSent(id) }))
	mux.HandleFunc("/admin/contact-email/failed", h.handleMark(func(s Store, id int) error { return s.FailEmailConfirmation(id) }))
	mux.HandleFunc("/admin/contact-email/cancel", h.handleCancel)
	mux.HandleFunc("/admin/contact-email/peek", h.handlePeek)
	mux.HandleFunc("/admin/contact-email/confirm", h.handleConfirm)
}

func (h *Handler) writeError(w http.ResponseWriter, err error) {
	var rate *RateError
	switch {
	case errors.As(err, &rate):
		if secs := int(time.Until(rate.RetryAt).Seconds()) + 1; secs > 0 {
			w.Header().Set("Retry-After", strconv.Itoa(secs))
		}
		httpkit.WriteErrorToken(w, http.StatusTooManyRequests, rate.Kind.Error())
	case h.ErrDisabled != nil && errors.Is(err, h.ErrDisabled):
		httpkit.WriteErrorToken(w, http.StatusForbidden, err.Error())
	case errors.Is(err, ErrEmailInvalid):
		httpkit.WriteErrorToken(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, ErrEmailUnchanged):
		httpkit.WriteErrorToken(w, http.StatusConflict, err.Error())
	case errors.Is(err, ErrTokenUnknown):
		httpkit.WriteErrorToken(w, http.StatusNotFound, err.Error())
	case errors.Is(err, ErrTokenUsed), errors.Is(err, ErrTokenExpired):
		httpkit.WriteErrorToken(w, http.StatusGone, err.Error())
	default:
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

func (h *Handler) handleGet(w http.ResponseWriter, req *http.Request) {
	if !h.RequireAdmin(w, req) || !httpkit.RequireMethod(w, req, http.MethodGet) {
		return
	}
	provider, subject, ok := RequireIdentityParams(w, req.URL.Query().Get("provider"), req.URL.Query().Get("subject"))
	if !ok {
		return
	}
	out, err := h.Store().ContactEmail(provider, subject)
	if err != nil {
		h.writeError(w, err)
		return
	}
	httpkit.WriteJSON(w, out)
}

func (h *Handler) handleSend(w http.ResponseWriter, req *http.Request) {
	if !h.RequireAdmin(w, req) || !httpkit.RequireMethod(w, req, http.MethodPost) {
		return
	}
	var body struct {
		Provider string `json:"provider"`
		Subject  string `json:"subject"`
		Login    string `json:"login"`
		Address  string `json:"address"`
		Next     string `json:"next"`
	}
	if !httpkit.DecodeJSON(w, req, &body) {
		return
	}
	provider, subject, ok := RequireIdentityParams(w, body.Provider, body.Subject)
	if !ok {
		return
	}
	address, err := ValidateAddress(body.Address)
	if err != nil {
		h.writeError(w, err)
		return
	}
	next := body.Next
	if next == "" {
		next = "/"
	}
	sent, token, err := h.Store().IssueEmailConfirmation(provider, subject, strings.TrimSpace(body.Login), address, next)
	if err != nil {
		h.writeError(w, err)
		return
	}
	httpkit.WriteJSON(w, map[string]any{"id": sent.ID, "token": token, "address": sent.Address, "expires_at": sent.ExpiresAt})
}

func (h *Handler) handleMark(fn func(Store, int) error) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		if !h.RequireAdmin(w, req) || !httpkit.RequireMethod(w, req, http.MethodPost) {
			return
		}
		var body struct {
			ID int `json:"id"`
		}
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil || body.ID <= 0 {
			http.Error(w, "id required", http.StatusBadRequest)
			return
		}
		httpkit.WriteStatusOrError(w, http.StatusNoContent, fn(h.Store(), body.ID))
	}
}

func (h *Handler) handleCancel(w http.ResponseWriter, req *http.Request) {
	if !h.RequireAdmin(w, req) || !httpkit.RequireMethod(w, req, http.MethodPost) {
		return
	}
	var body struct {
		Provider string `json:"provider"`
		Subject  string `json:"subject"`
	}
	if !httpkit.DecodeJSON(w, req, &body) {
		return
	}
	provider, subject, ok := RequireIdentityParams(w, body.Provider, body.Subject)
	if !ok {
		return
	}
	if err := h.Store().CancelEmailConfirmations(provider, subject); err != nil {
		h.writeError(w, err)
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

// handlePeek inspects a link without spending it (POST keeps tokens out of URLs).
func (h *Handler) handlePeek(w http.ResponseWriter, req *http.Request) {
	if !h.RequireAdmin(w, req) || !httpkit.RequireMethod(w, req, http.MethodPost) {
		return
	}
	token, ok := tokenBody(w, req)
	if !ok {
		return
	}
	link, err := h.Store().PeekEmailConfirmation(token)
	state := "live"
	switch {
	case errors.Is(err, ErrTokenUsed):
		state = "used"
	case errors.Is(err, ErrTokenExpired):
		state = "expired"
	case err != nil:
		h.writeError(w, err)
		return
	}
	httpkit.WriteJSON(w, map[string]any{"state": state, "login": link.Login, "address": link.Address})
}

func (h *Handler) handleConfirm(w http.ResponseWriter, req *http.Request) {
	if !h.RequireAdmin(w, req) || !httpkit.RequireMethod(w, req, http.MethodPost) {
		return
	}
	token, ok := tokenBody(w, req)
	if !ok {
		return
	}
	link, err := h.Store().ConfirmEmail(token)
	if err != nil {
		h.writeError(w, err)
		return
	}
	httpkit.WriteJSON(w, map[string]any{
		"provider": link.Provider, "subject": link.Subject,
		"login": link.Login, "address": link.Address, "next": link.Next,
	})
}
