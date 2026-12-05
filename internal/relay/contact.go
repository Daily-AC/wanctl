package relay

import (
	"net/http"

	"wanctl/internal/relay/contact"
)

const emailTokenTTL = contact.TokenTTL

// ContactEmail is one identity's address as shown by the portal.
type ContactEmail = contact.Email

// EmailConfirmation is one confirmation link.
type EmailConfirmation = contact.Confirmation

// EmailRateError is a rate-limit refusal with the moment it lifts.
type EmailRateError = contact.RateError

// Error tokens matched verbatim by the portal.
var (
	ErrEmailInvalid      = contact.ErrEmailInvalid
	ErrEmailUnchanged    = contact.ErrEmailUnchanged
	ErrEmailRateIdentity = contact.ErrEmailRateIdentity
	ErrEmailRateAddress  = contact.ErrEmailRateAddress
	ErrTokenUnknown      = contact.ErrTokenUnknown
	ErrTokenUsed         = contact.ErrTokenUsed
	ErrTokenExpired      = contact.ErrTokenExpired
)

func contactAddress(input string) (string, error) { return contact.ValidateAddress(input) }
func identityParams(provider, subject string) (string, string, bool) {
	return contact.IdentityParams(provider, subject)
}
func requireIdentityParams(w http.ResponseWriter, provider, subject string) (string, string, bool) {
	return contact.RequireIdentityParams(w, provider, subject)
}

func (r *Relay) registerContact(mux *http.ServeMux) {
	(&contact.Handler{
		RequireAdmin: r.requireAdminStore,
		Store:        func() contact.Store { return r.admin },
		ErrDisabled:  ErrAccountDisabled,
	}).Register(mux)
}

func (p *PGStore) ContactEmail(provider, subject string) (ContactEmail, error) {
	return contact.Get(p.db, provider, subject, ErrAccountDisabled)
}
func (p *PGStore) IssueEmailConfirmation(provider, subject, login, address, next string) (EmailConfirmation, string, error) {
	return contact.Issue(p.db, provider, subject, login, address, next, ErrAccountDisabled)
}
func (p *PGStore) MarkEmailConfirmationSent(id int) error { return contact.MarkSent(p.db, id) }
func (p *PGStore) FailEmailConfirmation(id int) error     { return contact.MarkFailed(p.db, id) }
func (p *PGStore) CancelEmailConfirmations(provider, subject string) error {
	return contact.Cancel(p.db, provider, subject, ErrAccountDisabled)
}
func (p *PGStore) PeekEmailConfirmation(token string) (EmailConfirmation, error) {
	return contact.Peek(p.db, token)
}
func (p *PGStore) ConfirmEmail(token string) (EmailConfirmation, error) {
	return contact.Confirm(p.db, token)
}
