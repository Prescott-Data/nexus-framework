package handlers

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"

	"github.com/Prescott-Data/nexus-framework/nexus-broker/internal/audit"
	"github.com/Prescott-Data/nexus-framework/nexus-broker/pkg/httputil"
	"github.com/Prescott-Data/nexus-framework/nexus-broker/pkg/provider"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

// ProvidersHandler handles provider-related HTTP requests
type ProvidersHandler struct {
	store provider.ProfileStorer
	audit audit.Logger
}

// NewProvidersHandler creates a new providers handler
func NewProvidersHandler(store provider.ProfileStorer, auditSvc audit.Logger) *ProvidersHandler {
	return &ProvidersHandler{store: store, audit: auditSvc}
}

// Get handles GET /providers/{id} to retrieve a provider profile
// writeStoreError maps an operational secret-backend failure to a sanitized
// 503; everything else gets the status and code the caller chose.
func writeStoreError(w http.ResponseWriter, err error, status int, code, message string) {
	// Backend failures first: a not-found that also failed to clean up its
	// secret must read as retryable, not as a final 404.
	if errors.Is(err, provider.ErrSecretBackend) {
		httputil.WriteError(w, http.StatusServiceUnavailable, "secret_backend_unavailable", "The provider secret backend is unavailable; retry later")
		return
	}
	if errors.Is(err, provider.ErrProviderNotFound) {
		httputil.WriteError(w, http.StatusNotFound, "provider_not_found", "Provider not found")
		return
	}
	if errors.Is(err, provider.ErrInvalidProfile) {
		httputil.WriteError(w, http.StatusBadRequest, "invalid_profile", strings.TrimPrefix(err.Error(), provider.ErrInvalidProfile.Error()+": "))
		return
	}
	httputil.WriteError(w, status, code, message)
}

func (h *ProvidersHandler) Get(w http.ResponseWriter, r *http.Request) {
	idStr := chi.URLParam(r, "id")
	id, err := uuid.Parse(idStr)
	if err != nil {
		httputil.WriteError(w, http.StatusBadRequest, "invalid_provider_id", "Invalid provider ID")
		return
	}
	profile, err := h.store.GetProfile(id)
	if err != nil {
		writeStoreError(w, err, http.StatusNotFound, "provider_not_found", "Provider not found")
		return
	}
	httputil.WriteJSON(w, http.StatusOK, profile.Redacted())
}

// Update handles PUT /providers/{id} to update a provider profile
func (h *ProvidersHandler) Update(w http.ResponseWriter, r *http.Request) {
	idStr := chi.URLParam(r, "id")
	id, err := uuid.Parse(idStr)
	if err != nil {
		httputil.WriteError(w, http.StatusBadRequest, "invalid_provider_id", "Invalid provider ID")
		return
	}

	var profile provider.Profile
	if err := json.NewDecoder(r.Body).Decode(&profile); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, "invalid_json", "Invalid JSON")
		return
	}

	profile.ID = id

	if err := h.store.UpdateProfile(&profile); err != nil {
		writeStoreError(w, err, http.StatusInternalServerError, "update_failed", "Failed to update provider profile")
		return
	}

	if h.audit != nil {
		if err := h.audit.Log("provider.updated", nil, map[string]interface{}{"provider_id": profile.ID.String(), "name": profile.Name}, r); err != nil {
			log.Printf("audit: failed to log provider.updated for provider_id=%v: %v", profile.ID, err)
		}
	}

	w.WriteHeader(http.StatusOK)
}

// redactLeaves replaces every scalar in a JSON value with "[REDACTED]",
// keeping the shape (object keys, array lengths).
func redactLeaves(v interface{}) interface{} {
	switch val := v.(type) {
	case map[string]interface{}:
		out := make(map[string]interface{}, len(val))
		for k, inner := range val {
			out[k] = redactLeaves(inner)
		}
		return out
	case []interface{}:
		out := make([]interface{}, len(val))
		for i, inner := range val {
			out[i] = redactLeaves(inner)
		}
		return out
	case nil:
		return nil
	default:
		return "[REDACTED]"
	}
}

