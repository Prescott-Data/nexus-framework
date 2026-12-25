package service_test

import (
	"context"
	"encoding/json"
	"net/http"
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

func serviceErrorOf(t *testing.T, err error) *service.ServiceError {
	t.Helper()
	svcErr, ok := err.(*service.ServiceError)
	if !ok {
		t.Fatalf("error %v (%T) is not a *service.ServiceError", err, err)
	}
	return svcErr
}

func ownedOAuthProfile(id uuid.UUID, owner string) *provider.Profile {
	return &provider.Profile{
		ID:             id,
		Name:           "drive",
		AuthType:       "oauth2",
		AuthURL:        ptr("https://provider.example/auth"),
		ClientID:       ptr("org-client"),
		OwnerWorkspace: ptr(owner),
	}
}

// An org's own client registration signs in only that org's connections.
func TestCreateConsentSpec_OwnedProfileRefusedForAnotherWorkspace(t *testing.T) {
	for _, workspace := range []string{"ws-b", "ws-a-2", "ws-", "WS-A"} {
		_, _, providerStore, svc := setupTestService(t)
		providerID := uuid.New()
		providerStore.On("GetProfile", providerID).Return(ownedOAuthProfile(providerID, "ws-a"), nil)

		_, err := svc.CreateConsentSpec(context.Background(), service.CreateConsentRequest{
			WorkspaceID: workspace,
			ProviderID:  providerID.String(),
			ReturnURL:   "http://app.example.com/callback",
		})
		svcErr := serviceErrorOf(t, err)
		assert.Equal(t, http.StatusForbidden, svcErr.HTTPStatus, workspace)
		assert.Equal(t, "profile_not_owned", svcErr.Code, workspace)
	}
}

func TestCreateConsentSpec_OwnedProfileAllowedForItsWorkspace(t *testing.T) {
	connRepo, _, providerStore, svc := setupTestService(t)
	providerID := uuid.New()
	providerStore.On("GetProfile", providerID).Return(ownedOAuthProfile(providerID, "ws-a"), nil)
	connRepo.On("Create", mock.Anything, mock.Anything).Return(nil)

	resp, err := svc.CreateConsentSpec(context.Background(), service.CreateConsentRequest{
		WorkspaceID: "ws-a",
		ProviderID:  providerID.String(),
		ReturnURL:   "http://app.example.com/callback",
	})
	assert.NoError(t, err)
	assert.Contains(t, resp.AuthURL, "client_id=org-client")
}

// The owner is checked again on every token: a connection whose workspace is
// not exactly the profile's owner gets nothing, even if one was stored.
func TestGetToken_RefusesConnectionOfAnotherWorkspaceOnOwnedProfile(t *testing.T) {
	connRepo, tokenRepo, _, svc := setupTestService(t)
	connID := uuid.New()
	connRepo.On("GetWithProvider", mock.Anything, connID).Return(&domain.ConnectionWithProvider{
		Connection:             domain.Connection{ID: connID, WorkspaceID: "ws-a-2", Status: "active"},
		AuthType:               "oauth2",
		ProviderOwnerWorkspace: ptr("ws-a"),
	}, nil)
	expires := time.Now().Add(time.Hour)
	blob, _ := json.Marshal(map[string]interface{}{"access_token": "tok"})
	enc, _ := tokenvault.Encrypt([]byte("12345678901234567890123456789012"), blob)
	tokenRepo.On("Get", mock.Anything, connID).Return(&domain.Token{ConnectionID: connID, EncryptedData: enc, ExpiresAt: &expires}, nil).Maybe()

	resp, _, err := svc.GetToken(context.Background(), connID)
	assert.Nil(t, resp)
	svcErr := serviceErrorOf(t, err)
	assert.Equal(t, http.StatusForbidden, svcErr.HTTPStatus)
	assert.Equal(t, "profile_not_owned", svcErr.Code)
}

func TestGetToken_AllowsConnectionOfTheOwner(t *testing.T) {
	connRepo, tokenRepo, _, svc := setupTestService(t)
	connID := uuid.New()
	connRepo.On("GetWithProvider", mock.Anything, connID).Return(&domain.ConnectionWithProvider{
		Connection:             domain.Connection{ID: connID, WorkspaceID: "ws-a", Status: "active"},
		AuthType:               "oauth2",
		ProviderOwnerWorkspace: ptr("ws-a"),
	}, nil)
	expires := time.Now().Add(time.Hour)
	blob, _ := json.Marshal(map[string]interface{}{"access_token": "tok"})
	enc, _ := tokenvault.Encrypt([]byte("12345678901234567890123456789012"), blob)
	tokenRepo.On("Get", mock.Anything, connID).Return(&domain.Token{ConnectionID: connID, EncryptedData: enc, ExpiresAt: &expires}, nil)

	resp, _, err := svc.GetToken(context.Background(), connID)
	assert.NoError(t, err)
	assert.Equal(t, "tok", resp["access_token"])
}

// A refresh mints a credential too: it is refused the same way.
func TestRefresh_RefusesConnectionOfAnotherWorkspaceOnOwnedProfile(t *testing.T) {
	connRepo, _, _, svc := setupTestService(t)
	connID := uuid.New()
	connRepo.On("GetWithProvider", mock.Anything, connID).Return(&domain.ConnectionWithProvider{
		Connection:             domain.Connection{ID: connID, WorkspaceID: "ws-b", Status: "active"},
		AuthType:               "oauth2",
		ProviderOwnerWorkspace: ptr("ws-a"),
	}, nil)

	_, err := svc.Refresh(context.Background(), connID)
	svcErr := serviceErrorOf(t, err)
	assert.Equal(t, http.StatusForbidden, svcErr.HTTPStatus)
	assert.Equal(t, "profile_not_owned", svcErr.Code)
}
