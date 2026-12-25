//go:build integration

package service

import (
	"context"
	"crypto/rsa"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
)

func jwtCredentials(t *testing.T, key *rsa.PrivateKey, extra map[string]interface{}) json.RawMessage {
	t.Helper()
	c := map[string]interface{}{
		"issuer":                  "svc@example.test",
		"private_key":             pkcs8PEM(t, key),
		"key_id":                  "kid-1",
		"allowed_subject_domains": []string{"Example.test"},
	}
	for k, v := range extra {
		c[k] = v
	}
	b, _ := json.Marshal(c)
	return b
}

func jwtProfile(t *testing.T, db *sqlx.DB, endpoint *tokenEndpoint, extra map[string]interface{}) uuid.UUID {
	t.Helper()
	fields := map[string]interface{}{
		"auth_type": "jwt_bearer",
		"token_url": endpoint.srv.URL + "/token",
		"scopes":    []string{"directory.read"},
	}
	for k, v := range extra {
		fields[k] = v
	}
	return registerMachineProfile(t, db, fields)
}

func TestIntegrationMachineJWTBearerActsAsAllowedSubjects(t *testing.T) {
	db := requireDB(t)
	key := testRSAKey(t)
	endpoint := newTokenEndpoint(t, tokenAnswer)
	providerID := jwtProfile(t, db, endpoint, nil)
	svc := newIntegrationService(t, db, true)
	ctx := context.Background()
	workspace := "ws-" + uuid.NewString()[:8]

	conn, err := svc.CreateMachineConnection(ctx, CreateMachineConnectionRequest{
		WorkspaceID: workspace, ProviderID: providerID.String(), Credentials: jwtCredentials(t, key, nil),
	})
	if err != nil {
		t.Fatalf("CreateMachineConnection: %v", err)
	}
	if conn.AuthType != "jwt_bearer" || conn.Status != "active" {
		t.Fatalf("connection = %+v", conn)
	}
	if endpoint.count() != 0 {
		t.Error("a connection with no default subject minted at creation")
	}
	var stored string
	if err := db.QueryRow(`SELECT encrypted_data FROM tokens WHERE connection_id = $1`, conn.ConnectionID).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(stored, "PRIVATE KEY") || strings.Contains(stored, "svc@example.test") {
		t.Error("the credentials are stored in plaintext")
	}

	// Acting as a person in an allowed domain.
	grant, err := svc.MintToken(ctx, conn.ConnectionID, MintTokenRequest{Subject: "ada@example.test"})
	if err != nil {
		t.Fatalf("MintToken: %v", err)
	}
	if grant.Response["access_token"] != "at-1" || grant.Subject != "ada@example.test" || grant.AuthType != "jwt_bearer" {
		t.Errorf("grant = %+v", grant)
	}
	if s, _ := grant.Response["strategy"].(map[string]interface{}); s["type"] != "oauth2" || grant.Response["expired"] != false {
		t.Errorf("response = %v", grant.Response)
	}
	req := endpoint.last()
	if req.form.Get("grant_type") != "urn:ietf:params:oauth:grant-type:jwt-bearer" || req.hasBasic {
		t.Errorf("token request: form=%v basic=%v; want the jwt-bearer grant, no client auth (no secret)", req.form, req.hasBasic)
	}
	header, claims := decodeJWT(t, req.form.Get("assertion"), &key.PublicKey)
	if header["kid"] != "kid-1" || claims["iss"] != "svc@example.test" || claims["sub"] != "ada@example.test" ||
		claims["aud"] != endpoint.srv.URL+"/token" || claims["scope"] != "directory.read" {
		t.Errorf("assertion header=%v claims=%v", header, claims)
	}

	// Cached per subject: the same subject is not minted again, another is.
	if again, err := svc.MintToken(ctx, conn.ConnectionID, MintTokenRequest{Subject: "ada@example.test"}); err != nil || again.Response["access_token"] != "at-1" {
		t.Errorf("second mint for ada = %+v, %v; want the cached token", again, err)
	}
	if endpoint.count() != 1 {
		t.Errorf("%d token requests, want 1 (cached)", endpoint.count())
	}
	if bob, err := svc.MintToken(ctx, conn.ConnectionID, MintTokenRequest{Subject: "bob@example.test"}); err != nil || bob.Response["access_token"] != "at-2" {
		t.Errorf("mint for bob = %+v, %v", bob, err)
	}

	// Exact domains only, and nothing reaches the provider for a refused one.
	before := endpoint.count()
	for _, subject := range []string{"eve@sub.example.test", "eve@badexample.test", "eve@example.test.evil", "eve@other.test", "example.test"} {
		if _, err := svc.MintToken(ctx, conn.ConnectionID, MintTokenRequest{Subject: subject}); statusCodeOf(err) != 403 || errorCodeOf(err) != "subject_not_allowed" {
			t.Errorf("subject %q: %v, want 403 subject_not_allowed", subject, err)
		}
	}
	if endpoint.count() != before {
		t.Error("a refused subject reached the provider")
	}
	if _, err := svc.MintToken(ctx, conn.ConnectionID, MintTokenRequest{SubjectToken: "tok"}); errorCodeOf(err) != "subject_not_supported" {
		t.Errorf("subject_token on jwt_bearer: %v, want subject_not_supported", err)
	}

	// No subject and no default: the issuer acting as itself (no sub claim).
	resp, _, err := svc.GetToken(ctx, conn.ConnectionID)
	if err != nil || resp["access_token"] == nil {
		t.Fatalf("GetToken = %v, %v", resp, err)
	}
	if _, claims := decodeJWT(t, endpoint.last().form.Get("assertion"), &key.PublicKey); claims["sub"] != nil {
		t.Errorf("acting as the issuer, the assertion carries sub=%v", claims["sub"])
	}
	if strings.Contains(mustJSON(resp), "PRIVATE KEY") {
		t.Error("GET returned the stored credentials")
	}

	// A connection that is not active gets nothing, cached token or not.
	if _, err := db.Exec(`UPDATE connections SET status = 'attention' WHERE id = $1`, conn.ConnectionID); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.MintToken(ctx, conn.ConnectionID, MintTokenRequest{Subject: "ada@example.test"}); statusCodeOf(err) != http.StatusConflict {
		t.Errorf("attention connection with a cached token: %v, want 409", err)
	}
	if _, err := db.Exec(`UPDATE connections SET status = 'active' WHERE id = $1`, conn.ConnectionID); err != nil {
		t.Fatal(err)
	}

	// Revoked: 410 even though tokens are cached, and the cache is dropped.
	if _, err := svc.RevokeConnection(ctx, RevokeRequest{ConnectionID: conn.ConnectionID}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.MintToken(ctx, conn.ConnectionID, MintTokenRequest{Subject: "ada@example.test"}); statusCodeOf(err) != http.StatusGone {
		t.Errorf("revoked connection: %v, want 410", err)
	}
	if n := svc.(*connectionService).grants.connectionEntries(conn.ConnectionID); n != 0 {
		t.Errorf("%d cached tokens survived the revocation", n)
	}
}

func TestIntegrationMachineJWTBearerDefaultSubjectAndClientAuth(t *testing.T) {
	db := requireDB(t)
	key := testRSAKey(t)
	endpoint := newTokenEndpoint(t, tokenAnswer)
	providerID := jwtProfile(t, db, endpoint, map[string]interface{}{
		"client_id": "jwt-client", "client_secret": "jwt-secret",
		"params": map[string]string{"audience": "https://login.example.test"},
	})
	svc := newIntegrationService(t, db, true)
	ctx := context.Background()

	conn, err := svc.CreateMachineConnection(ctx, CreateMachineConnectionRequest{
		WorkspaceID: "ws-" + uuid.NewString()[:8], ProviderID: providerID.String(),
		Credentials: jwtCredentials(t, key, map[string]interface{}{"subject": "integration@example.test"}),
	})
	if err != nil {
		t.Fatalf("CreateMachineConnection: %v", err)
	}
	if endpoint.count() != 1 {
		t.Fatalf("%d token requests at creation, want 1 (proof for the default subject)", endpoint.count())
	}
	req := endpoint.last()
	if !req.hasBasic || req.basicUser != "jwt-client" || req.basicPass != "jwt-secret" {
		t.Errorf("client auth with a secret: basic=%v user=%q", req.hasBasic, req.basicUser)
	}
	_, claims := decodeJWT(t, req.form.Get("assertion"), &key.PublicKey)
	if claims["sub"] != "integration@example.test" || claims["aud"] != "https://login.example.test" {
		t.Errorf("claims = %v", claims)
	}
	// GET acts as the default subject, served from the proof's cache entry.
	resp, _, err := svc.GetToken(ctx, conn.ConnectionID)
	if err != nil || resp["access_token"] != "at-1" || endpoint.count() != 1 {
		t.Errorf("GetToken = %v, %v (requests %d); want the default subject's cached token", resp, err, endpoint.count())
	}
}

func TestIntegrationMachineJWTBearerCreationRefusals(t *testing.T) {
	db := requireDB(t)
	key := testRSAKey(t)
	refusing := newTokenEndpoint(t, func(int, url.Values) (int, string) {
		return 400, `{"error":"invalid_grant","error_description":"assertion echoed here"}`
	})
	providerID := jwtProfile(t, db, refusing, nil)
	svc := newIntegrationService(t, db, true)
	ctx := context.Background()

	_, err := svc.CreateMachineConnection(ctx, CreateMachineConnectionRequest{
		WorkspaceID: "ws-" + uuid.NewString()[:8], ProviderID: providerID.String(),
		Credentials: jwtCredentials(t, key, map[string]interface{}{"subject": "integration@example.test"}),
	})
	if statusCodeOf(err) != 403 || errorCodeOf(err) != "grant_refused" || strings.Contains(err.Error(), "echoed") {
		t.Errorf("refused proof: %v, want 403 grant_refused without the description", err)
	}
	if connectionCount(t, db, providerID) != 0 {
		t.Error("a refused jwt_bearer connection was stored")
	}

	for name, creds := range map[string]json.RawMessage{
		"bad key":    jwtCredentials(t, key, map[string]interface{}{"private_key": "nope"}),
		"no domains": jwtCredentials(t, key, map[string]interface{}{"allowed_subject_domains": []string{}}),
		"none":       nil,
	} {
		if _, err := svc.CreateMachineConnection(ctx, CreateMachineConnectionRequest{
			WorkspaceID: "ws-x", ProviderID: providerID.String(), Credentials: creds,
		}); statusCodeOf(err) != 400 {
			t.Errorf("%s: %v, want 400", name, err)
		}
	}
	if refusing.count() != 1 {
		t.Errorf("invalid credentials reached the provider (%d requests)", refusing.count())
	}
}

func TestIntegrationMachineTokenExchange(t *testing.T) {
	db := requireDB(t)
	endpoint := newTokenEndpoint(t, func(n int, form url.Values) (int, string) {
		if form.Get("subject_token") == "refuse-me" {
			return 400, `{"error":"invalid_grant"}`
		}
		return tokenAnswer(n, form)
	})
	providerID := registerMachineProfile(t, db, map[string]interface{}{
		"auth_type": "token_exchange", "token_url": endpoint.srv.URL + "/token",
		"client_id": "exchange-client", "client_secret": "exchange-secret",
		"scopes": []string{"api"},
		"params": map[string]string{"audience": "https://api.example.test", "resource": "https://res.example.test", "token_endpoint_auth_method": "client_secret_post"},
	})
	svc := newIntegrationService(t, db, true)
	ctx := context.Background()

	if _, err := svc.CreateMachineConnection(ctx, CreateMachineConnectionRequest{
		WorkspaceID: "ws-x", ProviderID: providerID.String(), Credentials: json.RawMessage(`{"issuer":"x"}`),
	}); errorCodeOf(err) != "credentials_not_supported" {
		t.Errorf("credentials for token_exchange: %v", err)
	}
	conn, err := svc.CreateMachineConnection(ctx, CreateMachineConnectionRequest{WorkspaceID: "ws-" + uuid.NewString()[:8], ProviderID: providerID.String()})
	if err != nil || conn.Status != "active" {
		t.Fatalf("CreateMachineConnection = %+v, %v", conn, err)
	}
	if endpoint.count() != 0 {
		t.Error("token_exchange minted at creation")
	}

	if _, err := svc.MintToken(ctx, conn.ConnectionID, MintTokenRequest{}); statusCodeOf(err) != 400 || errorCodeOf(err) != "subject_token_required" {
		t.Errorf("no subject_token: %v", err)
	}
	if _, _, err := svc.GetToken(ctx, conn.ConnectionID); statusCodeOf(err) != 400 || errorCodeOf(err) != "subject_token_required" {
		t.Errorf("GET: %v, want 400 subject_token_required", err)
	}
	if _, err := svc.MintToken(ctx, conn.ConnectionID, MintTokenRequest{Subject: "ada@example.test", SubjectToken: "t"}); errorCodeOf(err) != "subject_not_supported" {
		t.Errorf("subject on token_exchange: %v", err)
	}

	grant, err := svc.MintToken(ctx, conn.ConnectionID, MintTokenRequest{SubjectToken: "caller-token-1"})
	if err != nil || grant.Response["access_token"] != "at-1" || grant.AuthType != "token_exchange" {
		t.Fatalf("MintToken = %+v, %v", grant, err)
	}
	f := endpoint.last().form
	want := map[string]string{
		"grant_type":           "urn:ietf:params:oauth:grant-type:token-exchange",
		"subject_token":        "caller-token-1",
		"subject_token_type":   "urn:ietf:params:oauth:token-type:jwt",
		"requested_token_type": "urn:ietf:params:oauth:token-type:access_token",
		"scope":                "api",
		"audience":             "https://api.example.test",
		"resource":             "https://res.example.test",
		"client_id":            "exchange-client",
		"client_secret":        "exchange-secret",
	}
	for k, v := range want {
		if f.Get(k) != v {
			t.Errorf("form %s = %q, want %q", k, f.Get(k), v)
		}
	}
	if endpoint.last().hasBasic {
		t.Error("client_secret_post sent basic auth")
	}

	// Cached per subject token (and type).
	if again, err := svc.MintToken(ctx, conn.ConnectionID, MintTokenRequest{SubjectToken: "caller-token-1"}); err != nil || again.Response["access_token"] != "at-1" {
		t.Errorf("same subject token = %+v, %v; want cached", again, err)
	}
	other, err := svc.MintToken(ctx, conn.ConnectionID, MintTokenRequest{SubjectToken: "caller-token-1", SubjectTokenType: "urn:ietf:params:oauth:token-type:access_token"})
	if err != nil || other.Response["access_token"] != "at-2" || endpoint.last().form.Get("subject_token_type") != "urn:ietf:params:oauth:token-type:access_token" {
		t.Errorf("explicit subject_token_type = %+v, %v; form %v", other, err, endpoint.last().form)
	}

	// A refusal leaves the connection as it is.
	if _, err := svc.MintToken(ctx, conn.ConnectionID, MintTokenRequest{SubjectToken: "refuse-me"}); statusCodeOf(err) != 403 || errorCodeOf(err) != "grant_refused" {
		t.Errorf("refused exchange: %v", err)
	}
	var status string
	_ = db.QueryRow(`SELECT status FROM connections WHERE id = $1`, conn.ConnectionID).Scan(&status)
	if status != "active" {
		t.Errorf("status after a refused exchange = %q, want active", status)
	}
}
