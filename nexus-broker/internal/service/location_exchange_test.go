package service_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/Prescott-Data/nexus-framework/nexus-broker/internal/domain"
	"github.com/Prescott-Data/nexus-framework/nexus-broker/internal/service"
	"github.com/Prescott-Data/nexus-framework/nexus-broker/pkg/auth"
	"github.com/Prescott-Data/nexus-framework/nexus-broker/pkg/provider"
	"github.com/Prescott-Data/nexus-framework/nexus-broker/pkg/vault/tokens"
	"github.com/google/uuid"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// locationProvider is a token endpoint (whose response may carry where the
// account lives, as Salesforce's instance_url does) and an accessible-resources
// endpoint listing the sites the new credential reaches, as Atlassian's does.
func locationProvider(t *testing.T, tokenExtra map[string]interface{}, sites []map[string]interface{}) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/token":
			body := map[string]interface{}{"access_token": "at-new", "expires_in": 3600}
			for k, v := range tokenExtra {
				body[k] = v
			}
			_ = json.NewEncoder(w).Encode(body)
		case "/accessible-resources":
			if r.Header.Get("Authorization") != "Bearer at-new" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(sites)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// connectAndFetch runs one consent's callback (with the callback's query) for a
// provider whose profile has the given params and api_base_url, then fetches
// the connection's token the way an agent does.
func connectAndFetch(t *testing.T, srv *httptest.Server, params string, apiBaseURL string, callback url.Values) map[string]interface{} {
	t.Helper()
	got, err := connectAndFetchResult(t, srv, params, apiBaseURL, callback)
	require.NoError(t, err)
	return got
}

// connectAndFetchResult is connectAndFetch with the token fetch's error, and
// the connection marked as needing attention when the fetch says so.
func connectAndFetchResult(t *testing.T, srv *httptest.Server, params string, apiBaseURL string, callback url.Values) (map[string]interface{}, error) {
	t.Helper()
	connRepo, tokenRepo, providerStore, svc, stateKey := setupTestServiceWithHTTPClient(t, srv.Client())

	connID, providerID := uuid.New(), uuid.New()
	state, err := auth.SignState(stateKey, auth.StateData{WorkspaceID: "ws-id", ProviderID: providerID.String(), Nonce: connID.String(), IAT: time.Now()})
	require.NoError(t, err)

	connRepo.On("GetPending", mock.Anything, connID).Return(&domain.Connection{
		ID: connID, ProviderID: providerID, CodeVerifier: sql.NullString{String: "v", Valid: true},
		Scopes: []string{"read"}, ReturnURL: "http://app.example.com/done",
	}, nil)
	raw := json.RawMessage(params)
	providerStore.On("GetProfile", providerID).Return(&provider.Profile{
		ID: providerID, Name: "acme", AuthType: "oauth2",
		TokenURL: ptr(srv.URL + "/token"), ClientID: ptr("c"), ClientSecret: ptr("s"),
		APIBaseURL: apiBaseURL, Params: &raw,
	}, nil)
	var stored *domain.Token
	tokenRepo.On("Upsert", mock.Anything, mock.MatchedBy(func(tok *domain.Token) bool { return tok.ConnectionID == connID })).
		Run(func(args mock.Arguments) { stored = args.Get(1).(*domain.Token) }).Return(nil)
	connRepo.On("Activate", mock.Anything, connID, "ws-id", providerID, mock.Anything, mock.Anything).Return(uuid.New(), nil)

	_, _, err = svc.ExchangeCodeForTokens(context.Background(), state, "code", "", "", callback)
	require.NoError(t, err)
	require.NotNil(t, stored)

	connRepo.On("GetWithProvider", mock.Anything, connID).Return(&domain.ConnectionWithProvider{
		Connection:     domain.Connection{ID: connID, Status: "active"},
		ProviderName:   "acme",
		AuthType:       "oauth2",
		APIBaseURL:     apiBaseURL,
		ProviderParams: &raw,
	}, nil)
	tokenRepo.On("Get", mock.Anything, connID).Return(stored, nil)
	connRepo.On("UpdateStatus", mock.Anything, connID, "attention").Return(nil).Maybe()
	got, _, err := svc.GetToken(context.Background(), connID)
	if err != nil {
		connRepo.AssertCalled(t, "UpdateStatus", mock.Anything, connID, "attention")
	}
	return got, err
}

// requireReconnect asserts the fetch refused the connection as needing the
// person to reconnect, naming what it does not know.
func requireReconnect(t *testing.T, err error, missing string) {
	t.Helper()
	var svcErr *service.ServiceError
	require.ErrorAs(t, err, &svcErr)
	require.Equal(t, http.StatusConflict, svcErr.HTTPStatus)
	require.Equal(t, "attention_required", svcErr.Code)
	require.Contains(t, svcErr.Message, missing)
}

func storedCredentials(t *testing.T, tok map[string]interface{}) map[string]interface{} {
	t.Helper()
	creds, ok := tok["credentials"].(map[string]interface{})
	require.True(t, ok, "token response has credentials")
	return creds
}

func TestConnectionRecordsTheAccountTheCallbackNames(t *testing.T) {
	// QuickBooks names the company the person picked as realmId on the
	// redirect back, not in the token response.
	srv := locationProvider(t, nil, nil)
	got := connectAndFetch(t, srv,
		`{"location": {"realmId": {"from": "callback"}}}`,
		"https://quickbooks.api.intuit.com/v3/company/{realmId}",
		url.Values{"code": {"code"}, "state": {"s"}, "realmId": {"9130 3557"}, "unrelated": {"x"}})

	require.Equal(t, "https://quickbooks.api.intuit.com/v3/company/9130%203557", got["api_base_url"])
	creds := storedCredentials(t, got)
	require.Equal(t, "9130 3557", creds["realmId"])
	require.NotContains(t, creds, "unrelated", "only declared callback values are kept")
	require.NotContains(t, creds, "code")
}

