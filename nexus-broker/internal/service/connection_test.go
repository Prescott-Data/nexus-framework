package service_test

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"database/sql"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"

	"github.com/Prescott-Data/nexus-framework/nexus-broker/internal/domain"
	"github.com/Prescott-Data/nexus-framework/nexus-broker/internal/service"
	"github.com/Prescott-Data/nexus-framework/nexus-broker/pkg/auth"
	"github.com/Prescott-Data/nexus-framework/nexus-broker/pkg/provider"
	tokenvault "github.com/Prescott-Data/nexus-framework/nexus-broker/pkg/vault/tokens"
)

// MockConnectionRepository is a mock of repository.ConnectionRepository
type MockConnectionRepository struct {
	mock.Mock
}

func (m *MockConnectionRepository) Create(ctx context.Context, conn *domain.Connection) error {
	args := m.Called(ctx, conn)
	return args.Error(0)
}

func (m *MockConnectionRepository) GetPending(ctx context.Context, id uuid.UUID) (*domain.Connection, error) {
	args := m.Called(ctx, id)
	if args.Get(0) != nil {
		return args.Get(0).(*domain.Connection), args.Error(1)
	}
	return nil, args.Error(1)
}

func (m *MockConnectionRepository) GetWithProvider(ctx context.Context, id uuid.UUID) (*domain.ConnectionWithProvider, error) {
	args := m.Called(ctx, id)
	if args.Get(0) != nil {
		return args.Get(0).(*domain.ConnectionWithProvider), args.Error(1)
	}
	return nil, args.Error(1)
}

func (m *MockConnectionRepository) GetReturnURL(ctx context.Context, id uuid.UUID) (string, error) {
	args := m.Called(ctx, id)
	return args.String(0), args.Error(1)
}

func (m *MockConnectionRepository) UpdateStatus(ctx context.Context, id uuid.UUID, status string) error {
	args := m.Called(ctx, id, status)
	return args.Error(0)
}

func (m *MockConnectionRepository) CountByStatus(ctx context.Context) (map[string]int64, error) {
	args := m.Called(ctx)
	if args.Get(0) != nil {
		return args.Get(0).(map[string]int64), args.Error(1)
	}
	return nil, args.Error(1)
}

func (m *MockConnectionRepository) GetActiveByWorkspaceAndProvider(ctx context.Context, workspaceID, providerName, account string) (*domain.ConnectionWithProvider, error) {
	args := m.Called(ctx, workspaceID, providerName, account)
	if args.Get(0) != nil {
		return args.Get(0).(*domain.ConnectionWithProvider), args.Error(1)
	}
	return nil, args.Error(1)
}

func (m *MockConnectionRepository) ListByWorkspace(ctx context.Context, workspaceID string) ([]domain.ConnectionSummary, error) {
	args := m.Called(ctx, workspaceID)
	if args.Get(0) != nil {
		return args.Get(0).([]domain.ConnectionSummary), args.Error(1)
	}
	return nil, args.Error(1)
}

// MockTokenRepository is a mock of repository.TokenRepository
type MockTokenRepository struct {
	mock.Mock
}

func (m *MockTokenRepository) Upsert(ctx context.Context, token *domain.Token) error {
	args := m.Called(ctx, token)
	return args.Error(0)
}

func (m *MockTokenRepository) Get(ctx context.Context, connectionID uuid.UUID) (*domain.Token, error) {
	args := m.Called(ctx, connectionID)
	if args.Get(0) != nil {
		return args.Get(0).(*domain.Token), args.Error(1)
	}
	return nil, args.Error(1)
}

func (m *MockTokenRepository) Delete(ctx context.Context, connectionID uuid.UUID) error {
	args := m.Called(ctx, connectionID)
	return args.Error(0)
}

// MockProfileStorer is a mock of provider.ProfileStorer
type MockProfileStorer struct {
	mock.Mock
}

func (m *MockProfileStorer) RegisterProfile(jsonStr string) (*provider.Profile, error) {
	args := m.Called(jsonStr)
	if args.Get(0) != nil {
		return args.Get(0).(*provider.Profile), args.Error(1)
	}
	return nil, args.Error(1)
}

// ResolveClientSecret is a no-op unless a test sets an expectation; the
// profiles these tests build carry their secret inline.
func (m *MockProfileStorer) ResolveClientSecret(ctx context.Context, p *provider.Profile) error {
	for _, c := range m.ExpectedCalls {
		if c.Method == "ResolveClientSecret" {
			return m.Called(ctx, p).Error(0)
		}
	}
	return nil
}

func (m *MockProfileStorer) GetProfile(id uuid.UUID) (*provider.Profile, error) {
	args := m.Called(id)
	if args.Get(0) != nil {
		return args.Get(0).(*provider.Profile), args.Error(1)
	}
	return nil, args.Error(1)
}

func (m *MockProfileStorer) UpdateProfile(p *provider.Profile) error {
	args := m.Called(p)
	return args.Error(0)
}

func (m *MockProfileStorer) PatchProfile(id uuid.UUID, updates map[string]interface{}) error {
	args := m.Called(id, updates)
	return args.Error(0)
}

func (m *MockProfileStorer) DeleteProfile(id uuid.UUID) error {
	args := m.Called(id)
	return args.Error(0)
}

func (m *MockProfileStorer) GetProfileByName(name string) (*provider.Profile, error) {
	args := m.Called(name)
	if args.Get(0) != nil {
		return args.Get(0).(*provider.Profile), args.Error(1)
	}
	return nil, args.Error(1)
}

func (m *MockProfileStorer) DeleteProfileByName(name string) (int64, error) {
	args := m.Called(name)
	return args.Get(0).(int64), args.Error(1)
}

func (m *MockProfileStorer) ListProfiles() ([]provider.ProfileList, error) {
	args := m.Called()
	if args.Get(0) != nil {
		return args.Get(0).([]provider.ProfileList), args.Error(1)
	}
	return nil, args.Error(1)
}

func (m *MockProfileStorer) ListOwnedProfiles(owner string) ([]provider.Profile, error) {
	args := m.Called(owner)
	if args.Get(0) != nil {
		return args.Get(0).([]provider.Profile), args.Error(1)
	}
	return nil, args.Error(1)
}

