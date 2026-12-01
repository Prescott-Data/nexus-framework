package oauthsdk

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"
)

type gatewayCall struct {
	method, path string
	query        url.Values
	body         string
}

// fakeAccountsGateway answers resolve with a token named after the account, and
// the account routes with fixed bodies, recording every call.
func fakeAccountsGateway(t *testing.T) (*httptest.Server, *[]gatewayCall) {
	t.Helper()
	var calls []gatewayCall
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		calls = append(calls, gatewayCall{r.Method, r.URL.Path, r.URL.Query(), string(b)})
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/v1/resolve":
			who := r.URL.Query().Get("account")
			if who == "" {
				who = "default"
			}
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"credentials": map[string]interface{}{
				"access_token": "at-" + who, "expires_at": time.Now().Add(time.Hour).Format(time.RFC3339)}})
		case r.URL.Path == "/v1/accounts":
			_, _ = w.Write([]byte(`{"accounts":[{"id":"a1","provider_name":"google","label":"ada@work","is_default":true,
				"connection":{"id":"c1","status":"active","scopes":["s"],"health_status":"healthy"}},
				{"id":"a2","provider_name":"google","is_default":false}]}`))
		case r.Method == http.MethodPatch:
			_, _ = w.Write([]byte(`{"id":"a2","provider_name":"google","is_default":true,"label":"Home"}`))
		case r.Method == http.MethodDelete:
			_, _ = w.Write([]byte(`{"account_id":"a2","connections":[{"connection_id":"c2","token_deleted":true,"sessions_closed":1}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

func TestResolveTokenForAccountSendsTheAccountOnlyWhenNamed(t *testing.T) {
	srv, calls := fakeAccountsGateway(t)
	c := New(srv.URL)
	if _, err := c.ResolveToken(context.Background(), "ws", "google"); err != nil {
		t.Fatal(err)
	}
	got, err := c.ResolveTokenForAccount(context.Background(), "ws", "google", "ada@home")
	if err != nil {
		t.Fatal(err)
	}
	if got.AccessToken != "at-ada@home" {
		t.Errorf("token: %q", got.AccessToken)
	}
	if _, sent := (*calls)[0].query["account"]; sent {
		t.Error("ResolveToken sent an account")
	}
	if (*calls)[1].query.Get("account") != "ada@home" {
		t.Errorf("account not sent: %v", (*calls)[1].query)
	}
}

func TestEachAccountIsCachedOnItsOwn(t *testing.T) {
	srv, calls := fakeAccountsGateway(t)
	c := New(srv.URL)
	cache := NewTokenCache(30 * time.Second)
	ctx := context.Background()

	def, _ := c.GetCachedToken(ctx, cache, "ws", "google")
	home, _ := c.GetCachedTokenForAccount(ctx, cache, "ws", "google", "ada@home")
	if def.AccessToken != "at-default" || home.AccessToken != "at-ada@home" {
		t.Fatalf("tokens: default %q, home %q", def.AccessToken, home.AccessToken)
	}
	def2, _ := c.GetCachedToken(ctx, cache, "ws", "google")
	home2, _ := c.GetCachedTokenForAccount(ctx, cache, "ws", "google", "ada@home")
	if def2.AccessToken != "at-default" || home2.AccessToken != "at-ada@home" {
		t.Errorf("cached tokens crossed accounts: %q %q", def2.AccessToken, home2.AccessToken)
	}
	if len(*calls) != 2 {
		t.Errorf("gateway calls: %d, want 2 (the second round from the cache)", len(*calls))
	}

	// The transport for a named account injects that account's token.
	var seen string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { seen = r.Header.Get("Authorization") }))
	defer api.Close()
	resp, err := c.AuthenticatedHTTPClientForAccount(cache, "ws", "google", "ada@home").Get(api.URL)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if seen != "Bearer at-ada@home" {
		t.Errorf("transport sent %q", seen)
	}
}

func TestAccountRoutes(t *testing.T) {
	srv, calls := fakeAccountsGateway(t)
	c := New(srv.URL)
	ctx := context.Background()

	accounts, err := c.ListAccounts(ctx, "ws", "google")
	if err != nil {
		t.Fatal(err)
	}
	if len(accounts) != 2 || !accounts[0].IsDefault || accounts[0].Label != "ada@work" ||
		accounts[0].Connection == nil || accounts[0].Connection.HealthStatus != "healthy" || accounts[1].Connection != nil {
		t.Errorf("accounts: %+v", accounts)
	}
	if q := (*calls)[0].query; q.Get("workspace_id") != "ws" || q.Get("provider_name") != "google" {
		t.Errorf("list query: %v", q)
	}

	acct, err := c.SetDefaultAccount(ctx, "a2", "ws")
	if err != nil || !acct.IsDefault {
		t.Fatalf("SetDefaultAccount: %+v %v", acct, err)
	}
	var sent map[string]interface{}
	_ = json.Unmarshal([]byte((*calls)[1].body), &sent)
	if (*calls)[1].method != http.MethodPatch || (*calls)[1].path != "/v1/accounts/a2" || sent["is_default"] != true || sent["workspace_id"] != "ws" {
		t.Errorf("set default call: %+v", (*calls)[1])
	}
	if _, err := c.RenameAccount(ctx, "a2", "", "Home"); err != nil {
		t.Fatal(err)
	}
	_ = json.Unmarshal([]byte((*calls)[2].body), &sent)
	if sent["label"] != "Home" {
		t.Errorf("rename body: %s", (*calls)[2].body)
	}

	res, err := c.DisconnectAccount(ctx, "a2", &RevokeOptions{WorkspaceID: "ws", Reason: "old"})
	if err != nil {
		t.Fatal(err)
	}
	if res.AccountID != "a2" || len(res.Connections) != 1 || !res.Connections[0].TokenDeleted || res.Connections[0].SessionsClosed != 1 {
		t.Errorf("disconnect: %+v", res)
	}
	if q := (*calls)[3].query; q.Get("workspace_id") != "ws" || q.Get("reason") != "old" {
		t.Errorf("disconnect query: %v", q)
	}
	if _, err := c.ListAccounts(ctx, " ", ""); err == nil {
		t.Error("an empty workspace_id must be refused")
	}
}

func TestRequestConnectionCarriesPromptAndAccount(t *testing.T) {
	var got map[string]interface{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&got)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"authUrl":"http://p/auth","connection_id":"c"}`))
	}))
	defer srv.Close()
	c := New(srv.URL)
	_, err := c.RequestConnection(context.Background(), RequestConnectionInput{UserID: "ws", ProviderName: "google",
		Scopes: []string{"s"}, ReturnURL: "http://x", Prompt: "select_account", AccountID: "a1"})
	if err != nil {
		t.Fatal(err)
	}
	if got["prompt"] != "select_account" || got["account_id"] != "a1" {
		t.Errorf("body: %v", got)
	}
	got = nil
	_, _ = c.RequestConnection(context.Background(), RequestConnectionInput{UserID: "ws", ProviderName: "google", Scopes: []string{"s"}, ReturnURL: "http://x"})
	if _, sent := got["prompt"]; sent {
		t.Errorf("an absent prompt was sent: %v", got)
	}
}
