package service

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Prescott-Data/nexus-framework/nexus-broker/internal/audit"
	"github.com/Prescott-Data/nexus-framework/nexus-broker/internal/domain"
	"github.com/Prescott-Data/nexus-framework/nexus-broker/internal/repository"
	"github.com/Prescott-Data/nexus-framework/nexus-broker/pkg/auth"
	"github.com/Prescott-Data/nexus-framework/nexus-broker/pkg/discovery"
	oidcutil "github.com/Prescott-Data/nexus-framework/nexus-broker/pkg/oidc"
	"github.com/Prescott-Data/nexus-framework/nexus-broker/pkg/provider"
	"github.com/Prescott-Data/nexus-framework/nexus-broker/pkg/server"
	tokenvault "github.com/Prescott-Data/nexus-framework/nexus-broker/pkg/vault/tokens"
	"github.com/google/uuid"
)

// brokerInternalParams lists provider profile params.* keys that configure
// broker-side behaviour (token exchange/refresh, scope handling, auth
// strategy, etc.) and must never be forwarded to the provider's authorization
// URL as query parameters.
var brokerInternalParams = map[string]struct{}{
	"skip_scope_on_auth":     {},
	"skip_scope_on_exchange": {},
	"token_request_format":   {},
	"auth_strategy":          {},
	"identity":               {},
}

// promptValues are the OIDC prompt values a consent may ask for (OpenID Connect
// Core 1.0, 3.1.2.1); several may be combined, space-separated.
var promptValues = map[string]struct{}{"none": {}, "login": {}, "consent": {}, "select_account": {}}

type ConnectionService interface {
	CreateConsentSpec(ctx context.Context, req CreateConsentRequest) (*ConsentSpecResponse, error)
	ExchangeCodeForTokens(ctx context.Context, state, code, errorParam, errorDesc string, callback url.Values) (string, bool, error)
	ExchangeSAMLResponse(ctx context.Context, r *http.Request) (string, error)
	GetSAMLMetadata(ctx context.Context, providerID uuid.UUID) ([]byte, error)
	GetToken(ctx context.Context, connectionID uuid.UUID) (map[string]interface{}, string, error)
	GetTokenByWorkspaceAndProvider(ctx context.Context, workspaceID, providerName, account string) (map[string]interface{}, string, error)
	GetCaptureSchema(ctx context.Context, state string) (string, json.RawMessage, error)
	SaveCredential(ctx context.Context, state string, credentials map[string]interface{}) (string, error)
	Refresh(ctx context.Context, connectionID uuid.UUID) (*RefreshResponse, error)
	ListConnections(ctx context.Context, workspaceID string) ([]domain.ConnectionSummary, error)
	// CreateMachineConnection creates a connection that needs no browser
	// sign-in (POST /connections), for a machine grant profile.
	CreateMachineConnection(ctx context.Context, req CreateMachineConnectionRequest) (*MachineConnection, error)
	// MintToken hands out a token, acting as a subject where the grant
	// allows (POST /connections/{id}/token).
	MintToken(ctx context.Context, connectionID uuid.UUID, req MintTokenRequest) (*TokenGrant, error)
	RevokeConnection(ctx context.Context, req RevokeRequest) (*RevokeResult, error)
	ListAccounts(ctx context.Context, workspaceID, providerName string) ([]domain.AccountSummary, error)
	GetAccount(ctx context.Context, id uuid.UUID, workspaceID string) (*domain.Account, error)
	UpdateAccount(ctx context.Context, req UpdateAccountRequest) (*domain.Account, error)
	RevokeAccount(ctx context.Context, req RevokeAccountRequest) (*RevokeAccountResult, error)
}

type connectionService struct {
	connRepo      repository.ConnectionRepository
	tokenRepo     repository.TokenRepository
	providerStore provider.ProfileStorer
	audit         audit.Logger
	baseURL       string
	redirectPath  string
	encryptionKey []byte
	stateKey      []byte
	httpClient    *http.Client
	// probeClient is a plain, uncached client reserved for credential-validation
	// probes. See validationClient() for why these must bypass httpClient.
	probeClient          *http.Client
	enforceReturnURL     bool
	allowedReturnDomains []string
	// agentRepo is optional. When present, revoking a connection also closes the
	// agent sessions that were issued against it.
	agentRepo sessionCloser
	// grants caches tokens minted per subject (jwt_bearer, token_exchange).
	grants *grantCache
}

