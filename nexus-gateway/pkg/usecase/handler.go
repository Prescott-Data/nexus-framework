package usecase

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	gwmiddleware "github.com/Prescott-Data/nexus-framework/nexus-gateway/pkg/middleware"
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/Prescott-Data/nexus-framework/nexus-gateway/pkg/broker"
	"github.com/Prescott-Data/nexus-framework/nexus-gateway/pkg/logging"
)

// Structured error codes for HTTP responses
var (
	ErrInvalidJSON           = errors.New("invalid_json")
	ErrMissingFields         = errors.New("missing_fields")
	ErrInvalidState          = errors.New("invalid_state")
	ErrBrokerUnavailable     = errors.New("broker_unavailable")
	ErrBrokerInvalidResponse = errors.New("broker_invalid_response")
	ErrProviderNotFound      = errors.New("provider_not_found")
	ErrProviderAmbiguous     = errors.New("provider_ambiguous")
)

// BrokerStatusError is a non-200 answer from the broker. Body is the broker's
// own error, relayed to the caller for a 4xx so it can tell what it got wrong.
type BrokerStatusError struct {
	Status int
	Body   []byte
}

func (e *BrokerStatusError) Error() string { return fmt.Sprintf("broker status %d", e.Status) }

// writeJSON marshals v to JSON and writes it to w with the given status code.
// Marshalling happens before any bytes are written to w, so a 500 can still be
// sent if encoding fails.
// brokerToken is a token response as the broker sent it. The broker's response is the
// contract (TokenResponse allows additional properties): re-encoding it through the
// generated struct dropped api_base_url, expires_at, expires_in and scope. The typed
// value is only a fallback for a body that is not a JSON object.
func brokerToken(body []byte, typed any) map[string]any {
	var token map[string]any
	if err := json.Unmarshal(body, &token); err == nil && token != nil {
		return token
	}
	data, _ := json.Marshal(typed)
	_ = json.Unmarshal(data, &token)
	return token
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	data, err := json.Marshal(v)
	if err != nil {
		http.Error(w, `{"error":"internal server error"}`, http.StatusInternalServerError)
		logging.Error(context.Background(), "writeJSON.marshal_failed", map[string]any{"error": err.Error()})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

// writeError writes a structured error body
func writeError(w http.ResponseWriter, status int, code, message string, fields map[string]any) {
	body := map[string]any{
		"error":   code,
		"message": message,
	}
	for k, v := range fields {
		body[k] = v
	}
	writeJSON(w, status, body)
}

type Handler struct {
	brokerBaseURL string
	stateKey      []byte
	brokerClient  *broker.ClientWithResponses
	providerCache map[string]providerCacheEntry
	cacheMu       sync.RWMutex
	brokerAPIKey  string
	httpClient    *http.Client
}

type providerCacheEntry struct {
	providerID string
	expiresAt  time.Time
}

func NewHandler(brokerBaseURL string, stateKey []byte, httpClient *http.Client) *Handler {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}

	baseURL := strings.TrimRight(brokerBaseURL, "/")
	apiKey := strings.TrimSpace(getEnv("BROKER_API_KEY", ""))

	// Create the generated client
	client, err := broker.NewClientWithResponses(baseURL,
		broker.WithHTTPClient(httpClient),
		broker.WithRequestEditorFn(func(ctx context.Context, req *http.Request) error {
			if apiKey != "" {
				req.Header.Set("X-API-Key", apiKey)
			}
			// Whose credential this is for travels to the broker, which decides.
			gwmiddleware.ForwardSubject(ctx, req)
			return nil
		}),
	)
	if err != nil {
		// Should only happen if URL is invalid, but NewClient doesn't return error often.
		// We panic here because a bad base URL is a startup config error.
		panic(fmt.Errorf("failed to create broker client: %w", err))
	}

	return &Handler{
		brokerBaseURL: baseURL,
		stateKey:      stateKey,
		brokerClient:  client,
		httpClient:    httpClient,
		providerCache: make(map[string]providerCacheEntry),
		brokerAPIKey:  apiKey,
	}
}

func getEnv(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

// requestConnectionRequest is input for initiating a connection
type requestConnectionRequest struct {
	UserID       string   `json:"user_id"`
	ProviderID   string   `json:"provider_id,omitempty"`
	ProviderName string   `json:"provider_name,omitempty"`
	Scopes       []string `json:"scopes"`
	ReturnURL    string   `json:"return_url"`
	Action       string   `json:"action"`
	Prompt       string   `json:"prompt,omitempty"`
	AccountID    string   `json:"account_id,omitempty"`
}

// requestConnectionResponse mirrors broker consentSpec plus connection_id
type requestConnectionResponse struct {
	AuthURL      string   `json:"authUrl"`
	State        string   `json:"state"`
	Scopes       []string `json:"scopes"`
	ProviderID   string   `json:"provider_id"`
	ConnectionID string   `json:"connection_id"`
}

// Core I/O types for reuse in HTTP and gRPC

type RequestConnectionInput struct {
	UserID       string
	ProviderID   string
	ProviderName string
	Scopes       []string
	ReturnURL    string
	Action       string
	// Prompt: OIDC prompt values; select_account shows the provider's account
	// chooser. AccountID: an account of the workspace's to reconnect (#130).
	Prompt    string
	AccountID string
}

// ErrInvalidAccountID is an account_id that isn't a UUID.
var ErrInvalidAccountID = errors.New("account_id must be a UUID")

type RequestConnectionOutput struct {
	AuthURL      string
	State        string
	Scopes       []string
	ProviderID   string
	ConnectionID string
}

// RequestConnectionCore performs the broker call and state validation.
func (h *Handler) RequestConnectionCore(ctx context.Context, in RequestConnectionInput) (RequestConnectionOutput, error) {
	logging.Info(ctx, "request_connection.core_start", map[string]any{
		"provider_id":   in.ProviderID,
		"provider_name": in.ProviderName,
		"scopes":        in.Scopes,
		"return_url":    in.ReturnURL,
		"user_id":       in.UserID,
	})

	// Resolve provider_id when only provider_name is provided
	providerID := strings.TrimSpace(in.ProviderID)
	if providerID == "" {
		if strings.TrimSpace(in.ProviderName) == "" {
			return RequestConnectionOutput{}, fmt.Errorf("%w: provider_id or provider_name is required", ErrMissingFields)
		}
		id, err := h.resolveProviderID(ctx, in.ProviderName)
		if err != nil {
			return RequestConnectionOutput{}, err
		}
		providerID = id
	}

	// Azure guidance log (non-mutating)
	if strings.Contains(strings.ToLower(strings.TrimSpace(in.ProviderName)), "azure") || strings.Contains(strings.ToLower(in.ProviderID), "azure") {
		baseOnly := true
		for _, s := range in.Scopes {
			ls := strings.ToLower(strings.TrimSpace(s))
			if ls != "openid" && ls != "email" && ls != "profile" && ls != "offline_access" {
				baseOnly = false
				break
			}
		}
		if baseOnly {
			logging.Info(ctx, "azure_scopes.missing_resource_scope", map[string]any{
				"hint":   "Add a resource scope like User.Read for Azure v2",
				"scopes": in.Scopes,
			})
		}
	}

	// Call Broker using generated client
	reqBody := broker.ConsentSpecRequest{
		WorkspaceId: in.UserID,
		ProviderId:  &providerID,
		Scopes:      &in.Scopes,
		ReturnUrl:   in.ReturnURL,
	}
	if p := strings.TrimSpace(in.Prompt); p != "" {
		reqBody.Prompt = &p
	}
	if a := strings.TrimSpace(in.AccountID); a != "" {
		id, err := uuid.Parse(a)
		if err != nil {
			return RequestConnectionOutput{}, ErrInvalidAccountID
		}
		reqBody.AccountId = &id
	}

	resp, err := h.brokerClient.PostAuthConsentSpecWithResponse(ctx, reqBody)
	if err != nil {
		logging.Error(ctx, "request_connection.core_broker_error", map[string]any{"error": err.Error()})
		return RequestConnectionOutput{}, fmt.Errorf("%w: %v", ErrBrokerUnavailable, err)
	}

	if resp.StatusCode() != http.StatusOK {
		logging.Error(ctx, "request_connection.core_broker_status", map[string]any{"status": resp.StatusCode()})
		return RequestConnectionOutput{}, &BrokerStatusError{Status: resp.StatusCode(), Body: resp.Body}
	}

	if resp.JSON200 == nil {
		logging.Error(ctx, "request_connection.core_empty_response", nil)
		return RequestConnectionOutput{}, fmt.Errorf("%w: empty response", ErrBrokerInvalidResponse)
	}
	spec := resp.JSON200

	// The generated struct fields might be pointers if nullable in YAML.
	// In our YAML, they are strings (not nullable). oapi-codegen usually generates pointers for optional fields.
	// Checking yaml: fields are not 'required' in the response schema?
	// Wait, in openapi.yaml ConsentSpecResponse fields were NOT marked required explicitly in the schema object,
	// so they will likely be pointers.
	// Let's handle pointers safely.

	state := ""
	if spec.State != nil {
		state = *spec.State
	}

	authURL := ""
	if spec.AuthUrl != nil {
		authURL = *spec.AuthUrl
	}

	connectionID, err := VerifyAndExtractConnectionID(h.stateKey, state)
	if err != nil {
		logging.Error(ctx, "request_connection.core_state_invalid", map[string]any{"error": err.Error()})
		return RequestConnectionOutput{}, fmt.Errorf("%w: %v", ErrInvalidState, err)
	}

	var scopes []string
	if spec.Scopes != nil {
		scopes = *spec.Scopes
	}

	var pid string
	if spec.ProviderId != nil {
		pid = *spec.ProviderId
	}

	out := RequestConnectionOutput{
		AuthURL:      authURL,
		State:        state,
		Scopes:       scopes,
		ProviderID:   pid,
		ConnectionID: connectionID,
	}
	logging.Info(ctx, "request_connection.core_success", map[string]any{
		"provider_id":   pid,
		"connection_id": connectionID,
		"auth_url":      logging.RedactQuery(authURL),
	})
	return out, nil
}

// resolveProviderID looks up the provider_id by a human-friendly provider name via the broker.
func (h *Handler) resolveProviderID(ctx context.Context, providerName string) (string, error) {
	name := strings.TrimSpace(providerName)
	if name == "" {
		return "", fmt.Errorf("empty provider_name")
	}

	// Try canonical by-name endpoint
	resp, err := h.brokerClient.GetProvidersByNameNameWithResponse(ctx, name)
	if err == nil && resp.StatusCode() == http.StatusOK && resp.JSON200 != nil && resp.JSON200.Id != nil {
		return *resp.JSON200.Id, nil
	}

	// Fallback: list and filter
	listResp, err := h.brokerClient.GetProvidersWithResponse(ctx)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrBrokerUnavailable, err)
	}
	if listResp.StatusCode() != http.StatusOK {
		return "", &BrokerStatusError{Status: listResp.StatusCode()}
	}
	if listResp.JSON200 == nil {
		return "", fmt.Errorf("%w: empty list", ErrBrokerInvalidResponse)
	}

	lower := strings.ToLower(name)
	var matchedID string
	matches := 0

	for _, p := range *listResp.JSON200 {
		if p.Name != nil && strings.ToLower(strings.TrimSpace(*p.Name)) == lower {
			if p.Id != nil {
				matchedID = *p.Id
				matches++
			}
		}
	}

	if matches == 0 {
		return "", fmt.Errorf("%w: %s", ErrProviderNotFound, name)
	}
	if matches > 1 {
		return "", fmt.Errorf("%w: %s", ErrProviderAmbiguous, name)
	}
	return matchedID, nil
}