func (m *MockProfileStorer) GetAllProfiles() ([]provider.Profile, error) {
	args := m.Called()
	if args.Get(0) != nil {
		return args.Get(0).([]provider.Profile), args.Error(1)
	}
	return nil, args.Error(1)
}

func (m *MockProfileStorer) GetAllHealthStatuses() ([]provider.ProviderHealthSummary, error) {
	args := m.Called()
	if args.Get(0) != nil {
		return args.Get(0).([]provider.ProviderHealthSummary), args.Error(1)
	}
	return nil, args.Error(1)
}

func (m *MockProfileStorer) GetMetadata() (map[string]map[string]interface{}, error) {
	args := m.Called()
	if args.Get(0) != nil {
		return args.Get(0).(map[string]map[string]interface{}), args.Error(1)
	}
	return nil, args.Error(1)
}

func ptr(s string) *string {
	return &s
}

func setupTestService(t *testing.T) (*MockConnectionRepository, *MockTokenRepository, *MockProfileStorer, service.ConnectionService) {
	connRepo := new(MockConnectionRepository)
	tokenRepo := new(MockTokenRepository)
	providerStore := new(MockProfileStorer)

	encryptionKey := []byte("12345678901234567890123456789012") // 32 bytes
	stateKey := []byte("12345678901234567890123456789012")      // 32 bytes

	svc := service.NewConnectionService(
		connRepo,
		tokenRepo,
		providerStore,
		nil, // Skip audit service for pure unit tests
		"http://localhost:8080",
		"/auth/callback",
		encryptionKey,
		stateKey,
		http.DefaultClient,
		false, // enforceReturnURL
		[]string{},
	)

	return connRepo, tokenRepo, providerStore, svc
}

func TestConnectionService_CreateConsentSpec_OAuth2(t *testing.T) {
	connRepo, _, providerStore, svc := setupTestService(t)

	req := service.CreateConsentRequest{
		WorkspaceID: "ws-123",
		ProviderID:  uuid.New().String(),
		Scopes:      []string{"read", "write"},
		ReturnURL:   "http://app.example.com/callback",
	}

	providerID := uuid.MustParse(req.ProviderID)
	prof := &provider.Profile{
		ID:       providerID,
		Name:     "TestOAuth",
		AuthType: "oauth2",
		AuthURL:  ptr("https://provider.com/auth"),
		ClientID: ptr("client-123"),
	}

	providerStore.On("GetProfile", providerID).Return(prof, nil)
	connRepo.On("Create", mock.Anything, mock.MatchedBy(func(c *domain.Connection) bool {
		return c.WorkspaceID == req.WorkspaceID && c.ProviderID == providerID && c.ReturnURL == req.ReturnURL
	})).Return(nil)

	resp, err := svc.CreateConsentSpec(context.Background(), req)

	assert.NoError(t, err)
	assert.NotNil(t, resp)
	assert.Equal(t, req.ProviderID, resp.ProviderID)
	assert.Contains(t, resp.AuthURL, "https://provider.com/auth")
	assert.Contains(t, resp.AuthURL, "client_id=client-123")
	assert.Contains(t, resp.AuthURL, "redirect_uri=http%3A%2F%2Flocalhost%3A8080%2Fauth%2Fcallback")
	assert.Contains(t, resp.AuthURL, "response_type=code")
	assert.Contains(t, resp.AuthURL, "scope=read+write")
	assert.NotEmpty(t, resp.State)

	providerStore.AssertExpectations(t)
	connRepo.AssertExpectations(t)
}

// A consent that names no scopes asks for the ones the provider was registered with:
// an empty scope parameter is refused by many providers, or grants nothing.
func TestConnectionService_CreateConsentSpec_OAuth2_DefaultsToRegisteredScopes(t *testing.T) {
	connRepo, _, providerStore, svc := setupTestService(t)

	req := service.CreateConsentRequest{
		WorkspaceID: "ws-123",
		ProviderID:  uuid.New().String(),
		ReturnURL:   "http://app.example.com/callback",
	}
	providerID := uuid.MustParse(req.ProviderID)
	providerStore.On("GetProfile", providerID).Return(&provider.Profile{
		ID:       providerID,
		Name:     "claimshub",
		AuthType: "oauth2",
		AuthURL:  ptr("https://claims.example.com/oauth/authorize"),
		ClientID: ptr("client-123"),
		Scopes:   []string{"claims:read", "claims:write"},
	}, nil)
	connRepo.On("Create", mock.Anything, mock.MatchedBy(func(c *domain.Connection) bool {
		return len(c.Scopes) == 2 && c.Scopes[0] == "claims:read"
	})).Return(nil)

	resp, err := svc.CreateConsentSpec(context.Background(), req)

	assert.NoError(t, err)
	assert.Contains(t, resp.AuthURL, "scope=claims%3Aread+claims%3Awrite")
	connRepo.AssertExpectations(t)
}

// TestConnectionService_CreateConsentSpec_OAuth2_TokenRequestFormatNotLeaked
// guards against params.token_request_format (a broker-internal,
// token-endpoint-only setting) leaking into the provider's authorization
// URL for a profile that carries no other params.
func TestConnectionService_CreateConsentSpec_OAuth2_TokenRequestFormatNotLeaked(t *testing.T) {
	connRepo, _, providerStore, svc := setupTestService(t)

	req := service.CreateConsentRequest{
		WorkspaceID: "ws-123",
		ProviderID:  uuid.New().String(),
		Scopes:      []string{"read", "write"},
		ReturnURL:   "http://app.example.com/callback",
	}

	providerID := uuid.MustParse(req.ProviderID)
	paramsRaw := json.RawMessage(`{"token_request_format":"json"}`)
	prof := &provider.Profile{
		ID:       providerID,
		Name:     "Notion",
		AuthType: "oauth2",
		AuthURL:  ptr("https://api.notion.com/v1/oauth/authorize"),
		ClientID: ptr("notion-client-id"),
		Params:   &paramsRaw,
	}

	providerStore.On("GetProfile", providerID).Return(prof, nil)
	connRepo.On("Create", mock.Anything, mock.MatchedBy(func(c *domain.Connection) bool {
		return c.WorkspaceID == req.WorkspaceID && c.ProviderID == providerID && c.ReturnURL == req.ReturnURL
	})).Return(nil)

	resp, err := svc.CreateConsentSpec(context.Background(), req)

	assert.NoError(t, err)
	assert.NotNil(t, resp)
	assert.Contains(t, resp.AuthURL, "https://api.notion.com/v1/oauth/authorize")
	assert.NotContains(t, resp.AuthURL, "token_request_format")

	providerStore.AssertExpectations(t)
	connRepo.AssertExpectations(t)
}