// ConnectionServiceOption customises an optional dependency of the service.
type ConnectionServiceOption func(*connectionService)

// WithAgentSessionCloser lets revocation cascade into outstanding agent
// sessions. Without it a revoked connection still refuses to mint tokens, but
// its sessions are left open in the registry.
func WithAgentSessionCloser(closer sessionCloser) ConnectionServiceOption {
	return func(s *connectionService) {
		s.agentRepo = closer
	}
}

type txRunner interface {
	InTx(ctx context.Context, fn func(context.Context) error) error
}

type CreateConsentRequest struct {
	WorkspaceID string   `json:"workspace_id"`
	ProviderID  string   `json:"provider_id"`
	Scopes      []string `json:"scopes"`
	ReturnURL   string   `json:"return_url"`
	// Prompt asks the provider for its account chooser ("select_account"), a
	// fresh login or consent screen; OIDC values, space-separated (#130).
	Prompt string `json:"prompt,omitempty"`
	// AccountID names one of the workspace's accounts with the provider to
	// reconnect: the provider is told which account to suggest (login_hint).
	// The grant still goes to whichever account the person actually picks.
	AccountID string `json:"account_id,omitempty"`
}

type ConsentSpecResponse struct {
	AuthURL    string   `json:"authUrl"`
	State      string   `json:"state"`
	Scopes     []string `json:"scopes"`
	ProviderID string   `json:"provider_id"`
}

func NewConnectionService(
	connRepo repository.ConnectionRepository,
	tokenRepo repository.TokenRepository,
	providerStore provider.ProfileStorer,
	auditService audit.Logger,
	baseURL, redirectPath string,
	encryptionKey, stateKey []byte,
	httpClient *http.Client,
	enforceReturnURL bool,
	allowedReturnDomains []string,
	opts ...ConnectionServiceOption,
) ConnectionService {
	svc := &connectionService{
		connRepo:             connRepo,
		tokenRepo:            tokenRepo,
		providerStore:        providerStore,
		audit:                auditService,
		baseURL:              baseURL,
		redirectPath:         redirectPath,
		encryptionKey:        encryptionKey,
		stateKey:             stateKey,
		httpClient:           httpClient,
		probeClient:          newProbeClient(),
		grants:               newGrantCache(defaultGrantCacheEntries),
		enforceReturnURL:     enforceReturnURL,
		allowedReturnDomains: allowedReturnDomains,
	}
	for _, opt := range opts {
		opt(svc)
	}
	return svc
}