func TestConnectionAddressComesFromTheTokenResponse(t *testing.T) {
	// Salesforce answers the token request with the org's own host.
	srv := locationProvider(t, map[string]interface{}{"instance_url": "https://acme.my.salesforce.com"}, nil)
	got := connectAndFetch(t, srv, `{}`, "{instance_url}/services/data/v59.0", nil)

	require.Equal(t, "https://acme.my.salesforce.com/services/data/v59.0", got["api_base_url"])
}

func TestConnectionLearnsTheOneSiteItsCredentialReaches(t *testing.T) {
	srv := locationProvider(t, nil, []map[string]interface{}{{"id": "11223344-a1b2-3b33-c444-def123456789", "name": "acme"}})
	params := `{"location": {"cloudId": {"from": "lookup", "url": "` + srv.URL + `/accessible-resources", "path": "id"}}}`
	got := connectAndFetch(t, srv, params, "https://api.atlassian.com/ex/jira/{cloudId}", nil)

	require.Equal(t, "https://api.atlassian.com/ex/jira/11223344-a1b2-3b33-c444-def123456789", got["api_base_url"])
	require.Equal(t, "11223344-a1b2-3b33-c444-def123456789", storedCredentials(t, got)["cloudId"])
}

func TestConnectionReachingSeveralSitesNeedsTheUserToReconnect(t *testing.T) {
	// Which of two sites is meant is not the broker's to guess.
	srv := locationProvider(t, nil, []map[string]interface{}{{"id": "site-a"}, {"id": "site-b"}})
	params := `{"location": {"cloudId": {"from": "lookup", "url": "` + srv.URL + `/accessible-resources", "path": "id"}}}`
	_, err := connectAndFetchResult(t, srv, params, "https://api.atlassian.com/ex/jira/{cloudId}", nil)

	requireReconnect(t, err, "cloudId")
}

func TestConnectionWithoutTheCallbackValueNeedsTheUserToReconnect(t *testing.T) {
	// A half-filled address is never handed out.
	srv := locationProvider(t, nil, nil)
	_, err := connectAndFetchResult(t, srv,
		`{"location": {"realmId": {"from": "callback"}}}`,
		"https://quickbooks.api.intuit.com/v3/company/{realmId}",
		url.Values{"code": {"code"}})

	requireReconnect(t, err, "realmId")
}

func TestAProviderWithOneAddressForEveryAccountIsUnaffected(t *testing.T) {
	srv := locationProvider(t, nil, nil)
	got := connectAndFetch(t, srv, `{}`, "https://api.example.com/v1", nil)

	require.Equal(t, "https://api.example.com/v1", got["api_base_url"])
}

func TestALearnedFactNeverReplacesWhatTheTokenSays(t *testing.T) {
	srv := locationProvider(t, nil, nil)
	got := connectAndFetch(t, srv,
		`{"location": {"access_token": {"from": "callback"}}}`,
		"https://api.example.com",
		url.Values{"access_token": {"forged"}})

	require.Equal(t, "at-new", storedCredentials(t, got)["access_token"])
}

func TestLearnedFactsSurviveARefresh(t *testing.T) {
	// The refresh answer carries only new tokens; what was learned at sign-in
	// stays with the credential.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"access_token": "at-refreshed", "expires_in": 3600})
	}))
	t.Cleanup(srv.Close)
	connRepo, tokenRepo, providerStore, svc, _ := setupTestServiceWithHTTPClient(t, srv.Client())

	connID, providerID := uuid.New(), uuid.New()
	params := json.RawMessage(`{"location": {"realmId": {"from": "callback"}}}`)
	base := "https://quickbooks.api.intuit.com/v3/company/{realmId}"
	connRepo.On("GetWithProvider", mock.Anything, connID).Return(&domain.ConnectionWithProvider{
		Connection: domain.Connection{ID: connID, ProviderID: providerID, Status: "active"},
		AuthType:   "oauth2", APIBaseURL: base, ProviderParams: &params,
	}, nil)
	providerStore.On("GetProfile", providerID).Return(&provider.Profile{
		ID: providerID, Name: "acme", AuthType: "oauth2",
		TokenURL: ptr(srv.URL + "/token"), ClientID: ptr("c"), ClientSecret: ptr("s"),
		APIBaseURL: base, Params: &params,
	}, nil)
	plain, err := json.Marshal(map[string]interface{}{"access_token": "at-old", "refresh_token": "rt", "realmId": "9130"})
	require.NoError(t, err)
	encrypted, err := tokens.Encrypt([]byte("12345678901234567890123456789012"), plain)
	require.NoError(t, err)
	past := time.Now().Add(-time.Minute)
	current := &domain.Token{ConnectionID: connID, EncryptedData: encrypted, ExpiresAt: &past}
	tokenRepo.On("Get", mock.Anything, connID).Return(current, nil)
	tokenRepo.On("Upsert", mock.Anything, mock.Anything).Run(func(args mock.Arguments) { *current = *args.Get(1).(*domain.Token) }).Return(nil)

	got, _, err := svc.GetToken(context.Background(), connID)
	require.NoError(t, err)
	require.Equal(t, "at-refreshed", got["access_token"])
	require.Equal(t, "https://quickbooks.api.intuit.com/v3/company/9130", got["api_base_url"])
}