func TestConnectionService_CreateConsentSpec_ApiKey(t *testing.T) {
	connRepo, _, providerStore, svc := setupTestService(t)

	req := service.CreateConsentRequest{
		WorkspaceID: "ws-123",
		ProviderID:  uuid.New().String(),
		ReturnURL:   "http://app.example.com/callback",
	}

	providerID := uuid.MustParse(req.ProviderID)
	prof := &provider.Profile{
		ID:       providerID,
		Name:     "TestAPIKey",
		AuthType: "api_key",
	}

	providerStore.On("GetProfile", providerID).Return(prof, nil)
	connRepo.On("Create", mock.Anything, mock.MatchedBy(func(c *domain.Connection) bool {
		return c.WorkspaceID == req.WorkspaceID && c.ProviderID == providerID
	})).Return(nil)

	resp, err := svc.CreateConsentSpec(context.Background(), req)

	assert.NoError(t, err)
	assert.NotNil(t, resp)
	assert.Equal(t, req.ProviderID, resp.ProviderID)
	assert.Contains(t, resp.AuthURL, "http://localhost:8080/auth/capture-schema")
	assert.Contains(t, resp.AuthURL, "state=")
	assert.NotEmpty(t, resp.State)

	providerStore.AssertExpectations(t)
	connRepo.AssertExpectations(t)
}

func TestConnectionService_GetToken_Active(t *testing.T) {
	connRepo, tokenRepo, _, svc := setupTestService(t)

	connID := uuid.New()
	connWithProv := &domain.ConnectionWithProvider{
		Connection: domain.Connection{
			ID:     connID,
			Status: "active",
		},
		AuthType: "oauth2",
	}

	expiresAt := time.Now().Add(1 * time.Hour)
	tokenData := map[string]interface{}{"access_token": "super-secret-token"}
	tokenBytes, _ := json.Marshal(tokenData)

	encryptionKey := []byte("12345678901234567890123456789012")
	encryptedData, _ := tokenvault.Encrypt(encryptionKey, tokenBytes)

	token := &domain.Token{
		ConnectionID:  connID,
		EncryptedData: encryptedData,
		ExpiresAt:     &expiresAt,
	}

	connRepo.On("GetWithProvider", mock.Anything, connID).Return(connWithProv, nil)
	tokenRepo.On("Get", mock.Anything, connID).Return(token, nil)

	resp, _, err := svc.GetToken(context.Background(), connID)

	assert.NoError(t, err)
	assert.NotNil(t, resp)

	strategy := resp["strategy"].(map[string]interface{})
	assert.Equal(t, "oauth2", strategy["type"])

	creds := resp["credentials"].(map[string]interface{})
	assert.Equal(t, "super-secret-token", creds["access_token"])
	assert.False(t, creds["expired"].(bool))

	connRepo.AssertExpectations(t)
	tokenRepo.AssertExpectations(t)
}

func TestConnectionService_GetToken_NotActive(t *testing.T) {
	connRepo, _, _, svc := setupTestService(t)

	connID := uuid.New()
	connWithProv := &domain.ConnectionWithProvider{
		Connection: domain.Connection{
			ID:     connID,
			Status: "pending",
		},
	}

	connRepo.On("GetWithProvider", mock.Anything, connID).Return(connWithProv, nil)

	resp, _, err := svc.GetToken(context.Background(), connID)

	assert.Error(t, err)
	assert.Nil(t, resp)

	var svcErr *service.ServiceError
	assert.True(t, errors.As(err, &svcErr))
	assert.Equal(t, "connection_not_active", svcErr.Code)

	connRepo.AssertExpectations(t)
}

// --- setupTestServiceWithHTTPClient creates a service with a custom HTTP client (for mock servers) ---

func setupTestServiceWithHTTPClient(t *testing.T, httpClient *http.Client) (*MockConnectionRepository, *MockTokenRepository, *MockProfileStorer, service.ConnectionService, []byte) {
	// Credential-validation probes refuse to dial non-public addresses (SSRF
	// guard, see service.newProbeClient). Callers here point the provider at an
	// httptest stub on 127.0.0.1, so opt out explicitly rather than depending on
	// the guard being absent.
	t.Setenv(service.AllowPrivateProbeTargetsEnv, "true")

	connRepo := new(MockConnectionRepository)
	tokenRepo := new(MockTokenRepository)
	providerStore := new(MockProfileStorer)

	encryptionKey := []byte("12345678901234567890123456789012")
	stateKey := []byte("12345678901234567890123456789012")

	svc := service.NewConnectionService(
		connRepo,
		tokenRepo,
		providerStore,
		nil,
		"http://localhost:8080",
		"/auth/callback",
		encryptionKey,
		stateKey,
		httpClient,
		false,
		[]string{},
	)

	return connRepo, tokenRepo, providerStore, svc, stateKey
}

// =============================================================================
// SaveCredential Tests
// =============================================================================

func TestConnectionService_SaveCredential(t *testing.T) {
	// Validation endpoint that accepts the credential (non-401/403).
	validationSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer validationSrv.Close()

	connRepo, tokenRepo, _, svc, stateKey := setupTestServiceWithHTTPClient(t, validationSrv.Client())

	connID := uuid.New()
	providerID := uuid.New()

	// Sign a valid state
	stateData := auth.StateData{
		WorkspaceID: "ws-test",
		ProviderID:  providerID.String(),
		Nonce:       connID.String(),
		IAT:         time.Now(),
	}
	signedState, err := auth.SignState(stateKey, stateData)
	assert.NoError(t, err)

	// Mock: GetWithProvider returns a validatable api_key connection; validation passes.
	connWithProv := &domain.ConnectionWithProvider{
		Connection: domain.Connection{
			ID:         connID,
			ProviderID: providerID,
			Status:     "pending",
			ReturnURL:  "http://app.example.com/callback",
		},
		AuthType:         "api_key",
		APIBaseURL:       validationSrv.URL,
		UserInfoEndpoint: "/me",
	}
	connRepo.On("GetWithProvider", mock.Anything, connID).Return(connWithProv, nil)
	tokenRepo.On("Upsert", mock.Anything, mock.MatchedBy(func(t *domain.Token) bool {
		return t.ConnectionID == connID && t.EncryptedData != ""
	})).Return(nil)
	connRepo.On("Activate", mock.Anything, connID, "ws-test", providerID, (*domain.AccountIdentity)(nil), (*domain.IdentifiedAccount)(nil)).Return(uuid.New(), nil)

	credentials := map[string]interface{}{"api_key": "my-secret-key"}
	returnURL, err := svc.SaveCredential(context.Background(), signedState, credentials)

	assert.NoError(t, err)
	assert.Contains(t, returnURL, "http://app.example.com/callback")
	assert.Contains(t, returnURL, "status=success")
	assert.Contains(t, returnURL, "connection_id="+connID.String())

	connRepo.AssertExpectations(t)
	tokenRepo.AssertExpectations(t)
}