// CheckConnectionCore reports a connection's status. It asks the broker's status
// route, which releases no credential and so needs no subject; a broker from
// before 0.7 has none, and its token route is probed instead.
func (h *Handler) CheckConnectionCore(ctx context.Context, connectionID string) (string, error) {
	if status, ok := h.connectionStatus(ctx, connectionID); ok {
		return status, nil
	}
	resp, err := h.brokerClient.GetConnectionsConnectionIDTokenWithResponse(ctx, connectionID)
	if err != nil {
		return "", fmt.Errorf("broker request failed: %w", err)
	}

	status := "pending"
	if resp.StatusCode() == http.StatusOK {
		status = "active"
	} else if resp.StatusCode() >= 400 && resp.StatusCode() < 500 {
		status = "failed"
	}
	return status, nil
}

func (h *Handler) connectionStatus(ctx context.Context, connectionID string) (string, bool) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		h.brokerBaseURL+"/connections/"+url.PathEscape(connectionID)+"/status", nil)
	if err != nil {
		return "", false
	}
	if h.brokerAPIKey != "" {
		req.Header.Set("X-API-Key", h.brokerAPIKey)
	}
	resp, err := h.httpClient.Do(req)
	if err != nil {
		return "", false
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
		var body struct {
			Status string `json:"status"`
		}
		if json.NewDecoder(resp.Body).Decode(&body) != nil || body.Status == "" {
			return "", false
		}
		switch body.Status {
		case "active", "pending":
			// Pending: the person has not finished the consent yet.
			return body.Status, true
		}
		// Failed, attention, revoked, superseded: no wait makes it active.
		return "failed", true
	case http.StatusNotFound:
		var body struct {
			Error string `json:"error"`
		}
		if json.NewDecoder(resp.Body).Decode(&body) == nil && body.Error == "connection_not_found" {
			return "failed", true
		}
	}
	return "", false
}

