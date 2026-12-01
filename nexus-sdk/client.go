package oauthsdk

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Client is a thin HTTP client for the Dromos OAuth Gateway.
type Client struct {
	GatewayBaseURL string
	HTTPClient     *http.Client

	// Optional for temporary direct refresh via Broker until gateway has proxy
	BrokerBaseURL string
	BrokerAPIKey  string
	// APIKey is presented to the Gateway as X-API-Key on every request.
	// Required when the Gateway runs with GATEWAY_REQUIRE_API_KEY=true.
	APIKey string

	// Optional logger and retry policy
	Logger      Logger
	RetryPolicy RetryPolicy

	randMu     sync.Mutex
	randSource *rand.Rand
}

// New creates a new Client with sane defaults.
func New(gatewayBaseURL string, opts ...Option) *Client {
	c := &Client{
		GatewayBaseURL: strings.TrimRight(gatewayBaseURL, "/"),
		HTTPClient:     &http.Client{Timeout: 30 * time.Second},
		randSource:     rand.New(rand.NewSource(time.Now().UnixNano())),
	}
	for _, o := range opts {
		o(c)
	}
	return c
}

type Option func(*Client)

func WithHTTPClient(h *http.Client) Option { return func(c *Client) { c.HTTPClient = h } }
func WithBroker(baseURL, apiKey string) Option {
	return func(c *Client) {
		c.BrokerBaseURL = strings.TrimRight(baseURL, "/")
		c.BrokerAPIKey = apiKey
	}
}
func WithLogger(l Logger) Option { return func(c *Client) { c.Logger = l } }

// WithAPIKey sets the key the Gateway requires from callers (X-API-Key).
func WithAPIKey(key string) Option   { return func(c *Client) { c.APIKey = key } }
func WithRetry(p RetryPolicy) Option { return func(c *Client) { c.RetryPolicy = p } }

// Logger is a minimal logging interface.
type Logger interface {
	Infof(format string, args ...any)
	Errorf(format string, args ...any)
}

// RetryPolicy configures basic retry behavior.
type RetryPolicy struct {
	Retries    int           // total attempts = Retries + 1
	MinDelay   time.Duration // base backoff (e.g., 200ms)
	MaxDelay   time.Duration // cap (e.g., 2s)
	RetryOn429 bool          // also retry on 429
}

func (p RetryPolicy) normalized() RetryPolicy {
	q := p
	if q.Retries < 0 {
		q.Retries = 0
	}
	if q.MinDelay <= 0 {
		q.MinDelay = 200 * time.Millisecond
	}
	if q.MaxDelay <= 0 {
		q.MaxDelay = 2 * time.Second
	}
	if q.MaxDelay < q.MinDelay {
		q.MaxDelay = q.MinDelay
	}
	return q
}

type RequestConnectionInput struct {
	UserID       string   `json:"user_id"`
	ProviderName string   `json:"provider_name"`
	Scopes       []string `json:"scopes"`
	ReturnURL    string   `json:"return_url"`
	Metadata     any      `json:"metadata,omitempty"`
	// Prompt: OIDC prompt values; "select_account" shows the provider's
	// account chooser, so a person can add another account.
	Prompt string `json:"prompt,omitempty"`
	// AccountID reconnects one of the workspace's accounts with the provider.
	// The grant goes to whichever account the person picks; the return URL's
	// account_id says which.
	AccountID string `json:"account_id,omitempty"`
}

type RequestConnectionResponse struct {
	AuthURL      string   `json:"authUrl"`
	ConnectionID string   `json:"connection_id"`
	State        string   `json:"state,omitempty"`
	Scopes       []string `json:"scopes,omitempty"`
	ProviderID   string   `json:"provider_id,omitempty"`
}

type ConnectionStatusResponse struct {
	Status string `json:"status"`
}

// RevokeOptions carries the optional inputs of a revocation.
type RevokeOptions struct {
	// WorkspaceID, when set, must match the connection's workspace. Supplying it
	// prevents a caller from revoking another workspace's connection.
	WorkspaceID string
	// Reason is recorded on the connection and in the audit log.
	Reason string
}

// RevokeResult reports what a revocation accomplished.
type RevokeResult struct {
	ConnectionID string `json:"connection_id"`
	ProviderName string `json:"provider_name"`
	Status       string `json:"status"`
	RevokedAt    string `json:"revoked_at"`
	// AlreadyRevoked is true when an earlier request had already revoked it.
	AlreadyRevoked bool `json:"already_revoked"`
	// TokenDeleted reports that Nexus destroyed its copy of the credential.
	TokenDeleted   bool  `json:"token_deleted"`
	SessionsClosed int64 `json:"sessions_closed"`
	// ProviderRevoked is true only when the provider accepted an RFC 7009
	// revocation. When false the credential may remain valid at the provider
	// until it expires, even though Nexus can no longer use it.
	ProviderRevoked         bool   `json:"provider_revoked"`
	ProviderRevocationError string `json:"provider_revocation_error,omitempty"`
}

