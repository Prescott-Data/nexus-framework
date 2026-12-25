package provider

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// stringPtr is a helper to get a pointer to a string
func stringPtr(s string) *string {
	return &s
}

func TestHealthWorker_CheckProvider_NonOAuth2_MissingURLs(t *testing.T) {
	worker := NewHealthWorker(nil, time.Minute)

	status, msg := worker.checkProvider(context.Background(), Profile{
		AuthType: "api_key",
	})
	assert.Equal(t, "unknown", status)
	assert.Contains(t, msg, "No API Base URL or User Info Endpoint configured")
}

func TestHealthWorker_CheckProvider_PerAccountAddressIsNotProbed(t *testing.T) {
	// An address template names each account's own host; there is no one
	// provider-wide URL to probe.
	worker := NewHealthWorker(nil, time.Minute)

	status, msg := worker.checkProvider(context.Background(), Profile{
		AuthType:   "api_key",
		APIBaseURL: "{instance_url}/services/data/v59.0",
	})
	assert.Equal(t, "unknown", status)
	assert.Contains(t, msg, "each account")
}

func TestHealthWorker_CheckProvider_NonOAuth2_Healthy(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "HEAD", r.Method)
		w.WriteHeader(http.StatusUnauthorized) // 401 is healthy for a reachability check
	}))
	defer server.Close()

	worker := NewHealthWorker(nil, time.Minute)

	status, msg := worker.checkProvider(context.Background(), Profile{
		AuthType:   "api_key",
		APIBaseURL: server.URL,
	})
	assert.Equal(t, "healthy", status)
	assert.Contains(t, msg, "Endpoint reachable (status 401)")
}

func TestHealthWorker_CheckProvider_NonOAuth2_Unhealthy(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway) // 502
	}))
	defer server.Close()

	worker := NewHealthWorker(nil, time.Minute)

	status, msg := worker.checkProvider(context.Background(), Profile{
		AuthType:         "api_key",
		UserInfoEndpoint: server.URL,
	})
	assert.Equal(t, "unhealthy", status)
	assert.Contains(t, msg, "Server Error (502)")
}

func TestHealthWorker_CheckProvider_MissingTokenURL(t *testing.T) {
	worker := NewHealthWorker(nil, time.Minute)

	status, msg := worker.checkProvider(context.Background(), Profile{
		AuthType: "oauth2",
		TokenURL: nil, // explicitly nil
	})
	assert.Equal(t, "unknown", status)
	assert.Contains(t, msg, "No token URL available")
}

func TestHealthWorker_CheckProvider_Healthy(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "POST", r.Method)
		assert.Equal(t, "application/x-www-form-urlencoded", r.Header.Get("Content-Type"))

		err := r.ParseForm()
		assert.NoError(t, err)
		assert.Equal(t, "authorization_code", r.FormValue("grant_type"))
		assert.Equal(t, "dummy_code_for_health_check", r.FormValue("code"))

		w.WriteHeader(http.StatusBadRequest) // 400 is expected for dummy code
		_, _ = w.Write([]byte(`{"error": "invalid_grant"}`))
	}))
	defer server.Close()

	worker := NewHealthWorker(nil, time.Minute)

	status, msg := worker.checkProvider(context.Background(), Profile{
		AuthType:     "oauth2",
		TokenURL:     stringPtr(server.URL),
		ClientID:     stringPtr("test-client"),
		ClientSecret: stringPtr("test-secret"),
	})

	assert.Equal(t, "healthy", status)
	assert.Contains(t, msg, "expected OAuth error")
}

func TestHealthWorker_CheckProvider_Unhealthy_500(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()

	worker := NewHealthWorker(nil, time.Minute)

	status, msg := worker.checkProvider(context.Background(), Profile{
		AuthType: "oauth2",
		TokenURL: stringPtr(server.URL),
	})

	assert.Equal(t, "unhealthy", status)
	assert.Contains(t, msg, "Server Error (500)")
}