func (h *Handler) RequestConnection(w http.ResponseWriter, r *http.Request) {
	var req requestConnectionRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", "invalid json", nil)
		return
	}
	if req.ReturnURL == "" || (req.ProviderID == "" && req.ProviderName == "") {
		writeError(w, http.StatusBadRequest, "missing_fields", "return_url and provider are required", nil)
		return
	}

	outCore, err := h.RequestConnectionCore(r.Context(), RequestConnectionInput{
		UserID:       req.UserID,
		ProviderID:   req.ProviderID,
		ProviderName: req.ProviderName,
		Scopes:       req.Scopes,
		ReturnURL:    req.ReturnURL,
		Action:       req.Action,
		Prompt:       req.Prompt,
		AccountID:    req.AccountID,
	})
	if err != nil {
		// Map error types to HTTP statuses
		var be *BrokerStatusError
		switch {
		case errors.Is(err, ErrInvalidAccountID):
			writeError(w, http.StatusBadRequest, "invalid_account_id", "account_id must be a UUID", nil)
			return
		case errors.As(err, &be) && be.Status >= 400 && be.Status < 500 && len(bytes.TrimSpace(be.Body)) > 0:
			// The broker refused the request itself (invalid_prompt,
			// account_not_found, ...): the caller gets its answer, not a 502.
			writeBrokerError(w, be.Status, be.Body)
			return
		case errors.Is(err, ErrInvalidState):
			writeError(w, http.StatusBadRequest, "invalid_state", "state verification failed", nil)
			return
		case errors.Is(err, ErrProviderNotFound):
			writeError(w, http.StatusNotFound, "provider_not_found", "provider not found", map[string]any{"provider_name": req.ProviderName})
			return
		case errors.Is(err, ErrProviderAmbiguous):
			writeError(w, http.StatusConflict, "provider_ambiguous", "multiple providers matched", map[string]any{"provider_name": req.ProviderName})
			return
		case errors.As(err, &be):
			writeError(w, http.StatusBadGateway, "broker_error", fmt.Sprintf("broker returned status %d", be.Status), map[string]any{"status": be.Status})
			return
		case errors.Is(err, ErrBrokerUnavailable):
			writeError(w, http.StatusBadGateway, "broker_unavailable", "broker request failed", nil)
			return
		case errors.Is(err, ErrBrokerInvalidResponse):
			writeError(w, http.StatusBadGateway, "broker_invalid_response", "invalid broker response", nil)
			return
		default:
			writeError(w, http.StatusBadGateway, "upstream_error", err.Error(), nil)
			return
		}
	}

	out := requestConnectionResponse{
		AuthURL:      outCore.AuthURL,
		State:        outCore.State,
		Scopes:       outCore.Scopes,
		ProviderID:   outCore.ProviderID,
		ConnectionID: outCore.ConnectionID,
	}

	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) CheckConnection(w http.ResponseWriter, r *http.Request) {
	connectionID := strings.TrimSpace(strings.TrimPrefix(r.URL.Path, "/v1/check-connection/"))
	if connectionID == "" {
		http.Error(w, "missing connection id", http.StatusBadRequest)
		return
	}

	logging.Info(r.Context(), "check_connection.start", map[string]any{"connection_id": connectionID})
	status, err := h.CheckConnectionCore(r.Context(), connectionID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	logging.Info(r.Context(), "check_connection.result", map[string]any{"connection_id": connectionID, "status": status})

	writeJSON(w, http.StatusOK, map[string]string{"status": status})
}

func (h *Handler) ResolveToken(w http.ResponseWriter, r *http.Request) {
	workspaceID := r.URL.Query().Get("workspace_id")
	providerName := r.URL.Query().Get("provider_name")

	if workspaceID == "" || providerName == "" {
		writeError(w, http.StatusBadRequest, "missing_fields", "missing workspace_id or provider_name", nil)
		return
	}

	logging.Info(r.Context(), "resolve_token.start", map[string]any{"workspace_id": workspaceID, "provider_name": providerName})

	params := &broker.GetConnectionsResolveParams{
		WorkspaceId:  workspaceID,
		ProviderName: providerName,
	}
	// account names one of the workspace's accounts with the provider (id,
	// external id or exact label). It is not logged: a label is usually an
	// email address.
	if account := strings.TrimSpace(r.URL.Query().Get("account")); account != "" {
		params.Account = &account
	}
	resp, err := h.brokerClient.GetConnectionsResolveWithResponse(r.Context(), params)
	if err != nil {
		logging.Error(r.Context(), "resolve_token.broker_error", map[string]any{"error": err.Error()})
		writeError(w, http.StatusBadGateway, "broker_unavailable", "broker request failed", nil)
		return
	}

	if resp.StatusCode() == http.StatusOK && resp.JSON200 != nil {
		logging.Info(r.Context(), "resolve_token.success", map[string]any{"workspace_id": workspaceID, "provider_name": providerName})
		writeJSON(w, http.StatusOK, brokerToken(resp.Body, resp.JSON200))
		return
	}

	if resp.StatusCode() >= 400 {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(resp.StatusCode())
		if resp.Body != nil {
			_, _ = w.Write(resp.Body)
		}
		return
	}

	writeError(w, http.StatusBadGateway, "broker_unexpected_status",
		fmt.Sprintf("broker returned unexpected status %d", resp.StatusCode()), nil)
}

func (h *Handler) GetToken(w http.ResponseWriter, r *http.Request) {
	connectionID := strings.TrimSpace(strings.TrimPrefix(r.URL.Path, "/v1/token/"))
	if connectionID == "" {
		writeError(w, http.StatusBadRequest, "missing_fields", "missing connection id", nil)
		return
	}

	logging.Info(r.Context(), "get_token.start", map[string]any{"connection_id": connectionID})

	// Using generated client
	resp, err := h.brokerClient.GetConnectionsConnectionIDTokenWithResponse(r.Context(), connectionID)
	if err != nil {
		logging.Error(r.Context(), "get_token.broker_error", map[string]any{"error": err.Error()})
		writeError(w, http.StatusBadGateway, "broker_unavailable", "broker request failed", nil)
		return
	}

	logging.Info(r.Context(), "get_token.proxy", map[string]any{"connection_id": connectionID, "status": resp.StatusCode()})

	if resp.StatusCode() == http.StatusOK && resp.JSON200 != nil {
		writeJSON(w, http.StatusOK, brokerToken(resp.Body, resp.JSON200))
		return
	}

	// Forward the broker's error body, not just its status. The broker
	// distinguishes a revoked connection (410 connection_revoked, terminal —
	// stop retrying and reconnect) from a merely inactive one (400
	// connection_not_active), and that distinction is only in the body.
	writeBrokerError(w, resp.StatusCode(), resp.Body)
}

// writeBrokerError forwards a non-success broker response to the caller with
// its JSON error body intact, falling back to a bare status when the broker
// sent no body. Error codes such as connection_revoked are part of the public
// API contract, so dropping the body here would make the gateway's 4xx
// responses unactionable.
func writeBrokerError(w http.ResponseWriter, status int, body []byte) {
	if len(bytes.TrimSpace(body)) > 0 {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write(body)
		return
	}
	w.WriteHeader(status)
}

// GetTokenCore fetches the decrypted token JSON from the broker and returns it as a generic map.
func (h *Handler) GetTokenCore(ctx context.Context, connectionID string) (map[string]any, int, error) {
	result, status, _, err := h.getTokenRaw(ctx, connectionID)
	return result, status, err
}

// getTokenRaw is GetTokenCore plus the broker's raw response body, which HTTP
// callers forward so broker error codes survive the hop.
func (h *Handler) getTokenRaw(ctx context.Context, connectionID string) (map[string]any, int, []byte, error) {
	resp, err := h.brokerClient.GetConnectionsConnectionIDTokenWithResponse(ctx, connectionID)
	if err != nil {
		return nil, http.StatusBadGateway, nil, fmt.Errorf("broker request failed: %w", err)
	}

	if resp.StatusCode() != http.StatusOK {
		return nil, resp.StatusCode(), resp.Body, nil
	}

	if resp.JSON200 == nil {
		return nil, resp.StatusCode(), resp.Body, fmt.Errorf("empty response")
	}

	return brokerToken(resp.Body, resp.JSON200), http.StatusOK, resp.Body, nil
}

// RefreshConnectionCore forces a token refresh via the broker.
func (h *Handler) RefreshConnectionCore(ctx context.Context, connectionID string) (map[string]any, int, error) {
	result, status, _, err := h.refreshConnectionRaw(ctx, connectionID)
	return result, status, err
}

// refreshConnectionRaw is RefreshConnectionCore plus the broker's raw response
// body, so the HTTP handler can forward broker error codes verbatim.
func (h *Handler) refreshConnectionRaw(ctx context.Context, connectionID string) (map[string]any, int, []byte, error) {
	resp, err := h.brokerClient.PostConnectionsConnectionIDRefreshWithResponse(ctx, connectionID)
	if err != nil {
		return nil, http.StatusBadGateway, nil, fmt.Errorf("broker request failed: %w", err)
	}

	if resp.StatusCode() != http.StatusOK {
		return nil, resp.StatusCode(), resp.Body, nil
	}

	if resp.JSON200 == nil {
		return nil, resp.StatusCode(), resp.Body, fmt.Errorf("empty response")
	}

	return brokerToken(resp.Body, resp.JSON200), http.StatusOK, resp.Body, nil
}

func (h *Handler) RefreshConnection(w http.ResponseWriter, r *http.Request) {
	connectionID := strings.TrimSpace(strings.TrimPrefix(r.URL.Path, "/v1/refresh/"))
	if connectionID == "" {
		writeError(w, http.StatusBadRequest, "missing_fields", "missing connection id", nil)
		return
	}

	logging.Info(r.Context(), "refresh_connection.start", map[string]any{"connection_id": connectionID})

	tokenMap, status, brokerBody, err := h.refreshConnectionRaw(r.Context(), connectionID)
	if err != nil {
		logging.Error(r.Context(), "refresh_connection.broker_error", map[string]any{"error": err.Error()})
		writeError(w, status, "broker_unavailable", "broker request failed", nil)
		return
	}

	if status != http.StatusOK {
		logging.Error(r.Context(), "refresh_connection.broker_status", map[string]any{"status": status})
		writeBrokerError(w, status, brokerBody)
		return
	}

	logging.Info(r.Context(), "refresh_connection.success", map[string]any{"connection_id": connectionID})
	writeJSON(w, http.StatusOK, tokenMap)
}

// RevokeConnectionInput describes a revocation forwarded to the broker.
type RevokeConnectionInput struct {
	ConnectionID string
	WorkspaceID  string
	Reason       string
}

// RevokeConnectionCore forwards a revocation to the broker and returns the
// broker's result verbatim. The gateway does not interpret the outcome: the
// distinction between "destroyed locally" and "revoked at the provider" must
// reach the caller intact.
func (h *Handler) RevokeConnectionCore(ctx context.Context, in RevokeConnectionInput) (map[string]any, int, error) {
	result, status, _, err := h.revokeConnectionRaw(ctx, in)
	return result, status, err
}

// revokeConnectionRaw is RevokeConnectionCore plus the broker's raw response
// body, so the HTTP handler can forward broker error codes verbatim.
func (h *Handler) revokeConnectionRaw(ctx context.Context, in RevokeConnectionInput) (map[string]any, int, []byte, error) {
	connectionID, err := uuid.Parse(strings.TrimSpace(in.ConnectionID))
	if err != nil {
		return nil, http.StatusBadRequest, nil, fmt.Errorf("%w: connection_id must be a UUID", ErrMissingFields)
	}

	params := &broker.RevokeConnectionParams{}
	if ws := strings.TrimSpace(in.WorkspaceID); ws != "" {
		params.WorkspaceId = &ws
	}
	if reason := strings.TrimSpace(in.Reason); reason != "" {
		params.Reason = &reason
	}

	resp, err := h.brokerClient.RevokeConnectionWithResponse(ctx, connectionID, params, broker.RevokeConnectionJSONRequestBody{})
	if err != nil {
		return nil, http.StatusBadGateway, nil, fmt.Errorf("broker request failed: %w", err)
	}

	if resp.StatusCode() != http.StatusOK {
		return nil, resp.StatusCode(), resp.Body, nil
	}

	if resp.JSON200 == nil {
		return nil, resp.StatusCode(), resp.Body, fmt.Errorf("empty response")
	}

	data, _ := json.Marshal(resp.JSON200)
	var result map[string]any
	_ = json.Unmarshal(data, &result)

	return result, http.StatusOK, resp.Body, nil
}

// revokeRequestBody mirrors the broker's optional revoke body. The gateway
// accepts the same shape so a client that sends workspace_id/reason in JSON —
// which the API documentation and the broker both allow — is not silently
// stripped of both on the way through.
type revokeRequestBody struct {
	Reason      string `json:"reason,omitempty"`
	WorkspaceID string `json:"workspace_id,omitempty"`
}

// maxRevokeBody caps the revoke request body; it carries two short strings.
const maxRevokeBody = 4 << 10

// RevokeConnection handles DELETE /v1/connections/{connectionID}
func (h *Handler) RevokeConnection(w http.ResponseWriter, r *http.Request) {
	connectionID := strings.TrimSpace(chi.URLParam(r, "connectionID"))
	if connectionID == "" {
		writeError(w, http.StatusBadRequest, "missing_fields", "missing connection id", nil)
		return
	}

	var body revokeRequestBody
	if r.Body != nil {
		raw, readErr := io.ReadAll(io.LimitReader(r.Body, maxRevokeBody))
		if readErr != nil {
			writeError(w, http.StatusBadRequest, "invalid_body", "could not read request body", nil)
			return
		}
		if len(strings.TrimSpace(string(raw))) > 0 {
			if err := json.Unmarshal(raw, &body); err != nil {
				writeError(w, http.StatusBadRequest, "invalid_json", "request body must be a JSON object", nil)
				return
			}
		}
	}

	workspaceID := strings.TrimSpace(body.WorkspaceID)
	if workspaceID == "" {
		workspaceID = r.URL.Query().Get("workspace_id")
	}
	reason := strings.TrimSpace(body.Reason)
	if reason == "" {
		reason = r.URL.Query().Get("reason")
	}

	logging.Info(r.Context(), "revoke_connection.start", map[string]any{"connection_id": connectionID})

	result, status, brokerBody, err := h.revokeConnectionRaw(r.Context(), RevokeConnectionInput{
		ConnectionID: connectionID,
		WorkspaceID:  workspaceID,
		Reason:       reason,
	})
	if err != nil {
		if errors.Is(err, ErrMissingFields) {
			writeError(w, http.StatusBadRequest, "invalid_connection_id", "connection_id must be a UUID", nil)
			return
		}
		logging.Error(r.Context(), "revoke_connection.broker_error", map[string]any{"error": err.Error()})
		writeError(w, status, "broker_unavailable", "broker request failed", nil)
		return
	}

	if status != http.StatusOK {
		logging.Error(r.Context(), "revoke_connection.broker_status", map[string]any{"status": status})
		writeBrokerError(w, status, brokerBody)
		return
	}

	logging.Info(r.Context(), "revoke_connection.success", map[string]any{
		"connection_id":    connectionID,
		"provider_revoked": result["provider_revoked"],
	})
	writeJSON(w, http.StatusOK, result)
}

// GetProvidersCore fetches provider metadata from the broker
func (h *Handler) GetProvidersCore(ctx context.Context) (map[string]any, error) {
	resp, err := h.brokerClient.GetProvidersMetadataWithResponse(ctx)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrBrokerUnavailable, err)
	}

	if resp.StatusCode() != http.StatusOK {
		return nil, &BrokerStatusError{Status: resp.StatusCode()}
	}

	if resp.JSON200 == nil {
		return nil, fmt.Errorf("%w: empty response", ErrBrokerInvalidResponse)
	}

	// The generated type MetadataResponse is already a map[string]... structure
	// defined as AdditionalProperties in YAML.
	// oapi-codegen generates: type MetadataResponse map[string]map[string]interface{}
	// Wait, the YAML says:
	// MetadataResponse:
	//   additionalProperties:
	//     type: object
	//     additionalProperties: ...
	// So `resp.JSON200` should be `*MetadataResponse`.
	// We can cast it or marshal/unmarshal if types don't align exactly with map[string]any.
	// Since `MetadataResponse` IS a map type in Go (usually), let's see.
	// Ideally we return the struct, but the signature here asks for map[string]any.

	// Let's marshal/unmarshal to be safe and generic
	data, _ := json.Marshal(resp.JSON200)
	var metadata map[string]any
	_ = json.Unmarshal(data, &metadata)

	return metadata, nil
}