// TestConnectionService_SaveCredential_NotValidatable proves that a static-auth
// provider with no validation endpoint configured fails closed instead of being
// marked active with an unverified credential.
func TestConnectionService_SaveCredential_NotValidatable(t *testing.T) {
	connRepo, tokenRepo, _, svc, stateKey := setupTestServiceWithHTTPClient(t, http.DefaultClient)

	connID := uuid.New()
	providerID := uuid.New()

	stateData := auth.StateData{
		WorkspaceID: "ws-test",
		ProviderID:  providerID.String(),
		Nonce:       connID.String(),
		IAT:         time.Now(),
	}
	signedState, err := auth.SignState(stateKey, stateData)
	assert.NoError(t, err)

	connWithProv := &domain.ConnectionWithProvider{
		Connection: domain.Connection{
			ID:         connID,
			ProviderID: providerID,
			Status:     "pending",
			ReturnURL:  "http://app.example.com/callback",
		},
		AuthType:         "api_key",
		APIBaseURL:       "",
		UserInfoEndpoint: "",
	}
	connRepo.On("GetWithProvider", mock.Anything, connID).Return(connWithProv, nil)

	credentials := map[string]interface{}{"api_key": "my-secret-key"}
	_, err = svc.SaveCredential(context.Background(), signedState, credentials)

	// The credential must be rejected and never stored or activated.
	assert.Error(t, err)
	tokenRepo.AssertNotCalled(t, "Upsert", mock.Anything, mock.Anything)
	connRepo.AssertNotCalled(t, "UpdateStatus", mock.Anything, mock.Anything, mock.Anything)
}

func TestConnectionService_SaveCredential_InvalidState(t *testing.T) {
	_, _, _, svc := setupTestService(t)

	_, err := svc.SaveCredential(context.Background(), "garbage-state", map[string]interface{}{"api_key": "test"})

	assert.Error(t, err)
	assert.Contains(t, err.Error(), "invalid state")
}

// =============================================================================
// Refresh Tests
// =============================================================================

func TestConnectionService_Refresh_StaticToken(t *testing.T) {
	connRepo, _, _, svc := setupTestService(t)

	connID := uuid.New()
	connWithProv := &domain.ConnectionWithProvider{
		Connection: domain.Connection{
			ID:     connID,
			Status: "active",
		},
		AuthType: "api_key",
	}
	connRepo.On("GetWithProvider", mock.Anything, connID).Return(connWithProv, nil)

	resp, err := svc.Refresh(context.Background(), connID)

	assert.Error(t, err)
	assert.Nil(t, resp)

	var svcErr *service.ServiceError
	assert.True(t, errors.As(err, &svcErr))
	assert.Equal(t, "static_token", svcErr.Code)

	connRepo.AssertExpectations(t)
}

func TestConnectionService_Refresh_NoRefreshToken(t *testing.T) {
	connRepo, tokenRepo, providerStore, svc := setupTestService(t)

	connID := uuid.New()
	providerID := uuid.New()
	encryptionKey := []byte("12345678901234567890123456789012")

	connWithProv := &domain.ConnectionWithProvider{
		Connection: domain.Connection{
			ID:         connID,
			ProviderID: providerID,
			Status:     "active",
		},
		AuthType: "oauth2",
	}

	prof := &provider.Profile{
		ID:           providerID,
		TokenURL:     ptr("https://provider.com/token"),
		ClientID:     ptr("client-id"),
		ClientSecret: ptr("client-secret"),
	}

	// Stored token has no refresh_token
	tokenData := map[string]interface{}{"access_token": "at-12345"}
	tokenBytes, _ := json.Marshal(tokenData)
	encryptedData, _ := tokenvault.Encrypt(encryptionKey, tokenBytes)

	token := &domain.Token{
		ConnectionID:  connID,
		EncryptedData: encryptedData,
	}

	connRepo.On("GetWithProvider", mock.Anything, connID).Return(connWithProv, nil)
	providerStore.On("GetProfile", providerID).Return(prof, nil)
	tokenRepo.On("Get", mock.Anything, connID).Return(token, nil)

	resp, err := svc.Refresh(context.Background(), connID)

	assert.Error(t, err)
	assert.Nil(t, resp)

	var svcErr *service.ServiceError
	assert.True(t, errors.As(err, &svcErr))
	assert.Equal(t, "no_refresh_token", svcErr.Code)

	connRepo.AssertExpectations(t)
	providerStore.AssertExpectations(t)
	tokenRepo.AssertExpectations(t)
}

