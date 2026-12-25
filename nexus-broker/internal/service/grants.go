package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Prescott-Data/nexus-framework/nexus-broker/internal/domain"
	"github.com/Prescott-Data/nexus-framework/nexus-broker/internal/repository"
	"github.com/Prescott-Data/nexus-framework/nexus-broker/pkg/provider"
	tokenvault "github.com/Prescott-Data/nexus-framework/nexus-broker/pkg/vault/tokens"
	"github.com/google/uuid"
)

// Machine grants: connections that need no browser sign-in. The caller (a
// policy service holding the broker's API key) decides who may use them; the
// broker keeps the credentials, mints the tokens and holds the bounds (the
// profile's owner, the allowed subjects, the connection's status).

const (
	// grantExpirySkew is how long before its expiry a minted token is treated
	// as expired, so a token handed out is never about to lapse in flight.
	grantExpirySkew = 60 * time.Second
	// defaultGrantLifetime is assumed when a token endpoint gives no
	// expires_in.
	defaultGrantLifetime = 3600 * time.Second
	// maxGrantResponse bounds how much of a token endpoint's answer is read.
	maxGrantResponse = 64 << 10
)

// CreateMachineConnectionRequest is the body of POST /connections.
type CreateMachineConnectionRequest struct {
	WorkspaceID  string          `json:"workspace_id"`
	ProviderID   string          `json:"provider_id"`
	Scopes       []string        `json:"scopes"`
	AccountLabel string          `json:"account_label,omitempty"`
	Credentials  json.RawMessage `json:"credentials,omitempty"`
}

// MachineConnection is the answer to POST /connections. Never a credential.
type MachineConnection struct {
	ConnectionID uuid.UUID `json:"connection_id"`
	Status       string    `json:"status"`
	ProviderName string    `json:"provider_name"`
	AuthType     string    `json:"auth_type"`
	Scopes       []string  `json:"scopes"`
	AccountID    uuid.UUID `json:"account_id"`
	AccountLabel string    `json:"account_label,omitempty"`
}

// MintTokenRequest is the body of POST /connections/{id}/token. It travels in
// a body so that emails and tokens never sit in URLs or access logs.
type MintTokenRequest struct {
	Subject          string `json:"subject,omitempty"`
	SubjectToken     string `json:"subject_token,omitempty"`
	SubjectTokenType string `json:"subject_token_type,omitempty"`
}

// TokenGrant is a token handed out by MintToken: the same response GET
// /connections/{id}/token gives, and what the audit records about it.
type TokenGrant struct {
	Response     map[string]interface{}
	ProviderName string
	AuthType     string
	// Subject is who the token acts as, when it acts as someone other than
	// the connection's own identity (jwt_bearer).
	Subject string
}

// grantParams are the profile params a machine grant reads.
type grantParams struct {
	Audience                string `json:"audience"`
	Resource                string `json:"resource"`
	TokenEndpointAuthMethod string `json:"token_endpoint_auth_method"`
	SubjectTokenType        string `json:"subject_token_type"`
}

func readGrantParams(raw *json.RawMessage) grantParams {
	var g grantParams
	if raw != nil {
		var fields map[string]interface{}
		if err := json.Unmarshal(*raw, &fields); err == nil {
			g.Audience, _ = fields["audience"].(string)
			g.Resource, _ = fields["resource"].(string)
			g.TokenEndpointAuthMethod, _ = fields["token_endpoint_auth_method"].(string)
			g.SubjectTokenType, _ = fields["subject_token_type"].(string)
		}
	}
	return g
}

// grantClient is what a token request needs from the provider profile.
type grantClient struct {
	tokenURL string
	clientID string
	secret   string
	params   grantParams
}