func (h *Handler) GetProviders(w http.ResponseWriter, r *http.Request) {
	logging.Info(r.Context(), "get_providers.start", nil)
	metadata, err := h.GetProvidersCore(r.Context())
	if err != nil {
		var be *BrokerStatusError
		if errors.As(err, &be) {
			writeError(w, http.StatusBadGateway, "broker_error", fmt.Sprintf("broker returned status %d", be.Status), map[string]any{"status": be.Status})
			return
		}
		writeError(w, http.StatusBadGateway, "broker_unavailable", "failed to fetch providers", map[string]any{"error": err.Error()})
		return
	}

	writeJSON(w, http.StatusOK, metadata)
}

// CreateProvider registers a new provider via the broker
func (h *Handler) CreateProvider(w http.ResponseWriter, r *http.Request) {
	logging.Info(r.Context(), "create_provider.start", nil)

	var body broker.PostProvidersJSONRequestBody
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", "invalid json body", nil)
		return
	}

	resp, err := h.brokerClient.PostProvidersWithResponse(r.Context(), body)
	if err != nil {
		logging.Error(r.Context(), "create_provider.broker_error", map[string]any{"error": err.Error()})
		writeError(w, http.StatusBadGateway, "broker_unavailable", "broker request failed", nil)
		return
	}

	if resp.StatusCode() != http.StatusCreated && resp.StatusCode() != http.StatusOK {
		// Parse the broker's error response
		var brokerError struct {
			Error   string `json:"error"`
			Message string `json:"message"`
		}

		var errCode, errMsg string

		if resp.Body != nil && len(resp.Body) > 0 {
			// Try to parse as JSON first
			if err := json.Unmarshal(resp.Body, &brokerError); err == nil {
				errCode = brokerError.Error
				errMsg = brokerError.Message
			} else {
				// Fall back to raw body if not JSON
				errCode = "broker_error"
				errMsg = string(resp.Body)
			}
		} else {
			errCode = "broker_error"
			errMsg = fmt.Sprintf("broker returned status %d", resp.StatusCode())
		}

		logging.Error(r.Context(), "create_provider.broker_error", map[string]any{
			"status":  resp.StatusCode(),
			"error":   errCode,
			"message": errMsg,
		})

		writeError(w, resp.StatusCode(), errCode, errMsg, nil)
		return
	}

	if resp.JSON201 != nil {
		writeJSON(w, http.StatusCreated, resp.JSON201)
	} else {
		w.WriteHeader(http.StatusCreated)
	}
}

