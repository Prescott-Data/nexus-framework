//go:build integration

package service

import (
	"context"
	"net/http"
	"testing"

	"github.com/google/uuid"
)

// Disconnecting an account goes through the revocation path for each of its
// connections: the credential is destroyed, sessions are closed, the provider
// is told, and only then is the account itself marked disconnected.
func TestIntegrationRevokeAccountRevokesItsConnections(t *testing.T) {
	db := requireDB(t)
	recorder := &revocationRecorder{}
	srv := recorder.server(t, http.StatusOK)

	workspaceID := "ws-" + uuid.New().String()[:8]
	_, connectionID, _, _ := seedFixture(t, db, workspaceID, srv.URL+"/revoke")
	var accountID uuid.UUID
	if err := db.QueryRow(`
		INSERT INTO provider_accounts (workspace_id, provider_id, external_id, label, is_default)
		SELECT workspace_id, provider_id, 'sub-x', 'x@example.test', TRUE FROM connections WHERE id = $1
		RETURNING id`, connectionID).Scan(&accountID); err != nil {
		t.Fatalf("seed account: %v", err)
	}
	if _, err := db.Exec(`UPDATE connections SET account_id = $2 WHERE id = $1`, connectionID, accountID); err != nil {
		t.Fatal(err)
	}

	svc := newIntegrationService(t, db, true)

	if _, err := svc.RevokeAccount(context.Background(), RevokeAccountRequest{ID: accountID, WorkspaceID: "ws-someone-else"}); statusCodeOf(err) != http.StatusNotFound {
		t.Fatalf("another workspace's account: got %v, want 404", err)
	}

	result, err := svc.RevokeAccount(context.Background(), RevokeAccountRequest{ID: accountID, WorkspaceID: workspaceID, Reason: "left the company"})
	if err != nil {
		t.Fatalf("RevokeAccount: %v", err)
	}
	if !result.WasDefault || len(result.Connections) != 1 || result.Connections[0].ConnectionID != connectionID {
		t.Fatalf("result: %+v", result)
	}
	c := result.Connections[0]
	if !c.TokenDeleted || c.SessionsClosed != 1 || !c.ProviderRevoked {
		t.Errorf("connection revocation: %+v", c)
	}
	var tokens int
	_ = db.QueryRow(`SELECT count(*) FROM tokens WHERE connection_id = $1`, connectionID).Scan(&tokens)
	if tokens != 0 {
		t.Errorf("the credential survived: %d token rows", tokens)
	}
	var revoked, isDefault bool
	_ = db.QueryRow(`SELECT revoked_at IS NOT NULL, is_default FROM provider_accounts WHERE id = $1`, accountID).Scan(&revoked, &isDefault)
	if !revoked || isDefault {
		t.Errorf("account: revoked=%v default=%v, want revoked and no longer the default", revoked, isDefault)
	}

	again, err := svc.RevokeAccount(context.Background(), RevokeAccountRequest{ID: accountID, WorkspaceID: workspaceID})
	if err != nil || !again.AlreadyRevoked {
		t.Errorf("a second disconnect: got %+v, %v; want already_revoked", again, err)
	}
}