func (s *connectionService) CreateConsentSpec(ctx context.Context, req CreateConsentRequest) (*ConsentSpecResponse, error) {
	if req.WorkspaceID == "" || req.ProviderID == "" || req.ReturnURL == "" {
		return nil, ErrBadRequest("missing_fields", "Missing required fields")
	}

	if !server.IsReturnURLAllowed(req.ReturnURL, s.enforceReturnURL, s.allowedReturnDomains) {
		return nil, ErrBadRequest("return_url_not_allowed", "return_url not allowed")
	}

	providerID, err := uuid.Parse(req.ProviderID)
	if err != nil {
		return nil, ErrBadRequest("invalid_provider_id", "Invalid provider ID")
	}

	p, err := s.providerStore.GetProfile(providerID)
	if err != nil {
		if errors.Is(err, provider.ErrSecretBackend) {
			return nil, ErrBadGatewayWithErr(err, "secret_backend_unavailable", "Provider secret backend unavailable")
		}
		return nil, ErrNotFoundWithErr(err, "provider_not_found", "Provider not found")
	}
	if err := refuseUnownedProfile(p.OwnerWorkspace, req.WorkspaceID); err != nil {
		return nil, err
	}

	if len(req.Scopes) == 0 {
		// Nothing asked for: ask for what the provider was registered with, not an empty scope.
		req.Scopes = p.Scopes
	}

	prompt, err := normalizePrompt(req.Prompt)
	if err != nil {
		return nil, err
	}
	loginHint := ""
	if strings.TrimSpace(req.AccountID) != "" {
		loginHint, err = s.loginHintFor(ctx, req.AccountID, req.WorkspaceID, providerID)
		if err != nil {
			return nil, err
		}
	}

	switch p.AuthType {
	case "oauth2", "":
		codeVerifier, codeChallenge, err := auth.GeneratePKCE()
		if err != nil {
			return nil, ErrInternalWithErr(err, "pkce_failed", "Failed to generate PKCE")
		}

		connID := uuid.New()
		conn := &domain.Connection{
			ID:           connID,
			WorkspaceID:  req.WorkspaceID,
			ProviderID:   providerID,
			CodeVerifier: sql.NullString{String: codeVerifier, Valid: codeVerifier != ""},
			Scopes:       req.Scopes,
			ReturnURL:    req.ReturnURL,
			ExpiresAt:    time.Now().Add(10 * time.Minute),
		}

		if err := s.connRepo.Create(ctx, conn); err != nil {
			return nil, ErrInternalWithErr(err, "connection_create_failed", "Failed to create connection")
		}

		stateData := auth.StateData{
			WorkspaceID: req.WorkspaceID,
			ProviderID:  req.ProviderID,
			Nonce:       connID.String(),
			IAT:         time.Now(),
		}
		signedState, err := auth.SignState(s.stateKey, stateData)
		if err != nil {
			return nil, ErrInternalWithErr(err, "state_sign_failed", "Failed to sign state")
		}

		useAuthURL := ""
		if p.AuthURL != nil {
			useAuthURL = *p.AuthURL
		}
		hasOpenID := false
		for _, scope := range req.Scopes {
			if strings.EqualFold(scope, "openid") {
				hasOpenID = true
				break
			}
		}

		if hasOpenID && useAuthURL != "" {
			if md, errD := discovery.Discover(ctx, s.httpClient, discovery.Hint{AuthURL: useAuthURL}); errD == nil && strings.TrimSpace(md.AuthorizationEndpoint) != "" {
				useAuthURL = md.AuthorizationEndpoint
			}
		}

		clientID := ""
		if p.ClientID != nil {
			clientID = *p.ClientID
		}

		authURL, err := s.buildAuthURL(useAuthURL, clientID, signedState, codeChallenge, req.Scopes, p.Params, prompt, loginHint)
		if err != nil {
			return nil, ErrInternalWithErr(err, "auth_url_failed", "Failed to build auth URL")
		}

		return &ConsentSpecResponse{
			AuthURL:    authURL,
			State:      signedState,
			Scopes:     req.Scopes,
			ProviderID: req.ProviderID,
		}, nil

	case "saml":
		return s.createSAMLConsentSpec(ctx, req, providerID, p)

	case "api_key", "basic_auth":
		connID := uuid.New()
		conn := &domain.Connection{
			ID:          connID,
			WorkspaceID: req.WorkspaceID,
			ProviderID:  providerID,
			Scopes:      req.Scopes,
			ReturnURL:   req.ReturnURL,
			ExpiresAt:   time.Now().Add(10 * time.Minute),
		}

		if err := s.connRepo.Create(ctx, conn); err != nil {
			return nil, ErrInternalWithErr(err, "connection_create_failed", "Failed to create connection")
		}

		stateData := auth.StateData{
			WorkspaceID: req.WorkspaceID,
			ProviderID:  req.ProviderID,
			Nonce:       connID.String(),
			IAT:         time.Now(),
		}
		signedState, err := auth.SignState(s.stateKey, stateData)
		if err != nil {
			return nil, ErrInternalWithErr(err, "state_sign_failed", "Failed to sign state")
		}

		captureURL, _ := url.JoinPath(s.baseURL, "/auth/capture-schema")
		u, _ := url.Parse(captureURL)
		q := u.Query()
		q.Set("state", signedState)
		u.RawQuery = q.Encode()

		return &ConsentSpecResponse{
			AuthURL:    u.String(),
			State:      signedState,
			Scopes:     req.Scopes,
			ProviderID: req.ProviderID,
		}, nil

	default:
		return nil, ErrBadRequest("unsupported_auth_type", "Unsupported provider auth_type")
	}
}