// GetProvider retrieves a single provider profile by ID
func (h *Handler) GetProvider(w http.ResponseWriter, r *http.Request) {
	idStr := chi.URLParam(r, "id")
	providerID, err := uuid.Parse(idStr)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_id", "invalid provider id", nil)
		return
	}

	logging.Info(r.Context(), "get_provider.start", map[string]any{"id": idStr})

	resp, err := h.brokerClient.GetProvidersIdWithResponse(r.Context(), providerID)
	if err != nil {
		logging.Error(r.Context(), "get_provider.broker_error", map[string]any{"error": err.Error()})
		writeError(w, http.StatusBadGateway, "broker_unavailable", "broker request failed", nil)
		return
	}

	if resp.StatusCode() != http.StatusOK {
		w.WriteHeader(resp.StatusCode())
		return
	}

	if resp.JSON200 != nil {
		writeJSON(w, http.StatusOK, resp.JSON200)
	} else {
		w.WriteHeader(http.StatusOK)
	}
}

// UpdateProvider updates an existing provider by ID
func (h *Handler) UpdateProvider(w http.ResponseWriter, r *http.Request) {
	idStr := chi.URLParam(r, "id")
	providerID, err := uuid.Parse(idStr)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_id", "invalid provider id", nil)
		return
	}

	logging.Info(r.Context(), "update_provider.start", map[string]any{"id": idStr})

	var body broker.PutProvidersIdJSONRequestBody
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", "invalid json body", nil)
		return
	}

	resp, err := h.brokerClient.PutProvidersIdWithResponse(r.Context(), providerID, body)
	if err != nil {
		logging.Error(r.Context(), "update_provider.broker_error", map[string]any{"error": err.Error()})
		writeError(w, http.StatusBadGateway, "broker_unavailable", "broker request failed", nil)
		return
	}

	if resp.StatusCode() != http.StatusOK {
		w.WriteHeader(resp.StatusCode())
		return
	}

	w.WriteHeader(http.StatusOK)
}

