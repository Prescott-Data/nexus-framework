//go:build integration

// Machine grants against a real PostgreSQL: a connection created without a
// browser is stored and activated in one transaction with its proof token,
// and the token endpoint's every answer is read the way the contract says.
//
// Run with:
//
//	NEXUS_TEST_DATABASE_URL="postgres://..." go test -tags=integration ./internal/service/ -run Machine -v
package service

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/Prescott-Data/nexus-framework/nexus-broker/pkg/provider"
	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
)

// tokenEndpoint stands in for a provider's token endpoint. answer decides the
// reply to each request; every request's form and basic-auth user are kept.
type tokenEndpoint struct {
	mu       sync.Mutex
	requests []tokenRequest
	answer   func(n int, form url.Values) (int, string)
	srv      *httptest.Server
}

type tokenRequest struct {
	form      url.Values
	basicUser string
	basicPass string
	hasBasic  bool
}

func newTokenEndpoint(t *testing.T, answer func(n int, form url.Values) (int, string)) *tokenEndpoint {
	t.Helper()
	e := &tokenEndpoint{answer: answer}
	e.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Errorf("token endpoint: parse form: %v", err)
		}
		user, pass, ok := r.BasicAuth()
		e.mu.Lock()
		e.requests = append(e.requests, tokenRequest{form: r.PostForm, basicUser: user, basicPass: pass, hasBasic: ok})
		n := len(e.requests)
		e.mu.Unlock()
		status, body := e.answer(n, r.PostForm)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(e.srv.Close)
	return e
}

func (e *tokenEndpoint) count() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.requests)
}

func (e *tokenEndpoint) last() tokenRequest {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.requests[len(e.requests)-1]
}

// tokenAnswer issues a distinct access token per request.
func tokenAnswer(n int, _ url.Values) (int, string) {
	return http.StatusOK, fmt.Sprintf(`{"access_token":"at-%d","token_type":"Bearer","expires_in":3600}`, n)
}

// registerMachineProfile registers a profile through the store, as POST
// /providers does, and removes it and its connections when the test ends.
func registerMachineProfile(t *testing.T, db *sqlx.DB, fields map[string]interface{}) uuid.UUID {
	t.Helper()
	if _, ok := fields["name"]; !ok {
		fields["name"] = "machine-" + uuid.NewString()[:8]
	}
	body, _ := json.Marshal(fields)
	p, err := provider.NewStore(db).RegisterProfile(string(body))
	if err != nil {
		t.Fatalf("register profile: %v", err)
	}
	t.Cleanup(func() {
		db.Exec(`DELETE FROM tokens WHERE connection_id IN (SELECT id FROM connections WHERE provider_id = $1)`, p.ID)
		db.Exec(`UPDATE connections SET account_id = NULL WHERE provider_id = $1`, p.ID)
		db.Exec(`DELETE FROM provider_accounts WHERE provider_id = $1`, p.ID)
		db.Exec(`DELETE FROM connections WHERE provider_id = $1`, p.ID)
		db.Exec(`DELETE FROM provider_profiles WHERE id = $1`, p.ID)
	})
	return p.ID
}

func errorCodeOf(err error) string {
	if svcErr, ok := err.(*ServiceError); ok {
		return svcErr.Code
	}
	return ""
}