// ExchangeCodeForTokens completes a consent. callback is the whole query of the
// provider's redirect back: the values the profile declares as location facts
// are read from it (see location.go), nothing else is.
func (s *connectionService) ExchangeCodeForTokens(ctx context.Context, state, code, errorParam, errorDesc string, callback url.Values) (string, bool, error) {
	if errorParam != "" {
		return "", false, fmt.Errorf("oauth error: %s - %s", errorParam, errorDesc)
	}

	stateData, err := auth.VerifyState(s.stateKey, state)
	if err != nil {
		return "", false, ErrBadRequestWithErr(err, "invalid_state", "Invalid state")
	}

	connID, err := uuid.Parse(stateData.Nonce)
	if err != nil {
		return "", false, ErrBadRequest("invalid_connection_id", "Invalid connection ID in state")
	}

	conn, err := s.connRepo.GetPending(ctx, connID)
	if err != nil {
		return "", false, ErrNotFoundWithErr(err, "connection_not_found", "Connection not found or expired")
	}

	p, err := s.providerStore.GetProfile(conn.ProviderID)
	if err != nil {
		return "", false, ErrInternalWithErr(err, "provider_not_found", "Provider not found")
	}
	if err := refuseUnownedProfile(p.OwnerWorkspace, stateData.WorkspaceID); err != nil {
		s.connRepo.UpdateStatus(ctx, connID, "failed")
		return "", false, err
	}
	// Resolve before reading any other field: if the referenced version was
	// retired by a rotation in flight, the resolver reloads the whole row, and
	// every parameter below must come from that same row.
	if err := s.providerStore.ResolveClientSecret(ctx, p); err != nil {
		s.connRepo.UpdateStatus(ctx, connID, "failed")
		return "", false, ErrBadGatewayWithErr(err, "secret_backend_unavailable", "Provider secret backend unavailable")
	}
	clientSecret, err := p.RequireClientSecret()
	if err != nil {
		s.connRepo.UpdateStatus(ctx, connID, "failed")
		return "", false, ErrInternalWithErr(err, "provider_secret_missing", "Provider client secret is missing from the secret backend")
	}

	redirectURI, _ := url.JoinPath(s.baseURL, s.redirectPath)

	skipScopeOnExchange := false
	useJSONBody := false
	if p.Params != nil {
		var paramsMap map[string]interface{}
		if err := json.Unmarshal(*p.Params, &paramsMap); err == nil {
			if skip, ok := paramsMap["skip_scope_on_exchange"].(bool); ok {
				skipScopeOnExchange = skip
			}
			// Some providers (e.g. Notion) deviate from the OAuth2 spec and
			// require the token endpoint body as JSON instead of the standard
			// application/x-www-form-urlencoded encoding. Opt in per-provider
			// via params.token_request_format = "json".
			if format, ok := paramsMap["token_request_format"].(string); ok && strings.EqualFold(format, "json") {
				useJSONBody = true
			}
		}
	}

	useTokenURL := ""
	if p.TokenURL != nil {
		useTokenURL = *p.TokenURL
	}
	if p.EnableDiscovery {
		issuer := ""
		if p.Issuer != nil {
			issuer = *p.Issuer
		}
		if md, errD := discovery.Discover(ctx, s.httpClient, discovery.Hint{
			Issuer:  issuer,
			AuthURL: useTokenURL,
		}); errD == nil && strings.TrimSpace(md.TokenEndpoint) != "" {
			useTokenURL = md.TokenEndpoint
		}
	}

	clientID := ""
	if p.ClientID != nil {
		clientID = *p.ClientID
	}

	tokens, err := s.executeExchange(ctx, useTokenURL, clientID, clientSecret, code, conn.CodeVerifier.String, redirectURI, conn.Scopes, p.AuthHeader, skipScopeOnExchange, useJSONBody)
	if err != nil {
		s.connRepo.UpdateStatus(ctx, connID, "failed")
		return "", false, ErrInternalWithErr(err, "token_exchange_failed", "Token exchange failed")
	}

	hasIDToken := false
	if raw, ok := tokens["id_token"].(string); ok && raw != "" {
		hasIDToken = true
		if containsScope(conn.Scopes, "openid") {
			if _, err := oidcutil.VerifyIDToken(ctx, s.httpClient, raw, clientID, state); err != nil {
				s.connRepo.UpdateStatus(ctx, connID, "failed")
				return "", false, ErrBadRequest("invalid_id_token", "Invalid id_token")
			}
		}
	}

	// Where the account lives, where the provider serves each account at its
	// own address. Learned first: the identity lookup may need the address.
	s.learnLocation(ctx, p, tokens, callback)

	// Which account this consent was for, where the provider declares how to tell
	// (#130). The id_token is trusted only when it was verified above.
	identity, earlier := s.accountFor(ctx, stateData.WorkspaceID, connID, conn.ProviderID, p, tokens,
		hasIDToken && containsScope(conn.Scopes, "openid"))
	var accountID uuid.UUID

	tokenJSON, err := json.Marshal(tokens)
	if err != nil {
		return "", false, ErrInternalWithErr(err, "token_marshal_failed", "Failed to serialize token response")
	}
	encryptedData, err := tokenvault.Encrypt(s.encryptionKey, tokenJSON)
	if err != nil {
		return "", false, ErrInternalWithErr(err, "encryption_failed", "Failed to encrypt tokens")
	}

	var expiresAt *time.Time
	if expiresIn, ok := tokens["expires_in"].(float64); ok {
		expiry := time.Now().Add(time.Duration(expiresIn) * time.Second)
		expiresAt = &expiry
	}

	if err := s.inTx(ctx, func(txCtx context.Context) error {
		if err := s.tokenRepo.Upsert(txCtx, &domain.Token{
			ConnectionID:  connID,
			EncryptedData: encryptedData,
			ExpiresAt:     expiresAt,
		}); err != nil {
			return ErrInternalWithErr(err, "token_store_failed", "Failed to store tokens")
		}
		var err error
		if accountID, err = s.connRepo.Activate(txCtx, connID, stateData.WorkspaceID, conn.ProviderID, identity, earlier); err != nil {
			return ErrInternalWithErr(err, "activation_failed", "Failed to activate the connection")
		}
		return nil
	}); err != nil {
		return "", false, err
	}

	if !server.IsReturnURLAllowed(conn.ReturnURL, s.enforceReturnURL, s.allowedReturnDomains) {
		return "", false, ErrBadRequest("return_url_not_allowed", "return_url not allowed")
	}

	returnURL, err := url.Parse(conn.ReturnURL)
	if err != nil {
		return "", false, fmt.Errorf("invalid return_url")
	}

	query := returnURL.Query()
	query.Set("status", "success")
	query.Set("connection_id", connID.String())
	query.Set("provider", p.Name)
	// The account the grant landed on: the one the person picked, which may not
	// be the one the consent asked to reconnect.
	query.Set("account_id", accountID.String())
	returnURL.RawQuery = query.Encode()

	return returnURL.String(), hasIDToken, nil
}