// grantClientFor loads the profile's token endpoint and client credentials,
// refusing a profile owned by a workspace other than workspaceID.
func (s *connectionService) grantClientFor(ctx context.Context, providerID uuid.UUID, workspaceID string) (*provider.Profile, grantClient, error) {
	p, err := s.providerStore.GetProfile(providerID)
	if err != nil {
		return nil, grantClient{}, ErrNotFoundWithErr(err, "provider_not_found", "Provider not found")
	}
	if err := refuseUnownedProfile(p.OwnerWorkspace, workspaceID); err != nil {
		return nil, grantClient{}, err
	}
	// Resolve before reading any other field; see ExchangeCodeForTokens.
	if err := s.providerStore.ResolveClientSecret(ctx, p); err != nil {
		return nil, grantClient{}, ErrBadGatewayWithErr(err, "secret_backend_unavailable", "Provider secret backend unavailable")
	}
	secret, err := p.RequireClientSecret()
	if err != nil {
		return nil, grantClient{}, ErrInternalWithErr(err, "provider_secret_missing", "Provider client secret is missing from the secret backend")
	}
	c := grantClient{secret: secret, params: readGrantParams(p.Params)}
	if p.TokenURL != nil {
		c.tokenURL = strings.TrimSpace(*p.TokenURL)
	}
	if p.ClientID != nil {
		c.clientID = *p.ClientID
	}
	if c.tokenURL == "" {
		return nil, grantClient{}, ErrInternal("provider_misconfigured", "Provider has no token_url")
	}
	return p, c, nil
}

// clientAuth says how a token request authenticates the client: with its
// secret (client_secret_basic by default, or client_secret_post) when it has
// one; otherwise, when idWithoutSecret, by naming its client_id in the form
// (a public client, RFC 6749 §3.2.1).
type clientAuth struct {
	idWithoutSecret bool
}

// requestGrant posts a token request and reads the answer:
//
//   - 2xx with an access_token: the token response.
//   - 4xx other than 429: the provider refused the grant. 403 grant_refused,
//     carrying the provider's OAuth error code (RFC 6749 §5.2) in details.
//   - no answer, 5xx, 429, or a 2xx without an access_token: the provider
//     cannot issue a token now. 503 token_unavailable; nothing is changed.
//
// Nothing the provider sends back is logged or put in an error message
// beyond its error code: token endpoints may echo the assertion or subject
// token they were sent.
func (s *connectionService) requestGrant(ctx context.Context, c grantClient, form url.Values, auth clientAuth) (map[string]interface{}, error) {
	useBasic := false
	switch {
	case c.secret != "" && strings.EqualFold(c.params.TokenEndpointAuthMethod, "client_secret_post"):
		form.Set("client_id", c.clientID)
		form.Set("client_secret", c.secret)
	case c.secret != "":
		useBasic = true
	case auth.idWithoutSecret && c.clientID != "":
		form.Set("client_id", c.clientID)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, ErrInternalWithErr(err, "provider_misconfigured", "Provider token_url is invalid")
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	if useBasic {
		req.SetBasicAuth(c.clientID, c.secret)
	}

	// A POST passes straight through the shared caching transport, so this is
	// the client the OAuth exchange and refresh use (token endpoints may live
	// on private hosts, which the probe client refuses).
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return nil, tokenUnavailable(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxGrantResponse))

	switch {
	case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500:
		return nil, tokenUnavailable(fmt.Errorf("token endpoint answered %d", resp.StatusCode))
	case resp.StatusCode >= 400:
		return nil, grantRefused(providerErrorCode(body, resp.StatusCode))
	case resp.StatusCode < 200 || resp.StatusCode > 299:
		return nil, tokenUnavailable(fmt.Errorf("token endpoint answered %d", resp.StatusCode))
	}

	var tokens map[string]interface{}
	if err := json.Unmarshal(body, &tokens); err != nil {
		return nil, tokenUnavailable(errors.New("token endpoint answered with no JSON token response"))
	}
	if at, _ := tokens["access_token"].(string); strings.TrimSpace(at) == "" {
		return nil, tokenUnavailable(errors.New("token endpoint answered without an access_token"))
	}
	return tokens, nil
}

var oauthErrorCode = regexp.MustCompile(`^[A-Za-z0-9_.\-]{1,64}$`)

// providerErrorCode is the OAuth error code of a refusal (RFC 6749 §5.2), or
// http_<status> when the answer carries none. Only a code-shaped value is
// passed on; the description is never repeated.
func providerErrorCode(body []byte, status int) string {
	var answer struct {
		Error interface{} `json:"error"`
	}
	if err := json.Unmarshal(body, &answer); err == nil {
		if code, ok := answer.Error.(string); ok && oauthErrorCode.MatchString(code) {
			return code
		}
	}
	return "http_" + strconv.Itoa(status)
}

func grantRefused(providerError string) *ServiceError {
	err := NewServiceError(http.StatusForbidden, nil, "grant_refused",
		"The provider refused the grant ("+providerError+")")
	err.Details = map[string]string{"provider_error": providerError}
	return err
}