func TestConnectionService_Refresh_OAuth2_Success(t *testing.T) {
	// Mock token endpoint that returns fresh tokens
	mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"access_token":  "new-at-99999",
			"refresh_token": "new-rt-88888",
			"expires_in":    3600,
		})
	}))
	defer mockServer.Close()

	connRepo, tokenRepo, providerStore, svc, _ := setupTestServiceWithHTTPClient(t, mockServer.Client())

	connID := uuid.New()
	providerID := uuid.New()
	encryptionKey := []byte("12345678901234567890123456789012")

	connWithProv := &domain.ConnectionWithProvider{
		Connection: domain.Connection{
			ID:         connID,
			ProviderID: providerID,
			Status:     "active",
		},
		AuthType: "oauth2",
	}

	prof := &provider.Profile{
		ID:           providerID,
		TokenURL:     ptr(mockServer.URL),
		ClientID:     ptr("client-id"),
		ClientSecret: ptr("client-secret"),
	}

	// Stored token has a refresh_token
	tokenData := map[string]interface{}{
		"access_token":  "old-at-11111",
		"refresh_token": "old-rt-22222",
	}
	tokenBytes, _ := json.Marshal(tokenData)
	encryptedData, _ := tokenvault.Encrypt(encryptionKey, tokenBytes)
	token := &domain.Token{
		ConnectionID:  connID,
		EncryptedData: encryptedData,
	}

	connRepo.On("GetWithProvider", mock.Anything, connID).Return(connWithProv, nil)
	providerStore.On("GetProfile", providerID).Return(prof, nil)
	tokenRepo.On("Get", mock.Anything, connID).Return(token, nil)
	tokenRepo.On("Upsert", mock.Anything, mock.MatchedBy(func(t *domain.Token) bool {
		return t.ConnectionID == connID && t.EncryptedData != ""
	})).Return(nil)

	resp, err := svc.Refresh(context.Background(), connID)

	assert.NoError(t, err)
	assert.NotNil(t, resp)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "new-at-99999", resp.Tokens["access_token"])
	assert.Equal(t, "new-rt-88888", resp.Tokens["refresh_token"])

	connRepo.AssertExpectations(t)
	providerStore.AssertExpectations(t)
	tokenRepo.AssertExpectations(t)
}

// TestConnectionService_Refresh_JSONBody_BasicAuth mirrors Notion's real token
// endpoint contract: application/json body (not form-urlencoded) plus HTTP
// Basic auth for the client credentials, driven by
// params.token_request_format = "json" + auth_header = client_secret_basic.
func TestConnectionService_Refresh_JSONBody_BasicAuth(t *testing.T) {
	mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "application/json", r.Header.Get("Content-Type"))

		user, pass, ok := r.BasicAuth()
		assert.True(t, ok, "expected HTTP Basic auth header")
		assert.Equal(t, "notion-client-id", user)
		assert.Equal(t, "notion-client-secret", pass)

		var body map[string]interface{}
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		assert.Equal(t, "refresh_token", body["grant_type"])
		assert.Equal(t, "old-rt-22222", body["refresh_token"])
		// Credentials must NOT be duplicated in the JSON body when Basic auth is used.
		_, hasClientID := body["client_id"]
		_, hasClientSecret := body["client_secret"]
		assert.False(t, hasClientID)
		assert.False(t, hasClientSecret)

		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"access_token":  "new-at-notion",
			"refresh_token": "new-rt-notion",
		})
	}))
	defer mockServer.Close()

	connRepo, tokenRepo, providerStore, svc, _ := setupTestServiceWithHTTPClient(t, mockServer.Client())

	connID := uuid.New()
	providerID := uuid.New()
	encryptionKey := []byte("12345678901234567890123456789012")

	connWithProv := &domain.ConnectionWithProvider{
		Connection: domain.Connection{
			ID:         connID,
			ProviderID: providerID,
			Status:     "active",
		},
		AuthType: "oauth2",
	}

	paramsRaw := json.RawMessage(`{"token_request_format":"json"}`)
	prof := &provider.Profile{
		ID:           providerID,
		AuthHeader:   "client_secret_basic",
		TokenURL:     ptr(mockServer.URL),
		ClientID:     ptr("notion-client-id"),
		ClientSecret: ptr("notion-client-secret"),
		Params:       &paramsRaw,
	}

	tokenData := map[string]interface{}{
		"access_token":  "old-at-11111",
		"refresh_token": "old-rt-22222",
	}
	tokenBytes, _ := json.Marshal(tokenData)
	encryptedData, _ := tokenvault.Encrypt(encryptionKey, tokenBytes)
	token := &domain.Token{
		ConnectionID:  connID,
		EncryptedData: encryptedData,
	}

	connRepo.On("GetWithProvider", mock.Anything, connID).Return(connWithProv, nil)
	providerStore.On("GetProfile", providerID).Return(prof, nil)
	tokenRepo.On("Get", mock.Anything, connID).Return(token, nil)
	tokenRepo.On("Upsert", mock.Anything, mock.MatchedBy(func(t *domain.Token) bool {
		return t.ConnectionID == connID && t.EncryptedData != ""
	})).Return(nil)

	resp, err := svc.Refresh(context.Background(), connID)

	assert.NoError(t, err)
	assert.NotNil(t, resp)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "new-at-notion", resp.Tokens["access_token"])
	assert.Equal(t, "new-rt-notion", resp.Tokens["refresh_token"])

	connRepo.AssertExpectations(t)
	providerStore.AssertExpectations(t)
	tokenRepo.AssertExpectations(t)
}

// =============================================================================
// ExchangeCodeForTokens Tests
// =============================================================================

func TestConnectionService_ExchangeCodeForTokens_InvalidState(t *testing.T) {
	_, _, _, svc := setupTestService(t)

	_, _, err := svc.ExchangeCodeForTokens(context.Background(), "bad-state", "some-code", "", "", nil)

	assert.Error(t, err)
	assert.Contains(t, err.Error(), "invalid state")
}