func (s *connectionService) inTx(ctx context.Context, fn func(context.Context) error) error {
	if runner, ok := s.connRepo.(txRunner); ok {
		return runner.InTx(ctx, fn)
	}
	return fn(ctx)
}

// GetTokenByWorkspaceAndProvider is resolve: the credential of the account
// named (by id, external id or exact label), or of the default account when
// none is named (see ConnectionRepository.GetActiveByWorkspaceAndProvider).
func (s *connectionService) GetTokenByWorkspaceAndProvider(ctx context.Context, workspaceID, providerName, account string) (map[string]interface{}, string, error) {
	conn, err := s.connRepo.GetActiveByWorkspaceAndProvider(ctx, workspaceID, providerName, account)
	if err != nil {
		if errors.Is(err, repository.ErrAccountAmbiguous) {
			return nil, "", ErrConflict("account_ambiguous", "More than one account has that label; name the account by its id or external id")
		}
		if account != "" {
			return nil, "", ErrNotFoundWithErr(err, "account_not_found", "No active connection for that account")
		}
		return nil, "", ErrNotFoundWithErr(err, "connection_not_found", "Active connection not found for workspace and provider")
	}

	return s.GetToken(ctx, conn.ID)
}

func (s *connectionService) GetToken(ctx context.Context, connectionID uuid.UUID) (map[string]interface{}, string, error) {
	conn, err := s.connRepo.GetWithProvider(ctx, connectionID)
	if err != nil {
		return nil, "", ErrNotFoundWithErr(err, "connection_not_found", "Connection not found")
	}

	if err := refuseUnusable(conn); err != nil {
		return nil, "", err
	}

	// Machine grants mint their tokens; the stored credential (if any) is
	// never the answer.
	switch conn.AuthType {
	case provider.AuthTypeClientCredentials:
		response, err := s.clientCredentialsToken(ctx, conn)
		if err != nil {
			return nil, "", err
		}
		return response, conn.ProviderName, nil
	case provider.AuthTypeJWTBearer:
		// No subject named: the default subject, or the issuer itself.
		grant, err := s.mintJWTBearer(ctx, conn, "")
		if err != nil {
			return nil, "", err
		}
		return grant.Response, conn.ProviderName, nil
	case provider.AuthTypeTokenExchange:
		return nil, "", subjectTokenRequired()
	}

	token, err := s.tokenRepo.Get(ctx, connectionID)
	if err != nil {
		return nil, "", ErrNotFoundWithErr(err, "token_not_found", "Token not found")
	}

	decryptedData, err := tokenvault.Decrypt(s.encryptionKey, token.EncryptedData)
	if err != nil {
		return nil, "", ErrInternalWithErr(err, "decrypt_failed", "Failed to decrypt token")
	}

	var credentials map[string]interface{}
	if err := json.Unmarshal(decryptedData, &credentials); err != nil {
		return nil, "", ErrInternalWithErr(err, "invalid_token_format", "Invalid token format")
	}

	if token.ExpiresAt != nil && token.ExpiresAt.Before(time.Now()) {
		if conn.AuthType == "saml" {
			_ = s.connRepo.UpdateStatus(ctx, connectionID, "attention")
			return nil, "", ErrConflict("attention_required", "SAML assertion has expired. The user must re-authenticate.")
		}
		if conn.AuthType == "oauth2" || conn.AuthType == "" {
			if refreshed, refreshErr := s.Refresh(ctx, connectionID); refreshErr != nil {
				return nil, "", refreshFailure(refreshed, refreshErr)
			}
			token, err = s.tokenRepo.Get(ctx, connectionID)
			if err != nil {
				return nil, "", ErrInternalWithErr(err, "token_not_found", "Failed to fetch refreshed token")
			}
			decryptedData, err = tokenvault.Decrypt(s.encryptionKey, token.EncryptedData)
			if err != nil {
				return nil, "", ErrInternalWithErr(err, "decrypt_failed", "Failed to decrypt refreshed token")
			}
			if err = json.Unmarshal(decryptedData, &credentials); err != nil {
				return nil, "", ErrInternalWithErr(err, "invalid_token_format", "Invalid refreshed token format")
			}
		}
	}

	// A connection to a provider that serves each account at its own address
	// is usable only once it knows where its account lives (location.go).
	if missing := missingLocation(conn.APIBaseURL, credentials); len(missing) > 0 {
		_ = s.connRepo.UpdateStatus(ctx, connectionID, "attention")
		return nil, "", ErrConflict("attention_required", fmt.Sprintf(
			"The connection does not know which %s account it is for (%s was not learned at sign-in). The user must reconnect.",
			conn.ProviderName, strings.Join(missing, ", ")))
	}

	if token.ExpiresAt != nil {
		credentials["expires_at"] = token.ExpiresAt.Format(time.RFC3339)
		credentials["expired"] = token.ExpiresAt.Before(time.Now())
	}

	response := make(map[string]interface{})
	var strategy map[string]interface{}

	if conn.AuthType == "oauth2" || conn.AuthType == "" {
		strategy = map[string]interface{}{
			"type": "oauth2",
		}
		for k, v := range credentials {
			response[k] = v
		}
	} else {
		foundStrategy := false
		if conn.ProviderParams != nil {
			var paramsMap map[string]interface{}
			if err := json.Unmarshal(*conn.ProviderParams, &paramsMap); err == nil {
				if st, ok := paramsMap["auth_strategy"].(map[string]interface{}); ok {
					strategy = st
					foundStrategy = true
				}
			}
		}
		if !foundStrategy {
			switch conn.AuthType {
			case "api_key":
				strategy = map[string]interface{}{"type": "header", "config": map[string]string{"header_name": "X-API-Key", "credential_field": "api_key"}}
			case "basic_auth":
				strategy = map[string]interface{}{"type": "basic_auth"}
			default:
				strategy = map[string]interface{}{"type": conn.AuthType}
			}
		}
	}

	response["strategy"] = strategy
	response["credentials"] = credentials
	response["health_status"] = conn.HealthStatus
	// Resolve the base URL the caller should target: the provider's configured
	// api_base_url, or the user-supplied instance URL for self-hosted providers.
	if base := effectiveBaseURL(conn.APIBaseURL, credentials); base != "" {
		response["api_base_url"] = base
	}

	return response, conn.ProviderName, nil
}