// TokenResponse is minimally typed; extra fields are retained in Raw.
type TokenResponse struct {
	AccessToken string  `json:"access_token"`
	TokenType   *string `json:"token_type,omitempty"`
	ExpiresIn   *int64  `json:"expires_in,omitempty"`
	ExpiresAt   any     `json:"expires_at,omitempty"`
	Scope       *string `json:"scope,omitempty"`
	IDToken     *string `json:"id_token,omitempty"`
	// Deprecated: since 0.6.8 the broker never returns the refresh token; it is the master
	// secret and stays in the broker's vault. Always nil from current brokers.
	RefreshToken *string                `json:"refresh_token,omitempty"`
	Provider     *string                `json:"provider,omitempty"`
	APIBaseURL   *string                `json:"api_base_url,omitempty"`
	Strategy     map[string]interface{} `json:"strategy,omitempty"`
	Credentials  map[string]interface{} `json:"credentials,omitempty"`
	Raw          map[string]any         `json:"-"`
}

type ErrorEnvelope struct {
	Code       string `json:"code"`
	Message    string `json:"message"`
	StatusCode int    `json:"-"` // HTTP status code (not serialized)

	// ErrorCode carries the Gateway's own envelope, {"error": "<code>", ...},
	// which its handlers and the API key middleware write. Code is filled
	// from it when "code" is absent, so callers can keep matching on Code.
	ErrorCode string `json:"error"`
}

func (e ErrorEnvelope) Error() string { return fmt.Sprintf("%s: %s", e.Code, e.Message) }

// RequestConnection wraps POST /v1/request-connection
func (c *Client) RequestConnection(ctx context.Context, in RequestConnectionInput) (*RequestConnectionResponse, error) {
	body, err := json.Marshal(in)
	if err != nil {
		return nil, err
	}
	resp, err := c.do(ctx, http.MethodPost, c.GatewayBaseURL+"/v1/request-connection", map[string]string{"Content-Type": "application/json"}, body)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var out RequestConnectionResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	return &out, nil
}

// CheckConnection wraps GET /v1/check-connection/{connection_id}
func (c *Client) CheckConnection(ctx context.Context, connectionID string) (string, error) {
	if strings.TrimSpace(connectionID) == "" {
		return "", errors.New("missing connection_id")
	}
	resp, err := c.do(ctx, http.MethodGet, c.GatewayBaseURL+"/v1/check-connection/"+url.PathEscape(connectionID), nil, nil)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var out ConnectionStatusResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return "", err
	}
	return out.Status, nil
}

