package usecase

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Prescott-Data/nexus-framework/nexus-gateway/pkg/broker"
)

// consentBroker answers /auth/consent-spec with status and body (or, for a 200,
// a signed state), recording the request it got.
func consentBroker(t *testing.T, key []byte, status int, body string, got *broker.ConsentSpecRequest) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/auth/consent-spec" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewDecoder(r.Body).Decode(got)
		w.Header().Set("Content-Type", "application/json")
		if status != http.StatusOK {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
			return
		}
		state := generateState(key, got.WorkspaceId, *got.ProviderId, "conn-1")
		_ = json.NewEncoder(w).Encode(broker.ConsentSpecResponse{AuthUrl: ptr("https://p.example/auth"), State: &state})
	}))
	t.Cleanup(srv.Close)
	return srv
}

func consentRequest(body map[string]interface{}) *http.Request {
	b, _ := json.Marshal(body)
	return httptest.NewRequest("POST", "/v1/request-connection", bytes.NewReader(b))
}

func TestRequestConnectionForwardsPromptAndAccount(t *testing.T) {
	key := []byte("12345678901234567890123456789012")
	var got broker.ConsentSpecRequest
	srv := consentBroker(t, key, http.StatusOK, "", &got)
	h := NewHandler(srv.URL, key, nil)

	const account = "6b7f0c2e-8d1a-4a51-9c3e-2f0b5d9a7e11"
	w := httptest.NewRecorder()
	h.RequestConnection(w, consentRequest(map[string]interface{}{
		"user_id": "ws-ada", "provider_id": "google-uuid", "return_url": "http://localhost",
		"prompt": "select_account", "account_id": account,
	}))
	if w.Code != http.StatusOK {
		t.Fatalf("got %d: %s", w.Code, w.Body)
	}
	if got.Prompt == nil || *got.Prompt != "select_account" || got.AccountId == nil || got.AccountId.String() != account {
		t.Errorf("broker request: prompt %v account %v", got.Prompt, got.AccountId)
	}

	got = broker.ConsentSpecRequest{}
	h.RequestConnection(httptest.NewRecorder(), consentRequest(map[string]interface{}{
		"user_id": "ws-ada", "provider_id": "google-uuid", "return_url": "http://localhost",
	}))
	if got.Prompt != nil || got.AccountId != nil {
		t.Errorf("absent prompt and account must not reach the broker: %v %v", got.Prompt, got.AccountId)
	}
}

func TestRequestConnectionRelaysTheBrokersRefusal(t *testing.T) {
	key := []byte("12345678901234567890123456789012")
	var got broker.ConsentSpecRequest
	srv := consentBroker(t, key, http.StatusNotFound, `{"error":"account_not_found","message":"Account not found"}`, &got)
	h := NewHandler(srv.URL, key, nil)

	w := httptest.NewRecorder()
	h.RequestConnection(w, consentRequest(map[string]interface{}{
		"user_id": "ws-ada", "provider_id": "google-uuid", "return_url": "http://localhost",
		"account_id": "6b7f0c2e-8d1a-4a51-9c3e-2f0b5d9a7e11",
	}))
	if w.Code != http.StatusNotFound || !strings.Contains(w.Body.String(), "account_not_found") {
		t.Errorf("got %d %s, want the broker's 404 account_not_found", w.Code, w.Body)
	}

	w = httptest.NewRecorder()
	h.RequestConnection(w, consentRequest(map[string]interface{}{
		"user_id": "ws-ada", "provider_id": "google-uuid", "return_url": "http://localhost", "account_id": "nope",
	}))
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "invalid_account_id") {
		t.Errorf("malformed account_id: got %d %s", w.Code, w.Body)
	}
}

func TestRequestConnectionCoreKeepsTheBrokersBody(t *testing.T) {
	key := []byte("12345678901234567890123456789012")
	var got broker.ConsentSpecRequest
	srv := consentBroker(t, key, http.StatusBadRequest, `{"error":"invalid_prompt"}`, &got)
	h := NewHandler(srv.URL, key, nil)
	_, err := h.RequestConnectionCore(context.Background(), RequestConnectionInput{
		UserID: "ws-ada", ProviderID: "google-uuid", ReturnURL: "http://localhost", Prompt: "nonsense",
	})
	var be *BrokerStatusError
	if !errors.As(err, &be) || be.Status != http.StatusBadRequest || !strings.Contains(string(be.Body), "invalid_prompt") {
		t.Errorf("got %v", err)
	}
}