// Patch handles PATCH /providers/{id} to update specific fields of a provider profile
func (h *ProvidersHandler) Patch(w http.ResponseWriter, r *http.Request) {
	idStr := chi.URLParam(r, "id")
	id, err := uuid.Parse(idStr)
	if err != nil {
		httputil.WriteError(w, http.StatusBadRequest, "invalid_provider_id", "Invalid provider ID")
		return
	}

	var updates map[string]interface{}
	dec := json.NewDecoder(r.Body)
	dec.UseNumber() // a large integer in params must reach the row as written, not rounded through float64
	if err := dec.Decode(&updates); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, "invalid_json", "Invalid JSON")
		return
	}

	if err := h.store.PatchProfile(id, updates); err != nil {
		writeStoreError(w, err, http.StatusInternalServerError, "patch_failed", "Failed to patch provider profile")
		return
	}

	if h.audit != nil {
		// Redact sensitive fields — log only field names for credentials.
		// params may carry credentials for static providers (an API key, a
		// webhook secret), so its values are masked too; its keys are kept
		// so the audit row still says which parameters changed.
		redactedUpdates := make(map[string]interface{})
		for k, v := range updates {
			switch k {
			case "client_secret", "client_id":
				redactedUpdates[k] = "[REDACTED]"
			case "params":
				redactedUpdates[k] = redactLeaves(v)
			default:
				redactedUpdates[k] = v
			}
		}
		if err := h.audit.Log("provider.updated", nil, map[string]interface{}{"provider_id": id.String(), "updates": redactedUpdates}, r); err != nil {
			log.Printf("audit: failed to log provider.updated for provider_id=%v: %v", id, err)
		}
	}

	w.WriteHeader(http.StatusOK)
}

// Delete handles DELETE /providers/{id} to delete a provider profile
func (h *ProvidersHandler) Delete(w http.ResponseWriter, r *http.Request) {
	idStr := chi.URLParam(r, "id")
	id, err := uuid.Parse(idStr)
	if err != nil {
		httputil.WriteError(w, http.StatusBadRequest, "invalid_provider_id", "Invalid provider ID")
		return
	}

	if err := h.store.DeleteProfile(id); err != nil {
		writeStoreError(w, err, http.StatusInternalServerError, "delete_failed", "Failed to delete provider profile")
		return
	}

	if h.audit != nil {
		if err := h.audit.Log("provider.deleted", nil, map[string]interface{}{"provider_id": id.String()}, r); err != nil {
			log.Printf("audit: failed to log provider.deleted for provider_id=%v: %v", id, err)
		}
	}

	w.WriteHeader(http.StatusOK)
}

// Register handles POST /providers for registering a new provider profile
func (h *ProvidersHandler) Register(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Profile json.RawMessage `json:"profile"`
		// OwnerWorkspace may be given beside the profile as well as inside it.
		OwnerWorkspace string `json:"owner_workspace"`
	}

	// Decode request
	if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
		httputil.WriteJSON(w, http.StatusBadRequest, map[string]string{
			"error":   "invalid_json",
			"message": "Invalid JSON payload",
		})
		return
	}

	if request.Profile == nil {
		httputil.WriteJSON(w, http.StatusBadRequest, map[string]string{
			"error":   "missing_profile",
			"message": "Missing 'profile' key in JSON",
		})
		return
	}

	if owner := strings.TrimSpace(request.OwnerWorkspace); owner != "" {
		merged, err := withOwnerWorkspace(request.Profile, owner)
		if err != nil {
			httputil.WriteError(w, http.StatusBadRequest, err.code, err.message)
			return
		}
		request.Profile = merged
	}

	// Register the profile using the store
	profile, err := h.store.RegisterProfile(string(request.Profile))
	if err != nil {
		if errors.Is(err, provider.ErrSecretBackend) {
			httputil.WriteError(w, http.StatusServiceUnavailable, "secret_backend_unavailable", "The provider secret backend is unavailable; retry later")
			return
		}
		w.WriteHeader(http.StatusBadRequest)

		// Default error key
		errorKey := "provider_creation_failed"

		// Use error prefix from store if present
		if strings.Contains(err.Error(), "name:") || strings.Contains(err.Error(), "invalid provider name") {
			errorKey = "invalid_provider_name"
		} else if strings.Contains(err.Error(), "missing required field") {
			field := strings.Split(err.Error(), ":")[1]
			errorKey = "missing_" + strings.TrimSpace(field)
		}

		httputil.WriteJSON(w, http.StatusBadRequest, map[string]string{
			"error":   errorKey,
			"message": err.Error(),
		})
		return
	}

	if h.audit != nil {
		if err := h.audit.Log("provider.created", nil, map[string]interface{}{"provider_id": profile.ID.String(), "name": profile.Name}, r); err != nil {
			log.Printf("audit: failed to log provider.created for provider_id=%v: %v", profile.ID, err)
		}
	}

	httputil.WriteJSON(w, http.StatusCreated, map[string]interface{}{
		"id":      profile.ID,
		"message": "Provider profile created successfully",
	})
}

type ownerError struct{ code, message string }

