package oauthsdk

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
)

// Several accounts per provider: list a workspace's accounts, choose the
// default, rename one, disconnect one. Resolve a named one with
// ResolveTokenForAccount or GetCachedTokenForAccount.

// Account is a workspace's account with a provider. It never carries a credential.
type Account struct {
	ID           string `json:"id"`
	ProviderID   string `json:"provider_id"`
	ProviderName string `json:"provider_name"`
	// ExternalID is the provider's stable id for the account, when the broker knows it.
	ExternalID string `json:"external_id,omitempty"`
	// Label is what a person reads, usually an email address or handle.
	Label string `json:"label,omitempty"`
	// IsDefault: resolve returns this account when none is named.
	IsDefault bool   `json:"is_default"`
	CreatedAt string `json:"created_at"`
	// Connection is the account's active connection, if it has one.
	Connection *AccountConnection `json:"connection,omitempty"`
}

// AccountConnection is an account's active connection, as listed with it.
type AccountConnection struct {
	ID           string   `json:"id"`
	Status       string   `json:"status"`
	Scopes       []string `json:"scopes"`
	HealthStatus string   `json:"health_status"`
	UpdatedAt    string   `json:"updated_at"`
}

// DisconnectAccountResult reports each of the account's connection revocations.
type DisconnectAccountResult struct {
	AccountID      string         `json:"account_id"`
	AlreadyRevoked bool           `json:"already_revoked"`
	WasDefault     bool           `json:"was_default"`
	Connections    []RevokeResult `json:"connections"`
}

// ListAccounts wraps GET /v1/accounts: the workspace's accounts, default first
// per provider, each with its active connection. An empty provider lists every
// provider's.
func (c *Client) ListAccounts(ctx context.Context, workspaceID, provider string) ([]Account, error) {
	if strings.TrimSpace(workspaceID) == "" {
		return nil, errors.New("missing workspace_id")
	}
	q := url.Values{"workspace_id": {workspaceID}}
	if p := strings.TrimSpace(provider); p != "" {
		q.Set("provider_name", p)
	}
	resp, err := c.do(ctx, http.MethodGet, c.GatewayBaseURL+"/v1/accounts?"+q.Encode(), nil, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var out struct {
		Accounts []Account `json:"accounts"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	if out.Accounts == nil {
		out.Accounts = []Account{}
	}
	return out.Accounts, nil
}

// SetDefaultAccount wraps PATCH /v1/accounts/{id} with is_default: resolve then
// returns this account when none is named. A non-empty workspaceID must be the
// account's workspace.
func (c *Client) SetDefaultAccount(ctx context.Context, accountID, workspaceID string) (*Account, error) {
	return c.updateAccount(ctx, accountID, workspaceID, map[string]interface{}{"is_default": true})
}

// RenameAccount wraps PATCH /v1/accounts/{id} with a new label.
func (c *Client) RenameAccount(ctx context.Context, accountID, workspaceID, label string) (*Account, error) {
	return c.updateAccount(ctx, accountID, workspaceID, map[string]interface{}{"label": label})
}

// DisconnectAccount wraps DELETE /v1/accounts/{id}: each of the account's
// connections is revoked (credential destroyed, agent sessions closed, the
// provider told where it supports it), then the account. Idempotent.
func (c *Client) DisconnectAccount(ctx context.Context, accountID string, opts *RevokeOptions) (*DisconnectAccountResult, error) {
	if strings.TrimSpace(accountID) == "" {
		return nil, errors.New("missing account_id")
	}
	endpoint := c.GatewayBaseURL + "/v1/accounts/" + url.PathEscape(accountID)
	if opts != nil {
		q := url.Values{}
		if strings.TrimSpace(opts.WorkspaceID) != "" {
			q.Set("workspace_id", opts.WorkspaceID)
		}
		if strings.TrimSpace(opts.Reason) != "" {
			q.Set("reason", opts.Reason)
		}
		if len(q) > 0 {
			endpoint += "?" + q.Encode()
		}
	}
	resp, err := c.do(ctx, http.MethodDelete, endpoint, nil, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var out DisconnectAccountResult
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) updateAccount(ctx context.Context, accountID, workspaceID string, change map[string]interface{}) (*Account, error) {
	if strings.TrimSpace(accountID) == "" {
		return nil, errors.New("missing account_id")
	}
	if ws := strings.TrimSpace(workspaceID); ws != "" {
		change["workspace_id"] = ws
	}
	body, err := json.Marshal(change)
	if err != nil {
		return nil, err
	}
	resp, err := c.do(ctx, http.MethodPatch, c.GatewayBaseURL+"/v1/accounts/"+url.PathEscape(accountID),
		map[string]string{"Content-Type": "application/json"}, body)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var out Account
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	return &out, nil
}