// GetToken wraps GET /v1/token/{connection_id}
func (c *Client) GetToken(ctx context.Context, connectionID string) (*TokenResponse, error) {
	if strings.TrimSpace(connectionID) == "" {
		return nil, errors.New("missing connection_id")
	}
	resp, err := c.do(ctx, http.MethodGet, c.GatewayBaseURL+"/v1/token/"+url.PathEscape(connectionID), nil, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var out TokenResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	return &out, nil
}

// RefreshConnection calls the Gateway to force a token refresh.
func (c *Client) RefreshConnection(ctx context.Context, connectionID string) (*TokenResponse, error) {
	if strings.TrimSpace(connectionID) == "" {
		return nil, errors.New("missing connection_id")
	}
	resp, err := c.do(ctx, http.MethodPost, c.GatewayBaseURL+"/v1/refresh/"+url.PathEscape(connectionID), nil, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var out TokenResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	return &out, nil
}

// RevokeConnection wraps DELETE /v1/connections/{connection_id}.
//
// Revocation is permanent: the stored credential is destroyed and the
// connection can never be used again. Inspect ProviderRevoked on the result to
// tell whether the token was also invalidated at the provider — Nexus always
// destroys its own copy, but not every provider supports RFC 7009 revocation.
//
// The call is idempotent, so retrying after a timeout is safe.
func (c *Client) RevokeConnection(ctx context.Context, connectionID string, opts *RevokeOptions) (*RevokeResult, error) {
	if strings.TrimSpace(connectionID) == "" {
		return nil, errors.New("missing connection_id")
	}

	endpoint := c.GatewayBaseURL + "/v1/connections/" + url.PathEscape(connectionID)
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
	var out RevokeResult
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (t *TokenResponse) UnmarshalJSON(data []byte) error {
	type Alias TokenResponse
	var aux Alias
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	*t = TokenResponse(aux)
	if err := json.Unmarshal(data, &t.Raw); err != nil {
		return err
	}
	return nil
}

// RefreshViaBroker calls RefreshConnection (Gateway Proxy).
// Deprecated: Use RefreshConnection instead. This method no longer calls the Broker directly.
func (c *Client) RefreshViaBroker(ctx context.Context, connectionID string) (*TokenResponse, error) {
	return c.RefreshConnection(ctx, connectionID)
}

func readGatewayError(r io.Reader, status int) error {
	var e ErrorEnvelope
	b, _ := io.ReadAll(r)
	if err := json.Unmarshal(b, &e); err == nil {
		if e.Code == "" {
			e.Code = e.ErrorCode
		}
		if e.Code != "" {
			e.StatusCode = status
			return e
		}
	}
	if len(b) > 0 {
		return fmt.Errorf("gateway error %d: %s", status, strings.TrimSpace(string(b)))
	}
	return fmt.Errorf("gateway error %d", status)
}

// WaitForActive polls check-connection until active/failed or timeout.
func (c *Client) WaitForActive(ctx context.Context, connectionID string, interval time.Duration) (string, error) {
	if interval <= 0 {
		interval = 1500 * time.Millisecond
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		status, err := c.CheckConnection(ctx, connectionID)
		if err != nil {
			return "", err
		}
		switch status {
		case "active":
			return status, nil
		case "failed":
			return status, nil
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-ticker.C:
		}
	}
}

// do executes an HTTP request with retries according to the policy.
func (c *Client) do(ctx context.Context, method, urlStr string, headers map[string]string, body []byte) (*http.Response, error) {
	// single attempt helper
	attempt := func() (*http.Response, error) {
		var bodyReader io.Reader
		if body != nil {
			bodyReader = bytes.NewReader(body)
		}
		req, err := http.NewRequestWithContext(ctx, method, urlStr, bodyReader)
		if err != nil {
			return nil, err
		}
		// The Gateway checks X-API-Key when GATEWAY_REQUIRE_API_KEY is on.
		// This is the caller key from WithAPIKey, the same option the
		// TypeScript and Python SDKs expose as apiKey; BrokerAPIKey is the
		// separate credential for talking to the Broker directly.
		if c.APIKey != "" {
			req.Header.Set("X-API-Key", c.APIKey)
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := c.HTTPClient.Do(req)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return resp, nil
		}
		// classify retryable statuses
		retryable := resp.StatusCode == http.StatusBadGateway || resp.StatusCode == http.StatusServiceUnavailable || resp.StatusCode == http.StatusGatewayTimeout
		if c.RetryPolicy.RetryOn429 && resp.StatusCode == http.StatusTooManyRequests {
			retryable = true
		}
		if !retryable {
			// return immediate error with body preserved
			return nil, readGatewayError(resp.Body, resp.StatusCode)
		}
		// drain body before retry
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		return nil, fmt.Errorf("retryable status: %d", resp.StatusCode)
	}

	pol := c.RetryPolicy.normalized()
	var resp *http.Response
	var err error
	for i := 0; i <= pol.Retries; i++ {
		if c.Logger != nil {
			c.Logger.Infof("http %s %s attempt %d", method, urlStr, i+1)
		}
		resp, err = attempt()
		if err == nil && resp != nil {
			return resp, nil
		}
		// last attempt
		if i == pol.Retries {
			if err == nil {
				return resp, nil
			}
			return nil, err
		}
		// backoff with jitter
		delay := c.backoff(i, pol.MinDelay, pol.MaxDelay)
		if c.Logger != nil {
			c.Logger.Infof("retrying in %s: %v", delay, err)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(delay):
		}
	}
	return resp, err
}

func (c *Client) backoff(attempt int, minDelay, maxDelay time.Duration) time.Duration {
	// exponential with jitter, capped growth
	if attempt < 0 {
		attempt = 0
	}
	if attempt > 10 {
		attempt = 10
	}
	factor := 1 << uint(attempt)
	base := float64(minDelay) * float64(factor)
	if base > float64(maxDelay) {
		base = float64(maxDelay)
	}
	c.randMu.Lock()
	jitter := 0.2 + c.randSource.Float64()*0.6 // 0.2..0.8
	c.randMu.Unlock()
	return time.Duration(base * jitter)
}