func TestConnectionService_ExchangeCodeForTokens_Success(t *testing.T) {
	// Mock token endpoint
	mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"access_token":  "at-exchanged",
			"refresh_token": "rt-exchanged",
			"expires_in":    7200,
		})
	}))
	defer mockServer.Close()

	connRepo, tokenRepo, providerStore, svc, stateKey := setupTestServiceWithHTTPClient(t, mockServer.Client())

	connID := uuid.New()
	providerID := uuid.New()

	// Sign a valid state
	stateData := auth.StateData{
		WorkspaceID: "ws-exchange",
		ProviderID:  providerID.String(),
		Nonce:       connID.String(),
		IAT:         time.Now(),
	}
	signedState, err := auth.SignState(stateKey, stateData)
	assert.NoError(t, err)

	// Mock GetPending
	conn := &domain.Connection{
		ID:           connID,
		ProviderID:   providerID,
		CodeVerifier: sql.NullString{String: "test-verifier", Valid: true},
		Scopes:       []string{"read"},
		ReturnURL:    "http://app.example.com/done",
	}
	connRepo.On("GetPending", mock.Anything, connID).Return(conn, nil)

	// Mock GetProfile
	prof := &provider.Profile{
		ID:           providerID,
		Name:         "test-provider",
		AuthType:     "oauth2",
		TokenURL:     ptr(mockServer.URL),
		ClientID:     ptr("client-123"),
		ClientSecret: ptr("secret-456"),
	}
	providerStore.On("GetProfile", providerID).Return(prof, nil)

	// Mock token storage
	tokenRepo.On("Upsert", mock.Anything, mock.MatchedBy(func(t *domain.Token) bool {
		return t.ConnectionID == connID && t.EncryptedData != ""
	})).Return(nil)

	// Mock status update
	accountID := uuid.New()
	connRepo.On("Activate", mock.Anything, connID, "ws-exchange", providerID, (*domain.AccountIdentity)(nil), (*domain.IdentifiedAccount)(nil)).Return(accountID, nil)

	returnURL, _, err := svc.ExchangeCodeForTokens(context.Background(), signedState, "auth-code-xyz", "", "", nil)

	assert.NoError(t, err)
	assert.Contains(t, returnURL, "http://app.example.com/done")
	assert.Contains(t, returnURL, "status=success")
	assert.Contains(t, returnURL, fmt.Sprintf("connection_id=%s", connID))
	assert.Contains(t, returnURL, "provider=test-provider")
	assert.Contains(t, returnURL, fmt.Sprintf("account_id=%s", accountID), "the redirect names the account the grant landed on")

	connRepo.AssertExpectations(t)
	providerStore.AssertExpectations(t)
	tokenRepo.AssertExpectations(t)
}

// TestConnectionService_ExchangeCodeForTokens_JSONBody_BasicAuth mirrors
// Notion's real token endpoint contract (application/json body + HTTP Basic
// auth) on the initial authorization_code exchange, not just refresh.
func TestConnectionService_ExchangeCodeForTokens_JSONBody_BasicAuth(t *testing.T) {
	mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "application/json", r.Header.Get("Content-Type"))

		user, pass, ok := r.BasicAuth()
		assert.True(t, ok, "expected HTTP Basic auth header")
		assert.Equal(t, "notion-client-id", user)
		assert.Equal(t, "notion-client-secret", pass)

		var body map[string]interface{}
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		assert.Equal(t, "authorization_code", body["grant_type"])
		assert.Equal(t, "auth-code-notion", body["code"])
		_, hasClientID := body["client_id"]
		_, hasClientSecret := body["client_secret"]
		assert.False(t, hasClientID)
		assert.False(t, hasClientSecret)
		// Notion registers with no scopes and enable_discovery=false — the
		// exchange must not send an empty scope field either.
		_, hasScope := body["scope"]
		assert.False(t, hasScope)

		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"access_token": "at-notion-exchanged",
		})
	}))
	defer mockServer.Close()

	connRepo, tokenRepo, providerStore, svc, stateKey := setupTestServiceWithHTTPClient(t, mockServer.Client())

	connID := uuid.New()
	providerID := uuid.New()

	stateData := auth.StateData{
		WorkspaceID: "ws-notion",
		ProviderID:  providerID.String(),
		Nonce:       connID.String(),
		IAT:         time.Now(),
	}
	signedState, err := auth.SignState(stateKey, stateData)
	assert.NoError(t, err)

	conn := &domain.Connection{
		ID:         connID,
		ProviderID: providerID,
		ReturnURL:  "http://app.example.com/done",
	}
	connRepo.On("GetPending", mock.Anything, connID).Return(conn, nil)

	paramsRaw := json.RawMessage(`{"token_request_format":"json"}`)
	prof := &provider.Profile{
		ID:           providerID,
		Name:         "notion",
		AuthType:     "oauth2",
		AuthHeader:   "client_secret_basic",
		TokenURL:     ptr(mockServer.URL),
		ClientID:     ptr("notion-client-id"),
		ClientSecret: ptr("notion-client-secret"),
		Params:       &paramsRaw,
	}
	providerStore.On("GetProfile", providerID).Return(prof, nil)

	tokenRepo.On("Upsert", mock.Anything, mock.MatchedBy(func(t *domain.Token) bool {
		return t.ConnectionID == connID && t.EncryptedData != ""
	})).Return(nil)

	connRepo.On("Activate", mock.Anything, connID, "ws-notion", providerID, (*domain.AccountIdentity)(nil), (*domain.IdentifiedAccount)(nil)).Return(uuid.New(), nil)

	returnURL, _, err := svc.ExchangeCodeForTokens(context.Background(), signedState, "auth-code-notion", "", "", nil)

	assert.NoError(t, err)
	assert.Contains(t, returnURL, "status=success")

	connRepo.AssertExpectations(t)
	providerStore.AssertExpectations(t)
	tokenRepo.AssertExpectations(t)
}