func (s *connectionService) ListConnections(ctx context.Context, workspaceID string) ([]domain.ConnectionSummary, error) {
	if workspaceID == "" {
		return nil, ErrBadRequest("missing_workspace_id", "workspace_id is required")
	}
	return s.connRepo.ListByWorkspace(ctx, workspaceID)
}

// Helpers

// buildAuthURL builds the provider's authorization URL. prompt and loginHint
// come from the consent request; a prompt the provider profile also sets is
// combined with it (OIDC prompt values are space-separated).
func (s *connectionService) buildAuthURL(providerAuthURL, clientID, state, codeChallenge string, scopes []string, providerParams *json.RawMessage, prompt, loginHint string) (string, error) {
	redirectURI, _ := url.JoinPath(s.baseURL, s.redirectPath)

	if providerAuthURL == "" {
		return "", fmt.Errorf("provider auth_url is required for OAuth2")
	}

	u, err := url.Parse(providerAuthURL)
	if err != nil {
		return "", err
	}

	skipScopeOnAuth := false
	if providerParams != nil {
		var paramsMap map[string]interface{}
		if err := json.Unmarshal(*providerParams, &paramsMap); err == nil {
			if skip, ok := paramsMap["skip_scope_on_auth"].(bool); ok {
				skipScopeOnAuth = skip
			}
		}
	}

	q := u.Query()
	q.Set("client_id", clientID)
	q.Set("redirect_uri", redirectURI)
	q.Set("response_type", "code")

	if !skipScopeOnAuth {
		if len(scopes) > 0 {
			q.Set("scope", strings.Join(scopes, " "))
		} else {
			q.Set("scope", "")
		}
	}

	q.Set("state", state)
	q.Set("code_challenge", codeChallenge)
	q.Set("code_challenge_method", "S256")

	for _, scope := range scopes {
		if strings.EqualFold(scope, "openid") {
			q.Set("nonce", state)
			break
		}
	}

	// Every string param that isn't the broker's own goes to the provider. Params
	// of any other type (a flag, the identity object) configure the broker; they
	// are skipped one by one. Decoding into map[string]string used to fail on the
	// first non-string value and drop every param, access_type=offline included.
	if providerParams != nil && len(*providerParams) > 0 {
		var params map[string]interface{}
		if err := json.Unmarshal(*providerParams, &params); err == nil {
			for key, raw := range params {
				if _, internal := brokerInternalParams[key]; internal {
					continue
				}
				if value, ok := raw.(string); ok {
					q.Set(key, value)
				}
			}
		}
	}

	if prompt != "" {
		q.Set("prompt", mergePrompt(q.Get("prompt"), prompt))
	}
	if loginHint != "" {
		q.Set("login_hint", loginHint)
	}

	u.RawQuery = q.Encode()
	return u.String(), nil
}

