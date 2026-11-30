package handlers

import (
	"encoding/json"
	"io"
	"log"
	"net/http"
	"strings"

	"github.com/Prescott-Data/nexus-framework/nexus-broker/internal/audit"
	"github.com/Prescott-Data/nexus-framework/nexus-broker/internal/service"
	"github.com/Prescott-Data/nexus-framework/nexus-broker/pkg/httputil"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

// AccountsHandler serves a workspace's accounts with its providers (#130):
//
//	GET    /accounts?workspace_id=&provider_name=   list (provider_name optional)
//	PATCH  /accounts/{accountID}                     {"is_default": true} and/or {"label": "..."}
//	DELETE /accounts/{accountID}                     disconnect: revoke every connection, then the account
//
// None of them releases a credential, but labels are usually email addresses,
// so subject binding applies as it does to the token routes: a request naming
// a subject is served only for that subject's workspace.
type AccountsHandler struct {
	svc            service.ConnectionService
	audit          audit.Logger
	subjectBinding string
}

// AccountsHandlerOption configures an AccountsHandler.
type AccountsHandlerOption func(*AccountsHandler)

// WithAccountsAudit records default changes and disconnections.
func WithAccountsAudit(a audit.Logger) AccountsHandlerOption {
	return func(h *AccountsHandler) { h.audit = a }
}

// WithAccountsSubjectBinding sets the subject binding mode ("off", "optional",
// "required"), as for the token routes.
func WithAccountsSubjectBinding(mode string) AccountsHandlerOption {
	return func(h *AccountsHandler) { h.subjectBinding = bindingMode(mode) }
}

func NewAccountsHandler(svc service.ConnectionService, opts ...AccountsHandlerOption) *AccountsHandler {
	h := &AccountsHandler{svc: svc, subjectBinding: "optional"}
	for _, opt := range opts {
		opt(h)
	}
	return h
}

// maxAccountBody caps a PATCH or DELETE body: a flag and two short strings.
const maxAccountBody = 4 << 10

func (h *AccountsHandler) record(r *http.Request, event string, data map[string]string) {
	if h.audit == nil {
		return
	}
	payload := map[string]interface{}{}
	for k, v := range releaseRecord(r, data) {
		payload[k] = v
	}
	if err := h.audit.Log(event, nil, payload, r); err != nil {
		log.Printf("audit: failed to log %s: %v", event, err)
	}
}

// refuseForSubject answers 403 when the request names a subject other than the
// workspace (or names none where binding is required). It returns true when it
// answered.
func (h *AccountsHandler) refuseForSubject(w http.ResponseWriter, r *http.Request, workspaceID string) bool {
	if h.subjectBinding == "off" {
		return false
	}
	subject := Subject(r)
	if subject == "" {
		if h.subjectBinding == "required" {
			h.record(r, "accounts_refused_subject", map[string]string{"reason": "subject_required"})
			httputil.WriteError(w, http.StatusForbidden, "subject_required",
				"This broker serves accounts only for a named subject: send "+HeaderSubject+".")
			return true
		}
		return false
	}
	if subject != workspaceID {
		h.record(r, "accounts_refused_subject", map[string]string{"reason": "subject_mismatch"})
		httputil.WriteError(w, http.StatusForbidden, "subject_mismatch",
			"These accounts do not belong to the subject the request acts for.")
		return true
	}
	return false
}

// List handles GET /accounts.
func (h *AccountsHandler) List(w http.ResponseWriter, r *http.Request) {
	workspaceID := strings.TrimSpace(r.URL.Query().Get("workspace_id"))
	if workspaceID == "" {
		httputil.WriteError(w, http.StatusBadRequest, "missing_workspace_id", "workspace_id query parameter is required")
		return
	}
	if h.refuseForSubject(w, r, workspaceID) {
		return
	}
	accounts, err := h.svc.ListAccounts(r.Context(), workspaceID, r.URL.Query().Get("provider_name"))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]interface{}{"accounts": accounts})
}

