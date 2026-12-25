package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"

	"github.com/Prescott-Data/nexus-framework/nexus-broker/internal/service"
)

func (m *MockConnectionService) CreateMachineConnection(ctx context.Context, req service.CreateMachineConnectionRequest) (*service.MachineConnection, error) {
	args := m.Called(ctx, req)
	if args.Get(0) != nil {
		return args.Get(0).(*service.MachineConnection), args.Error(1)
	}
	return nil, args.Error(1)
}

func (m *MockConnectionService) MintToken(ctx context.Context, connectionID uuid.UUID, req service.MintTokenRequest) (*service.TokenGrant, error) {
	args := m.Called(ctx, connectionID, req)
	if args.Get(0) != nil {
		return args.Get(0).(*service.TokenGrant), args.Error(1)
	}
	return nil, args.Error(1)
}

const privateKeyMarker = "-----BEGIN PRIVATE KEY-----MIIEsecret"

func TestCreateConnection_AnswersWithoutCredentials(t *testing.T) {
	svc := new(MockConnectionService)
	auditLog := new(MockAuditLogger)
	connID := uuid.New()
	svc.On("CreateMachineConnection", mock.Anything, mock.MatchedBy(func(r service.CreateMachineConnectionRequest) bool {
		return r.WorkspaceID == "ws-a" && r.AccountLabel == "ops" && strings.Contains(string(r.Credentials), "issuer")
	})).Return(&service.MachineConnection{
		ConnectionID: connID, Status: "active", ProviderName: "directory", AuthType: "jwt_bearer",
		Scopes: []string{"read"}, AccountLabel: "ops",
	}, nil)
	auditLog.On("Log", "connection.created", &connID, mock.MatchedBy(func(d map[string]interface{}) bool {
		raw, _ := json.Marshal(d)
		return d["auth_type"] == "jwt_bearer" && !strings.Contains(string(raw), "MIIEsecret")
	}), mock.Anything).Return(nil)

	h := NewConnectionsHandler(svc, WithConnectionsAudit(auditLog))
	body := `{"workspace_id":"ws-a","provider_id":"` + uuid.NewString() + `","scopes":["read"],"account_label":"ops",
		"credentials":{"issuer":"svc@example.test","private_key":"` + privateKeyMarker + `","allowed_subject_domains":["example.test"]}}`
	rr := httptest.NewRecorder()
	h.Create(rr, httptest.NewRequest(http.MethodPost, "/connections", bytes.NewBufferString(body)))

	assert.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
	assert.NotContains(t, rr.Body.String(), "MIIEsecret")
	var got map[string]interface{}
	assert.NoError(t, json.Unmarshal(rr.Body.Bytes(), &got))
	assert.Equal(t, connID.String(), got["connection_id"])
	assert.Equal(t, "active", got["status"])
	assert.Equal(t, "jwt_bearer", got["auth_type"])
	assert.Equal(t, "ops", got["account_label"])
	auditLog.AssertExpectations(t)
}

func TestCreateConnection_GrantRefusedCarriesTheProviderError(t *testing.T) {
	svc := new(MockConnectionService)
	refused := service.ErrForbidden("grant_refused", "The provider refused the grant")
	refused.Details = map[string]string{"provider_error": "invalid_client"}
	svc.On("CreateMachineConnection", mock.Anything, mock.Anything).Return(nil, refused)

	h := NewConnectionsHandler(svc)
	rr := httptest.NewRecorder()
	h.Create(rr, httptest.NewRequest(http.MethodPost, "/connections", bytes.NewBufferString(`{"workspace_id":"ws-a","provider_id":"`+uuid.NewString()+`"}`)))

	assert.Equal(t, http.StatusForbidden, rr.Code)
	var got struct {
		Error   string            `json:"error"`
		Details map[string]string `json:"details"`
	}
	assert.NoError(t, json.Unmarshal(rr.Body.Bytes(), &got))
	assert.Equal(t, "grant_refused", got.Error)
	assert.Equal(t, "invalid_client", got.Details["provider_error"])
}

func TestCreateConnection_RejectsBadJSON(t *testing.T) {
	h := NewConnectionsHandler(new(MockConnectionService))
	rr := httptest.NewRecorder()
	h.Create(rr, httptest.NewRequest(http.MethodPost, "/connections", bytes.NewBufferString(`{`)))
	assert.Equal(t, http.StatusBadRequest, rr.Code)
}