func (s *connectionService) executeExchange(ctx context.Context, tokenURL, clientID, clientSecret, code, codeVerifier, redirectURI string, scopes []string, authHeader string, skipScopeOnExchange, useJSONBody bool) (map[string]interface{}, error) {
	fields := map[string]string{
		"grant_type":   "authorization_code",
		"code":         code,
		"redirect_uri": redirectURI,
	}
	if codeVerifier != "" {
		fields["code_verifier"] = codeVerifier
	}

	useBasicAuth := strings.EqualFold(authHeader, "client_secret_basic") || strings.EqualFold(authHeader, "Basic")
	if !useBasicAuth {
		if clientID != "" {
			fields["client_id"] = clientID
		}
		if clientSecret != "" {
			fields["client_secret"] = clientSecret
		}
	}

	if len(scopes) > 0 && !skipScopeOnExchange {
		fields["scope"] = strings.Join(scopes, " ")
	}

	req, err := buildTokenRequest(ctx, tokenURL, fields, useJSONBody)
	if err != nil {
		return nil, err
	}

	if useBasicAuth {
		req.SetBasicAuth(clientID, clientSecret)
	}

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("token exchange failed: %s", string(body))
	}

	var tokens map[string]interface{}
	if err := json.NewDecoder(resp.Body).Decode(&tokens); err != nil {
		return nil, err
	}

	return tokens, nil
}

