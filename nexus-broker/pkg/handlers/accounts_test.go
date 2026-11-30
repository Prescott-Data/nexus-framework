package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Prescott-Data/nexus-framework/nexus-broker/internal/domain"
	"github.com/Prescott-Data/nexus-framework/nexus-broker/internal/service"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func accountsRouter(h *AccountsHandler) http.Handler {
	r := chi.NewRouter()
	r.Get("/accounts", h.List)
	r.Patch("/accounts/{accountID}", h.Update)
	r.Delete("/accounts/{accountID}", h.Revoke)
	return r
}

func serve(h http.Handler, method, target, subject, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	if subject != "" {
		req.Header.Set(HeaderSubject, subject)
	}
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	return rr
}

func strp(s string) *string { return &s }

func TestAccountsListIsForTheSubjectsOwnWorkspace(t *testing.T) {
	svc := new(MockConnectionService)
	label := "ada@example.test"
	svc.On("ListAccounts", mock.Anything, "ws-ada", "google").
		Return([]domain.AccountSummary{{ID: uuid.New(), ProviderName: "google", Label: &label, IsDefault: true}}, nil)
	h := accountsRouter(NewAccountsHandler(svc, WithAccountsSubjectBinding("required")))

	rr := serve(h, "GET", "/accounts?workspace_id=ws-ada&provider_name=google", "ws-ada", "")
	require.Equal(t, http.StatusOK, rr.Code)
	var body struct {
		Accounts []domain.AccountSummary `json:"accounts"`
	}
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &body))
	require.Len(t, body.Accounts, 1)
	require.Equal(t, "ada@example.test", *body.Accounts[0].Label)

	require.Equal(t, http.StatusForbidden, serve(h, "GET", "/accounts?workspace_id=ws-ada", "ws-bob", "").Code)
	require.Equal(t, http.StatusForbidden, serve(h, "GET", "/accounts?workspace_id=ws-ada", "", "").Code, "required binding refuses an unnamed caller")
	require.Equal(t, http.StatusBadRequest, serve(h, "GET", "/accounts", "ws-ada", "").Code)
	svc.AssertNumberOfCalls(t, "ListAccounts", 1)
}

func TestAccountsUpdateChecksTheAccountsOwner(t *testing.T) {
	svc := new(MockConnectionService)
	id := uuid.New()
	owned := &domain.Account{ID: id, WorkspaceID: "ws-ada", ProviderName: "google"}
	svc.On("GetAccount", mock.Anything, id, "").Return(owned, nil)
	yes := true
	svc.On("UpdateAccount", mock.Anything, service.UpdateAccountRequest{ID: id, WorkspaceID: "ws-ada", IsDefault: &yes, Label: strp("work")}).
		Return(&domain.Account{ID: id, WorkspaceID: "ws-ada", ProviderName: "google", IsDefault: true, Label: strp("work")}, nil).Once()
	h := accountsRouter(NewAccountsHandler(svc))

	rr := serve(h, "PATCH", "/accounts/"+id.String(), "ws-ada", `{"is_default": true, "label": "work"}`)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	require.Contains(t, rr.Body.String(), `"is_default":true`)

	rr = serve(h, "PATCH", "/accounts/"+id.String(), "ws-bob", `{"is_default": true}`)
	require.Equal(t, http.StatusForbidden, rr.Code, "another subject can't move someone's default")
	require.Equal(t, http.StatusBadRequest, serve(h, "PATCH", "/accounts/not-a-uuid", "ws-ada", `{}`).Code)
	require.Equal(t, http.StatusBadRequest, serve(h, "PATCH", "/accounts/"+id.String(), "ws-ada", `{not json`).Code)
	svc.AssertNumberOfCalls(t, "UpdateAccount", 1)
}

func TestAccountsRevokeDisconnectsThroughTheService(t *testing.T) {
	svc := new(MockConnectionService)
	id := uuid.New()
	svc.On("GetAccount", mock.Anything, id, "ws-ada").Return(&domain.Account{ID: id, WorkspaceID: "ws-ada"}, nil)
	svc.On("RevokeAccount", mock.Anything, service.RevokeAccountRequest{ID: id, WorkspaceID: "ws-ada", Reason: "lost laptop"}).
		Return(&service.RevokeAccountResult{AccountID: id, Connections: []service.RevokeResult{}}, nil).Once()
	h := accountsRouter(NewAccountsHandler(svc))

	rr := serve(h, "DELETE", "/accounts/"+id.String()+"?workspace_id=ws-ada&reason=lost+laptop", "", "")
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	require.Contains(t, rr.Body.String(), id.String())
}

func TestResolvePassesTheAccountThrough(t *testing.T) {
	svc := new(MockConnectionService)
	svc.On("GetTokenByWorkspaceAndProvider", mock.Anything, "ws-ada", "google", "work@example.test").
		Return(map[string]interface{}{"access_token": "at-work"}, "google", nil).Once()
	svc.On("GetTokenByWorkspaceAndProvider", mock.Anything, "ws-ada", "google", "shared").
		Return(nil, "", service.ErrConflict("account_ambiguous", "two accounts")).Once()
	handler := NewCallbackHandler(CallbackHandlerConfig{Service: svc})

	for account, want := range map[string]int{"work@example.test": http.StatusOK, "shared": http.StatusConflict} {
		req := httptest.NewRequest("GET", "/connections/resolve?workspace_id=ws-ada&provider_name=google&account="+account, nil)
		rr := httptest.NewRecorder()
		handler.ResolveToken(rr, req.WithContext(context.Background()))
		require.Equal(t, want, rr.Code, account)
	}
	svc.AssertExpectations(t)
}