func tokenUnavailable(cause error) *ServiceError {
	return NewServiceError(http.StatusServiceUnavailable, cause, "token_unavailable",
		"The provider could not issue a token now; nothing was changed. Try again shortly.")
}

// grantExpiry reads a token response's lifetime (expires_in, a number or a
// numeric string), defaulting when absent or unusable.
func grantExpiry(tokens map[string]interface{}, now time.Time) time.Time {
	lifetime := defaultGrantLifetime
	switch v := tokens["expires_in"].(type) {
	case float64:
		if v > 0 {
			lifetime = time.Duration(v) * time.Second
		}
	case string:
		if n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64); err == nil && n > 0 {
			lifetime = time.Duration(n) * time.Second
		}
	}
	return now.Add(lifetime)
}

// grantTokenResponse shapes a minted token as GET /connections/{id}/token
// answers for oauth2: the token fields at the top level and under
// "credentials", with expires_at and expired, strategy oauth2.
func grantTokenResponse(conn *domain.ConnectionWithProvider, tokens map[string]interface{}, expiresAt time.Time) map[string]interface{} {
	credentials := make(map[string]interface{}, len(tokens)+2)
	for k, v := range tokens {
		credentials[k] = v
	}
	credentials["expires_at"] = expiresAt.Format(time.RFC3339)
	credentials["expired"] = !expiresAt.After(time.Now())

	response := make(map[string]interface{}, len(credentials)+4)
	for k, v := range credentials {
		response[k] = v
	}
	response["strategy"] = map[string]interface{}{"type": "oauth2"}
	response["credentials"] = credentials
	response["health_status"] = conn.HealthStatus
	if base := effectiveBaseURL(conn.APIBaseURL, credentials); base != "" {
		response["api_base_url"] = base
	}
	return response
}

// refuseUnusable refuses a connection that may not hand out a credential.
func refuseUnusable(conn *domain.ConnectionWithProvider) error {
	if conn.Status != "active" {
		if conn.Status == "attention" {
			return ErrConflict("attention_required", "Connection requires attention. The user must re-authenticate.")
		}
		if conn.Status == StatusRevoked {
			return ErrGone("connection_revoked", "Connection has been revoked. A new connection must be established.")
		}
		return ErrBadRequest("connection_not_active", "Connection not active")
	}
	return refuseUnownedProfile(conn.ProviderOwnerWorkspace, conn.WorkspaceID)
}

