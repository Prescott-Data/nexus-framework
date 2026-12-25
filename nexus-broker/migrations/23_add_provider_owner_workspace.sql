-- Provider profiles owned by one workspace.
--
-- A workspace may register its own client (its own OAuth app registration,
-- its own machine identity) for a provider. Such a profile is used only for
-- that workspace's connections: it never appears in a catalog or a lookup by
-- name, and a connection of any other workspace may not use it.
--
-- owner_workspace is NULL for the global profiles every workspace shares, as
-- every existing profile is.

ALTER TABLE provider_profiles
    ADD COLUMN IF NOT EXISTS owner_workspace VARCHAR(255);

-- Name uniqueness among non-deleted profiles becomes per owner: one global
-- profile per name, and one profile per name for each owner, so an owned
-- "drive" may sit beside the global "drive". Two partial indexes, because
-- NULLs are distinct in a unique index.
DROP INDEX IF EXISTS idx_provider_profiles_name_unique;

CREATE UNIQUE INDEX IF NOT EXISTS idx_provider_profiles_name_unique
    ON provider_profiles (name)
    WHERE deleted_at IS NULL AND owner_workspace IS NULL;

CREATE UNIQUE INDEX IF NOT EXISTS idx_provider_profiles_owned_name_unique
    ON provider_profiles (owner_workspace, name)
    WHERE deleted_at IS NULL AND owner_workspace IS NOT NULL;

COMMENT ON INDEX idx_provider_profiles_name_unique IS
'Global provider names are unique among non-deleted global providers.';
COMMENT ON INDEX idx_provider_profiles_owned_name_unique IS
'A workspace''s own provider names are unique among its non-deleted providers; the index also serves listing a workspace''s own providers.';
