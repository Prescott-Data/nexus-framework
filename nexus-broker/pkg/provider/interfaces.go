package provider

import (
	"context"
	"github.com/google/uuid"
)

// ProfileList is the (id, name) struct for the List method
type ProfileList struct {
	ID   string `db:"id" json:"id"`
	Name string `db:"name" json:"name"`
}

// ProfileStorer defines the store's behavior for the provider handler.
type ProfileStorer interface {
	RegisterProfile(profileJSON string) (*Profile, error)
	GetProfile(id uuid.UUID) (*Profile, error)
	GetProfileByName(name string) (*Profile, error)
	// ...
	UpdateProfile(p *Profile) error
	PatchProfile(id uuid.UUID, updates map[string]interface{}) error
	DeleteProfile(id uuid.UUID) error
	// ...
	DeleteProfileByName(name string) (int64, error)
	ListProfiles() ([]ProfileList, error)
	// ListOwnedProfiles lists the profiles owned by exactly one workspace.
	ListOwnedProfiles(owner string) ([]Profile, error)
	GetAllProfiles() ([]Profile, error)
	GetAllHealthStatuses() ([]ProviderHealthSummary, error)
	GetMetadata() (map[string]map[string]interface{}, error)
	// ResolveClientSecret loads the client secret for an execution path.
	// Reads return metadata only.
	ResolveClientSecret(ctx context.Context, p *Profile) error
}