// PatchProvider updates specific fields of a provider by ID
func (h *Handler) PatchProvider(w http.ResponseWriter, r *http.Request) {
	idStr := chi.URLParam(r, "id")
	providerID, err := uuid.Parse(idStr)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_id", "invalid provider id", nil)
		return
	}

	logging.Info(r.Context(), "patch_provider.start", map[string]any{"id": idStr})

	var body broker.PatchProvidersIdJSONRequestBody
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", "invalid json body", nil)
		return
	}

	resp, err := h.brokerClient.PatchProvidersIdWithResponse(r.Context(), providerID, body)
	if err != nil {
		logging.Error(r.Context(), "patch_provider.broker_error", map[string]any{"error": err.Error()})
		writeError(w, http.StatusBadGateway, "broker_unavailable", "broker request failed", nil)
		return
	}

	if resp.StatusCode() != http.StatusOK {
		logging.Error(r.Context(), "patch_provider.broker_status", map[string]any{
			"status": resp.StatusCode(),
			"body":   string(resp.Body),
		})
		w.WriteHeader(resp.StatusCode())
		return
	}

	w.WriteHeader(http.StatusOK)
}

// DeleteProvider deletes a provider by ID
func (h *Handler) DeleteProvider(w http.ResponseWriter, r *http.Request) {
	idStr := chi.URLParam(r, "id")
	providerID, err := uuid.Parse(idStr)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_id", "invalid provider id", nil)
		return
	}

	logging.Info(r.Context(), "delete_provider.start", map[string]any{"id": idStr})

	resp, err := h.brokerClient.DeleteProvidersIdWithResponse(r.Context(), providerID)
	if err != nil {
		logging.Error(r.Context(), "delete_provider.broker_error", map[string]any{"error": err.Error()})
		writeError(w, http.StatusBadGateway, "broker_unavailable", "broker request failed", nil)
		return
	}

	if resp.StatusCode() != http.StatusOK {
		w.WriteHeader(resp.StatusCode())
		return
	}

	w.WriteHeader(http.StatusOK)
}