// withOwnerWorkspace sets owner_workspace in a profile's JSON, refusing a
// profile that already names a different owner.
func withOwnerWorkspace(profile json.RawMessage, owner string) (json.RawMessage, *ownerError) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(profile, &fields); err != nil {
		return nil, &ownerError{"invalid_json", "'profile' must be a JSON object"}
	}
	if raw, ok := fields["owner_workspace"]; ok {
		var inner *string
		if err := json.Unmarshal(raw, &inner); err != nil {
			return nil, &ownerError{"invalid_json", "owner_workspace must be a string"}
		}
		if inner != nil && strings.TrimSpace(*inner) != "" && strings.TrimSpace(*inner) != owner {
			return nil, &ownerError{"owner_workspace_conflict", "owner_workspace beside the profile differs from the one inside it"}
		}
	}
	encoded, _ := json.Marshal(owner)
	fields["owner_workspace"] = encoded
	merged, err := json.Marshal(fields)
	if err != nil {
		return nil, &ownerError{"invalid_json", "Invalid profile"}
	}
	return merged, nil
}

// List handles GET /providers to list provider ids and names: the global
// catalog. With ?owner_workspace=X it lists exactly X's own profiles instead,
// in full and redacted.
func (h *ProvidersHandler) List(w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Has("owner_workspace") {
		owner := strings.TrimSpace(r.URL.Query().Get("owner_workspace"))
		if owner == "" {
			httputil.WriteError(w, http.StatusBadRequest, "missing_owner_workspace", "owner_workspace must not be empty")
			return
		}
		profiles, err := h.store.ListOwnedProfiles(owner)
		if err != nil {
			httputil.WriteError(w, http.StatusInternalServerError, "list_failed", "Failed to list providers")
			return
		}
		out := make([]*provider.Profile, 0, len(profiles))
		for i := range profiles {
			out = append(out, profiles[i].Redacted())
		}
		httputil.WriteJSON(w, http.StatusOK, out)
		return
	}
	rows, err := h.store.ListProfiles()
	if err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, "list_failed", "Failed to list providers")
		return
	}
	httputil.WriteJSON(w, http.StatusOK, rows)
}

// Health handles GET /providers/health to list provider health statuses
func (h *ProvidersHandler) Health(w http.ResponseWriter, r *http.Request) {
	summaries, err := h.store.GetAllHealthStatuses()
	if err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, "health_failed", "Failed to retrieve provider health statuses")
		return
	}

	httputil.WriteJSON(w, http.StatusOK, summaries)
}

// GetByName handles GET /providers/by-name/{name}
func (h *ProvidersHandler) GetByName(w http.ResponseWriter, r *http.Request) {
	name := chi.URLParam(r, "name")
	if name == "" {
		httputil.WriteError(w, http.StatusBadRequest, "missing_name", "missing name")
		return
	}

	// Normalize to lowercase
	name = strings.ToLower(strings.TrimSpace(name))

	profile, err := h.store.GetProfileByName(name)
	if err != nil {
		writeStoreError(w, err, http.StatusNotFound, "provider_not_found", "Provider not found")
		return
	}

	httputil.WriteJSON(w, http.StatusOK, map[string]string{"id": profile.ID.String()})
}

// DeleteByName handles DELETE /providers/by-name/{name} to delete ALL providers with that name
func (h *ProvidersHandler) DeleteByName(w http.ResponseWriter, r *http.Request) {
	name := chi.URLParam(r, "name")
	if name == "" {
		httputil.WriteError(w, http.StatusBadRequest, "missing_name", "missing name")
		return
	}

	rowsAffected, err := h.store.DeleteProfileByName(name)
	if err != nil {
		writeStoreError(w, err, http.StatusInternalServerError, "delete_failed", "Failed to delete provider profile")
		return
	}

	if rowsAffected == 0 {
		httputil.WriteError(w, http.StatusNotFound, "provider_not_found", "provider not found")
		return
	}

	if h.audit != nil {
		if err := h.audit.Log("provider.deleted", nil, map[string]interface{}{"provider_name": name, "rows_affected": rowsAffected}, r); err != nil {
			log.Printf("audit: failed to log provider.deleted for provider_name=%s: %v", name, err)
		}
	}

	httputil.WriteJSON(w, http.StatusOK, map[string]string{"message": fmt.Sprintf("Deleted %d provider(s)", rowsAffected)})
}

// Metadata handles GET /providers/metadata to retrieve grouped integration config
func (h *ProvidersHandler) Metadata(w http.ResponseWriter, r *http.Request) {
	metadata, err := h.store.GetMetadata()
	if err != nil {
		httputil.WriteError(w, http.StatusInternalServerError, "metadata_failed", "Failed to retrieve metadata")
		return
	}
	httputil.WriteJSON(w, http.StatusOK, metadata)
}