// CreateMachineConnection creates a connection that needs no browser
// sign-in, for a profile of a machine grant type. When the grant can prove
// itself (client credentials) it mints a token first; a refusal stores
// nothing. The connection is stored, its credential with it, and activated
// in one transaction, as a completed consent is.
func (s *connectionService) CreateMachineConnection(ctx context.Context, req CreateMachineConnectionRequest) (*MachineConnection, error) {
	req.WorkspaceID = strings.TrimSpace(req.WorkspaceID)
	if req.WorkspaceID == "" || strings.TrimSpace(req.ProviderID) == "" {
		return nil, ErrBadRequest("missing_fields", "workspace_id and provider_id are required")
	}
	providerID, err := uuid.Parse(strings.TrimSpace(req.ProviderID))
	if err != nil {
		return nil, ErrBadRequest("invalid_provider_id", "Invalid provider ID")
	}
	p, err := s.providerStore.GetProfile(providerID)
	if err != nil {
		return nil, ErrNotFoundWithErr(err, "provider_not_found", "Provider not found")
	}
	if err := refuseUnownedProfile(p.OwnerWorkspace, req.WorkspaceID); err != nil {
		return nil, err
	}
	if !provider.IsMachineAuthType(p.AuthType) {
		return nil, ErrBadRequest("interactive_provider", "This provider connects through a person's sign-in; use POST /auth/consent-spec")
	}
	scopes := req.Scopes
	if len(scopes) == 0 {
		scopes = p.Scopes
	}
	if scopes == nil {
		scopes = []string{}
	}
	hasCredentials := len(bytes.TrimSpace(req.Credentials)) > 0 && string(bytes.TrimSpace(req.Credentials)) != "null"

	var stored map[string]interface{}
	var expiresAt *time.Time
	// proof is a token minted for a subject at creation, cached under
	// proofKey once the connection exists.
	var proof map[string]interface{}
	var proofKey string
	var proofExpiry time.Time
	switch p.AuthType {
	case provider.AuthTypeClientCredentials:
		if hasCredentials {
			return nil, ErrBadRequest("credentials_not_supported", "client_credentials connections take no credentials; the profile's client is the identity")
		}
		_, client, err := s.grantClientFor(ctx, providerID, req.WorkspaceID)
		if err != nil {
			return nil, err
		}
		tokens, err := s.requestGrant(ctx, client, clientCredentialsForm(client, scopes), clientAuth{idWithoutSecret: true})
		if err != nil {
			return nil, err
		}
		exp := grantExpiry(tokens, time.Now())
		stored, expiresAt = tokens, &exp
	case provider.AuthTypeJWTBearer:
		creds, key, err := parseJWTBearerCredentials(req.Credentials)
		if err != nil {
			return nil, err
		}
		if creds.Subject != "" {
			// Acting as the integration user: proven once before storing.
			_, client, err := s.grantClientFor(ctx, providerID, req.WorkspaceID)
			if err != nil {
				return nil, err
			}
			tokens, err := s.jwtBearerGrant(ctx, client, creds, key, creds.Subject, scopes)
			if err != nil {
				return nil, err
			}
			proof, proofKey, proofExpiry = tokens, subjectCacheKey(creds.Subject), grantExpiry(tokens, time.Now())
		}
		raw, err := json.Marshal(creds)
		if err != nil {
			return nil, ErrInternalWithErr(err, "credential_marshal_failed", "Failed to serialize the credential")
		}
		if err := json.Unmarshal(raw, &stored); err != nil {
			return nil, ErrInternalWithErr(err, "credential_marshal_failed", "Failed to serialize the credential")
		}
	case provider.AuthTypeTokenExchange:
		if hasCredentials {
			return nil, ErrBadRequest("credentials_not_supported", "token_exchange connections take no credentials; each token request brings its subject_token")
		}
		stored = map[string]interface{}{}
	default:
		return nil, ErrBadRequest("unsupported_auth_type", "Unsupported provider auth_type")
	}

	blob, err := json.Marshal(stored)
	if err != nil {
		return nil, ErrInternalWithErr(err, "credential_marshal_failed", "Failed to serialize the credential")
	}
	encrypted, err := tokenvault.Encrypt(s.encryptionKey, blob)
	if err != nil {
		return nil, ErrInternalWithErr(err, "encryption_failed", "Failed to encrypt the credential")
	}

	// An account label names the identity: connections created with the same
	// label are one account, the newest superseding the last; without one the
	// connection is the workspace's default account with the provider.
	label := strings.TrimSpace(req.AccountLabel)
	var identity *domain.AccountIdentity
	if label != "" {
		identity = &domain.AccountIdentity{ExternalID: label, Label: label}
	}

	connID := uuid.New()
	var accountID uuid.UUID
	if err := s.inTx(ctx, func(txCtx context.Context) error {
		if err := s.connRepo.Create(txCtx, &domain.Connection{
			ID:          connID,
			WorkspaceID: req.WorkspaceID,
			ProviderID:  providerID,
			Scopes:      scopes,
			ExpiresAt:   time.Now().Add(10 * time.Minute),
		}); err != nil {
			return ErrInternalWithErr(err, "connection_create_failed", "Failed to create connection")
		}
		if err := s.tokenRepo.Upsert(txCtx, &domain.Token{ConnectionID: connID, EncryptedData: encrypted, ExpiresAt: expiresAt}); err != nil {
			return ErrInternalWithErr(err, "credential_store_failed", "Failed to store the credential")
		}
		id, err := s.connRepo.Activate(txCtx, connID, req.WorkspaceID, providerID, identity, nil)
		if err != nil {
			return ErrInternalWithErr(err, "activation_failed", "Failed to activate the connection")
		}
		accountID = id
		return nil
	}); err != nil {
		return nil, err
	}
	if proof != nil {
		s.grants.put(connID, proofKey, proof, proofExpiry, proofExpiry.Add(-grantExpirySkew))
	}

	return &MachineConnection{
		ConnectionID: connID,
		Status:       "active",
		ProviderName: p.Name,
		AuthType:     p.AuthType,
		Scopes:       scopes,
		AccountID:    accountID,
		AccountLabel: label,
	}, nil
}

func clientCredentialsForm(c grantClient, scopes []string) url.Values {
	form := url.Values{}
	form.Set("grant_type", "client_credentials")
	if len(scopes) > 0 {
		form.Set("scope", strings.Join(scopes, " "))
	}
	if c.params.Audience != "" {
		form.Set("audience", c.params.Audience)
	}
	if c.params.Resource != "" {
		form.Set("resource", c.params.Resource)
	}
	return form
}

