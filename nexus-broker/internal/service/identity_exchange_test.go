package service_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Prescott-Data/nexus-framework/nexus-broker/internal/domain"
	"github.com/Prescott-Data/nexus-framework/nexus-broker/pkg/auth"
	"github.com/Prescott-Data/nexus-framework/nexus-broker/pkg/provider"
	"github.com/Prescott-Data/nexus-framework/nexus-broker/pkg/vault/tokens"
	"github.com/google/uuid"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// identityProvider is a token endpoint and a user-info endpoint that knows two
// access tokens: one per account.
func identityProvider(t *testing.T, userinfoStatus *int) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/token":
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"access_token": "at-new", "expires_in": 3600})
		case "/user":
			if userinfoStatus != nil && *userinfoStatus != http.StatusOK {
				w.WriteHeader(*userinfoStatus)
				return
			}
			switch r.Header.Get("Authorization") {
			case "Bearer at-new":
				_, _ = w.Write([]byte(`{"id": 583231, "login": "new-account"}`))
			case "Bearer at-earlier":
				_, _ = w.Write([]byte(`{"id": 1000001, "login": "earlier-account"}`))
			default:
				w.WriteHeader(http.StatusUnauthorized)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// exchangeWithIdentity runs one consent's callback against a provider that
// declares a user-info identity, with the repository expectations set by expect.
func exchangeWithIdentity(t *testing.T, userinfoStatus *int, expect func(connRepo *MockConnectionRepository, tokenRepo *MockTokenRepository, connID, providerID uuid.UUID)) {
	t.Helper()
	srv := identityProvider(t, userinfoStatus)
	connRepo, tokenRepo, providerStore, svc, stateKey := setupTestServiceWithHTTPClient(t, srv.Client())

	connID, providerID := uuid.New(), uuid.New()
	state, err := auth.SignState(stateKey, auth.StateData{WorkspaceID: "ws-id", ProviderID: providerID.String(), Nonce: connID.String(), IAT: time.Now()})
	require.NoError(t, err)

	connRepo.On("GetPending", mock.Anything, connID).Return(&domain.Connection{
		ID: connID, ProviderID: providerID, CodeVerifier: sql.NullString{String: "v", Valid: true},
		Scopes: []string{"read:user"}, ReturnURL: "http://app.example.com/done",
	}, nil)
	params := json.RawMessage(`{"identity": {"source": "userinfo", "external_id": "id", "label": "login"}}`)
	providerStore.On("GetProfile", providerID).Return(&provider.Profile{
		ID: providerID, Name: "gh", AuthType: "oauth2",
		TokenURL: ptr(srv.URL + "/token"), ClientID: ptr("c"), ClientSecret: ptr("s"),
		APIBaseURL: srv.URL, UserInfoEndpoint: "/user", Params: &params,
	}, nil)
	tokenRepo.On("Upsert", mock.Anything, mock.MatchedBy(func(tok *domain.Token) bool { return tok.ConnectionID == connID })).Return(nil)
	expect(connRepo, tokenRepo, connID, providerID)

	_, _, err = svc.ExchangeCodeForTokens(context.Background(), state, "code", "", "", nil)
	require.NoError(t, err)
	connRepo.AssertExpectations(t)
}

func TestExchangeLandsOnTheAccountTheProviderNames(t *testing.T) {
	exchangeWithIdentity(t, nil, func(connRepo *MockConnectionRepository, _ *MockTokenRepository, connID, providerID uuid.UUID) {
		connRepo.On("UnidentifiedAccount", mock.Anything, "ws-id", providerID).Return(nil, sql.ErrNoRows)
		connRepo.On("Activate", mock.Anything, connID, "ws-id", providerID,
			&domain.AccountIdentity{ExternalID: "583231", Label: "new-account"}, (*domain.IdentifiedAccount)(nil)).
			Return(uuid.New(), nil)
	})
}

func TestExchangeIdentifiesTheAccountFromBeforeIdentities(t *testing.T) {
	exchangeWithIdentity(t, nil, func(connRepo *MockConnectionRepository, tokenRepo *MockTokenRepository, connID, providerID uuid.UUID) {
		earlierAccount, earlierConn := uuid.New(), uuid.New()
		connRepo.On("UnidentifiedAccount", mock.Anything, "ws-id", providerID).
			Return(&domain.UnidentifiedAccount{AccountID: earlierAccount, ConnectionID: earlierConn}, nil)
		connRepo.On("GetWithProvider", mock.Anything, earlierConn).Return(&domain.ConnectionWithProvider{
			Connection: domain.Connection{ID: earlierConn, Status: "active", Scopes: []string{"read:user"}},
			AuthType:   "oauth2",
		}, nil)
		stored, err := json.Marshal(map[string]interface{}{"access_token": "at-earlier"})
		require.NoError(t, err)
		encrypted, err := tokens.Encrypt([]byte("12345678901234567890123456789012"), stored)
		require.NoError(t, err)
		tokenRepo.On("Get", mock.Anything, earlierConn).Return(&domain.Token{ConnectionID: earlierConn, EncryptedData: encrypted}, nil)

		connRepo.On("Activate", mock.Anything, connID, "ws-id", providerID,
			&domain.AccountIdentity{ExternalID: "583231", Label: "new-account"},
			&domain.IdentifiedAccount{AccountID: earlierAccount, ExternalID: "1000001"}).
			Return(uuid.New(), nil)
	})
}

func TestExchangeWithoutAnIdentityLandsAsBefore(t *testing.T) {
	failing := http.StatusInternalServerError
	exchangeWithIdentity(t, &failing, func(connRepo *MockConnectionRepository, _ *MockTokenRepository, connID, providerID uuid.UUID) {
		connRepo.On("Activate", mock.Anything, connID, "ws-id", providerID,
			(*domain.AccountIdentity)(nil), (*domain.IdentifiedAccount)(nil)).
			Return(uuid.New(), nil)
	})
}
