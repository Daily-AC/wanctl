-- Drop the legacy single-column unique constraint/index on users(provider_subject)
-- so distinct providers may share the same subject value (002 already added the
-- composite users_provider_provider_subject_key index).
ALTER TABLE users DROP CONSTRAINT IF EXISTS U&"users_fei\0073hu_open_id_key";
DROP INDEX IF EXISTS U&"users_fei\0073hu_open_id_key";

-- Deduplicate pending login-bound invites case-insensitively (keeping the lowest id),
-- normalize remaining pending logins to trimmed lowercase, and enforce
-- case-insensitive uniqueness on pending invites at the database level.
DELETE FROM invites a
 USING invites b
 WHERE a.used_at IS NULL
   AND b.used_at IS NULL
   AND a.github_login IS NOT NULL
   AND b.github_login IS NOT NULL
   AND lower(btrim(a.github_login)) = lower(btrim(b.github_login))
   AND a.id > b.id;

UPDATE invites
   SET github_login = lower(btrim(github_login))
 WHERE used_at IS NULL
   AND github_login IS NOT NULL
   AND github_login <> lower(btrim(github_login));

DROP INDEX IF EXISTS invites_pending_github_login_key;
CREATE UNIQUE INDEX IF NOT EXISTS invites_pending_github_login_key
    ON invites (lower(github_login)) WHERE used_at IS NULL;

-- Keep an exact-match partial unique index alongside the case-insensitive one
-- so rolling back to v0.30.0 (which uses ON CONFLICT (github_login) WHERE used_at IS NULL)
-- never fails with PostgreSQL 42P10. Since lower(github_login) uniqueness is strictly
-- stronger, this index rejects no valid writes.
CREATE UNIQUE INDEX IF NOT EXISTS invites_pending_github_login_compat_key
    ON invites (github_login) WHERE used_at IS NULL;

-- Unlink orphaned docs rows (without deleting articles) and enforce
-- docs.group_id -> doc_groups(id) ON DELETE RESTRICT.
UPDATE docs d
   SET group_id = NULL
 WHERE d.group_id IS NOT NULL
   AND NOT EXISTS (SELECT 1 FROM doc_groups g WHERE g.id = d.group_id);

DO $$
BEGIN
    IF NOT EXISTS (
        SELECT 1
          FROM pg_constraint c
          JOIN pg_class t ON t.oid = c.conrelid
          JOIN pg_namespace n ON n.oid = t.relnamespace
         WHERE n.nspname = current_schema()
           AND t.relname = 'docs'
           AND c.conname = 'docs_group_id_fkey'
    ) THEN
        ALTER TABLE docs
            ADD CONSTRAINT docs_group_id_fkey
            FOREIGN KEY (group_id) REFERENCES doc_groups (id) ON DELETE RESTRICT;
    END IF;
END $$;