// CaptureSchema proxies GET /v1/capture-schema?state=<token> to the broker's
// /auth/capture-schema endpoint, returning the credential field schema for
// api_key / basic_auth providers.
func (h *Handler) CaptureSchema(w http.ResponseWriter, r *http.Request) {
	target, err := url.Parse(h.brokerBaseURL)
	if err != nil {
		logging.Error(r.Context(), "capture_schema.parse_error", map[string]any{"error": err.Error()})
		http.Error(w, "invalid broker url", http.StatusInternalServerError)
		return
	}

	proxy := httputil.NewSingleHostReverseProxy(target)
	originalDirector := proxy.Director
	proxy.Director = func(req *http.Request) {
		originalDirector(req)
		req.URL.Path = "/auth/capture-schema"
		req.Host = target.Host
	}

	logging.Info(r.Context(), "capture_schema.start", map[string]any{"query": r.URL.RawQuery})
	proxy.ServeHTTP(w, r)
}

// CaptureCredential proxies POST /v1/capture-credential to the broker's
// /auth/capture-credential endpoint. The broker responds with a 302 redirect
// to the return_url containing ?status=success&connection_id=<id>. This handler
// intercepts that redirect and returns the connection_id as JSON so the client
// never needs to talk to the broker directly.
func (h *Handler) CaptureCredential(w http.ResponseWriter, r *http.Request) {
	brokerURL := h.brokerBaseURL + "/auth/capture-credential"

	body, err := io.ReadAll(r.Body)
	if err != nil {
		writeError(w, http.StatusBadRequest, "read_error", "failed to read request body", nil)
		return
	}

	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, brokerURL, bytes.NewReader(body))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "request_error", "failed to build broker request", nil)
		return
	}
	req.Header.Set("Content-Type", "application/json")
	if h.brokerAPIKey != "" {
		req.Header.Set("X-API-Key", h.brokerAPIKey)
	}

	// Use a client that does NOT follow redirects so we can inspect the 302
	noRedirectClient := &http.Client{
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	logging.Info(r.Context(), "capture_credential.start", nil)

	resp, err := noRedirectClient.Do(req)
	if err != nil {
		logging.Error(r.Context(), "capture_credential.broker_error", map[string]any{"error": err.Error()})
		writeError(w, http.StatusBadGateway, "broker_unavailable", "broker request failed", nil)
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusFound {
		respBody, _ := io.ReadAll(resp.Body)
		logging.Error(r.Context(), "capture_credential.unexpected_status", map[string]any{
			"status": resp.StatusCode,
			"body":   string(respBody),
		})
		writeError(w, http.StatusBadGateway, "broker_error", string(respBody), nil)
		return
	}

	location := resp.Header.Get("Location")
	if location == "" {
		writeError(w, http.StatusBadGateway, "broker_error", "missing redirect location", nil)
		return
	}

	parsed, err := url.Parse(location)
	if err != nil {
		writeError(w, http.StatusBadGateway, "broker_error", "invalid redirect location", nil)
		return
	}

	connectionID := parsed.Query().Get("connection_id")
	status := parsed.Query().Get("status")

	logging.Info(r.Context(), "capture_credential.success", map[string]any{
		"connection_id": connectionID,
		"status":        status,
	})

	writeJSON(w, http.StatusOK, map[string]any{
		"connection_id": connectionID,
		"status":        status,
		"redirect_url":  location,
	})
}

// ProxyCallback forwards the OAuth callback to the Broker
func (h *Handler) ProxyCallback(w http.ResponseWriter, r *http.Request) {
	// We construct a target URL to the Broker's callback endpoint
	target, err := url.Parse(h.brokerBaseURL)
	if err != nil {
		logging.Error(r.Context(), "proxy_callback.parse_error", map[string]any{"error": err.Error()})
		http.Error(w, "invalid broker url", http.StatusInternalServerError)
		return
	}

	// Create reverse proxy
	proxy := httputil.NewSingleHostReverseProxy(target)

	// Update the director to set the correct path
	originalDirector := proxy.Director
	proxy.Director = func(req *http.Request) {
		originalDirector(req)
		req.URL.Path = "/auth/callback" // Force path to broker's callback
		req.Host = target.Host          // Set host header to broker's host

		// Pass query params (code, state) as is
		// originalDirector already copies URL, so query params are preserved
	}

	// Logging
	logging.Info(r.Context(), "proxy_callback.start", map[string]any{
		"path":  r.URL.Path,
		"query": r.URL.RawQuery,
	})

	proxy.ServeHTTP(w, r)
}
