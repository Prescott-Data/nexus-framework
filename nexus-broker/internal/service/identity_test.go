package service

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func raw(s string) *json.RawMessage {
	m := json.RawMessage(s)
	return &m
}

// unsignedJWT builds a token with the given claims. identify never verifies a
// signature itself (that happened at the exchange), so tests need none.
func unsignedJWT(t *testing.T, claims map[string]interface{}) string {
	t.Helper()
	payload, err := json.Marshal(claims)
	require.NoError(t, err)
	enc := base64.RawURLEncoding
	return enc.EncodeToString([]byte(`{"alg":"none"}`)) + "." + enc.EncodeToString(payload) + ".sig"
}

func TestParseIdentitySpec(t *testing.T) {
	spec, err := parseIdentitySpec(nil)
	require.NoError(t, err)
	require.Nil(t, spec, "no params: nothing declared")

	spec, err = parseIdentitySpec(raw(`{"auth_strategy":{"type":"oauth2"}}`))
	require.NoError(t, err)
	require.Nil(t, spec, "params without identity: nothing declared")

	spec, err = parseIdentitySpec(raw(`{"identity":{"source":"id_token"}}`))
	require.NoError(t, err)
	require.Equal(t, &identitySpec{Source: "id_token", ExternalID: "sub", Label: "email"}, spec)

	spec, err = parseIdentitySpec(raw(`{"identity":{"source":"id_token","external_id":"oid","tenant":"tid"}}`))
	require.NoError(t, err)
	require.Equal(t, &identitySpec{Source: "id_token", ExternalID: "oid", Label: "email", Tenant: "tid"}, spec)

	_, err = parseIdentitySpec(raw(`{"identity":{"source":"userinfo"}}`))
	require.Error(t, err, "userinfo needs to say which field is the id")

	_, err = parseIdentitySpec(raw(`{"identity":{"source":"guess"}}`))
	require.Error(t, err)
}

func TestIdentityFromClaims(t *testing.T) {
	doc, err := decodeDocument([]byte(`{"id": 12345678901234567, "login": "octo",
		"data": {"id": "x-1", "username": "xuser"}, "team": {"id": "T1"}, "blank": "  "}`))
	require.NoError(t, err)

	got, err := (&identitySpec{ExternalID: "id", Label: "login"}).identityFromClaims(doc)
	require.NoError(t, err)
	require.Equal(t, "12345678901234567", got.ExternalID, "large numeric ids keep every digit")
	require.Equal(t, "octo", got.Label)

	got, err = (&identitySpec{ExternalID: "data.id", Label: "data.username", Tenant: "team.id"}).identityFromClaims(doc)
	require.NoError(t, err)
	require.Equal(t, "T1:x-1", got.ExternalID, "the tenant is folded in")
	require.Equal(t, "xuser", got.Label)

	got, err = (&identitySpec{ExternalID: "id", Label: "missing.path"}).identityFromClaims(doc)
	require.NoError(t, err)
	require.Equal(t, "", got.Label, "a missing label is not an error")

	_, err = (&identitySpec{ExternalID: "blank"}).identityFromClaims(doc)
	require.ErrorIs(t, err, errNoIdentity, "a blank id is no id")
	_, err = (&identitySpec{ExternalID: "id", Tenant: "nope"}).identityFromClaims(doc)
	require.ErrorIs(t, err, errNoIdentity, "a declared tenant that is missing is no id")
}

func TestIdentifyFromIDToken(t *testing.T) {
	s := &connectionService{httpClient: http.DefaultClient}
	spec := &identitySpec{Source: "id_token", ExternalID: "sub", Label: "email"}
	creds := map[string]interface{}{"id_token": unsignedJWT(t, map[string]interface{}{"sub": "1077", "email": "a@example.test"})}

	got, err := s.identify(context.Background(), spec, "oauth2", "", "", "", nil, creds, true)
	require.NoError(t, err)
	require.Equal(t, "1077", got.ExternalID)
	require.Equal(t, "a@example.test", got.Label)

	_, err = s.identify(context.Background(), spec, "oauth2", "", "", "", nil, creds, false)
	require.ErrorIs(t, err, errNoIdentity, "an id_token that was not verified is not used")

	_, err = s.identify(context.Background(), spec, "oauth2", "", "", "", nil, map[string]interface{}{}, true)
	require.ErrorIs(t, err, errNoIdentity)
}

func TestIdentifyFromUserinfo(t *testing.T) {
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		if r.URL.Path != "/user" {
			http.NotFound(w, r)
			return
		}
		if gotAuth != "Bearer good-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`{"id": 583231, "login": "octocat"}`))
	}))
	defer srv.Close()

	s := &connectionService{httpClient: srv.Client()}
	spec := &identitySpec{Source: "userinfo", ExternalID: "id", Label: "login"}

	got, err := s.identify(context.Background(), spec, "oauth2", "", srv.URL, "/user", nil,
		map[string]interface{}{"access_token": "good-token"}, false)
	require.NoError(t, err)
	require.Equal(t, "583231", got.ExternalID)
	require.Equal(t, "octocat", got.Label)
	require.Equal(t, "Bearer good-token", gotAuth, "the new credential authenticates the call")

	got, err = s.identify(context.Background(), spec, "oauth2", "", "", srv.URL+"/user", nil,
		map[string]interface{}{"access_token": "good-token"}, false)
	require.NoError(t, err, "an absolute endpoint needs no api_base_url")
	require.Equal(t, "583231", got.ExternalID)

	_, err = s.identify(context.Background(), spec, "oauth2", "", srv.URL, "/user", nil,
		map[string]interface{}{"access_token": "bad-token"}, false)
	require.ErrorIs(t, err, errNoIdentity, "a refused call is no identity")

	_, err = s.identify(context.Background(), spec, "oauth2", "", "", "/user", nil,
		map[string]interface{}{"access_token": "good-token"}, false)
	require.ErrorIs(t, err, errNoIdentity, "a relative endpoint without a base URL")

	big := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"id":"` + strings.Repeat("x", maxIdentityResponse) + `"}`))
	}))
	defer big.Close()
	_, err = (&connectionService{httpClient: big.Client()}).identify(context.Background(), spec, "oauth2", "", big.URL, "/", nil,
		map[string]interface{}{"access_token": "t"}, false)
	require.ErrorIs(t, err, errNoIdentity, "an oversized response is refused")
}
