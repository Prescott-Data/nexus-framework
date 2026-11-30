package repository

import (
	"context"
	"errors"
	"time"

	"github.com/Prescott-Data/nexus-framework/nexus-broker/internal/domain"
	"github.com/google/uuid"
)

// ErrConnectionRevoked is returned by writes that target a revoked connection.
// Revocation is terminal: once the credential has been destroyed, nothing may
// write a new one back into its place.
var ErrConnectionRevoked = errors.New("connection has been revoked")

// ErrAccountAmbiguous is returned when an account named by its label matches
// more than one of the workspace's accounts with the provider.
var ErrAccountAmbiguous = errors.New("more than one account has that label")

// ConnectionRepository handles database operations for connections
type ConnectionRepository interface {
	Create(ctx context.Context, conn *domain.Connection) error
	GetPending(ctx context.Context, id uuid.UUID) (*domain.Connection, error)
	GetWithProvider(ctx context.Context, id uuid.UUID) (*domain.ConnectionWithProvider, error)
	GetReturnURL(ctx context.Context, id uuid.UUID) (string, error)
	UpdateStatus(ctx context.Context, id uuid.UUID, status string) error
	CountByStatus(ctx context.Context) (map[string]int64, error)
	// GetActiveByWorkspaceAndProvider returns the active connection resolve hands
	// out. With account empty: the default account's, or, when the default has
	// none (or the workspace has no default), the most recently updated active
	// connection, as before accounts. With account set: the active connection of
	// the account it names, by id, external id or exact label, in that order of
	// precedence; ErrAccountAmbiguous when a label names two accounts.
	GetActiveByWorkspaceAndProvider(ctx context.Context, workspaceID, providerName, account string) (*domain.ConnectionWithProvider, error)
	GetForHealthCheck(ctx context.Context, limit int) ([]*domain.ConnectionWithProvider, error)
	UpdateHealthStatus(ctx context.Context, id uuid.UUID, status string) error
	ListByWorkspace(ctx context.Context, workspaceID string) ([]domain.ConnectionSummary, error)
	// Activate makes a connection whose consent just completed the active grant of
	// its account, and returns the account's id.
	//
	// With no identity, the account is the workspace's default account with the
	// provider, created if the workspace has none, and its previous active
	// connection (and any active connection with no account yet) is superseded.
	//
	// With an identity, the account is the one with that external id, created if
	// new (it becomes the default only if the workspace has none), and only that
	// account's previous connection is superseded. If earlier names the external
	// id learned for the workspace's unidentified account, that account takes it
	// first, so a consent for the same account reconnects it instead of adding a
	// second one.
	//
	// Activations for one workspace and provider are taken one after the other
	// (a transaction-scoped advisory lock). Call it inside the transaction that
	// stores the connection's credential.
	Activate(ctx context.Context, connectionID uuid.UUID, workspaceID string, providerID uuid.UUID, identity *domain.AccountIdentity, earlier *domain.IdentifiedAccount) (uuid.UUID, error)
	// ListAccounts lists the workspace's accounts in use (not revoked), with
	// each one's active connection, for one provider or, with providerName
	// empty, every provider.
	ListAccounts(ctx context.Context, workspaceID, providerName string) ([]domain.AccountSummary, error)
	// GetAccount returns an account, revoked or not, or sql.ErrNoRows.
	GetAccount(ctx context.Context, id uuid.UUID) (*domain.Account, error)
	// SetDefaultAccount makes the account its workspace's default for its
	// provider, and the previous default not. It refuses a revoked account
	// (sql.ErrNoRows).
	SetDefaultAccount(ctx context.Context, id uuid.UUID) error
	// SetAccountLabel changes what a person reads for the account.
	SetAccountLabel(ctx context.Context, id uuid.UUID, label string) error
	// AccountConnectionIDs lists the account's connections not yet revoked.
	AccountConnectionIDs(ctx context.Context, id uuid.UUID) ([]uuid.UUID, error)
	// MarkAccountRevoked stamps the account revoked and no longer the default.
	// Its connections are revoked one by one through the revocation path first.
	MarkAccountRevoked(ctx context.Context, id uuid.UUID) error
	// UnidentifiedAccount returns the workspace's account with the provider that
	// has no external id yet and has an active connection, or sql.ErrNoRows.
	UnidentifiedAccount(ctx context.Context, workspaceID string, providerID uuid.UUID) (*domain.UnidentifiedAccount, error)
	// MarkRevoked moves a connection to the terminal "revoked" status and stamps
	// revoked_at/revocation_reason/provider_revoked. It is a no-op on an
	// already-revoked row so a repeated revoke request stays idempotent, and it
	// reports the number of rows it changed so a caller that lost a concurrent
	// revoke can say so instead of claiming it performed the revocation.
	MarkRevoked(ctx context.Context, id uuid.UUID, reason string, revokedAt time.Time, providerRevoked bool) (int64, error)
	// GetRevocation returns the persisted revocation record for a connection.
	GetRevocation(ctx context.Context, id uuid.UUID) (*domain.ConnectionRevocation, error)
}

// TokenRepository handles database operations for tokens
type TokenRepository interface {
	// Upsert stores the credential for a connection. It returns
	// ErrConnectionRevoked if the connection has been revoked, so a credential
	// write that raced a revocation cannot resurrect a destroyed credential.
	Upsert(ctx context.Context, token *domain.Token) error
	Get(ctx context.Context, connectionID uuid.UUID) (*domain.Token, error)
	// Delete removes the stored credential for a connection. Deleting a token
	// that is not there is not an error: revocation must be idempotent.
	Delete(ctx context.Context, connectionID uuid.UUID) error
}

// AgentRepository handles database operations for agent principals and sessions.
type AgentRepository interface {
	CreateAgent(ctx context.Context, agent *domain.Agent) error
	GetAgent(ctx context.Context, id string) (*domain.Agent, error)
	ListAgents(ctx context.Context) ([]domain.Agent, error)
	CreateSession(ctx context.Context, session *domain.AgentSession) error
	GetSession(ctx context.Context, sessionID string) (*domain.AgentSession, error)
	CloseSession(ctx context.Context, sessionID string, closedAt time.Time) error
	// CloseSessionsForConnection closes every still-open session bound to a
	// connection and reports how many it closed. Used when a connection is
	// revoked so outstanding agent grants die with it.
	CloseSessionsForConnection(ctx context.Context, connectionID uuid.UUID, closedAt time.Time) (int64, error)
}