func TestConnectionService_ExchangeCodeForTokens_ExplicitEndpointSkipsDiscovery(t *testing.T) {
	var server *httptest.Server
	explicitCalls := 0
	discoveredCalls := 0
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			json.NewEncoder(w).Encode(map[string]interface{}{
				"issuer":         server.URL,
				"jwks_uri":       server.URL + "/jwks",
				"token_endpoint": server.URL + "/openid-token",
			})
		case "/oauth-token":
			explicitCalls++
			json.NewEncoder(w).Encode(map[string]interface{}{
				"access_token": "bot-access-token",
				"token_type":   "bot",
			})
		case "/openid-token":
			discoveredCalls++
			json.NewEncoder(w).Encode(map[string]interface{}{
				"id_token":   "identity-only-token",
				"token_type": "Bearer",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	connRepo, tokenRepo, providerStore, svc, stateKey := setupTestServiceWithHTTPClient(t, server.Client())
	connID := uuid.New()
	providerID := uuid.New()
	stateData := auth.StateData{
		WorkspaceID: "ws-explicit",
		ProviderID:  providerID.String(),
		Nonce:       connID.String(),
		IAT:         time.Now(),
	}
	signedState, err := auth.SignState(stateKey, stateData)
	assert.NoError(t, err)
	conn := &domain.Connection{
		ID:           connID,
		ProviderID:   providerID,
		CodeVerifier: sql.NullString{String: "test-verifier", Valid: true},
		Scopes:       []string{"chat:write"},
		ReturnURL:    "http://app.example.com/done",
	}
	prof := &provider.Profile{
		ID:              providerID,
		Name:            "slack-shaped",
		AuthType:        "oauth2",
		TokenURL:        ptr(server.URL + "/oauth-token"),
		ClientID:        ptr("client-123"),
		ClientSecret:    ptr("secret-456"),
		EnableDiscovery: false,
	}
	connRepo.On("GetPending", mock.Anything, connID).Return(conn, nil)
	providerStore.On("GetProfile", providerID).Return(prof, nil)
	tokenRepo.On("Upsert", mock.Anything, mock.MatchedBy(func(token *domain.Token) bool {
		return token.ConnectionID == connID && token.EncryptedData != ""
	})).Return(nil)
	connRepo.On("Activate", mock.Anything, connID, "ws-explicit", providerID, (*domain.AccountIdentity)(nil), (*domain.IdentifiedAccount)(nil)).Return(uuid.New(), nil)

	_, _, err = svc.ExchangeCodeForTokens(
		context.Background(), signedState, "auth-code-xyz", "", "", nil,
	)

	assert.NoError(t, err)
	assert.Equal(t, 1, explicitCalls)
	assert.Equal(t, 0, discoveredCalls)
}

func TestConnectionService_CreateConsentSpec_SAML(t *testing.T) {
	connRepo, _, providerStore, svc, stateKey := setupTestServiceWithHTTPClient(t, http.DefaultClient)

	req := service.CreateConsentRequest{
		WorkspaceID: "ws-saml",
		ProviderID:  uuid.New().String(),
		ReturnURL:   "http://app.example.com/callback",
	}
	providerID := uuid.MustParse(req.ProviderID)
	cert := testSAMLConnectionCertificatePEM(t)
	prof := &provider.Profile{
		ID:              providerID,
		Name:            "test-saml",
		AuthType:        "saml",
		SAMLIdpEntityID: ptr("https://idp.example.com/entity"),
		SAMLIdpSSOURL:   ptr("https://idp.example.com/sso"),
		SAMLIdpX509Cert: ptr(cert),
		SAMLSPEntityID:  ptr("https://broker.example.com/saml/sp"),
	}

	providerStore.On("GetProfile", providerID).Return(prof, nil)
	connRepo.On("Create", mock.Anything, mock.MatchedBy(func(c *domain.Connection) bool {
		return c.WorkspaceID == req.WorkspaceID && c.ProviderID == providerID && c.ReturnURL == req.ReturnURL && !c.CodeVerifier.Valid
	})).Return(nil)

	resp, err := svc.CreateConsentSpec(context.Background(), req)

	assert.NoError(t, err)
	assert.NotNil(t, resp)
	assert.Equal(t, req.ProviderID, resp.ProviderID)
	assert.NotEmpty(t, resp.State)

	authURL, err := url.Parse(resp.AuthURL)
	assert.NoError(t, err)
	assert.Equal(t, "https", authURL.Scheme)
	assert.Equal(t, "idp.example.com", authURL.Host)
	assert.Equal(t, "/sso", authURL.Path)
	assert.NotEmpty(t, authURL.Query().Get("SAMLRequest"))
	assert.Equal(t, resp.State, authURL.Query().Get("RelayState"))

	stateData, err := auth.VerifyState(stateKey, resp.State)
	assert.NoError(t, err)
	assert.Equal(t, req.WorkspaceID, stateData.WorkspaceID)
	assert.Equal(t, req.ProviderID, stateData.ProviderID)
	assert.NotEmpty(t, stateData.Nonce)
	assert.NotEmpty(t, stateData.SAMLRequestID)

	providerStore.AssertExpectations(t)
	connRepo.AssertExpectations(t)
}

func TestConnectionService_GetToken_SAML(t *testing.T) {
	connRepo, tokenRepo, _, svc := setupTestService(t)

	connID := uuid.New()
	connWithProv := &domain.ConnectionWithProvider{
		Connection: domain.Connection{ID: connID, Status: "active"},
		AuthType:   "saml",
	}
	expiresAt := time.Now().Add(time.Hour)
	credentialData := map[string]interface{}{
		"assertion_type": "saml2",
		"name_id":        "user@example.com",
		"attributes": map[string]interface{}{
			"email": "user@example.com",
		},
	}
	credentialBytes, _ := json.Marshal(credentialData)
	encryptedData, _ := tokenvault.Encrypt([]byte("12345678901234567890123456789012"), credentialBytes)
	token := &domain.Token{ConnectionID: connID, EncryptedData: encryptedData, ExpiresAt: &expiresAt}

	connRepo.On("GetWithProvider", mock.Anything, connID).Return(connWithProv, nil)
	tokenRepo.On("Get", mock.Anything, connID).Return(token, nil)

	resp, _, err := svc.GetToken(context.Background(), connID)

	assert.NoError(t, err)
	strategy := resp["strategy"].(map[string]interface{})
	assert.Equal(t, "saml", strategy["type"])
	creds := resp["credentials"].(map[string]interface{})
	assert.Equal(t, "user@example.com", creds["name_id"])
	assert.False(t, creds["expired"].(bool))

	connRepo.AssertExpectations(t)
	tokenRepo.AssertExpectations(t)
}

func TestConnectionService_GetToken_SAMLExpiredRequiresAttention(t *testing.T) {
	connRepo, tokenRepo, _, svc := setupTestService(t)

	connID := uuid.New()
	connWithProv := &domain.ConnectionWithProvider{
		Connection: domain.Connection{ID: connID, Status: "active"},
		AuthType:   "saml",
	}
	expiresAt := time.Now().Add(-time.Minute)
	credentialBytes, _ := json.Marshal(map[string]interface{}{"assertion_type": "saml2"})
	encryptedData, _ := tokenvault.Encrypt([]byte("12345678901234567890123456789012"), credentialBytes)
	token := &domain.Token{ConnectionID: connID, EncryptedData: encryptedData, ExpiresAt: &expiresAt}

	connRepo.On("GetWithProvider", mock.Anything, connID).Return(connWithProv, nil)
	tokenRepo.On("Get", mock.Anything, connID).Return(token, nil)
	connRepo.On("UpdateStatus", mock.Anything, connID, "attention").Return(nil)

	resp, _, err := svc.GetToken(context.Background(), connID)

	assert.Error(t, err)
	assert.Nil(t, resp)
	var svcErr *service.ServiceError
	assert.True(t, errors.As(err, &svcErr))
	assert.Equal(t, "attention_required", svcErr.Code)

	connRepo.AssertExpectations(t)
	tokenRepo.AssertExpectations(t)
}

func TestConnectionService_GetSAMLMetadata(t *testing.T) {
	_, _, providerStore, svc := setupTestService(t)

	providerID := uuid.New()
	cert := testSAMLConnectionCertificatePEM(t)
	prof := &provider.Profile{
		ID:              providerID,
		Name:            "test-saml",
		AuthType:        "saml",
		SAMLIdpEntityID: ptr("https://idp.example.com/entity"),
		SAMLIdpSSOURL:   ptr("https://idp.example.com/sso"),
		SAMLIdpX509Cert: ptr(cert),
		SAMLSPEntityID:  ptr("https://broker.example.com/saml/sp"),
	}
	providerStore.On("GetProfile", providerID).Return(prof, nil)

	metadata, err := svc.GetSAMLMetadata(context.Background(), providerID)

	assert.NoError(t, err)
	assert.Contains(t, string(metadata), "<EntityDescriptor")
	assert.Contains(t, string(metadata), "https://broker.example.com/saml/sp")
	assert.Contains(t, string(metadata), "AssertionConsumerService")
	providerStore.AssertExpectations(t)
}

func TestConnectionService_GetSAMLMetadataRejectsNonSAML(t *testing.T) {
	_, _, providerStore, svc := setupTestService(t)

	providerID := uuid.New()
	providerStore.On("GetProfile", providerID).Return(&provider.Profile{ID: providerID, AuthType: "oauth2"}, nil)

	metadata, err := svc.GetSAMLMetadata(context.Background(), providerID)

	assert.Error(t, err)
	assert.Nil(t, metadata)
	var svcErr *service.ServiceError
	assert.True(t, errors.As(err, &svcErr))
	assert.Equal(t, "invalid_auth_type", svcErr.Code)
	providerStore.AssertExpectations(t)
}

func TestConnectionService_ExchangeSAMLResponse_MissingResponse(t *testing.T) {
	_, _, _, svc := setupTestService(t)
	req := httptest.NewRequest(http.MethodPost, "/saml/acs", strings.NewReader("RelayState=state"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	returnURL, err := svc.ExchangeSAMLResponse(context.Background(), req)

	assert.Error(t, err)
	assert.Empty(t, returnURL)
	var svcErr *service.ServiceError
	assert.True(t, errors.As(err, &svcErr))
	assert.Equal(t, "missing_saml_response", svcErr.Code)
}

func TestConnectionService_ExchangeSAMLResponse_InvalidAssertionMarksFailed(t *testing.T) {
	connRepo, _, providerStore, svc, stateKey := setupTestServiceWithHTTPClient(t, http.DefaultClient)

	connID := uuid.New()
	providerID := uuid.New()
	stateData := auth.StateData{
		WorkspaceID:   "ws-saml",
		ProviderID:    providerID.String(),
		Nonce:         connID.String(),
		SAMLRequestID: "id-authn-request",
		IAT:           time.Now(),
	}
	signedState, err := auth.SignState(stateKey, stateData)
	assert.NoError(t, err)

	conn := &domain.Connection{ID: connID, ProviderID: providerID, ReturnURL: "http://app.example.com/callback"}
	cert := testSAMLConnectionCertificatePEM(t)
	prof := &provider.Profile{
		ID:              providerID,
		Name:            "test-saml",
		AuthType:        "saml",
		SAMLIdpEntityID: ptr("https://idp.example.com/entity"),
		SAMLIdpSSOURL:   ptr("https://idp.example.com/sso"),
		SAMLIdpX509Cert: ptr(cert),
		SAMLSPEntityID:  ptr("https://broker.example.com/saml/sp"),
	}

	connRepo.On("GetPending", mock.Anything, connID).Return(conn, nil)
	providerStore.On("GetProfile", providerID).Return(prof, nil)
	connRepo.On("UpdateStatus", mock.Anything, connID, "failed").Return(nil)

	form := url.Values{"SAMLResponse": {"not-valid-saml"}, "RelayState": {signedState}}
	req := httptest.NewRequest(http.MethodPost, "/saml/acs", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	returnURL, err := svc.ExchangeSAMLResponse(context.Background(), req)

	assert.Error(t, err)
	assert.Empty(t, returnURL)
	var svcErr *service.ServiceError
	assert.True(t, errors.As(err, &svcErr))
	assert.Equal(t, "saml_verification_failed", svcErr.Code)

	connRepo.AssertExpectations(t)
	providerStore.AssertExpectations(t)
}
func testSAMLConnectionCertificatePEM(t *testing.T) string {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		t.Fatalf("generate serial: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: "Test IdP"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create cert: %v", err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

func (m *MockConnectionRepository) ListAccounts(ctx context.Context, workspaceID, providerName string) ([]domain.AccountSummary, error) {
	args := m.Called(ctx, workspaceID, providerName)
	if a, ok := args.Get(0).([]domain.AccountSummary); ok {
		return a, args.Error(1)
	}
	return nil, args.Error(1)
}

func (m *MockConnectionRepository) GetAccount(ctx context.Context, id uuid.UUID) (*domain.Account, error) {
	args := m.Called(ctx, id)
	if a, ok := args.Get(0).(*domain.Account); ok {
		return a, args.Error(1)
	}
	return nil, args.Error(1)
}

func (m *MockConnectionRepository) SetDefaultAccount(ctx context.Context, id uuid.UUID) error {
	return m.Called(ctx, id).Error(0)
}

func (m *MockConnectionRepository) SetAccountLabel(ctx context.Context, id uuid.UUID, label string) error {
	return m.Called(ctx, id, label).Error(0)
}

func (m *MockConnectionRepository) AccountConnectionIDs(ctx context.Context, id uuid.UUID) ([]uuid.UUID, error) {
	args := m.Called(ctx, id)
	if a, ok := args.Get(0).([]uuid.UUID); ok {
		return a, args.Error(1)
	}
	return nil, args.Error(1)
}

func (m *MockConnectionRepository) MarkAccountRevoked(ctx context.Context, id uuid.UUID) error {
	return m.Called(ctx, id).Error(0)
}
