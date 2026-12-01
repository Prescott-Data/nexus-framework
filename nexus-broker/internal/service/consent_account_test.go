package service_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/url"
	"testing"
	"time"

	"github.com/Prescott-Data/nexus-framework/nexus-broker/internal/domain"
	"github.com/Prescott-Data/nexus-framework/nexus-broker/internal/service"
	"github.com/Prescott-Data/nexus-framework/nexus-broker/pkg/provider"
	"github.com/google/uuid"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// consentURL creates a consent for an OAuth2 provider with the given params and
// returns the authorization URL's query.
func consentURL(t *testing.T, params string, req service.CreateConsentRequest, setup func(*MockConnectionRepository, uuid.UUID)) (url.Values, error) {
	t.Helper()
	connRepo, _, providerStore, svc := setupTestService(t)
	providerID := uuid.New()
	req.ProviderID = providerID.String()
	if req.WorkspaceID == "" {
		req.WorkspaceID = "ws-ada"
	}
	req.ReturnURL = "http://app.example.com/callback"
	raw := json.RawMessage(params)
	providerStore.On("GetProfile", providerID).Return(&provider.Profile{
		ID: providerID, Name: "google", AuthType: "oauth2",
		AuthURL: ptr("https://accounts.example.test/o/oauth2/auth"), ClientID: ptr("cid"), Params: &raw,
	}, nil)
	connRepo.On("Create", mock.Anything, mock.Anything).Return(nil).Maybe()
	if setup != nil {
		setup(connRepo, providerID)
	}
	resp, err := svc.CreateConsentSpec(context.Background(), req)
	if err != nil {
		return nil, err
	}
	u, perr := url.Parse(resp.AuthURL)
	require.NoError(t, perr)
	return u.Query(), nil
}

// Before 0.9.3 a single non-string param (a flag, or the identity object) made
// every provider param disappear from the authorization URL, access_type
// included, so the provider issued no refresh token.
func TestConsentKeepsStringParamsBesideOtherKinds(t *testing.T) {
	q, err := consentURL(t, `{"access_type":"offline","include_granted_scopes":"true",
		"skip_scope_on_auth":false,"identity":{"source":"id_token"},"max_age":300}`, service.CreateConsentRequest{}, nil)
	require.NoError(t, err)
	require.Equal(t, "offline", q.Get("access_type"))
	require.Equal(t, "true", q.Get("include_granted_scopes"))
	for _, internal := range []string{"identity", "skip_scope_on_auth", "max_age"} {
		require.Empty(t, q.Get(internal), internal+" is the broker's, never the provider's")
	}
}

func TestConsentPrompt(t *testing.T) {
	q, err := consentURL(t, `{}`, service.CreateConsentRequest{Prompt: "select_account"}, nil)
	require.NoError(t, err)
	require.Equal(t, "select_account", q.Get("prompt"))

	q, err = consentURL(t, `{"prompt":"consent"}`, service.CreateConsentRequest{Prompt: "select_account select_account"}, nil)
	require.NoError(t, err)
	require.Equal(t, "consent select_account", q.Get("prompt"), "the profile's prompt and the consent's are combined")

	q, err = consentURL(t, `{"prompt":"consent"}`, service.CreateConsentRequest{}, nil)
	require.NoError(t, err)
	require.Equal(t, "consent", q.Get("prompt"), "without one in the request the profile's stands")

	for _, bad := range []string{"select-account", "none consent"} {
		_, err = consentURL(t, `{}`, service.CreateConsentRequest{Prompt: bad}, nil)
		var svcErr *service.ServiceError
		require.ErrorAs(t, err, &svcErr, bad)
		require.Equal(t, "invalid_prompt", svcErr.Code, bad)
	}
}

func TestConsentForAnAccountSuggestsIt(t *testing.T) {
	accountID := uuid.New()
	label, external := "ada@home.example", "1077"
	account := func(providerID uuid.UUID, workspace string, revoked bool, withLabel bool) *domain.Account {
		a := &domain.Account{ID: accountID, WorkspaceID: workspace, ProviderID: providerID, ExternalID: &external}
		if withLabel {
			a.Label = &label
		}
		if revoked {
			now := time.Now()
			a.RevokedAt = &now
		}
		return a
	}

	q, err := consentURL(t, `{}`, service.CreateConsentRequest{AccountID: accountID.String(), Prompt: "select_account"},
		func(r *MockConnectionRepository, p uuid.UUID) {
			r.On("GetAccount", mock.Anything, accountID).Return(account(p, "ws-ada", false, true), nil)
		})
	require.NoError(t, err)
	require.Equal(t, label, q.Get("login_hint"))
	require.Equal(t, "select_account", q.Get("prompt"))

	q, err = consentURL(t, `{}`, service.CreateConsentRequest{AccountID: accountID.String()},
		func(r *MockConnectionRepository, p uuid.UUID) {
			r.On("GetAccount", mock.Anything, accountID).Return(account(p, "ws-ada", false, false), nil)
		})
	require.NoError(t, err)
	require.Equal(t, external, q.Get("login_hint"), "without a label, the external id")

	for name, setup := range map[string]func(*MockConnectionRepository, uuid.UUID){
		"another workspace's": func(r *MockConnectionRepository, p uuid.UUID) {
			r.On("GetAccount", mock.Anything, accountID).Return(account(p, "ws-bob", false, true), nil)
		},
		"another provider's": func(r *MockConnectionRepository, _ uuid.UUID) {
			r.On("GetAccount", mock.Anything, accountID).Return(account(uuid.New(), "ws-ada", false, true), nil)
		},
		"a disconnected": func(r *MockConnectionRepository, p uuid.UUID) {
			r.On("GetAccount", mock.Anything, accountID).Return(account(p, "ws-ada", true, true), nil)
		},
		"an unknown": func(r *MockConnectionRepository, _ uuid.UUID) {
			r.On("GetAccount", mock.Anything, accountID).Return(nil, sql.ErrNoRows)
		},
	} {
		_, err := consentURL(t, `{}`, service.CreateConsentRequest{AccountID: accountID.String()}, setup)
		var svcErr *service.ServiceError
		require.ErrorAs(t, err, &svcErr, name)
		require.Equal(t, "account_not_found", svcErr.Code, name+" account")
	}

	_, err = consentURL(t, `{}`, service.CreateConsentRequest{AccountID: "not-a-uuid"}, nil)
	var svcErr *service.ServiceError
	require.ErrorAs(t, err, &svcErr)
	require.Equal(t, "invalid_account_id", svcErr.Code)
}
