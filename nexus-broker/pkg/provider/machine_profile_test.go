package provider

import (
	"context"
	"database/sql"
	"testing"

	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/DATA-DOG/go-sqlmock.v1"

	"github.com/Prescott-Data/nexus-framework/nexus-broker/pkg/vault/providers"
)

func TestRegisterProfile_MachineAuthTypesValidation(t *testing.T) {
	cases := []struct {
		json    string
		wantErr string
	}{
		{`{"name":"m","auth_type":"client_credentials","client_id":"c","client_secret":"s"}`, "token_url: missing required field"},
		{`{"name":"m","auth_type":"client_credentials","token_url":"https://x/token","client_secret":"s"}`, "client_id: missing required field"},
		{`{"name":"m","auth_type":"client_credentials","token_url":"https://x/token","client_id":"c"}`, "client_secret: missing required field"},
		{`{"name":"m","auth_type":"jwt_bearer"}`, "token_url: missing required field"},
		{`{"name":"m","auth_type":"token_exchange"}`, "token_url: missing required field"},
		{`{"name":"m","auth_type":"token_exchange","token_url":"https://x/token","params":{"token_endpoint_auth_method":"private_key_jwt"}}`, "token_endpoint_auth_method"},
	}
	for _, tc := range cases {
		db, _, err := sqlmock.New()
		require.NoError(t, err)
		_, err = NewStore(sqlx.NewDb(db, "sqlmock")).RegisterProfile(tc.json)
		if assert.Error(t, err, tc.json) {
			assert.Contains(t, err.Error(), tc.wantErr, tc.json)
		}
		db.Close()
	}
}

func TestRegisterProfile_MachineAuthTypesAccepted(t *testing.T) {
	for _, js := range []string{
		`{"name":"m","auth_type":"client_credentials","token_url":"https://x/token","client_id":"c","client_secret":"s","params":{"token_endpoint_auth_method":"client_secret_post"}}`,
		`{"name":"m","auth_type":"jwt_bearer","token_url":"https://x/token"}`,
		`{"name":"m","auth_type":"token_exchange","token_url":"https://x/token","client_id":"c"}`,
	} {
		db, mock, err := sqlmock.New()
		require.NoError(t, err)
		mock.ExpectQuery(`SELECT id FROM provider_profiles WHERE name = \$1`).WillReturnError(sql.ErrNoRows)
		mock.ExpectQuery(`INSERT INTO provider_profiles`).WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(testProviderID))
		_, err = NewStore(sqlx.NewDb(db, "sqlmock")).RegisterProfile(js)
		assert.NoError(t, err, js)
		assert.NoError(t, mock.ExpectationsWereMet(), js)
		db.Close()
	}
}

// A machine profile's client secret goes where an OAuth2 one does. For the
// grants where a secret is optional, a profile registered without one has
// none to resolve: it is not "missing".
func TestResolveClientSecret_MachineAuthTypes(t *testing.T) {
	internal := NewStore(nil)

	cc := &Profile{AuthType: "client_credentials"}
	require.NoError(t, internal.ResolveClientSecret(context.Background(), cc))
	assert.True(t, cc.ClientSecretMissing, "client_credentials needs its secret")

	for _, authType := range []string{"jwt_bearer", "token_exchange"} {
		p := &Profile{AuthType: authType}
		require.NoError(t, internal.ResolveClientSecret(context.Background(), p))
		assert.False(t, p.ClientSecretMissing, authType)
		secret, err := p.RequireClientSecret()
		assert.NoError(t, err, authType)
		assert.Equal(t, "", secret, authType)

		fp := SecretFingerprint("was-set")
		lost := &Profile{AuthType: authType, ClientSecretFingerprint: &fp}
		require.NoError(t, internal.ResolveClientSecret(context.Background(), lost))
		assert.True(t, lost.ClientSecretMissing, "%s registered with a secret that is gone", authType)
	}

	backend := providers.NewMemory()
	external, _ := newStoreWithBackend(t, backend)
	p := &Profile{AuthType: "jwt_bearer"}
	require.NoError(t, external.ResolveClientSecret(context.Background(), p))
	assert.False(t, p.ClientSecretMissing)
	assert.Nil(t, p.ClientSecret)
}
