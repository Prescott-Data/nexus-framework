package handlers

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Prescott-Data/nexus-framework/nexus-broker/internal/audit"
	"github.com/Prescott-Data/nexus-framework/nexus-broker/internal/service"
	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/require"
	sqlmock "gopkg.in/DATA-DOG/go-sqlmock.v1"
)

type oboHandlerService struct {
	*MockAgentService
	request service.OBOSessionRequest
}

func (s *oboHandlerService) RequestOBOSession(_ context.Context, req service.OBOSessionRequest) (*service.AgentSessionResponse, error) {
	s.request = req
	return &service.AgentSessionResponse{SessionID: "sess_obo", OBO: true, ActingFor: "alice"}, nil
}

func TestCreateOBOSession(t *testing.T) {
	svc := &oboHandlerService{MockAgentService: new(MockAgentService)}
	handler := NewAgentsHandler(svc, WithAgentSubjectBinding("off"))
	req := httptest.NewRequest(http.MethodPost, "/v1/agent-sessions/obo", strings.NewReader(`{"agent_id":"agent","provider_name":"provider","scopes":["read"],"user_context_token":"secret"}`))
	req.Header.Set(HeaderSubject, "alice")
	w := httptest.NewRecorder()
	handler.CreateOBOSession(w, req)
	require.Equal(t, http.StatusCreated, w.Code)
	require.Equal(t, "alice", svc.request.ActingFor)
	require.Equal(t, "secret", svc.request.UserContextToken)
	require.Equal(t, "no-store", w.Header().Get("Cache-Control"))
	require.NotContains(t, w.Body.String(), "secret")
}

func TestCreateOBOSessionInvalidJSON(t *testing.T) {
	for _, body := range []string{`{`, `{"tenant_id":"forged"}`, `{} {}`} {
		handler := NewAgentsHandler(new(MockAgentService))
		w := httptest.NewRecorder()
		handler.CreateOBOSession(w, httptest.NewRequest(http.MethodPost, "/v1/agent-sessions/obo", strings.NewReader(body)))
		require.Equal(t, http.StatusBadRequest, w.Code)
	}
}

// refusingOBOService refuses every OBO request with the given error.
type refusingOBOService struct {
	*MockAgentService
	err error
}

func (s *refusingOBOService) RequestOBOSession(context.Context, service.OBOSessionRequest) (*service.AgentSessionResponse, error) {
	return nil, s.err
}

// auditDataWith matches the audit row's event_data JSON when it holds every
// key/value given.
type auditDataWith map[string]string

func (want auditDataWith) Match(v driver.Value) bool {
	raw, ok := v.(string)
	if !ok {
		return false
	}
	var got map[string]interface{}
	if err := json.Unmarshal([]byte(raw), &got); err != nil {
		return false
	}
	for k, w := range want {
		if got[k] != w {
			return false
		}
	}
	return true
}

func TestCreateOBOSessionAuditsTheRefusalReason(t *testing.T) {
	for _, code := range []string{"user_scope_not_allowed", "scope_not_granted", "subject_mismatch"} {
		t.Run(code, func(t *testing.T) {
			db, dbMock, err := sqlmock.New()
			require.NoError(t, err)
			defer db.Close()
			dbMock.ExpectExec("INSERT INTO audit_events").
				WithArgs(nil, "agent_session_refused", auditDataWith{"reason": code, "agent_id": "agent", "acting_for": "alice"}, sqlmock.AnyArg(), sqlmock.AnyArg()).
				WillReturnResult(sqlmock.NewResult(1, 1))

			svc := &refusingOBOService{MockAgentService: new(MockAgentService), err: service.ErrForbidden(code, "refused")}
			handler := NewAgentsHandler(svc, WithAgentsAudit(audit.NewService(sqlx.NewDb(db, "postgres"))))
			req := httptest.NewRequest(http.MethodPost, "/v1/agent-sessions/obo", strings.NewReader(`{"agent_id":"agent","provider_name":"provider","scopes":["read"],"user_context_token":"secret"}`))
			req.Header.Set(HeaderSubject, "alice")
			w := httptest.NewRecorder()
			handler.CreateOBOSession(w, req)

			require.Equal(t, http.StatusForbidden, w.Code)
			require.NoError(t, dbMock.ExpectationsWereMet())
		})
	}
}

func TestCreateOBOSessionRefusesConflictingSubjects(t *testing.T) {
	svc := &oboHandlerService{MockAgentService: new(MockAgentService)}
	handler := NewAgentsHandler(svc)
	req := httptest.NewRequest(http.MethodPost, "/v1/agent-sessions/obo", strings.NewReader(`{"agent_id":"agent","provider_name":"provider","scopes":["read"],"acting_for":"bob","user_context_token":"secret"}`))
	req.Header.Set(HeaderSubject, "alice")
	w := httptest.NewRecorder()
	handler.CreateOBOSession(w, req)
	require.Equal(t, http.StatusBadRequest, w.Code)
	require.Contains(t, w.Body.String(), "subject_conflict")
	require.Empty(t, svc.request.UserContextToken, "the service must not be called")
}
