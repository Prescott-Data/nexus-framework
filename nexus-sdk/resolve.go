package oauthsdk

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// ──────────────────────────────────────────────
//  MCP / Workspace-Scoped Token Resolution
// ──────────────────────────────────────────────

// ResolveTokenResponse is the parsed response from GET /v1/resolve.
type ResolveTokenResponse struct {
	AccessToken string                 `json:"access_token"`
	TokenType   string                 `json:"token_type"`
	ExpiresAt   *string                `json:"expires_at,omitempty"`
	Strategy    map[string]interface{} `json:"strategy,omitempty"`
	Credentials map[string]interface{} `json:"credentials,omitempty"`
	APIBaseURL  string                 `json:"api_base_url,omitempty"`
}

// ResolveToken fetches a token from the Gateway using workspace ID + provider name.
// This is the primary method used by MCP servers for dynamic, workspace-scoped auth.
// Wraps GET /v1/resolve?workspace_id=...&provider_name=...
func (c *Client) ResolveToken(ctx context.Context, workspaceID, providerName string) (*ResolveTokenResponse, error) {
	return c.ResolveTokenForAccount(ctx, workspaceID, providerName, "")
}

// ResolveTokenForAccount is ResolveToken for one of the workspace's accounts
// with the provider: its account id, external id or exact label. An empty
// account is the workspace's default account, as ResolveToken.
// Wraps GET /v1/resolve?workspace_id=...&provider_name=...&account=...
func (c *Client) ResolveTokenForAccount(ctx context.Context, workspaceID, providerName, account string) (*ResolveTokenResponse, error) {
	if strings.TrimSpace(workspaceID) == "" {
		return nil, fmt.Errorf("missing workspace_id")
	}
	if strings.TrimSpace(providerName) == "" {
		return nil, fmt.Errorf("missing provider_name")
	}

	u := fmt.Sprintf("%s/v1/resolve?workspace_id=%s&provider_name=%s",
		c.GatewayBaseURL,
		url.QueryEscape(workspaceID),
		url.QueryEscape(providerName),
	)
	if a := strings.TrimSpace(account); a != "" {
		u += "&account=" + url.QueryEscape(a)
	}

	resp, err := c.do(ctx, http.MethodGet, u, nil, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	// Parse the full response into a raw map first
	var raw map[string]interface{}
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return nil, fmt.Errorf("resolve: decode error: %w", err)
	}

	out := &ResolveTokenResponse{}

	// Extract credentials block
	if creds, ok := raw["credentials"].(map[string]interface{}); ok {
		out.Credentials = creds
		if at, ok := creds["access_token"].(string); ok {
			out.AccessToken = at
		}
		if tt, ok := creds["token_type"].(string); ok {
			out.TokenType = tt
		}
		if ea, ok := creds["expires_at"].(string); ok {
			out.ExpiresAt = &ea
		}
	}

	// Fallback to top-level fields
	if out.AccessToken == "" {
		if at, ok := raw["access_token"].(string); ok {
			out.AccessToken = at
		}
	}
	if out.TokenType == "" {
		if tt, ok := raw["token_type"].(string); ok {
			out.TokenType = tt
		}
	}
	if out.ExpiresAt == nil {
		if ea, ok := raw["expires_at"].(string); ok {
			out.ExpiresAt = &ea
		}
	}

	// Extract strategy
	if strat, ok := raw["strategy"].(map[string]interface{}); ok {
		out.Strategy = strat
	}

	// Extract the resolved base URL (provider default or self-hosted instance URL)
	// so callers can target the correct host.
	if base, ok := raw["api_base_url"].(string); ok {
		out.APIBaseURL = base
	}

	// Default token type
	if out.TokenType == "" {
		out.TokenType = "Bearer"
	}

	if out.AccessToken == "" {
		return nil, fmt.Errorf("resolve: no access_token found in gateway response")
	}

	return out, nil
}

// GetCachedToken resolves a token from the cache or fetches a fresh one from the gateway.
// This is the high-level method that MCP servers should use.
func (c *Client) GetCachedToken(ctx context.Context, cache *TokenCache, workspaceID, providerName string) (*CachedToken, error) {
	return c.GetCachedTokenForAccount(ctx, cache, workspaceID, providerName, "")
}