type updateAccountBody struct {
	IsDefault   *bool   `json:"is_default,omitempty"`
	Label       *string `json:"label,omitempty"`
	WorkspaceID string  `json:"workspace_id,omitempty"`
	Reason      string  `json:"reason,omitempty"`
}

// readAccountBody reads an optional JSON body. An unreadable or malformed body
// is refused rather than treated as empty: it may have carried workspace_id.
func readAccountBody(w http.ResponseWriter, r *http.Request, body *updateAccountBody) bool {
	if r.Body == nil {
		return true
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxAccountBody+1))
	if err != nil || len(raw) > maxAccountBody {
		httputil.WriteError(w, http.StatusBadRequest, "invalid_body", "Could not read request body")
		return false
	}
	if strings.TrimSpace(string(raw)) == "" {
		return true
	}
	if err := json.Unmarshal(raw, body); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, "invalid_json", "Request body must be a JSON object")
		return false
	}
	return true
}

// accountInRequest parses the path id, reads the body, and checks the subject
// against the account's workspace. ok is false when it has answered.
func (h *AccountsHandler) accountInRequest(w http.ResponseWriter, r *http.Request) (id uuid.UUID, body updateAccountBody, workspaceID string, ok bool) {
	id, err := uuid.Parse(strings.TrimSpace(chi.URLParam(r, "accountID")))
	if err != nil {
		httputil.WriteError(w, http.StatusBadRequest, "invalid_account_id", "account id must be a UUID")
		return id, body, "", false
	}
	if !readAccountBody(w, r, &body) {
		return id, body, "", false
	}
	workspaceID = strings.TrimSpace(body.WorkspaceID)
	if workspaceID == "" {
		workspaceID = strings.TrimSpace(r.URL.Query().Get("workspace_id"))
	}
	account, err := h.svc.GetAccount(r.Context(), id, workspaceID)
	if err != nil {
		writeServiceError(w, err)
		return id, body, "", false
	}
	if h.refuseForSubject(w, r, account.WorkspaceID) {
		return id, body, "", false
	}
	return id, body, account.WorkspaceID, true
}

// Update handles PATCH /accounts/{accountID}.
func (h *AccountsHandler) Update(w http.ResponseWriter, r *http.Request) {
	id, body, workspaceID, ok := h.accountInRequest(w, r)
	if !ok {
		return
	}
	account, err := h.svc.UpdateAccount(r.Context(), service.UpdateAccountRequest{
		ID: id, WorkspaceID: workspaceID, IsDefault: body.IsDefault, Label: body.Label,
	})
	if err != nil {
		writeServiceError(w, err)
		return
	}
	if body.IsDefault != nil {
		h.record(r, "account_default_set", map[string]string{"account_id": id.String(), "provider": account.ProviderName})
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]interface{}{
		"id": account.ID, "provider_id": account.ProviderID, "provider_name": account.ProviderName,
		"external_id": account.ExternalID, "label": account.Label, "is_default": account.IsDefault,
		"created_at": account.CreatedAt,
	})
}

// Revoke handles DELETE /accounts/{accountID}.
func (h *AccountsHandler) Revoke(w http.ResponseWriter, r *http.Request) {
	id, body, workspaceID, ok := h.accountInRequest(w, r)
	if !ok {
		return
	}
	reason := strings.TrimSpace(body.Reason)
	if reason == "" {
		reason = strings.TrimSpace(r.URL.Query().Get("reason"))
	}
	if len(reason) > maxRevokeReasonLen {
		httputil.WriteError(w, http.StatusBadRequest, "reason_too_long", "reason must be at most 512 characters")
		return
	}
	result, err := h.svc.RevokeAccount(r.Context(), service.RevokeAccountRequest{ID: id, WorkspaceID: workspaceID, Reason: reason})
	if err != nil {
		h.record(r, "account_revoke_failed", map[string]string{"account_id": id.String(), "error": err.Error()})
		writeServiceError(w, err)
		return
	}
	h.record(r, "account_revoked", map[string]string{"account_id": id.String()})
	httputil.WriteJSON(w, http.StatusOK, result)
}
