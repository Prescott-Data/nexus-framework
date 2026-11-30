package usecase

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"

	"github.com/Prescott-Data/nexus-framework/nexus-gateway/pkg/broker"
	"github.com/Prescott-Data/nexus-framework/nexus-gateway/pkg/logging"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	openapi_types "github.com/oapi-codegen/runtime/types"
)

// A workspace's accounts with its providers (#130), forwarded to the broker:
//
//	GET    /v1/accounts?workspace_id=&provider_name=
//	PATCH  /v1/accounts/{accountID}   {"is_default": true} and/or {"label": "..."}
//	DELETE /v1/accounts/{accountID}   ?workspace_id=&reason=  (or the same in a JSON body)
//
// The broker decides and the gateway relays its answer as it is, status and
// body, so a caller sees the broker's error codes (subject_mismatch,
// account_not_found, account_revoked, ...). Subject headers reach the broker
// with every call, as for the token routes. Labels (usually email addresses)
// are never logged.

// maxAccountBody caps a PATCH or DELETE body; it carries a flag and short strings.
const maxAccountBody = 4 << 10

// relay writes the broker's response through, or 502 when the broker could not
// be reached.
func relay(w http.ResponseWriter, r *http.Request, event string, status int, body []byte, err error) {
	if err != nil {
		logging.Error(r.Context(), event+".broker_error", map[string]any{"error": err.Error()})
		writeError(w, http.StatusBadGateway, "broker_unavailable", "broker request failed", nil)
		return
	}
	logging.Info(r.Context(), event+".done", map[string]any{"status": status})
	if len(bytes.TrimSpace(body)) == 0 {
		w.WriteHeader(status)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

func accountIDParam(w http.ResponseWriter, r *http.Request) (openapi_types.UUID, bool) {
	id, err := uuid.Parse(strings.TrimSpace(chi.URLParam(r, "accountID")))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_account_id", "account id must be a UUID", nil)
		return openapi_types.UUID{}, false
	}
	return id, true
}

// readAccountBody reads an optional, bounded JSON body. An unreadable or
// oversized one is refused, not dropped: it may carry workspace_id.
func readAccountBody(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	if r.Body == nil {
		return nil, true
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxAccountBody+1))
	if err != nil || len(raw) > maxAccountBody {
		writeError(w, http.StatusBadRequest, "invalid_body", "could not read request body", nil)
		return nil, false
	}
	return raw, true
}

// ListAccounts handles GET /v1/accounts.
func (h *Handler) ListAccounts(w http.ResponseWriter, r *http.Request) {
	workspaceID := strings.TrimSpace(r.URL.Query().Get("workspace_id"))
	if workspaceID == "" {
		writeError(w, http.StatusBadRequest, "missing_fields", "missing workspace_id", nil)
		return
	}
	params := &broker.GetAccountsParams{WorkspaceId: workspaceID}
	if p := strings.TrimSpace(r.URL.Query().Get("provider_name")); p != "" {
		params.ProviderName = &p
	}
	resp, err := h.brokerClient.GetAccountsWithResponse(r.Context(), params)
	if err != nil {
		relay(w, r, "list_accounts", 0, nil, err)
		return
	}
	relay(w, r, "list_accounts", resp.StatusCode(), resp.Body, nil)
}

// UpdateAccount handles PATCH /v1/accounts/{accountID}. The body goes to the
// broker as the caller sent it, once it is known to be one JSON object.
func (h *Handler) UpdateAccount(w http.ResponseWriter, r *http.Request) {
	id, ok := accountIDParam(w, r)
	if !ok {
		return
	}
	raw, ok := readAccountBody(w, r)
	if !ok {
		return
	}
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(raw, &probe); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", "request body must be a JSON object", nil)
		return
	}
	resp, err := h.brokerClient.PatchAccountsAccountIDWithBodyWithResponse(r.Context(), id, "application/json", bytes.NewReader(raw))
	if err != nil {
		relay(w, r, "update_account", 0, nil, err)
		return
	}
	relay(w, r, "update_account", resp.StatusCode(), resp.Body, nil)
}

// RevokeAccount handles DELETE /v1/accounts/{accountID}.
func (h *Handler) RevokeAccount(w http.ResponseWriter, r *http.Request) {
	id, ok := accountIDParam(w, r)
	if !ok {
		return
	}
	raw, ok := readAccountBody(w, r)
	if !ok {
		return
	}
	var body revokeRequestBody
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, &body); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_json", "request body must be a JSON object", nil)
			return
		}
	}
	params := &broker.DeleteAccountsAccountIDParams{}
	ws := strings.TrimSpace(body.WorkspaceID)
	if ws == "" {
		ws = strings.TrimSpace(r.URL.Query().Get("workspace_id"))
	}
	if ws != "" {
		params.WorkspaceId = &ws
	}
	reason := strings.TrimSpace(body.Reason)
	if reason == "" {
		reason = strings.TrimSpace(r.URL.Query().Get("reason"))
	}
	if reason != "" {
		params.Reason = &reason
	}
	resp, err := h.brokerClient.DeleteAccountsAccountIDWithResponse(r.Context(), id, params)
	if err != nil {
		relay(w, r, "revoke_account", 0, nil, err)
		return
	}
	relay(w, r, "revoke_account", resp.StatusCode(), resp.Body, nil)
}
