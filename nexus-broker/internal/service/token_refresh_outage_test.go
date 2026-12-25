package service_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"

	"github.com/Prescott-Data/nexus-framework/nexus-broker/internal/domain"
	"github.com/Prescott-Data/nexus-framework/nexus-broker/internal/service"
	"github.com/Prescott-Data/nexus-framework/nexus-broker/pkg/provider"
	tokenvault "github.com/Prescott-Data/nexus-framework/nexus-broker/pkg/vault/tokens"
)

// An expired OAuth token is refreshed when it is fetched. Only the provider's
// refusal of the refresh (RFC 6749 §5.2: 400 invalid_grant, 401
// invalid_client) means the person must consent again. A token endpoint that
// cannot be reached, answers 5xx or asks the caller to slow down (429) says
// nothing about the grant: the connection stays as it is and the fetch is
// refused as unavailable, to be tried again. Locally 2026-12-23 the sandbox's
// token endpoint was down; every refresh failure was answered 409
// token_expired, the API dropped three working connections as gone and asked
// the person to connect them again.

type refreshCase struct {
	name         string
	tokenServer  func() *httptest.Server
	wantStatus   int
	wantCode     string
	wantAttended bool
}

func expiredOAuthConnection(t *testing.T, tokenURL string, client *http.Client) (*MockConnectionRepository, service.ConnectionService, uuid.UUID) {
	t.Helper()
	connRepo, tokenRepo, providerStore, svc, _ := setupTestServiceWithHTTPClient(t, client)
	connID, providerID := uuid.New(), uuid.New()
	connRepo.On("GetWithProvider", mock.Anything, connID).Return(&domain.ConnectionWithProvider{
		Connection: domain.Connection{ID: connID, ProviderID: providerID, Status: "active"},
		AuthType:   "oauth2",
	}, nil)
	providerStore.On("GetProfile", providerID).Return(&provider.Profile{
		ID:           providerID,
		TokenURL:     ptr(tokenURL),
		ClientID:     ptr("client-id"),
		ClientSecret: ptr("client-secret"),
	}, nil)
	expired := time.Now().Add(-time.Minute)
	blob, _ := json.Marshal(map[string]interface{}{"access_token": "old-at", "refresh_token": "old-rt"})
	sealed, _ := tokenvault.Encrypt([]byte("12345678901234567890123456789012"), blob)
	tokenRepo.On("Get", mock.Anything, connID).Return(&domain.Token{
		ConnectionID: connID, EncryptedData: sealed, ExpiresAt: &expired,
	}, nil)
	connRepo.On("UpdateStatus", mock.Anything, connID, "attention").Return(nil).Maybe()
	return connRepo, svc, connID
}

func answering(status int, body string) func() *httptest.Server {
	return func() *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
		}))
	}
}

func unreachable() *httptest.Server {
	srv := httptest.NewServer(http.NotFoundHandler())
	srv.Close() // its address now refuses connections
	return srv
}

func TestAFailedRefreshAsksForConsentOnlyWhenTheProviderRefusedIt(t *testing.T) {
	cases := []refreshCase{
		{"token endpoint unreachable", unreachable, http.StatusServiceUnavailable, "token_refresh_unavailable", false},
		{"token endpoint 503", answering(503, `{"error":"temporarily_unavailable"}`), http.StatusServiceUnavailable, "token_refresh_unavailable", false},
		{"token endpoint 500", answering(500, `oops`), http.StatusServiceUnavailable, "token_refresh_unavailable", false},
		{"token endpoint 429", answering(429, `{"error":"rate_limited"}`), http.StatusServiceUnavailable, "token_refresh_unavailable", false},
		{"grant refused (400 invalid_grant)", answering(400, `{"error":"invalid_grant"}`), http.StatusConflict, "token_expired", true},
		{"client refused (401 invalid_client)", answering(401, `{"error":"invalid_client"}`), http.StatusConflict, "token_expired", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := tc.tokenServer()
			defer srv.Close()
			connRepo, svc, connID := expiredOAuthConnection(t, srv.URL, srv.Client())

			resp, _, err := svc.GetToken(context.Background(), connID)

			assert.Nil(t, resp)
			var svcErr *service.ServiceError
			if assert.True(t, errors.As(err, &svcErr), "error %v is not a service error", err) {
				assert.Equal(t, tc.wantStatus, svcErr.HTTPStatus, "status")
				assert.Equal(t, tc.wantCode, svcErr.Code, "code")
			}
			if tc.wantAttended {
				connRepo.AssertCalled(t, "UpdateStatus", mock.Anything, connID, "attention")
			} else {
				connRepo.AssertNotCalled(t, "UpdateStatus", mock.Anything, connID, "attention")
			}
		})
	}
}
