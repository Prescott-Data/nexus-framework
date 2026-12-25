package handlers

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"

	"github.com/Prescott-Data/nexus-framework/nexus-broker/pkg/provider"
)

func (m *MockStore) ListOwnedProfiles(owner string) ([]provider.Profile, error) {
	args := m.Called(owner)
	if args.Get(0) == nil {
		return nil, args.Error(1)
	}
	return args.Get(0).([]provider.Profile), args.Error(1)
}

// GET /providers?owner_workspace=X lists exactly X's own profiles, redacted.
func TestListProviders_OwnerWorkspaceListsOwnedProfilesRedacted(t *testing.T) {
	store := new(MockStore)
	h := NewProvidersHandler(store, nil)
	id := uuid.New()
	store.On("ListOwnedProfiles", "ws-a").Return([]provider.Profile{{
		ID: id, Name: "drive", AuthType: "oauth2", ClientID: ptr("org-client"),
		ClientSecret: ptr("org-secret"), OwnerWorkspace: ptr("ws-a"),
	}}, nil)

	rr := httptest.NewRecorder()
	h.List(rr, httptest.NewRequest(http.MethodGet, "/providers?owner_workspace=ws-a", nil))

	assert.Equal(t, http.StatusOK, rr.Code)
	assert.NotContains(t, rr.Body.String(), "org-secret")
	var got []map[string]interface{}
	assert.NoError(t, json.Unmarshal(rr.Body.Bytes(), &got))
	if assert.Len(t, got, 1) {
		assert.Equal(t, id.String(), got[0]["id"])
		assert.Equal(t, "ws-a", got[0]["owner_workspace"])
	}
	store.AssertNotCalled(t, "ListProfiles")
}

func TestListProviders_WithoutOwnerListsTheGlobalCatalog(t *testing.T) {
	store := new(MockStore)
	h := NewProvidersHandler(store, nil)
	store.On("ListProfiles").Return([]provider.ProfileList{{ID: "1", Name: "drive"}}, nil)

	rr := httptest.NewRecorder()
	h.List(rr, httptest.NewRequest(http.MethodGet, "/providers", nil))

	assert.Equal(t, http.StatusOK, rr.Code)
	store.AssertNotCalled(t, "ListOwnedProfiles", mock.Anything)
}

// owner_workspace may be sent beside the profile as well as inside it.
func TestRegisterProvider_TopLevelOwnerWorkspaceIsTheProfileOwner(t *testing.T) {
	store := new(MockStore)
	h := NewProvidersHandler(store, nil)
	store.On("RegisterProfile", mock.MatchedBy(func(js string) bool {
		var p map[string]interface{}
		_ = json.Unmarshal([]byte(js), &p)
		return p["owner_workspace"] == "ws-a" && p["name"] == "drive"
	})).Return(&provider.Profile{ID: uuid.New(), Name: "drive"}, nil)

	body := `{"owner_workspace":"ws-a","profile":{"name":"drive","auth_type":"api_key"}}`
	rr := httptest.NewRecorder()
	h.Register(rr, httptest.NewRequest(http.MethodPost, "/providers", bytes.NewBufferString(body)))

	assert.Equal(t, http.StatusCreated, rr.Code, rr.Body.String())
	store.AssertNumberOfCalls(t, "RegisterProfile", 1)
}

func TestRegisterProvider_ConflictingOwnerWorkspaceIsRefused(t *testing.T) {
	store := new(MockStore)
	h := NewProvidersHandler(store, nil)

	body := `{"owner_workspace":"ws-a","profile":{"name":"drive","auth_type":"api_key","owner_workspace":"ws-b"}}`
	rr := httptest.NewRecorder()
	h.Register(rr, httptest.NewRequest(http.MethodPost, "/providers", bytes.NewBufferString(body)))

	assert.Equal(t, http.StatusBadRequest, rr.Code)
	assert.True(t, strings.Contains(rr.Body.String(), "owner_workspace_conflict"), rr.Body.String())
	store.AssertNotCalled(t, "RegisterProfile", mock.Anything)
}