func mintRequest(connID uuid.UUID, body string) *http.Request {
	req := httptest.NewRequest(http.MethodPost, "/connections/"+connID.String()+"/token", bytes.NewBufferString(body))
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("connectionID", connID.String())
	return req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))
}

// The token answer has GET's shape; the audit names the subject acted as but
// never a token, and the subject token stays out of the URL and the log.
func TestMintToken_AuditsTheSubjectNeverTheToken(t *testing.T) {
	svc := new(MockConnectionService)
	auditLog := new(MockAuditLogger)
	connID := uuid.New()
	svc.On("MintToken", mock.Anything, connID, service.MintTokenRequest{Subject: "ada@example.test"}).Return(&service.TokenGrant{
		Response: map[string]interface{}{
			"access_token": "at-ada", "refresh_token": "rt", "strategy": map[string]interface{}{"type": "oauth2"},
			"credentials": map[string]interface{}{"access_token": "at-ada", "refresh_token": "rt"},
		},
		ProviderName: "directory", AuthType: "jwt_bearer", Subject: "ada@example.test",
	}, nil)
	auditLog.On("Log", "token_issued", &connID, mock.MatchedBy(func(d map[string]interface{}) bool {
		raw, _ := json.Marshal(d)
		return d["auth_type"] == "jwt_bearer" && d["acting_as"] == "ada@example.test" && !strings.Contains(string(raw), "at-ada")
	}), mock.Anything).Return(nil)

	h := NewCallbackHandler(CallbackHandlerConfig{Service: svc, Audit: auditLog})
	rr := httptest.NewRecorder()
	h.MintToken(rr, mintRequest(connID, `{"subject":"ada@example.test"}`))

	assert.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.Contains(t, rr.Body.String(), "at-ada")
	assert.NotContains(t, rr.Body.String(), `"rt"`, "the refresh token never leaves the broker")
	auditLog.AssertExpectations(t)
}

func TestMintToken_FailureAuditOmitsTheSubjectToken(t *testing.T) {
	svc := new(MockConnectionService)
	auditLog := new(MockAuditLogger)
	connID := uuid.New()
	refused := service.ErrForbidden("grant_refused", "The provider refused the grant")
	svc.On("MintToken", mock.Anything, connID, mock.Anything).Return(nil, refused)
	auditLog.On("Log", "token_issue_failed", &connID, mock.MatchedBy(func(d map[string]interface{}) bool {
		raw, _ := json.Marshal(d)
		return d["error"] == "grant_refused" && !strings.Contains(string(raw), "eyJsecret")
	}), mock.Anything).Return(nil)

	h := NewCallbackHandler(CallbackHandlerConfig{Service: svc, Audit: auditLog})
	rr := httptest.NewRecorder()
	h.MintToken(rr, mintRequest(connID, `{"subject_token":"eyJsecret"}`))

	assert.Equal(t, http.StatusForbidden, rr.Code)
	auditLog.AssertExpectations(t)
}

func TestMintToken_EmptyBodyIsNoSubject(t *testing.T) {
	svc := new(MockConnectionService)
	connID := uuid.New()
	svc.On("MintToken", mock.Anything, connID, service.MintTokenRequest{}).Return(&service.TokenGrant{
		Response: map[string]interface{}{"access_token": "at"}, AuthType: "client_credentials",
	}, nil)
	h := NewCallbackHandler(CallbackHandlerConfig{Service: svc})
	rr := httptest.NewRecorder()
	h.MintToken(rr, mintRequest(connID, ``))
	assert.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
}

// The subject binding (X-Nexus-Subject: whose credential) applies as on GET.
func TestMintToken_SubjectBindingApplies(t *testing.T) {
	svc := new(MockConnectionService)
	connID := uuid.New()
	h := NewCallbackHandler(CallbackHandlerConfig{Service: svc, SubjectBinding: "optional", ConnectionOwner: ownedBy("ws-ada")})
	req := mintRequest(connID, `{}`)
	req.Header.Set(HeaderSubject, "ws-bob")
	rr := httptest.NewRecorder()
	h.MintToken(rr, req)
	assert.Equal(t, http.StatusForbidden, rr.Code)
	svc.AssertNotCalled(t, "MintToken", mock.Anything, mock.Anything, mock.Anything)
}