func TestHealthWorker_CheckProvider_Degraded_200(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"access_token": "wait_what"}`))
	}))
	defer server.Close()

	worker := NewHealthWorker(nil, time.Minute)

	status, msg := worker.checkProvider(context.Background(), Profile{
		AuthType: "oauth2",
		TokenURL: stringPtr(server.URL),
	})

	assert.Equal(t, "degraded", status)
	assert.Contains(t, msg, "Unexpected status code 200")
}

func TestHealthWorker_CheckProvider_NetworkError(t *testing.T) {
	worker := NewHealthWorker(nil, time.Minute)

	status, msg := worker.checkProvider(context.Background(), Profile{
		AuthType: "oauth2",
		TokenURL: stringPtr("http://localhost:12345/nonexistent-server-so-this-fails-to-connect"),
	})

	assert.Equal(t, "unhealthy", status)
	assert.Contains(t, msg, "Network error reaching token endpoint")
}

func TestHealthWorker_CheckProvider_MissingClientSecret_FailsClosed(t *testing.T) {
	// A provider whose secret is gone from the backend must be reported
	// unhealthy without contacting the token endpoint: the provider would
	// answer invalid_client, which looks exactly like the healthy response.
	contacted := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		contacted = true
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer server.Close()

	worker := NewHealthWorker(nil, time.Minute)

	status, msg := worker.checkProvider(context.Background(), Profile{
		AuthType:            "oauth2",
		ClientID:            stringPtr("client-id"),
		TokenURL:            stringPtr(server.URL),
		ClientSecretMissing: true,
	})
	assert.Equal(t, "unhealthy", status)
	assert.Contains(t, msg, "client_secret is missing")
	assert.False(t, contacted, "the token endpoint must not be contacted without a secret")
}

// A provider that rejects our client credentials answers invalid_client (RFC 6749
// §5.2), often with 401. That is a misconfigured provider, not a healthy one: the
// status code alone cannot tell it apart from the expected rejection of the dummy
// code, so the probe reads the OAuth error code.
func TestHealthWorker_CheckProvider_RejectedClientCredentialsAreUnhealthy(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"invalid_client_401", http.StatusUnauthorized, `{"error": "invalid_client", "error_description": "Client authentication failed"}`},
		{"invalid_client_400", http.StatusBadRequest, `{"error": "invalid_client"}`},
		{"unauthorized_client_400", http.StatusBadRequest, `{"error": "unauthorized_client"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer server.Close()

			status, msg := NewHealthWorker(nil, time.Minute).checkProvider(context.Background(), Profile{
				AuthType:     "oauth2",
				TokenURL:     stringPtr(server.URL),
				ClientID:     stringPtr("test-client"),
				ClientSecret: stringPtr("wrong-secret"),
			})

			assert.Equal(t, "unhealthy", status)
			assert.Contains(t, msg, "rejected the client credentials")
		})
	}
}

// The probe asks for a JSON answer so the OAuth error code can be read; some
// token endpoints answer form-encoded unless asked.
func TestHealthWorker_CheckProvider_AsksForJSON(t *testing.T) {
	var accept string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		accept = r.Header.Get("Accept")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error": "invalid_grant"}`))
	}))
	defer server.Close()

	status, _ := NewHealthWorker(nil, time.Minute).checkProvider(context.Background(), Profile{
		AuthType: "oauth2",
		TokenURL: stringPtr(server.URL),
	})

	assert.Equal(t, "healthy", status)
	assert.Equal(t, "application/json", accept)
}

// A 400/401 whose body carries no readable OAuth error code still shows a live
// token endpoint; that reading is unchanged.
func TestHealthWorker_CheckProvider_UnreadableRejectionStaysHealthy(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`bad request`))
	}))
	defer server.Close()

	status, _ := NewHealthWorker(nil, time.Minute).checkProvider(context.Background(), Profile{
		AuthType: "oauth2",
		TokenURL: stringPtr(server.URL),
	})

	assert.Equal(t, "healthy", status)
}
