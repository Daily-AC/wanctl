package relay

import (
	"context"
	"database/sql"
	"time"

	"wanctl/internal/delegation"
)

// CleanupDelegations deletes inactive delegation records older than retention
// (at least delegation.MinRetention so expired tickets cannot revive deleted IDs).
// Owner tokens and audit rows are preserved.
func (p *PGStore) CleanupDelegations(ctx context.Context, retention time.Duration) error {
	if retention < delegation.MinRetention {
		return delegation.ErrInvalid
	}
	cutoff := time.Now().Add(-retention)
	for {
		deleted, err := p.cleanupDelegationBatch(ctx, cutoff)
		if err != nil || deleted == 0 {
			return err
		}
	}
}

func (p *PGStore) cleanupDelegationBatch(ctx context.Context, cutoff time.Time) (int, error) {
	return withTxValueContext(ctx, p, func(tx *sql.Tx) (int, error) {
		type expiredRow struct {
			id      string
			tokenID sql.NullInt64
		}
		// Lock only requests (SKIP LOCKED so concurrent cleanup workers never collide).
		batch, err := scanRowsContext(ctx, tx, func(r rowScanner) (expiredRow, error) {
			var row expiredRow
			return row, r.Scan(&row.id, &row.tokenID)
		}, `SELECT r.id,t.id
 FROM delegation_requests r LEFT JOIN tokens t ON t.id=r.token_id
 WHERE r.created_at<$1 AND (
   r.status='rejected' OR
   (r.status='pending' AND r.request_expires_at<=now()) OR
   (r.status='approved' AND (t.id IS NULL OR t.revoked_at IS NOT NULL OR
     t.expires_at IS NULL OR t.expires_at<=now() OR
     EXISTS (SELECT 1 FROM delegation_devices g LEFT JOIN devices d
       ON d.owner_namespace=g.namespace AND d.device_id=g.device_id
       AND d.uses_device_id AND d.fingerprint=g.fingerprint
       WHERE g.grant_id=r.id AND d.id IS NULL)))
 ) ORDER BY r.created_at,r.id LIMIT 256 FOR UPDATE OF r SKIP LOCKED`, cutoff)
		if err != nil || len(batch) == 0 {
			return 0, err
		}
		ids := make([]string, 0, len(batch))
		var tokenIDs []int64
		for _, row := range batch {
			ids = append(ids, row.id)
			if row.tokenID.Valid {
				tokenIDs = append(tokenIDs, row.tokenID.Int64)
			}
		}
		for _, statement := range []string{
			`DELETE FROM delegation_jobs WHERE grant_id=ANY($1::text[])`,
			`DELETE FROM delegation_devices WHERE grant_id=ANY($1::text[])`,
			`DELETE FROM delegation_requests WHERE id=ANY($1::text[])`,
		} {
			if _, err := tx.ExecContext(ctx, statement, ids); err != nil {
				return 0, err
			}
		}
		if len(tokenIDs) > 0 {
			if _, err := tx.ExecContext(ctx, `DELETE FROM tokens WHERE id=ANY($1::integer[]) AND kind='delegated'`, tokenIDs); err != nil {
				return 0, err
			}
		}
		return len(ids), nil
	})
}
