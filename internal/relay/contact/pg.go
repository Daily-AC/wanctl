package contact

import (
	"database/sql"
	"errors"
	"strings"

	"wanctl/internal/relay/pgutil"
)

const confirmationColumns = `id, provider, subject, login, address, next, created_at, expires_at, used_at`

func scanConfirmation(row pgutil.RowScanner) (Confirmation, error) {
	var out Confirmation
	var usedAt sql.NullTime
	err := row.Scan(&out.ID, &out.Provider, &out.Subject, &out.Login, &out.Address, &out.Next,
		&out.CreatedAt, &out.ExpiresAt, &usedAt)
	out.UsedAt = pgutil.NullTimePtr(usedAt)
	return out, err
}

// Get returns the confirmed and pending contact email for (provider, subject).
func Get(db *sql.DB, provider, subject string, errDisabled error) (Email, error) {
	if err := accountEnabled(db, provider, subject, false, errDisabled); err != nil {
		return Email{}, err
	}
	var out Email
	var address, pending sql.NullString
	var confirmedAt, sentAt sql.NullTime
	err := db.QueryRow(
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
	out.ConfirmedAt = pgutil.NullTimePtr(confirmedAt)
	if pending.Valid {
		out.Pending = pending.String
		out.PendingSentAt = pgutil.NullTimePtr(sentAt)
	}
	return out, nil
}

// Issue mints a confirmation link under an advisory lock so concurrent sends
// cannot race past the daily identity cap or per-mailbox cooldown.
func Issue(db *sql.DB, provider, subject, login, address, next string, errDisabled error) (Confirmation, string, error) {
	var out Confirmation
	var token string
	err := pgutil.WithTx(db, func(tx *sql.Tx) error {
		if err := accountEnabled(tx, provider, subject, true, errDisabled); err != nil {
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
			provider, subject, SendWindow.Seconds(),
		).Scan(&sends, &oldest); err != nil {
			return err
		}
		if sends >= SendsPerDay {
			return &RateError{Kind: ErrEmailRateIdentity, RetryAt: oldest.Time.Add(SendWindow)}
		}
		var last sql.NullTime
		if err := tx.QueryRow(
			`SELECT max(created_at) FROM email_confirmations
			  WHERE lower(address) = lower($1) AND failed_at IS NULL
			    AND created_at > now() - make_interval(secs => $2)`,
			address, AddressInterval.Seconds(),
		).Scan(&last); err != nil {
			return err
		}
		if last.Valid {
			return &RateError{Kind: ErrEmailRateAddress, RetryAt: last.Time.Add(AddressInterval)}
		}
		token = newToken()
		out, err = scanConfirmation(tx.QueryRow(
			`INSERT INTO email_confirmations (token_hash, provider, subject, login, address, next, expires_at)
			 VALUES ($1, $2, $3, $4, $5, $6, now() + make_interval(secs => $7))
			 RETURNING `+confirmationColumns,
			tokenHash(token), provider, subject, login, address, next, TokenTTL.Seconds(),
		))
		return err
	})
	if err != nil {
		return Confirmation{}, "", err
	}
	return out, token, nil
}

// MarkSent supersedes older live links only after SMTP accepts delivery.
func MarkSent(db *sql.DB, id int) error {
	_, err := db.Exec(
		`UPDATE email_confirmations o SET expires_at = now()
		   FROM email_confirmations n
		  WHERE n.id = $1 AND o.provider = n.provider AND o.subject = n.subject
		    AND o.id <> n.id AND o.used_at IS NULL AND o.expires_at > now()`, id)
	return err
}

// MarkFailed expires a failed send while retaining the row for daily rate accounting.
func MarkFailed(db *sql.DB, id int) error {
	_, err := db.Exec(
		`UPDATE email_confirmations SET failed_at = now(), expires_at = LEAST(expires_at, now())
		  WHERE id = $1 AND used_at IS NULL`, id)
	return err
}

// Cancel expires all pending confirmation links for (provider, subject).
func Cancel(db *sql.DB, provider, subject string, errDisabled error) error {
	return pgutil.WithTx(db, func(tx *sql.Tx) error {
		if err := accountEnabled(tx, provider, subject, true, errDisabled); err != nil {
			return err
		}
		_, err := tx.Exec(`UPDATE email_confirmations SET expires_at = now()
 WHERE provider = $1 AND subject = $2 AND used_at IS NULL AND expires_at > now()`, provider, subject)
		return err
	})
}

func confirmationState(q pgutil.SQLQuerier, token string, lock bool) (Confirmation, error) {
	query := `SELECT ` + confirmationColumns + `, expires_at <= now()
	            FROM email_confirmations WHERE token_hash = $1`
	if lock {
		query += " FOR UPDATE"
	}
	var out Confirmation
	var usedAt sql.NullTime
	var expired bool
	err := q.QueryRow(query, tokenHash(token)).Scan(&out.ID, &out.Provider, &out.Subject, &out.Login,
		&out.Address, &out.Next, &out.CreatedAt, &out.ExpiresAt, &usedAt, &expired)
	if errors.Is(err, sql.ErrNoRows) {
		return Confirmation{}, ErrTokenUnknown
	}
	if err != nil {
		return Confirmation{}, err
	}
	if usedAt.Valid {
		out.UsedAt = pgutil.NullTimePtr(usedAt)
		return out, ErrTokenUsed
	}
	if expired {
		return out, ErrTokenExpired
	}
	return out, nil
}

// Peek returns the state of a confirmation link without spending it.
func Peek(db *sql.DB, token string) (Confirmation, error) {
	return confirmationState(db, token, false)
}

// Confirm spends a link, updates contact_emails, and expires sibling live links.
func Confirm(db *sql.DB, token string) (Confirmation, error) {
	return pgutil.WithTxValue(db, func(tx *sql.Tx) (Confirmation, error) {
		link, err := confirmationState(tx, token, true)
		if err != nil {
			return Confirmation{}, err
		}
		if _, err := tx.Exec(`UPDATE email_confirmations SET used_at = now() WHERE id = $1`, link.ID); err != nil {
			return Confirmation{}, err
		}
		if _, err := tx.Exec(
			`INSERT INTO contact_emails (provider, subject, address, confirmed_at)
			 VALUES ($1, $2, $3, now())
			 ON CONFLICT (provider, subject) DO UPDATE
			   SET address = EXCLUDED.address, confirmed_at = EXCLUDED.confirmed_at`,
			link.Provider, link.Subject, link.Address,
		); err != nil {
			return Confirmation{}, err
		}
		if _, err := tx.Exec(
			`UPDATE email_confirmations SET expires_at = now()
			  WHERE provider = $1 AND subject = $2 AND used_at IS NULL AND expires_at > now()`,
			link.Provider, link.Subject,
		); err != nil {
			return Confirmation{}, err
		}
		return link, nil
	})
}

// Lock admitted users through mutations so disabling cannot finish before a
// previously checked mutation commits. Missing users are applicants.
func accountEnabled(q pgutil.SQLQuerier, provider, subject string, lock bool, errDisabled error) error {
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
		return errDisabled
	}
	return nil
}
