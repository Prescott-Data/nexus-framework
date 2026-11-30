package usecase

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	gwmiddleware "github.com/Prescott-Data/nexus-framework/nexus-gateway/pkg/middleware"
)

type brokerCall struct {
	method, path string
	query        url.Values
	body         string
	subject      string
}

// fakeBroker records each call and answers with the given status and body.
func fakeBroker(t *testing.T, status int, body string) (*httptest.Server, *[]brokerCall) {
	t.Helper()
	var calls []brokerCall
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		calls = append(calls, brokerCall{r.Method, r.URL.Path, r.URL.Query(), string(b), r.Header.Get("X-Nexus-Subject")})
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

func accountRoutes(h *Handler) http.Handler {
	r := chi.NewRouter()
	r.Use(gwmiddleware.Subject)
	r.Get("/v1/resolve", h.ResolveToken)
	r.Get("/v1/accounts", h.ListAccounts)
	r.Patch("/v1/accounts/{accountID}", h.UpdateAccount)
	r.Delete("/v1/accounts/{accountID}", h.RevokeAccount)
	return r
}

func call(h http.Handler, method, target, subject, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	if subject != "" {
		req.Header.Set("X-Nexus-Subject", subject)
	}
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	return rr
}

const accountID = "6b7f0c2e-8d1a-4a51-9c3e-2f0b5d9a7e11"

func TestResolveForwardsTheAccount(t *testing.T) {
	srv, calls := fakeBroker(t, http.StatusOK, `{"access_token":"at-home"}`)
	h := accountRoutes(NewHandler(srv.URL, make([]byte, 32), nil))

	rr := call(h, "GET", "/v1/resolve?workspace_id=ws-ada&provider_name=google&account=ada%40home.example", "ws-ada", "")
	if rr.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rr.Code, rr.Body)
	}
	got := (*calls)[0]
	if got.path != "/connections/resolve" || got.query.Get("account") != "ada@home.example" || got.query.Get("workspace_id") != "ws-ada" {
		t.Errorf("broker call: %+v", got)
	}

	call(h, "GET", "/v1/resolve?workspace_id=ws-ada&provider_name=google", "", "")
	if _, sent := (*calls)[1].query["account"]; sent {
		t.Error("an absent account must not reach the broker as an empty one")
	}
}

func TestResolveRelaysAnAmbiguousAccount(t *testing.T) {
	srv, _ := fakeBroker(t, http.StatusConflict, `{"error":"account_ambiguous","message":"two accounts"}`)
	h := accountRoutes(NewHandler(srv.URL, make([]byte, 32), nil))
	rr := call(h, "GET", "/v1/resolve?workspace_id=ws-ada&provider_name=google&account=shared", "", "")
	if rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), "account_ambiguous") {
		t.Errorf("got %d %s, want the broker's 409 account_ambiguous", rr.Code, rr.Body)
	}
}

func TestListAccountsForwardsAndRelays(t *testing.T) {
	srv, calls := fakeBroker(t, http.StatusOK, `{"accounts":[{"id":"`+accountID+`","is_default":true}]}`)
	h := accountRoutes(NewHandler(srv.URL, make([]byte, 32), nil))

	rr := call(h, "GET", "/v1/accounts?workspace_id=ws-ada&provider_name=google", "ws-ada", "")
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), accountID) {
		t.Fatalf("got %d %s", rr.Code, rr.Body)
	}
	got := (*calls)[0]
	if got.method != "GET" || got.path != "/accounts" || got.query.Get("workspace_id") != "ws-ada" ||
		got.query.Get("provider_name") != "google" || got.subject != "ws-ada" {
		t.Errorf("broker call: %+v", got)
	}
	if rr := call(h, "GET", "/v1/accounts", "", ""); rr.Code != http.StatusBadRequest {
		t.Errorf("missing workspace_id: got %d", rr.Code)
	}
	if len(*calls) != 1 {
		t.Errorf("a refused request reached the broker: %d calls", len(*calls))
	}
}

func TestListAccountsRelaysTheBrokersRefusal(t *testing.T) {
	srv, _ := fakeBroker(t, http.StatusForbidden, `{"error":"subject_mismatch","message":"not yours"}`)
	h := accountRoutes(NewHandler(srv.URL, make([]byte, 32), nil))
	rr := call(h, "GET", "/v1/accounts?workspace_id=ws-ada", "ws-bob", "")
	if rr.Code != http.StatusForbidden || !strings.Contains(rr.Body.String(), "subject_mismatch") {
		t.Errorf("got %d %s, want the broker's 403 subject_mismatch", rr.Code, rr.Body)
	}
}

func TestUpdateAccountForwardsTheBody(t *testing.T) {
	srv, calls := fakeBroker(t, http.StatusOK, `{"id":"`+accountID+`","is_default":true}`)
	h := accountRoutes(NewHandler(srv.URL, make([]byte, 32), nil))

	rr := call(h, "PATCH", "/v1/accounts/"+accountID, "ws-ada", `{"is_default":true,"label":"Personal"}`)
	if rr.Code != http.StatusOK {
		t.Fatalf("got %d %s", rr.Code, rr.Body)
	}
	got := (*calls)[0]
	if got.method != "PATCH" || got.path != "/accounts/"+accountID || got.body != `{"is_default":true,"label":"Personal"}` {
		t.Errorf("broker call: %+v", got)
	}
	for _, bad := range []struct{ path, body string }{
		{"/v1/accounts/not-a-uuid", `{}`},
		{"/v1/accounts/" + accountID, `{not json`},
		{"/v1/accounts/" + accountID, `{"label":"` + strings.Repeat("x", maxAccountBody) + `"}`},
	} {
		if rr := call(h, "PATCH", bad.path, "", bad.body); rr.Code != http.StatusBadRequest {
			t.Errorf("PATCH %s: got %d, want 400", bad.path, rr.Code)
		}
	}
	if len(*calls) != 1 {
		t.Errorf("refused requests reached the broker: %d calls", len(*calls))
	}
}

func TestRevokeAccountForwardsWorkspaceAndReason(t *testing.T) {
	srv, calls := fakeBroker(t, http.StatusOK, `{"account_id":"`+accountID+`","connections":[]}`)
	h := accountRoutes(NewHandler(srv.URL, make([]byte, 32), nil))

	rr := call(h, "DELETE", "/v1/accounts/"+accountID, "ws-ada", `{"workspace_id":"ws-ada","reason":"lost laptop"}`)
	if rr.Code != http.StatusOK {
		t.Fatalf("got %d %s", rr.Code, rr.Body)
	}
	got := (*calls)[0]
	if got.method != "DELETE" || got.path != "/accounts/"+accountID || got.query.Get("workspace_id") != "ws-ada" || got.query.Get("reason") != "lost laptop" {
		t.Errorf("broker call: %+v", got)
	}
	call(h, "DELETE", "/v1/accounts/"+accountID+"?workspace_id=ws-ada", "", "")
	if q := (*calls)[1].query; q.Get("workspace_id") != "ws-ada" {
		t.Errorf("query-string workspace_id not forwarded: %v", q)
	}
}

func TestAccountsBrokerDownIs502(t *testing.T) {
	srv, _ := fakeBroker(t, http.StatusOK, `{}`)
	url := srv.URL
	srv.Close()
	h := accountRoutes(NewHandler(url, make([]byte, 32), nil))
	if rr := call(h, "GET", "/v1/accounts?workspace_id=ws-ada", "", ""); rr.Code != http.StatusBadGateway {
		t.Errorf("got %d, want 502", rr.Code)
	}
}
