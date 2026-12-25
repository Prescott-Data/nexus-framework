package service

import "github.com/Prescott-Data/nexus-framework/nexus-broker/internal/domain"

// refuseUnownedProfile refuses a provider profile owned by a workspace other
// than workspaceID. A workspace's own client registration serves only that
// workspace's connections; the comparison is exact (no prefix matching).
// Checked where a connection is created and again wherever a credential is
// minted or released, so a row that somehow pairs a workspace with another
// workspace's profile still yields nothing.
func refuseUnownedProfile(owner *string, workspaceID string) error {
	if domain.ProfileUsableBy(owner, workspaceID) {
		return nil
	}
	return ErrForbidden("profile_not_owned", "The provider profile belongs to another workspace")
}