// GetCachedTokenForAccount is GetCachedToken for one of the workspace's
// accounts with the provider ("" for the default account). Each account is
// cached on its own.
func (c *Client) GetCachedTokenForAccount(ctx context.Context, cache *TokenCache, workspaceID, providerName, account string) (*CachedToken, error) {
	if cache == nil {
		return nil, fmt.Errorf("token cache is nil")
	}
	account = strings.TrimSpace(account)

	// Check cache first
	if cached := cache.GetForAccount(workspaceID, providerName, account); cached != nil {
		if c.Logger != nil {
			c.Logger.Infof("using cached token for workspace=%s provider=%s", workspaceID, providerName)
		}
		return cached, nil
	}

	// Fetch fresh
	if c.Logger != nil {
		c.Logger.Infof("resolving fresh token for workspace=%s provider=%s", workspaceID, providerName)
	}

	resolved, err := c.ResolveTokenForAccount(ctx, workspaceID, providerName, account)
	if err != nil {
		return nil, err
	}

	// Parse expiration — conservative 5-minute default
	expiresAt := time.Now().Add(5 * time.Minute)
	if resolved.ExpiresAt != nil {
		if parsed, err := time.Parse(time.RFC3339, *resolved.ExpiresAt); err == nil {
			expiresAt = parsed
		} else if c.Logger != nil {
			c.Logger.Infof("could not parse expires_at=%q, using 5-minute fallback", *resolved.ExpiresAt)
		}
	} else if c.Logger != nil {
		c.Logger.Infof("no expires_at in response for workspace=%s provider=%s, using 5-minute fallback", workspaceID, providerName)
	}

	// Determine auth injection strategy from broker response
	headerName := "Authorization"
	valuePrefix := "Bearer "

	if stratType, _ := resolved.Strategy["type"].(string); stratType == "header" {
		if cfg, ok := resolved.Strategy["config"].(map[string]interface{}); ok {
			if hn, ok := cfg["header_name"].(string); ok && hn != "" {
				headerName = hn
			}
			if vp, ok := cfg["value_prefix"].(string); ok {
				// Explicit prefix from broker — may be empty for raw API keys
				valuePrefix = vp
			}
		}
	} else if strings.EqualFold(resolved.TokenType, "bearer") {
		valuePrefix = "Bearer "
	} else if resolved.TokenType != "" {
		valuePrefix = resolved.TokenType + " "
	}

	token := CachedToken{
		AccessToken: resolved.AccessToken,
		TokenType:   resolved.TokenType,
		ExpiresAt:   expiresAt,
		HeaderName:  headerName,
		ValuePrefix: valuePrefix,
	}

	cache.SetForAccount(workspaceID, providerName, account, token)
	return &token, nil
}

// ──────────────────────────────────────────────
//  Authenticated HTTP Transport (Go equivalent of createFetcher)
// ──────────────────────────────────────────────

// AuthenticatedTransport is an http.RoundTripper that automatically injects
// Nexus authentication headers into every outgoing request.
//
// This is the Go equivalent of the TypeScript SDK's createFetcher().
//
// Usage:
//
//	client := oauthsdk.New("https://gateway.example.com")
//	cache := oauthsdk.NewTokenCache(30 * time.Second)
//
//	httpClient := &http.Client{
//	    Transport: client.NewAuthenticatedTransport(cache, "ws-001", "github", nil),
//	}
//
//	// All requests through this httpClient will have Authorization headers injected.
//	resp, err := httpClient.Get("https://api.github.com/user/repos")
type AuthenticatedTransport struct {
	client      *Client
	cache       *TokenCache
	workspaceID string
	provider    string
	account     string
	base        http.RoundTripper
}

// NewAuthenticatedTransport creates an http.RoundTripper that injects Nexus auth headers.
// If base is nil, http.DefaultTransport is used.
func (c *Client) NewAuthenticatedTransport(cache *TokenCache, workspaceID, provider string, base http.RoundTripper) *AuthenticatedTransport {
	return c.NewAuthenticatedTransportForAccount(cache, workspaceID, provider, "", base)
}

// NewAuthenticatedTransportForAccount is NewAuthenticatedTransport for one of
// the workspace's accounts with the provider ("" for the default account).
func (c *Client) NewAuthenticatedTransportForAccount(cache *TokenCache, workspaceID, provider, account string, base http.RoundTripper) *AuthenticatedTransport {
	if base == nil {
		base = http.DefaultTransport
	}
	return &AuthenticatedTransport{
		client:      c,
		cache:       cache,
		workspaceID: workspaceID,
		provider:    provider,
		account:     account,
		base:        base,
	}
}

// RoundTrip implements the http.RoundTripper interface.
// It resolves a valid token and injects the correct auth header based on the
// broker's strategy (OAuth2 → Authorization: Bearer, API key → X-API-Key, etc.).
func (t *AuthenticatedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	token, err := t.client.GetCachedTokenForAccount(req.Context(), t.cache, t.workspaceID, t.provider, t.account)
	if err != nil {
		return nil, fmt.Errorf("nexus-sdk: failed to resolve token: %w", err)
	}

	// Clone the request to avoid mutating the original
	clone := req.Clone(req.Context())

	// Use headerName and valuePrefix from the resolved strategy
	clone.Header.Set(token.HeaderName, token.ValuePrefix+token.AccessToken)

	return t.base.RoundTrip(clone)
}

// AuthenticatedHTTPClient is a convenience method that returns an *http.Client
// with the AuthenticatedTransport pre-configured.
//
// Usage:
//
//	httpClient := nexusClient.AuthenticatedHTTPClient(cache, "ws-001", "github")
//	resp, err := httpClient.Get("https://api.github.com/user/repos")
func (c *Client) AuthenticatedHTTPClient(cache *TokenCache, workspaceID, provider string) *http.Client {
	return c.AuthenticatedHTTPClientForAccount(cache, workspaceID, provider, "")
}

// AuthenticatedHTTPClientForAccount is AuthenticatedHTTPClient for one of the
// workspace's accounts with the provider ("" for the default account).
func (c *Client) AuthenticatedHTTPClientForAccount(cache *TokenCache, workspaceID, provider, account string) *http.Client {
	return &http.Client{
		Transport: c.NewAuthenticatedTransportForAccount(cache, workspaceID, provider, account, nil),
		Timeout:   30 * time.Second,
	}
}
