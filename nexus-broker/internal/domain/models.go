package domain

import (
	"database/sql"
	"encoding/json"
	"time"

	"github.com/google/uuid"
)

// Connection represents a user's connection to a provider
type Connection struct {
	ID                uuid.UUID
	WorkspaceID       string
	ProviderID        uuid.UUID
	CodeVerifier      sql.NullString
	Scopes            []string
	ReturnURL         string
	Status            string
	ExpiresAt         time.Time
	LastHealthCheckAt sql.NullTime
	HealthStatus      string
}

// StatusAt is the connection's status as a caller should read it at now: a
// pending consent whose link has lapsed can no longer be completed (the
// callback reads only unexpired pending rows), so it is "expired", not pending.
func (c Connection) StatusAt(now time.Time) string {
	if c.Status == "pending" && !c.ExpiresAt.IsZero() && now.After(c.ExpiresAt) {
		return "expired"
	}
	return c.Status
}

// ConnectionWithProvider joins connection and basic provider info
type ConnectionWithProvider struct {
	Connection
	ProviderName     string
	AuthType         string
	AuthHeader       string
	APIBaseURL       string
	UserInfoEndpoint string
	ProviderParams   *json.RawMessage
	// ProviderOwnerWorkspace is the workspace that owns the connection's
	// provider profile, or nil for a global profile.
	ProviderOwnerWorkspace *string
}

// ProfileUsableBy reports whether a provider profile owned by owner (nil for
// a global profile) may serve a connection of workspaceID: a global profile
// serves every workspace, an owned one exactly its owner.
func ProfileUsableBy(owner *string, workspaceID string) bool {
	return owner == nil || *owner == workspaceID
}

// AccountIdentity is which account at the provider a credential belongs to
// (#130): the provider's own stable id for it, and what a person reads.
type AccountIdentity struct {
	ExternalID string
	Label      string
}

// UnidentifiedAccount is a workspace's account with a provider whose external
// id the broker does not know yet (every account from before identities), with
// its active connection.
type UnidentifiedAccount struct {
	AccountID    uuid.UUID
	ConnectionID uuid.UUID
}

// IdentifiedAccount names the external id the broker learned for an
// UnidentifiedAccount, from that account's own credential.
type IdentifiedAccount struct {
	AccountID  uuid.UUID
	ExternalID string
}

// ConnectionSummary is a lightweight view of a connection for frontend listing.
// It deliberately omits credentials and internal fields.
type ConnectionSummary struct {
	ID                uuid.UUID  `json:"id"`
	ProviderID        uuid.UUID  `json:"provider_id"`
	ProviderName      string     `json:"provider_name"`
	AuthType          string     `json:"auth_type"`
	Status            string     `json:"status"`
	Scopes            []string   `json:"scopes"`
	HealthStatus      string     `json:"health_status"`
	LastHealthCheckAt *time.Time `json:"last_health_check_at,omitempty"`
	RevokedAt         *time.Time `json:"revoked_at,omitempty"`
	CreatedAt         time.Time  `json:"created_at"`
	UpdatedAt         time.Time  `json:"updated_at"`
	// AccountID and AccountLabel name the account the connection belongs to,
	// when it belongs to one (#130).
	AccountID    *uuid.UUID `json:"account_id,omitempty"`
	AccountLabel *string    `json:"account_label,omitempty"`
}

// Account is a workspace's account with a provider (#130).
type Account struct {
	ID           uuid.UUID
	WorkspaceID  string
	ProviderID   uuid.UUID
	ProviderName string
	ExternalID   *string
	Label        *string
	IsDefault    bool
	CreatedAt    time.Time
	RevokedAt    *time.Time
}

// AccountSummary is an account as GET /accounts lists it: who it is, whether it
// is the default, and its active connection. Never a credential.
type AccountSummary struct {
	ID           uuid.UUID          `json:"id"`
	ProviderID   uuid.UUID          `json:"provider_id"`
	ProviderName string             `json:"provider_name"`
	ExternalID   *string            `json:"external_id,omitempty"`
	Label        *string            `json:"label,omitempty"`
	IsDefault    bool               `json:"is_default"`
	CreatedAt    time.Time          `json:"created_at"`
	Connection   *AccountConnection `json:"connection,omitempty"`
}

// AccountConnection is an account's active connection, as listed with it.
type AccountConnection struct {
	ID           uuid.UUID `json:"id"`
	Status       string    `json:"status"`
	Scopes       []string  `json:"scopes"`
	HealthStatus string    `json:"health_status"`
	UpdatedAt    time.Time `json:"updated_at"`
}

// ConnectionRevocation is the persisted record of a revocation. It exists so a
// repeated revoke request can report the original outcome — when the credential
// was destroyed and whether the provider actually invalidated it — rather than
// inventing a fresh timestamp and a default "not revoked upstream".
type ConnectionRevocation struct {
	RevokedAt       *time.Time `json:"revoked_at,omitempty"`
	Reason          string     `json:"revocation_reason,omitempty"`
	ProviderRevoked *bool      `json:"provider_revoked,omitempty"`
}

// Token represents an encrypted token at rest
type Token struct {
	ConnectionID  uuid.UUID
	EncryptedData string
	ExpiresAt     *time.Time
}

// Agent represents a registered agent principal and its authorization ceiling.
type Agent struct {
	ID            string    `json:"agent_id"`
	Description   string    `json:"description,omitempty"`
	AllowedScopes []string  `json:"allowed_scopes"`
	CreatedAt     time.Time `json:"created_at"`
	Active        bool      `json:"active"`
}

// AgentSession records a short-lived scoped credential grant for an agent.
type AgentSession struct {
	SessionID      string     `json:"session_id"`
	AgentID        string     `json:"agent_id"`
	ConnectionID   uuid.UUID  `json:"connection_id"`
	ScopesGranted  []string   `json:"scopes_granted"`
	ExpiresAt      time.Time  `json:"expires_at"`
	ClosedAt       *time.Time `json:"closed_at,omitempty"`
	OBO            bool       `json:"obo"`
	ActingFor      string     `json:"acting_for,omitempty"`
	TenantID       string     `json:"tenant_id,omitempty"`
	ClearanceLevel int        `json:"clearance_level"`
	CreatedAt      time.Time  `json:"created_at"`
}

// Active reports whether the session can still be used.
func (s AgentSession) Active(now time.Time) bool {
	return s.ClosedAt == nil && s.ExpiresAt.After(now)
}