func connectionCount(t *testing.T, db *sqlx.DB, providerID uuid.UUID) int {
	t.Helper()
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM connections WHERE provider_id = $1`, providerID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestIntegrationMachineClientCredentialsConnectsAndCachesItsToken(t *testing.T) {
	db := requireDB(t)
	endpoint := newTokenEndpoint(t, tokenAnswer)
	providerID := registerMachineProfile(t, db, map[string]interface{}{
		"auth_type":     "client_credentials",
		"token_url":     endpoint.srv.URL + "/token",
		"client_id":     "machine-client",
		"client_secret": "machine-secret",
		"scopes":        []string{"read"},
		"params":        map[string]string{"audience": "https://api.example.test"},
	})
	svc := newIntegrationService(t, db, true)
	ctx := context.Background()
	workspace := "ws-" + uuid.NewString()[:8]

	conn, err := svc.CreateMachineConnection(ctx, CreateMachineConnectionRequest{
		WorkspaceID: workspace, ProviderID: providerID.String(), AccountLabel: "reporting",
	})
	if err != nil {
		t.Fatalf("CreateMachineConnection: %v", err)
	}
	if conn.Status != "active" || conn.AuthType != "client_credentials" || conn.AccountLabel != "reporting" ||
		len(conn.Scopes) != 1 || conn.Scopes[0] != "read" {
		t.Fatalf("connection = %+v", conn)
	}
	req := endpoint.last()
	if req.form.Get("grant_type") != "client_credentials" || req.form.Get("scope") != "read" ||
		req.form.Get("audience") != "https://api.example.test" {
		t.Errorf("token request form = %v", req.form)
	}
	if !req.hasBasic || req.basicUser != "machine-client" || req.basicPass != "machine-secret" || req.form.Get("client_secret") != "" {
		t.Errorf("client auth: basic=%v user=%q form=%v; want client_secret_basic", req.hasBasic, req.basicUser, req.form)
	}

	// The proof token is stored encrypted, and served from the store.
	var stored string
	if err := db.QueryRow(`SELECT encrypted_data FROM tokens WHERE connection_id = $1`, conn.ConnectionID).Scan(&stored); err != nil {
		t.Fatalf("token row: %v", err)
	}
	if strings.Contains(stored, "at-1") {
		t.Error("the token is stored in plaintext")
	}
	resp, _, err := svc.GetToken(ctx, conn.ConnectionID)
	if err != nil {
		t.Fatalf("GetToken: %v", err)
	}
	if resp["access_token"] != "at-1" || resp["expired"] != false || resp["expires_at"] == nil {
		t.Errorf("GetToken = %v", resp)
	}
	if strategy, _ := resp["strategy"].(map[string]interface{}); strategy["type"] != "oauth2" {
		t.Errorf("strategy = %v", resp["strategy"])
	}
	if endpoint.count() != 1 {
		t.Errorf("a cached token was minted again: %d token requests", endpoint.count())
	}

	// An expired token is minted again (client credentials have no refresh).
	if _, err := db.Exec(`UPDATE tokens SET expires_at = NOW() - INTERVAL '1 minute' WHERE connection_id = $1`, conn.ConnectionID); err != nil {
		t.Fatal(err)
	}
	resp, _, err = svc.GetToken(ctx, conn.ConnectionID)
	if err != nil || resp["access_token"] != "at-2" {
		t.Fatalf("GetToken after expiry = %v, %v; want a fresh token", resp, err)
	}

	// It is listed like any connection, and revocable.
	list, err := svc.ListConnections(ctx, workspace)
	if err != nil || len(list) != 1 || list[0].ID != conn.ConnectionID || list[0].AuthType != "client_credentials" {
		t.Fatalf("ListConnections = %+v, %v", list, err)
	}
	if _, err := svc.RevokeConnection(ctx, RevokeRequest{ConnectionID: conn.ConnectionID, WorkspaceID: workspace}); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	if _, _, err := svc.GetToken(ctx, conn.ConnectionID); statusCodeOf(err) != http.StatusGone {
		t.Errorf("GetToken after revoke = %v, want 410", err)
	}
}

func TestIntegrationMachineClientSecretPost(t *testing.T) {
	db := requireDB(t)
	endpoint := newTokenEndpoint(t, tokenAnswer)
	providerID := registerMachineProfile(t, db, map[string]interface{}{
		"auth_type":     "client_credentials",
		"token_url":     endpoint.srv.URL + "/token",
		"client_id":     "machine-client",
		"client_secret": "machine-secret",
		"params":        map[string]string{"token_endpoint_auth_method": "client_secret_post", "resource": "https://res.example.test"},
	})
	svc := newIntegrationService(t, db, true)

	if _, err := svc.CreateMachineConnection(context.Background(), CreateMachineConnectionRequest{
		WorkspaceID: "ws-" + uuid.NewString()[:8], ProviderID: providerID.String(),
	}); err != nil {
		t.Fatalf("CreateMachineConnection: %v", err)
	}
	req := endpoint.last()
	if req.hasBasic || req.form.Get("client_id") != "machine-client" || req.form.Get("client_secret") != "machine-secret" ||
		req.form.Get("resource") != "https://res.example.test" {
		t.Errorf("client_secret_post request: basic=%v form=%v", req.hasBasic, req.form)
	}
}

// A refused grant stores nothing and says which OAuth error the provider gave;
// an unreachable or failing endpoint stores nothing and is retryable.
func TestIntegrationMachineRefusedOrUnavailableStoresNothing(t *testing.T) {
	db := requireDB(t)
	cases := []struct {
		status        int
		body          string
		wantStatus    int
		wantCode      string
		providerError string
	}{
		{401, `{"error":"invalid_client","error_description":"bad secret"}`, 403, "grant_refused", "invalid_client"},
		{400, `{"error":"invalid_scope"}`, 403, "grant_refused", "invalid_scope"},
		{400, `{"error":"unauthorized_client"}`, 403, "grant_refused", "unauthorized_client"},
		{503, `upstream down`, 503, "token_unavailable", ""},
		{500, `{"error":"server_error"}`, 503, "token_unavailable", ""},
		{429, `{"error":"slow_down"}`, 503, "token_unavailable", ""},
		{200, `{"token_type":"Bearer"}`, 503, "token_unavailable", ""},
	}
	for _, tc := range cases {
		endpoint := newTokenEndpoint(t, func(int, url.Values) (int, string) { return tc.status, tc.body })
		providerID := registerMachineProfile(t, db, map[string]interface{}{
			"auth_type": "client_credentials", "token_url": endpoint.srv.URL + "/token",
			"client_id": "machine-client", "client_secret": "machine-secret",
		})
		svc := newIntegrationService(t, db, true)

		_, err := svc.CreateMachineConnection(context.Background(), CreateMachineConnectionRequest{
			WorkspaceID: "ws-" + uuid.NewString()[:8], ProviderID: providerID.String(),
		})
		if statusCodeOf(err) != tc.wantStatus || errorCodeOf(err) != tc.wantCode {
			t.Errorf("provider %d %s: got %v, want %d %s", tc.status, tc.body, err, tc.wantStatus, tc.wantCode)
			continue
		}
		if tc.providerError != "" {
			details, _ := err.(*ServiceError).Details.(map[string]string)
			if details["provider_error"] != tc.providerError {
				t.Errorf("provider %d: details = %v, want provider_error %s", tc.status, err.(*ServiceError).Details, tc.providerError)
			}
		}
		if strings.Contains(err.Error(), "bad secret") {
			t.Errorf("the provider's error description leaked: %v", err)
		}
		if n := connectionCount(t, db, providerID); n != 0 {
			t.Errorf("provider %d: %d connections stored, want none", tc.status, n)
		}
	}

	// No answer at all.
	providerID := registerMachineProfile(t, db, map[string]interface{}{
		"auth_type": "client_credentials", "token_url": "http://127.0.0.1:1/token",
		"client_id": "machine-client", "client_secret": "machine-secret",
	})
	_, err := newIntegrationService(t, db, true).CreateMachineConnection(context.Background(), CreateMachineConnectionRequest{
		WorkspaceID: "ws-" + uuid.NewString()[:8], ProviderID: providerID.String(),
	})
	if statusCodeOf(err) != 503 || errorCodeOf(err) != "token_unavailable" || connectionCount(t, db, providerID) != 0 {
		t.Errorf("unreachable endpoint: %v", err)
	}
}

func TestIntegrationMachineConnectionRefusals(t *testing.T) {
	db := requireDB(t)
	endpoint := newTokenEndpoint(t, tokenAnswer)
	svc := newIntegrationService(t, db, true)
	ctx := context.Background()

	interactive := registerMachineProfile(t, db, map[string]interface{}{
		"auth_type": "oauth2", "client_id": "c", "client_secret": "s",
		"auth_url": "https://example.test/auth", "token_url": "https://example.test/token",
	})
	if _, err := svc.CreateMachineConnection(ctx, CreateMachineConnectionRequest{WorkspaceID: "ws-x", ProviderID: interactive.String()}); statusCodeOf(err) != 400 || errorCodeOf(err) != "interactive_provider" {
		t.Errorf("oauth2 profile: %v, want 400 interactive_provider", err)
	}

	owned := registerMachineProfile(t, db, map[string]interface{}{
		"auth_type": "client_credentials", "token_url": endpoint.srv.URL + "/token",
		"client_id": "c", "client_secret": "s", "owner_workspace": "ws-owner",
	})
	for _, ws := range []string{"ws-other", "ws-owner-2", "ws-own"} {
		if _, err := svc.CreateMachineConnection(ctx, CreateMachineConnectionRequest{WorkspaceID: ws, ProviderID: owned.String()}); statusCodeOf(err) != 403 || errorCodeOf(err) != "profile_not_owned" {
			t.Errorf("owned profile for %s: %v, want 403 profile_not_owned", ws, err)
		}
	}
	if endpoint.count() != 0 {
		t.Errorf("a refused connection reached the provider")
	}
	if _, err := svc.CreateMachineConnection(ctx, CreateMachineConnectionRequest{WorkspaceID: "ws-owner", ProviderID: owned.String()}); err != nil {
		t.Errorf("owned profile for its owner: %v", err)
	}

	if _, err := svc.CreateMachineConnection(ctx, CreateMachineConnectionRequest{WorkspaceID: "ws-x"}); statusCodeOf(err) != 400 {
		t.Errorf("missing provider: %v, want 400", err)
	}
	if _, err := svc.CreateMachineConnection(ctx, CreateMachineConnectionRequest{WorkspaceID: "ws-x", ProviderID: uuid.NewString()}); statusCodeOf(err) != 404 {
		t.Errorf("unknown provider: %v, want 404", err)
	}
	cc := registerMachineProfile(t, db, map[string]interface{}{
		"auth_type": "client_credentials", "token_url": endpoint.srv.URL + "/token", "client_id": "c", "client_secret": "s",
	})
	if _, err := svc.CreateMachineConnection(ctx, CreateMachineConnectionRequest{
		WorkspaceID: "ws-x", ProviderID: cc.String(), Credentials: json.RawMessage(`{"issuer":"x"}`),
	}); statusCodeOf(err) != 400 || errorCodeOf(err) != "credentials_not_supported" {
		t.Errorf("credentials for client_credentials: %v, want 400 credentials_not_supported", err)
	}
}

// POST /connections/{id}/token: a client-credentials connection acts only as
// itself, and an interactive one is served exactly as GET would.
func TestIntegrationMachineMintRefusesSubjectsWhereNoneApply(t *testing.T) {
	db := requireDB(t)
	endpoint := newTokenEndpoint(t, tokenAnswer)
	providerID := registerMachineProfile(t, db, map[string]interface{}{
		"auth_type": "client_credentials", "token_url": endpoint.srv.URL + "/token", "client_id": "c", "client_secret": "s",
	})
	svc := newIntegrationService(t, db, true)
	ctx := context.Background()
	conn, err := svc.CreateMachineConnection(ctx, CreateMachineConnectionRequest{WorkspaceID: "ws-" + uuid.NewString()[:8], ProviderID: providerID.String()})
	if err != nil {
		t.Fatal(err)
	}
	for _, req := range []MintTokenRequest{{Subject: "a@example.test"}, {SubjectToken: "tok"}} {
		if _, err := svc.MintToken(ctx, conn.ConnectionID, req); statusCodeOf(err) != 400 || errorCodeOf(err) != "subject_not_supported" {
			t.Errorf("client_credentials with %+v: %v, want 400 subject_not_supported", req, err)
		}
	}
	grant, err := svc.MintToken(ctx, conn.ConnectionID, MintTokenRequest{})
	if err != nil || grant.Response["access_token"] != "at-1" || grant.AuthType != "client_credentials" {
		t.Errorf("MintToken without subject = %+v, %v; want the cached token", grant, err)
	}

	// An interactive (oauth2) connection: identical to GET, no subject.
	workspace := "ws-" + uuid.NewString()[:8]
	_, oauthConn, _, _ := seedFixture(t, db, workspace, "")
	if _, err := svc.MintToken(ctx, oauthConn, MintTokenRequest{Subject: "a@example.test"}); errorCodeOf(err) != "subject_not_supported" {
		t.Errorf("oauth2 with subject: %v, want subject_not_supported", err)
	}
	grant, err = svc.MintToken(ctx, oauthConn, MintTokenRequest{})
	if err != nil || grant.Response["access_token"] != "access-token-value" {
		t.Errorf("oauth2 MintToken = %+v, %v; want the stored token", grant, err)
	}
}
