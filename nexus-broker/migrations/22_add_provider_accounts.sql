-- A workspace's account with a provider (#130).
--
-- A workspace can hold more than one account with one provider: a work and a
-- personal Google account, two Notion workspaces. Each account has its grants
-- (connections), and at most one of them is active at a time: a new consent for
-- the same account supersedes the account's previous connection, and leaves the
-- workspace's other accounts with that provider alone.
--
-- external_id is the provider's own stable id for the account (an OIDC sub, a
-- GitHub user id). It is NULL until the broker learns it; an account with no
-- external_id is the one the workspace has always had with the provider.
-- label is what a person reads (an email address, a handle).
-- is_default marks the account resolve returns when no account is named; at most
-- one per workspace and provider, and it changes only when asked, never by
-- recency.

CREATE TABLE IF NOT EXISTS provider_accounts (
    id           UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id VARCHAR(255) NOT NULL,
    provider_id  UUID NOT NULL REFERENCES provider_profiles(id),
    external_id  TEXT,
    label        TEXT,
    is_default   BOOLEAN NOT NULL DEFAULT FALSE,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    revoked_at   TIMESTAMPTZ
);

-- One account per provider-side identity in a workspace. NULL external_ids are
-- distinct, as SQL makes them.
CREATE UNIQUE INDEX IF NOT EXISTS provider_accounts_identity_unique
    ON provider_accounts (workspace_id, provider_id, external_id);

-- At most one default per workspace and provider among accounts in use.
CREATE UNIQUE INDEX IF NOT EXISTS provider_accounts_one_default
    ON provider_accounts (workspace_id, provider_id)
    WHERE is_default AND revoked_at IS NULL;

ALTER TABLE connections
    ADD COLUMN IF NOT EXISTS account_id UUID REFERENCES provider_accounts(id);

CREATE INDEX IF NOT EXISTS idx_connections_account ON connections (account_id);

-- Existing data: every workspace and provider with an active connection gets one
-- account, its default, with no external_id yet. Its newest active connection is
-- attached to it; nothing else changes, so resolve, token and refresh answer
-- exactly as before. Older connections (superseded, revoked, failed) stay
-- unattached, as the history they are.
INSERT INTO provider_accounts (workspace_id, provider_id, is_default)
SELECT DISTINCT c.workspace_id, c.provider_id, TRUE
FROM connections c
WHERE c.status = 'active'
  AND NOT EXISTS (
      SELECT 1 FROM provider_accounts a
      WHERE a.workspace_id = c.workspace_id
        AND a.provider_id = c.provider_id
        AND a.is_default AND a.revoked_at IS NULL
  );

UPDATE connections c
SET account_id = a.id
FROM provider_accounts a
WHERE c.account_id IS NULL
  AND a.workspace_id = c.workspace_id
  AND a.provider_id = c.provider_id
  AND a.is_default AND a.revoked_at IS NULL
  AND c.id = (
      SELECT newest.id FROM connections newest
      WHERE newest.workspace_id = c.workspace_id
        AND newest.provider_id = c.provider_id
        AND newest.status = 'active'
      ORDER BY newest.updated_at DESC, newest.id
      LIMIT 1
  );

-- At most one active connection per account, held by the database.
CREATE UNIQUE INDEX IF NOT EXISTS connections_one_active_per_account
    ON connections (account_id)
    WHERE status = 'active' AND account_id IS NOT NULL;
