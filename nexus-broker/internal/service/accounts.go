package service

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/Prescott-Data/nexus-framework/nexus-broker/internal/domain"
	"github.com/google/uuid"
)

// A workspace's accounts with its providers (#130): list them, choose the
// default, rename one, disconnect one.

// maxAccountLabelLen bounds a label set by a caller.
const maxAccountLabelLen = 256

// UpdateAccountRequest changes an account. Nil fields are left as they are.
type UpdateAccountRequest struct {
	ID uuid.UUID
	// WorkspaceID, when given, must be the account's workspace.
	WorkspaceID string
	// IsDefault true makes the account the default for its provider. False is
	// refused: the default moves by making another account the default.
	IsDefault *bool
	Label     *string
}

// RevokeAccountRequest disconnects an account: every connection it has is
// revoked through the revocation path, then the account itself.
type RevokeAccountRequest struct {
	ID          uuid.UUID
	WorkspaceID string
	Reason      string
}

// RevokeAccountResult reports each connection's revocation.
type RevokeAccountResult struct {
	AccountID      uuid.UUID      `json:"account_id"`
	AlreadyRevoked bool           `json:"already_revoked"`
	WasDefault     bool           `json:"was_default"`
	Connections    []RevokeResult `json:"connections"`
}

func (s *connectionService) ListAccounts(ctx context.Context, workspaceID, providerName string) ([]domain.AccountSummary, error) {
	if strings.TrimSpace(workspaceID) == "" {
		return nil, ErrBadRequest("missing_workspace_id", "workspace_id is required")
	}
	accounts, err := s.connRepo.ListAccounts(ctx, workspaceID, strings.TrimSpace(providerName))
	if err != nil {
		return nil, ErrInternalWithErr(err, "list_accounts_failed", "Failed to list accounts")
	}
	return accounts, nil
}

// GetAccount returns the account. One in another workspace than the one given
// is reported as not found, as revocation does, so ids can't be probed.
func (s *connectionService) GetAccount(ctx context.Context, id uuid.UUID, workspaceID string) (*domain.Account, error) {
	account, err := s.connRepo.GetAccount(ctx, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound("account_not_found", "Account not found")
		}
		return nil, ErrInternalWithErr(err, "get_account_failed", "Failed to read account")
	}
	if workspaceID != "" && workspaceID != account.WorkspaceID {
		return nil, ErrNotFound("account_not_found", "Account not found")
	}
	return account, nil
}

func (s *connectionService) UpdateAccount(ctx context.Context, req UpdateAccountRequest) (*domain.Account, error) {
	if req.IsDefault == nil && req.Label == nil {
		return nil, ErrBadRequest("nothing_to_update", "Give is_default or label")
	}
	if req.IsDefault != nil && !*req.IsDefault {
		return nil, ErrBadRequest("default_not_unset", "The default moves by making another account the default")
	}
	if req.Label != nil && len(strings.TrimSpace(*req.Label)) > maxAccountLabelLen {
		return nil, ErrBadRequest("label_too_long", "label must be at most 256 characters")
	}
	account, err := s.GetAccount(ctx, req.ID, req.WorkspaceID)
	if err != nil {
		return nil, err
	}
	if account.RevokedAt != nil {
		return nil, ErrGone("account_revoked", "Account has been disconnected")
	}
	if req.Label != nil {
		if err := s.connRepo.SetAccountLabel(ctx, req.ID, strings.TrimSpace(*req.Label)); err != nil {
			return nil, ErrInternalWithErr(err, "update_account_failed", "Failed to update account")
		}
	}
	if req.IsDefault != nil {
		if err := s.connRepo.SetDefaultAccount(ctx, req.ID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil, ErrGone("account_revoked", "Account has been disconnected")
			}
			return nil, ErrInternalWithErr(err, "update_account_failed", "Failed to update account")
		}
	}
	return s.GetAccount(ctx, req.ID, req.WorkspaceID)
}

// RevokeAccount revokes every connection of the account, then marks the
// account revoked. If a connection's revocation fails the account is left in
// use, so retrying finishes the job; already-revoked connections are skipped.
// Disconnecting the default leaves the provider with no default: resolve then
// returns the most recently connected account until another is made the
// default.
func (s *connectionService) RevokeAccount(ctx context.Context, req RevokeAccountRequest) (*RevokeAccountResult, error) {
	account, err := s.GetAccount(ctx, req.ID, req.WorkspaceID)
	if err != nil {
		return nil, err
	}
	result := &RevokeAccountResult{AccountID: account.ID, WasDefault: account.IsDefault, Connections: []RevokeResult{}}
	if account.RevokedAt != nil {
		result.AlreadyRevoked = true
		return result, nil
	}
	ids, err := s.connRepo.AccountConnectionIDs(ctx, account.ID)
	if err != nil {
		return nil, ErrInternalWithErr(err, "revoke_account_failed", "Failed to list the account's connections")
	}
	for _, id := range ids {
		r, err := s.RevokeConnection(ctx, RevokeRequest{ConnectionID: id, WorkspaceID: account.WorkspaceID, Reason: req.Reason})
		if err != nil {
			return nil, err
		}
		result.Connections = append(result.Connections, *r)
	}
	if err := s.connRepo.MarkAccountRevoked(ctx, account.ID); err != nil {
		return nil, ErrInternalWithErr(err, "revoke_account_failed", "Failed to mark the account disconnected")
	}
	return result, nil
}