// clientCredentialsToken serves a client-credentials connection: the token
// in the store while it is not about to expire, else a fresh one (there is
// no refresh token; the grant is simply made again), stored for the next.
func (s *connectionService) clientCredentialsToken(ctx context.Context, conn *domain.ConnectionWithProvider) (map[string]interface{}, error) {
	if token, err := s.tokenRepo.Get(ctx, conn.ID); err == nil && token.ExpiresAt != nil && token.ExpiresAt.After(time.Now().Add(grantExpirySkew)) {
		if plaintext, err := tokenvault.Decrypt(s.encryptionKey, token.EncryptedData); err == nil {
			var tokens map[string]interface{}
			if err := json.Unmarshal(plaintext, &tokens); err == nil {
				return grantTokenResponse(conn, tokens, *token.ExpiresAt), nil
			}
		}
	}

	_, client, err := s.grantClientFor(ctx, conn.ProviderID, conn.WorkspaceID)
	if err != nil {
		return nil, err
	}
	tokens, err := s.requestGrant(ctx, client, clientCredentialsForm(client, conn.Scopes), clientAuth{idWithoutSecret: true})
	if err != nil {
		return nil, err
	}
	expiresAt := grantExpiry(tokens, time.Now())
	blob, err := json.Marshal(tokens)
	if err != nil {
		return nil, ErrInternalWithErr(err, "token_marshal_failed", "Failed to serialize the token")
	}
	encrypted, err := tokenvault.Encrypt(s.encryptionKey, blob)
	if err != nil {
		return nil, ErrInternalWithErr(err, "encryption_failed", "Failed to encrypt the token")
	}
	if err := s.tokenRepo.Upsert(ctx, &domain.Token{ConnectionID: conn.ID, EncryptedData: encrypted, ExpiresAt: &expiresAt}); err != nil {
		if errors.Is(err, repository.ErrConnectionRevoked) {
			return nil, ErrGone("connection_revoked", "Connection has been revoked. A new connection must be established.")
		}
		return nil, ErrInternalWithErr(err, "token_store_failed", "Failed to store the token")
	}
	return grantTokenResponse(conn, tokens, expiresAt), nil
}

// MintToken hands out a token for a connection, acting as the subject the
// request names where the connection's grant allows one. The connection's
// status and owner are checked first, before any cache, so a revoked or
// inactive connection gets nothing.
func (s *connectionService) MintToken(ctx context.Context, connectionID uuid.UUID, req MintTokenRequest) (*TokenGrant, error) {
	conn, err := s.connRepo.GetWithProvider(ctx, connectionID)
	if err != nil {
		return nil, ErrNotFoundWithErr(err, "connection_not_found", "Connection not found")
	}
	if err := refuseUnusable(conn); err != nil {
		return nil, err
	}
	req.Subject = strings.TrimSpace(req.Subject)
	hasSubject, hasSubjectToken := req.Subject != "", req.SubjectToken != ""

	switch conn.AuthType {
	case provider.AuthTypeJWTBearer:
		if hasSubjectToken {
			return nil, ErrBadRequest("subject_not_supported", "A jwt_bearer connection acts as a subject; it takes no subject_token")
		}
		return s.mintJWTBearer(ctx, conn, req.Subject)
	case provider.AuthTypeTokenExchange:
		if hasSubject {
			return nil, ErrBadRequest("subject_not_supported", "A token_exchange connection exchanges a subject_token; it takes no subject")
		}
		if !hasSubjectToken {
			return nil, subjectTokenRequired()
		}
		return s.mintTokenExchange(ctx, conn, req)
	default:
		// Interactive and static connections, and client credentials: the
		// credential is the connection's own, served as GET serves it.
		if hasSubject || hasSubjectToken {
			return nil, ErrBadRequest("subject_not_supported", "This connection acts only as its own identity; it takes no subject or subject_token")
		}
		response, providerName, err := s.GetToken(ctx, connectionID)
		if err != nil {
			return nil, err
		}
		return &TokenGrant{Response: response, ProviderName: providerName, AuthType: authTypeOrDefault(conn.AuthType)}, nil
	}
}

func authTypeOrDefault(authType string) string {
	if authType == "" {
		return "oauth2"
	}
	return authType
}