// buildTokenRequest encodes the given token-endpoint fields as either a
// standard application/x-www-form-urlencoded body (the OAuth2 spec default)
// or as a JSON body, for the handful of providers (e.g. Notion) whose token
// endpoint deviates from the spec and requires application/json.
func buildTokenRequest(ctx context.Context, tokenURL string, fields map[string]string, useJSONBody bool) (*http.Request, error) {
	var body io.Reader
	contentType := "application/x-www-form-urlencoded"

	if useJSONBody {
		payload := make(map[string]interface{}, len(fields))
		for k, v := range fields {
			payload[k] = v
		}
		jsonBytes, err := json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(jsonBytes)
		contentType = "application/json"
	} else {
		data := url.Values{}
		for k, v := range fields {
			data.Set(k, v)
		}
		body = strings.NewReader(data.Encode())
	}

	req, err := http.NewRequestWithContext(ctx, "POST", tokenURL, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Accept", "application/json")
	return req, nil
}

func containsScope(scopes []string, target string) bool {
	t := strings.ToLower(strings.TrimSpace(target))
	for _, s := range scopes {
		if strings.ToLower(strings.TrimSpace(s)) == t {
			return true
		}
	}
	return false
}

// normalizePrompt checks a consent's prompt against the OIDC values and
// returns it with duplicates and extra spaces removed.
func normalizePrompt(prompt string) (string, error) {
	var out []string
	seen := map[string]bool{}
	for _, v := range strings.Fields(prompt) {
		if _, ok := promptValues[v]; !ok {
			return "", ErrBadRequest("invalid_prompt", "prompt must be OIDC values: none, login, consent, select_account")
		}
		if !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	if seen["none"] && len(out) > 1 {
		return "", ErrBadRequest("invalid_prompt", "prompt none can't be combined with other values")
	}
	return strings.Join(out, " "), nil
}

// mergePrompt combines the provider profile's prompt with the consent's.
func mergePrompt(profile, request string) string {
	merged, _ := normalizePrompt(strings.TrimSpace(profile + " " + request))
	if merged == "" {
		return request
	}
	return merged
}

// loginHintFor is what to tell the provider to suggest when reconnecting an
// account: its label (usually the email address), else its external id. The
// account must be the workspace's, with this provider, and still in use.
func (s *connectionService) loginHintFor(ctx context.Context, accountID, workspaceID string, providerID uuid.UUID) (string, error) {
	id, err := uuid.Parse(strings.TrimSpace(accountID))
	if err != nil {
		return "", ErrBadRequest("invalid_account_id", "account_id must be a UUID")
	}
	account, err := s.GetAccount(ctx, id, workspaceID)
	if err != nil {
		return "", err
	}
	if account.ProviderID != providerID || account.RevokedAt != nil {
		return "", ErrNotFound("account_not_found", "Account not found")
	}
	if account.Label != nil && *account.Label != "" {
		return *account.Label, nil
	}
	if account.ExternalID != nil {
		return *account.ExternalID, nil
	}
	return "", nil
}

// refreshFailure answers a token fetch whose expired token could not be
// refreshed. The provider refusing the grant, or no refresh token to offer,
// needs the person's consent again (409 token_expired); a revoked connection
// stays gone (410). Anything else (the token endpoint unreachable, 5xx, 429,
// the broker's own dependencies) leaves the connection as it is: the fetch is
// unavailable now and is tried again (503 token_refresh_unavailable).
func refreshFailure(refreshed *RefreshResponse, err error) error {
	var svcErr *ServiceError
	if errors.As(err, &svcErr) {
		switch {
		case svcErr.HTTPStatus == http.StatusGone:
			return svcErr
		case svcErr.Code == "no_refresh_token":
			return ErrConflict("token_expired", "Token has expired and there is no refresh token. Re-authentication is required.")
		}
	}
	if refreshed != nil && RefreshRefused(refreshed.StatusCode) {
		return ErrConflict("token_expired", "Token has expired and the provider refused its refresh. Re-authentication is required.")
	}
	return NewServiceError(http.StatusServiceUnavailable, err, "token_refresh_unavailable", "Token has expired and could not be refreshed now; the connection is kept. Try again shortly.")
}
