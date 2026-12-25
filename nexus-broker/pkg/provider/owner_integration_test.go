//go:build integration

// Provider profiles owned by one workspace, against a real PostgreSQL: name
// uniqueness is held by partial unique indexes, which sqlmock cannot check.
//
// Run with:
//
//	NEXUS_TEST_DATABASE_URL="postgres://..." go test -tags=integration ./pkg/provider/ -run Owned -v
//
// Each test creates and drops its own database, so the URL's user needs CREATEDB.
package provider

import (
	"database/sql"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Prescott-Data/nexus-framework/nexus-broker/internal/migrate"
	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	_ "github.com/lib/pq"
)

func ownedTestStore(t *testing.T) (*Store, *sqlx.DB) {
	t.Helper()
	dsn := os.Getenv("NEXUS_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("NEXUS_TEST_DATABASE_URL not set; skipping integration test")
	}
	admin, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatalf("open admin db: %v", err)
	}
	t.Cleanup(func() { admin.Close() })
	name := "owned_" + strings.ReplaceAll(uuid.NewString()[:12], "-", "")
	if _, err := admin.Exec("CREATE DATABASE " + name); err != nil {
		t.Fatalf("create database: %v", err)
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	db, err := sqlx.Open("postgres", u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		db.Close()
		_, _ = admin.Exec("DROP DATABASE IF EXISTS " + name + " WITH (FORCE)")
	})
	dir, err := filepath.Abs("../../migrations")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := migrate.Run(db.DB, dir); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return NewStore(db), db
}

func registerJSON(t *testing.T, s *Store, js string) *Profile {
	t.Helper()
	p, err := s.RegisterProfile(js)
	if err != nil {
		t.Fatalf("register %s: %v", js, err)
	}
	return p
}

const staticProfile = `{"name":"drive","auth_type":"api_key"`

// An owned profile may share its name with the global one and with other
// workspaces' owned ones; within one owner (or among global profiles) a name
// is still unique.
func TestIntegrationOwnedProfileNamesArePerOwner(t *testing.T) {
	s, _ := ownedTestStore(t)

	global := registerJSON(t, s, staticProfile+`}`)
	ownedA := registerJSON(t, s, staticProfile+`,"owner_workspace":"ws-a"}`)
	registerJSON(t, s, staticProfile+`,"owner_workspace":"ws-b"}`)

	if ownedA.OwnerWorkspace == nil || *ownedA.OwnerWorkspace != "ws-a" {
		t.Fatalf("owned profile owner = %v, want ws-a", ownedA.OwnerWorkspace)
	}
	if _, err := s.RegisterProfile(staticProfile + `,"owner_workspace":"ws-a"}`); err == nil {
		t.Errorf("a second owned profile with the same name for the same workspace was accepted")
	}
	if _, err := s.RegisterProfile(staticProfile + `}`); err == nil {
		t.Errorf("a second global profile with the same name was accepted")
	}

	got, err := s.GetProfile(ownedA.ID)
	if err != nil || got.OwnerWorkspace == nil || *got.OwnerWorkspace != "ws-a" {
		t.Fatalf("GetProfile(owned) = %+v, %v; want owner ws-a", got, err)
	}
	if g, err := s.GetProfile(global.ID); err != nil || g.OwnerWorkspace != nil {
		t.Fatalf("GetProfile(global) = %+v, %v; want no owner", g, err)
	}
}

// Name lookups and catalogs see only global profiles; the owner listing sees
// exactly the owner's profiles.
func TestIntegrationOwnedProfilesStayOutOfCatalogs(t *testing.T) {
	s, _ := ownedTestStore(t)

	global := registerJSON(t, s, staticProfile+`}`)
	ownedA := registerJSON(t, s, staticProfile+`,"owner_workspace":"ws-a"}`)
	onlyOwned := registerJSON(t, s, `{"name":"private-crm","auth_type":"api_key","owner_workspace":"ws-a"}`)
	registerJSON(t, s, `{"name":"other","auth_type":"api_key","owner_workspace":"ws-ab"}`)

	byName, err := s.GetProfileByName("drive")
	if err != nil || byName.ID != global.ID {
		t.Fatalf("GetProfileByName(drive) = %+v, %v; want the global profile", byName, err)
	}
	if _, err := s.GetProfileByName("private-crm"); err == nil {
		t.Errorf("an owned profile was found by name")
	}

	list, err := s.ListProfiles()
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].ID != global.ID.String() {
		t.Errorf("ListProfiles = %+v, want only the global profile", list)
	}

	md, err := s.GetMetadata()
	if err != nil {
		t.Fatal(err)
	}
	if entry, ok := md["api_key"]["drive"].(map[string]interface{}); !ok || entry["id"] != global.ID.String() {
		t.Errorf("metadata drive = %v, want the global profile", md["api_key"]["drive"])
	}
	if _, ok := md["api_key"]["private-crm"]; ok {
		t.Errorf("an owned profile is in the metadata catalog")
	}

	health, err := s.GetAllHealthStatuses()
	if err != nil {
		t.Fatal(err)
	}
	if len(health) != 1 || health[0].ID != global.ID {
		t.Errorf("health = %+v, want only the global profile", health)
	}

	owned, err := s.ListOwnedProfiles("ws-a")
	if err != nil {
		t.Fatal(err)
	}
	ids := map[uuid.UUID]bool{}
	for _, p := range owned {
		ids[p.ID] = true
	}
	if len(owned) != 2 || !ids[ownedA.ID] || !ids[onlyOwned.ID] {
		t.Errorf("ListOwnedProfiles(ws-a) = %+v, want exactly ws-a's two profiles", owned)
	}
	if none, err := s.ListOwnedProfiles("ws"); err != nil || len(none) != 0 {
		t.Errorf("ListOwnedProfiles(ws) = %+v, %v; want none (no prefix matching)", none, err)
	}
}

// Deleting by name is a name lookup: it touches only the global profile.
func TestIntegrationDeleteByNameLeavesOwnedProfiles(t *testing.T) {
	s, _ := ownedTestStore(t)

	registerJSON(t, s, staticProfile+`}`)
	ownedA := registerJSON(t, s, staticProfile+`,"owner_workspace":"ws-a"}`)

	n, err := s.DeleteProfileByName("drive")
	if err != nil || n != 1 {
		t.Fatalf("DeleteProfileByName = %d, %v; want 1", n, err)
	}
	if _, err := s.GetProfile(ownedA.ID); err != nil {
		t.Errorf("the owned profile was deleted with the global one: %v", err)
	}
	// The name is free again among global profiles.
	registerJSON(t, s, staticProfile+`}`)
}
