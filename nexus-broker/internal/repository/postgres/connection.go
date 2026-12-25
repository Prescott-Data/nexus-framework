package postgres

import (
	"context"
	"database/sql"
	"time"

	"github.com/Prescott-Data/nexus-framework/nexus-broker/internal/domain"
	"github.com/Prescott-Data/nexus-framework/nexus-broker/internal/repository"
	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/lib/pq"
)

type connectionRepository struct {
	db *sqlx.DB
}

// NewConnectionRepository creates a new Postgres ConnectionRepository
func NewConnectionRepository(db *sqlx.DB) repository.ConnectionRepository {
	return &connectionRepository{db: db}
}

// InTx executes fn inside a database transaction. The transaction is stored in
// context so token/connection repository writes in the same request are atomic.
func (r *connectionRepository) InTx(ctx context.Context, fn func(context.Context) error) error {
	tx, err := r.db.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	ctxWithTx := withTx(ctx, tx)
	if err := fn(ctxWithTx); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

func (r *connectionRepository) Create(ctx context.Context, conn *domain.Connection) error {
	_, err := execerFromContext(ctx, r.db).ExecContext(ctx, `
		INSERT INTO connections (id, workspace_id, provider_id, code_verifier, scopes, return_url, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7)`,
		conn.ID, conn.WorkspaceID, conn.ProviderID, conn.CodeVerifier, pq.Array(conn.Scopes), conn.ReturnURL, conn.ExpiresAt)
	return err
}

func (r *connectionRepository) GetPending(ctx context.Context, id uuid.UUID) (*domain.Connection, error) {
	var conn domain.Connection
	err := r.db.QueryRowContext(ctx, `
		SELECT id, code_verifier, return_url, provider_id, scopes
		FROM connections
		WHERE id = $1 AND status = 'pending' AND expires_at > NOW()`, id).
		Scan(&conn.ID, &conn.CodeVerifier, &conn.ReturnURL, &conn.ProviderID, pq.Array(&conn.Scopes))
	if err != nil {
		return nil, err
	}
	return &conn, nil
}

func (r *connectionRepository) GetWithProvider(ctx context.Context, id uuid.UUID) (*domain.ConnectionWithProvider, error) {
	var conn domain.ConnectionWithProvider
	var expiresAt sql.NullTime
	err := r.db.QueryRowContext(ctx, `
		SELECT c.id, c.workspace_id, c.provider_id, c.status, c.scopes, c.return_url,
		       p.name, p.auth_type, COALESCE(p.auth_header, ''), COALESCE(p.api_base_url, ''), COALESCE(p.user_info_endpoint, ''), p.params,
		       COALESCE(c.health_status, 'unknown'), c.expires_at, p.owner_workspace
		FROM connections c
		JOIN provider_profiles p ON p.id = c.provider_id
		WHERE c.id = $1`, id).
		Scan(&conn.ID, &conn.WorkspaceID, &conn.ProviderID, &conn.Status, pq.Array(&conn.Scopes), &conn.ReturnURL,
			&conn.ProviderName, &conn.AuthType, &conn.AuthHeader, &conn.APIBaseURL, &conn.UserInfoEndpoint, &conn.ProviderParams,
			&conn.HealthStatus, &expiresAt, &conn.ProviderOwnerWorkspace)
	if err != nil {
		return nil, err
	}
	if expiresAt.Valid {
		conn.ExpiresAt = expiresAt.Time
	}
	return &conn, nil
}

// connectionWithProviderCols is what GetWithProvider and resolve read.
const connectionWithProviderCols = `
		c.id, c.workspace_id, c.provider_id, c.status, c.scopes, c.return_url,
		p.name, p.auth_type, COALESCE(p.auth_header, ''), COALESCE(p.api_base_url, ''), COALESCE(p.user_info_endpoint, ''), p.params,
		COALESCE(c.health_status, 'unknown'), p.owner_workspace`

func scanConnectionWithProvider(row interface{ Scan(...interface{}) error }, conn *domain.ConnectionWithProvider, extra ...interface{}) error {
	dest := []interface{}{&conn.ID, &conn.WorkspaceID, &conn.ProviderID, &conn.Status, pq.Array(&conn.Scopes), &conn.ReturnURL,
		&conn.ProviderName, &conn.AuthType, &conn.AuthHeader, &conn.APIBaseURL, &conn.UserInfoEndpoint, &conn.ProviderParams,
		&conn.HealthStatus, &conn.ProviderOwnerWorkspace}
	return row.Scan(append(dest, extra...)...)
}

// GetActiveByWorkspaceAndProvider: see the interface. Without an account, the
// default account's active connection sorts first; a connection with no
// account, or a workspace with no default, falls back to the newest, so a
// workspace with one connection per provider resolves exactly as before.
func (r *connectionRepository) GetActiveByWorkspaceAndProvider(ctx context.Context, workspaceID, providerName, account string) (*domain.ConnectionWithProvider, error) {
	if account == "" {
		var conn domain.ConnectionWithProvider
		err := scanConnectionWithProvider(r.db.QueryRowContext(ctx, `
			SELECT`+connectionWithProviderCols+`
			FROM connections c
			JOIN provider_profiles p ON p.id = c.provider_id
			LEFT JOIN provider_accounts a ON a.id = c.account_id
			WHERE c.workspace_id = $1 AND p.name = $2 AND c.status = 'active'
			  AND (p.owner_workspace IS NULL OR p.owner_workspace = c.workspace_id)
			ORDER BY COALESCE(a.is_default AND a.revoked_at IS NULL, FALSE) DESC, c.updated_at DESC
			LIMIT 1`, workspaceID, providerName), &conn)
		if err != nil {
			return nil, err
		}
		return &conn, nil
	}

	// The account by id beats the account by external id beats the account by
	// label. Two rows are read so a label shared by two accounts is reported
	// rather than one of them picked.
	rows, err := r.db.QueryContext(ctx, `
		SELECT`+connectionWithProviderCols+`, a.id,
		       CASE WHEN a.id::text = $3 THEN 0 WHEN a.external_id = $3 THEN 1 ELSE 2 END AS rank
		FROM connections c
		JOIN provider_profiles p ON p.id = c.provider_id
		JOIN provider_accounts a ON a.id = c.account_id
		WHERE c.workspace_id = $1 AND p.name = $2 AND c.status = 'active'
			  AND (p.owner_workspace IS NULL OR p.owner_workspace = c.workspace_id)
		  AND a.revoked_at IS NULL
		  AND (a.id::text = $3 OR a.external_id = $3 OR a.label = $3)
		ORDER BY rank, c.updated_at DESC
		LIMIT 2`, workspaceID, providerName, account)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type match struct {
		conn    domain.ConnectionWithProvider
		account uuid.UUID
		rank    int
	}
	var found []match
	for rows.Next() {
		var m match
		if err := scanConnectionWithProvider(rows, &m.conn, &m.account, &m.rank); err != nil {
			return nil, err
		}
		found = append(found, m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	switch {
	case len(found) == 0:
		return nil, sql.ErrNoRows
	case len(found) == 2 && found[0].rank == 2 && found[1].rank == 2 && found[0].account != found[1].account:
		return nil, repository.ErrAccountAmbiguous
	}
	return &found[0].conn, nil
}

const accountCols = `a.id, a.workspace_id, a.provider_id, p.name, a.external_id, a.label, a.is_default, a.created_at, a.revoked_at`

func scanAccount(row interface{ Scan(...interface{}) error }, a *domain.Account, extra ...interface{}) error {
	dest := []interface{}{&a.ID, &a.WorkspaceID, &a.ProviderID, &a.ProviderName, &a.ExternalID, &a.Label, &a.IsDefault, &a.CreatedAt, &a.RevokedAt}
	return row.Scan(append(dest, extra...)...)
}

func (r *connectionRepository) ListAccounts(ctx context.Context, workspaceID, providerName string) ([]domain.AccountSummary, error) {
	rows, err := r.db.QueryContext(ctx, `
		SELECT `+accountCols+`,
		       c.id, c.status, c.scopes, COALESCE(c.health_status, 'unknown'), c.updated_at
		FROM provider_accounts a
		JOIN provider_profiles p ON p.id = a.provider_id AND p.deleted_at IS NULL
		LEFT JOIN connections c ON c.account_id = a.id AND c.status = 'active'
		WHERE a.workspace_id = $1 AND a.revoked_at IS NULL
		  AND ($2 = '' OR p.name = $2)
		ORDER BY p.name, a.is_default DESC, a.created_at`, workspaceID, providerName)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	accounts := []domain.AccountSummary{}
	for rows.Next() {
		var a domain.Account
		var connID uuid.NullUUID
		var status, health sql.NullString
		var scopes []string
		var updated sql.NullTime
		if err := scanAccount(rows, &a, &connID, &status, pq.Array(&scopes), &health, &updated); err != nil {
			return nil, err
		}
		summary := domain.AccountSummary{
			ID: a.ID, ProviderID: a.ProviderID, ProviderName: a.ProviderName,
			ExternalID: a.ExternalID, Label: a.Label, IsDefault: a.IsDefault, CreatedAt: a.CreatedAt,
		}
		if connID.Valid {
			if scopes == nil {
				scopes = []string{}
			}
			summary.Connection = &domain.AccountConnection{
				ID: connID.UUID, Status: status.String, Scopes: scopes, HealthStatus: health.String, UpdatedAt: updated.Time,
			}
		}
		accounts = append(accounts, summary)
	}
	return accounts, rows.Err()
}

func (r *connectionRepository) GetAccount(ctx context.Context, id uuid.UUID) (*domain.Account, error) {
	var a domain.Account
	if err := scanAccount(r.db.QueryRowContext(ctx, `
		SELECT `+accountCols+`
		FROM provider_accounts a JOIN provider_profiles p ON p.id = a.provider_id
		WHERE a.id = $1`, id), &a); err != nil {
		return nil, err
	}
	return &a, nil
}

// SetDefaultAccount takes the same advisory lock as Activate, so a consent that
// would make a new account the default can't race it.
func (r *connectionRepository) SetDefaultAccount(ctx context.Context, id uuid.UUID) error {
	if !inTx(ctx) {
		return r.InTx(ctx, func(txCtx context.Context) error { return r.SetDefaultAccount(txCtx, id) })
	}
	q := queryerFromContext(ctx, r.db)
	var workspaceID string
	var providerID uuid.UUID
	if err := q.QueryRowContext(ctx, `
		SELECT workspace_id, provider_id FROM provider_accounts WHERE id = $1 AND revoked_at IS NULL`, id).
		Scan(&workspaceID, &providerID); err != nil {
		return err
	}
	if _, err := q.ExecContext(ctx,
		`SELECT pg_advisory_xact_lock(hashtextextended('provider_accounts:' || $1 || ':' || $2::text, 0))`,
		workspaceID, providerID); err != nil {
		return err
	}
	if _, err := q.ExecContext(ctx, `
		UPDATE provider_accounts SET is_default = FALSE, updated_at = NOW()
		WHERE workspace_id = $1 AND provider_id = $2 AND is_default AND id != $3`,
		workspaceID, providerID, id); err != nil {
		return err
	}
	res, err := q.ExecContext(ctx, `
		UPDATE provider_accounts SET is_default = TRUE, updated_at = NOW()
		WHERE id = $1 AND revoked_at IS NULL`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

func (r *connectionRepository) SetAccountLabel(ctx context.Context, id uuid.UUID, label string) error {
	res, err := execerFromContext(ctx, r.db).ExecContext(ctx, `
		UPDATE provider_accounts SET label = NULLIF($2, ''), updated_at = NOW()
		WHERE id = $1 AND revoked_at IS NULL`, id, label)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

func (r *connectionRepository) AccountConnectionIDs(ctx context.Context, id uuid.UUID) ([]uuid.UUID, error) {
	rows, err := r.db.QueryContext(ctx, `
		SELECT id FROM connections WHERE account_id = $1 AND revoked_at IS NULL ORDER BY created_at`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []uuid.UUID
	for rows.Next() {
		var cid uuid.UUID
		if err := rows.Scan(&cid); err != nil {
			return nil, err
		}
		ids = append(ids, cid)
	}
	return ids, rows.Err()
}

func (r *connectionRepository) MarkAccountRevoked(ctx context.Context, id uuid.UUID) error {
	_, err := execerFromContext(ctx, r.db).ExecContext(ctx, `
		UPDATE provider_accounts SET revoked_at = NOW(), is_default = FALSE, updated_at = NOW()
		WHERE id = $1 AND revoked_at IS NULL`, id)
	return err
}

func (r *connectionRepository) GetReturnURL(ctx context.Context, id uuid.UUID) (string, error) {
	var returnURL string
	err := r.db.QueryRowContext(ctx, "SELECT return_url FROM connections WHERE id = $1", id).Scan(&returnURL)
	return returnURL, err
}

// UpdateStatus moves a connection to a new status. The revoked_at guard makes
// "revoked" terminal: an OAuth exchange or static-credential capture that was
// already in flight when revocation committed cannot flip the row back to
// active behind it. Losing the race is silent here — the caller that matters
// (a credential write) is rejected by TokenRepository.Upsert, which takes the
// same lock and fails loudly.
func (r *connectionRepository) UpdateStatus(ctx context.Context, id uuid.UUID, status string) error {
	_, err := execerFromContext(ctx, r.db).ExecContext(ctx,
		"UPDATE connections SET status = $1, updated_at = NOW() WHERE id = $2 AND revoked_at IS NULL", status, id)
	return err
}

func (r *connectionRepository) CountByStatus(ctx context.Context) (map[string]int64, error) {
	rows, err := r.db.QueryContext(ctx, "SELECT status, COUNT(*) FROM connections GROUP BY status")
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	counts := make(map[string]int64)
	for rows.Next() {
		var status string
		var count int64
		if err := rows.Scan(&status, &count); err != nil {
			return nil, err
		}
		counts[status] = count
	}
	return counts, rows.Err()
}

func (r *connectionRepository) GetForHealthCheck(ctx context.Context, limit int) ([]*domain.ConnectionWithProvider, error) {
	var rows []domain.ConnectionWithProvider
	// Fetch active connections that haven't been checked in the last hour,
	// or have never been checked, prioritizing the oldest checks first.
	query := `
		SELECT c.id, c.workspace_id, c.provider_id, c.scopes, c.return_url, c.status, c.expires_at,
		       c.last_health_check_at, COALESCE(c.health_status, 'unknown'),
		       p.name, p.auth_type, COALESCE(p.auth_header, ''), COALESCE(p.api_base_url, ''), COALESCE(p.user_info_endpoint, ''), p.params
		FROM connections c
		JOIN provider_profiles p ON c.provider_id = p.id
		WHERE c.status = 'active'
		  AND (c.last_health_check_at IS NULL OR c.last_health_check_at < NOW() - INTERVAL '1 hour')
		ORDER BY c.last_health_check_at ASC NULLS FIRST
		LIMIT $1
	`
	dbRows, err := r.db.QueryContext(ctx, query, limit)
	if err != nil {
		return nil, err
	}
	defer dbRows.Close()

	for dbRows.Next() {
		var conn domain.ConnectionWithProvider
		err := dbRows.Scan(
			&conn.ID, &conn.WorkspaceID, &conn.ProviderID, pq.Array(&conn.Scopes), &conn.ReturnURL, &conn.Status, &conn.ExpiresAt,
			&conn.LastHealthCheckAt, &conn.HealthStatus,
			&conn.ProviderName, &conn.AuthType, &conn.AuthHeader, &conn.APIBaseURL, &conn.UserInfoEndpoint, &conn.ProviderParams,
		)
		if err != nil {
			return nil, err
		}
		rows = append(rows, conn)
	}

	if err = dbRows.Err(); err != nil {
		return nil, err
	}

	// Returning pointers as per interface
	var ptrRows []*domain.ConnectionWithProvider
	for i := range rows {
		ptrRows = append(ptrRows, &rows[i])
	}

	return ptrRows, nil
}

// Activate attaches the connection to its account and makes it that account's
// one active connection. In order:
//
//  1. Take a transaction-scoped advisory lock on the workspace and provider, so
//     concurrent consents for them are applied one after the other.
//  2. Find the account. Without an identity: the default account, created if
//     the workspace has none. With one: if earlier names the external id just
//     learned for the unidentified account, that account takes it; then the
//     account with this external id is found or created (its label refreshed,
//     a revoked one brought back), and made the default if there is none.
//  3. Supersede the account's active connection. Without an identity, also any
//     active connection for the workspace and provider with no account yet
//     (one from before accounts existed), as a new consent always has.
//  4. Activate the new connection on the account.
//
// Superseding comes before activating because connections_one_active_per_account
// is checked statement by statement. The revoked_at guard in step 4 keeps
// revocation terminal, as UpdateStatus does.
func (r *connectionRepository) Activate(ctx context.Context, connectionID uuid.UUID, workspaceID string, providerID uuid.UUID, identity *domain.AccountIdentity, earlier *domain.IdentifiedAccount) (uuid.UUID, error) {
	if !inTx(ctx) {
		var accountID uuid.UUID
		err := r.InTx(ctx, func(txCtx context.Context) error {
			var err error
			accountID, err = r.Activate(txCtx, connectionID, workspaceID, providerID, identity, earlier)
			return err
		})
		return accountID, err
	}
	q := queryerFromContext(ctx, r.db)

	if _, err := q.ExecContext(ctx,
		`SELECT pg_advisory_xact_lock(hashtextextended('provider_accounts:' || $1 || ':' || $2::text, 0))`,
		workspaceID, providerID); err != nil {
		return uuid.Nil, err
	}

	var accountID uuid.UUID
	if identity == nil || identity.ExternalID == "" {
		if _, err := q.ExecContext(ctx, `
			INSERT INTO provider_accounts (workspace_id, provider_id, is_default)
			VALUES ($1, $2, TRUE)
			ON CONFLICT (workspace_id, provider_id) WHERE is_default AND revoked_at IS NULL
			DO NOTHING`, workspaceID, providerID); err != nil {
			return uuid.Nil, err
		}
		if err := q.QueryRowContext(ctx, `
			SELECT id FROM provider_accounts
			WHERE workspace_id = $1 AND provider_id = $2 AND is_default AND revoked_at IS NULL`,
			workspaceID, providerID).Scan(&accountID); err != nil {
			return uuid.Nil, err
		}
		if _, err := q.ExecContext(ctx, `
			UPDATE connections
			SET status = 'superseded', updated_at = NOW()
			WHERE workspace_id = $1
			  AND provider_id = $2
			  AND id != $3
			  AND status = 'active'
			  AND (account_id = $4 OR account_id IS NULL)`,
			workspaceID, providerID, connectionID, accountID); err != nil {
			return uuid.Nil, err
		}
	} else {
		if earlier != nil && earlier.ExternalID != "" {
			if _, err := q.ExecContext(ctx, `
				UPDATE provider_accounts SET external_id = $2, updated_at = NOW()
				WHERE id = $1 AND external_id IS NULL
				  AND NOT EXISTS (
				      SELECT 1 FROM provider_accounts other
				      WHERE other.workspace_id = $3 AND other.provider_id = $4 AND other.external_id = $2
				  )`, earlier.AccountID, earlier.ExternalID, workspaceID, providerID); err != nil {
				return uuid.Nil, err
			}
		}
		if err := q.QueryRowContext(ctx, `
			INSERT INTO provider_accounts (workspace_id, provider_id, external_id, label)
			VALUES ($1, $2, $3, NULLIF($4, ''))
			ON CONFLICT (workspace_id, provider_id, external_id) DO UPDATE
			SET label = COALESCE(EXCLUDED.label, provider_accounts.label),
			    revoked_at = NULL,
			    updated_at = NOW()
			RETURNING id`, workspaceID, providerID, identity.ExternalID, identity.Label).Scan(&accountID); err != nil {
			return uuid.Nil, err
		}
		if _, err := q.ExecContext(ctx, `
			UPDATE provider_accounts SET is_default = TRUE, updated_at = NOW()
			WHERE id = $1
			  AND NOT EXISTS (
			      SELECT 1 FROM provider_accounts other
			      WHERE other.workspace_id = $2 AND other.provider_id = $3
			        AND other.is_default AND other.revoked_at IS NULL AND other.id != $1
			  )`, accountID, workspaceID, providerID); err != nil {
			return uuid.Nil, err
		}
		if _, err := q.ExecContext(ctx, `
			UPDATE connections
			SET status = 'superseded', updated_at = NOW()
			WHERE account_id = $1 AND id != $2 AND status = 'active'`,
			accountID, connectionID); err != nil {
			return uuid.Nil, err
		}
	}

	if _, err := q.ExecContext(ctx, `
		UPDATE connections
		SET status = 'active', account_id = $2, updated_at = NOW()
		WHERE id = $1 AND revoked_at IS NULL`, connectionID, accountID); err != nil {
		return uuid.Nil, err
	}
	return accountID, nil
}

// UnidentifiedAccount finds the workspace's account with the provider whose
// external id is not known yet, with its active connection.
func (r *connectionRepository) UnidentifiedAccount(ctx context.Context, workspaceID string, providerID uuid.UUID) (*domain.UnidentifiedAccount, error) {
	var u domain.UnidentifiedAccount
	err := r.db.QueryRowContext(ctx, `
		SELECT a.id, c.id
		FROM provider_accounts a
		JOIN connections c ON c.account_id = a.id AND c.status = 'active'
		WHERE a.workspace_id = $1 AND a.provider_id = $2
		  AND a.external_id IS NULL AND a.revoked_at IS NULL
		ORDER BY a.created_at
		LIMIT 1`, workspaceID, providerID).Scan(&u.AccountID, &u.ConnectionID)
	if err != nil {
		return nil, err
	}
	return &u, nil
}

// UpdateHealthStatus records the result of a health probe. Like UpdateStatus it
// refuses revoked connections: a health worker can select a connection while it
// is active and finish writing after a revocation commits, and a stale probe
// result must not overwrite the revocation tombstone.
func (r *connectionRepository) UpdateHealthStatus(ctx context.Context, id uuid.UUID, status string) error {
	_, err := execerFromContext(ctx, r.db).ExecContext(ctx, `
		UPDATE connections
		SET health_status = $1, last_health_check_at = NOW(), updated_at = NOW()
		WHERE id = $2 AND revoked_at IS NULL`, status, id)
	return err
}

// MarkRevoked stamps the connection as revoked and reports how many rows it
// changed. The revoked_at guard makes a second revoke of the same connection a
// no-op rather than overwriting the original revocation timestamp, reason and
// upstream outcome; the zero row count lets the caller report that honestly as
// already_revoked even when two revocations race past the pre-check.
//
// This UPDATE takes the row-exclusive lock on the connection that every
// credential write (TokenRepository.Upsert, AgentRepository.CreateSession)
// contends for, and it runs first in the revocation transaction, so those
// writers either committed before revocation started or block until it commits
// and are then rejected by their revoked_at predicate.
func (r *connectionRepository) MarkRevoked(ctx context.Context, id uuid.UUID, reason string, revokedAt time.Time, providerRevoked bool) (int64, error) {
	result, err := execerFromContext(ctx, r.db).ExecContext(ctx, `
		UPDATE connections
		SET status = 'revoked',
		    revoked_at = $2,
		    revocation_reason = NULLIF($3, ''),
		    provider_revoked = $4,
		    health_status = 'revoked',
		    updated_at = NOW()
		WHERE id = $1 AND revoked_at IS NULL`, id, revokedAt, reason, providerRevoked)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

// GetRevocation reads the persisted revocation record for a connection. It is
// how a repeated revoke reports the *original* outcome instead of fabricating a
// new timestamp and claiming the provider was never called.
func (r *connectionRepository) GetRevocation(ctx context.Context, id uuid.UUID) (*domain.ConnectionRevocation, error) {
	var rec domain.ConnectionRevocation
	err := r.db.QueryRowContext(ctx, `
		SELECT revoked_at, COALESCE(revocation_reason, ''), provider_revoked
		FROM connections
		WHERE id = $1`, id).
		Scan(&rec.RevokedAt, &rec.Reason, &rec.ProviderRevoked)
	if err != nil {
		return nil, err
	}
	return &rec, nil
}

func (r *connectionRepository) ListByWorkspace(ctx context.Context, workspaceID string) ([]domain.ConnectionSummary, error) {
	query := `
		SELECT c.id, c.provider_id, p.name, p.auth_type, c.status, c.scopes,
		       COALESCE(c.health_status, 'unknown'), c.last_health_check_at, c.revoked_at,
		       c.created_at, c.updated_at, c.account_id, a.label
		FROM connections c
		JOIN provider_profiles p ON c.provider_id = p.id AND p.deleted_at IS NULL
		LEFT JOIN provider_accounts a ON a.id = c.account_id
		WHERE c.workspace_id = $1 AND c.status != 'pending'
		ORDER BY c.updated_at DESC
	`

	rows, err := r.db.QueryContext(ctx, query, workspaceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var summaries []domain.ConnectionSummary
	for rows.Next() {
		var s domain.ConnectionSummary
		err := rows.Scan(
			&s.ID, &s.ProviderID, &s.ProviderName, &s.AuthType, &s.Status, pq.Array(&s.Scopes),
			&s.HealthStatus, &s.LastHealthCheckAt, &s.RevokedAt,
			&s.CreatedAt, &s.UpdatedAt, &s.AccountID, &s.AccountLabel,
		)
		if err != nil {
			return nil, err
		}
		summaries = append(summaries, s)
	}

	if err = rows.Err(); err != nil {
		return nil, err
	}

	// Return empty slice instead of nil for clean JSON
	if summaries == nil {
		summaries = []domain.ConnectionSummary{}
	}

	return summaries, nil
}
