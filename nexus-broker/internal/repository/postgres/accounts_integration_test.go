//go:build integration

// Provider accounts against a real PostgreSQL: the migration of existing data,
// and Activate's supersede-within-the-account rule. sqlmock can't check either:
// both depend on partial unique indexes, ON CONFLICT inference and row locks.
//
// Run with:
//
//	NEXUS_TEST_DATABASE_URL="postgres://..." go test -tags=integration ./internal/repository/postgres/ -run Accounts -v
//
// Each test creates and drops its own database, so the URL's user needs CREATEDB.
package postgres

import (
	"context"
	"database/sql"
	"fmt"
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

const accountsMigration = "22_add_provider_accounts.sql"

// freshDB creates an empty database, applies the broker's migrations to it (all
// of them, or all but the accounts migration when withoutAccounts is set), and
// drops it when the test ends.
func freshDB(t *testing.T, withoutAccounts bool) (*sqlx.DB, string) {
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

	name := "accounts_" + strings.ReplaceAll(uuid.NewString()[:12], "-", "")
	if _, err := admin.Exec("CREATE DATABASE " + name); err != nil {
		t.Fatalf("create database: %v", err)
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("parse dsn: %v", err)
	}
	u.Path = "/" + name
	db, err := sqlx.Open("postgres", u.String())
	if err != nil {
		t.Fatalf("open test db: %v", err)
	}
	t.Cleanup(func() {
		db.Close()
		_, _ = admin.Exec("DROP DATABASE IF EXISTS " + name + " WITH (FORCE)")
	})

	dir := migrationsDir(t, withoutAccounts)
	if _, err := migrate.Run(db.DB, dir); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return db, u.String()
}

// migrationsDir is the broker's migrations directory, or a copy of it without
// the accounts migration.
func migrationsDir(t *testing.T, withoutAccounts bool) string {
	t.Helper()
	src, err := filepath.Abs("../../../migrations")
	if err != nil {
		t.Fatal(err)
	}
	if !withoutAccounts {
		return src
	}
	dst := t.TempDir()
	entries, err := os.ReadDir(src)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.IsDir() || e.Name() == accountsMigration {
			continue
		}
		body, err := os.ReadFile(filepath.Join(src, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dst, e.Name()), body, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dst
}

func applyAccountsMigration(t *testing.T, db *sqlx.DB) {
	t.Helper()
	body, err := os.ReadFile(filepath.Join(migrationsDir(t, false), accountsMigration))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(string(body)); err != nil {
		t.Fatalf("apply %s: %v", accountsMigration, err)
	}
}

func seedProvider(t *testing.T, db *sqlx.DB) uuid.UUID {
	t.Helper()
	id := uuid.New()
	if _, err := db.Exec(`
		INSERT INTO provider_profiles (id, name, client_id, auth_url, token_url, scopes, auth_type, enable_discovery)
		VALUES ($1, $2, 'client', 'https://example.test/auth', 'https://example.test/token', ARRAY['read'], 'oauth2', false)`,
		id, "itest-"+id.String()[:8]); err != nil {
		t.Fatalf("seed provider: %v", err)
	}
	return id
}

// seedConnection inserts a connection with the given status, last updated
// `age` ago (a Postgres interval), and returns its id.
func seedConnection(t *testing.T, db *sqlx.DB, workspaceID string, providerID uuid.UUID, status, age string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	if _, err := db.Exec(fmt.Sprintf(`
		INSERT INTO connections (id, workspace_id, provider_id, status, code_verifier, scopes, return_url, created_at, updated_at)
		VALUES ($1, $2, $3, $4, 'verifier', ARRAY['read'], 'https://app.test/done', NOW() - INTERVAL '%s', NOW() - INTERVAL '%s')`, age, age),
		id, workspaceID, providerID, status); err != nil {
		t.Fatalf("seed connection: %v", err)
	}
	return id
}

type connRow struct {
	Status    string
	AccountID uuid.NullUUID
}

func connection(t *testing.T, db *sqlx.DB, id uuid.UUID) connRow {
	t.Helper()
	var r connRow
	if err := db.QueryRow(`SELECT status, account_id FROM connections WHERE id = $1`, id).Scan(&r.Status, &r.AccountID); err != nil {
		t.Fatalf("read connection: %v", err)
	}
	return r
}

func defaultAccount(t *testing.T, db *sqlx.DB, workspaceID string, providerID uuid.UUID) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	if err := db.QueryRow(`
		SELECT id FROM provider_accounts
		WHERE workspace_id = $1 AND provider_id = $2 AND is_default AND revoked_at IS NULL`,
		workspaceID, providerID).Scan(&id); err != nil {
		t.Fatalf("read default account: %v", err)
	}
	return id
}

func TestAccountsMigrationAttachesTheConnectionResolveReturnsToday(t *testing.T) {
	db, _ := freshDB(t, true)
	p := seedProvider(t, db)

	// ws-a: an active connection left over from before reconnects superseded,
	// a newer active one (the one resolve returns), and a superseded one.
	leftover := seedConnection(t, db, "ws-a", p, "active", "3 days")
	newest := seedConnection(t, db, "ws-a", p, "active", "1 day")
	old := seedConnection(t, db, "ws-a", p, "superseded", "5 days")
	// ws-b: one active connection. ws-c: only a revoked one.
	onlyB := seedConnection(t, db, "ws-b", p, "active", "2 days")
	revokedC := seedConnection(t, db, "ws-c", p, "revoked", "2 days")

	applyAccountsMigration(t, db)

	accountA := defaultAccount(t, db, "ws-a", p)
	if got := connection(t, db, newest); got.Status != "active" || got.AccountID.UUID != accountA {
		t.Errorf("newest ws-a connection: got %+v, want active on the default account", got)
	}
	for name, id := range map[string]uuid.UUID{"leftover": leftover, "superseded": old, "revoked": revokedC} {
		if got := connection(t, db, id); got.AccountID.Valid {
			t.Errorf("%s connection was attached to an account; history stays unattached", name)
		}
	}
	if got := connection(t, db, leftover); got.Status != "active" {
		t.Errorf("leftover status changed to %q; the migration changes no status", got.Status)
	}
	if got := connection(t, db, onlyB); got.AccountID.UUID != defaultAccount(t, db, "ws-b", p) {
		t.Errorf("ws-b connection not attached to its default account")
	}
	var accountsC int
	_ = db.QueryRow(`SELECT COUNT(*) FROM provider_accounts WHERE workspace_id = 'ws-c'`).Scan(&accountsC)
	if accountsC != 0 {
		t.Errorf("ws-c has no active connection, so no account; got %d", accountsC)
	}

	// Applying it again (docker-entrypoint-initdb.d runs every file) changes nothing.
	applyAccountsMigration(t, db)
	var accounts int
	_ = db.QueryRow(`SELECT COUNT(*) FROM provider_accounts`).Scan(&accounts)
	if accounts != 2 {
		t.Errorf("accounts after a second run: got %d, want 2", accounts)
	}
}

func TestAccountsActivateSupersedesOnlyWithinTheAccount(t *testing.T) {
	db, _ := freshDB(t, false)
	repo := &connectionRepository{db: db}
	ctx := context.Background()
	p := seedProvider(t, db)

	// The first consent creates the workspace's default account.
	first := seedConnection(t, db, "ws", p, "pending", "0 seconds")
	accountID, err := repo.Activate(ctx, first, "ws", p)
	if err != nil {
		t.Fatalf("activate first: %v", err)
	}
	if accountID != defaultAccount(t, db, "ws", p) {
		t.Fatalf("first consent did not land on the default account")
	}

	// A second account (as identity capture will create) with its own grant.
	var other uuid.UUID
	if err := db.QueryRow(`
		INSERT INTO provider_accounts (workspace_id, provider_id, external_id, label)
		VALUES ('ws', $1, 'other-sub', 'other@example.test') RETURNING id`, p).Scan(&other); err != nil {
		t.Fatalf("seed second account: %v", err)
	}
	otherConn := seedConnection(t, db, "ws", p, "pending", "0 seconds")
	if _, err := db.Exec(`UPDATE connections SET status = 'active', account_id = $2 WHERE id = $1`, otherConn, other); err != nil {
		t.Fatalf("activate second account's grant: %v", err)
	}

	// Reconnecting the default account supersedes its previous grant only.
	again := seedConnection(t, db, "ws", p, "pending", "0 seconds")
	again2, err := repo.Activate(ctx, again, "ws", p)
	if err != nil {
		t.Fatalf("activate reconnect: %v", err)
	}
	if again2 != accountID {
		t.Errorf("reconnect landed on account %s, want %s", again2, accountID)
	}
	if got := connection(t, db, first); got.Status != "superseded" {
		t.Errorf("previous grant of the account: got %q, want superseded", got.Status)
	}
	if got := connection(t, db, again); got.Status != "active" || got.AccountID.UUID != accountID {
		t.Errorf("new grant: got %+v, want active on the account", got)
	}
	if got := connection(t, db, otherConn); got.Status != "active" {
		t.Errorf("the other account's grant: got %q, want it left active", got.Status)
	}
}

func TestAccountsActivateSupersedesAnUnattachedLeftover(t *testing.T) {
	db, _ := freshDB(t, false)
	repo := &connectionRepository{db: db}
	p := seedProvider(t, db)

	// An active connection with no account (one from before accounts) is replaced
	// by the next consent, as a reconnect always replaced it.
	leftover := seedConnection(t, db, "ws", p, "active", "1 day")
	next := seedConnection(t, db, "ws", p, "pending", "0 seconds")
	if _, err := repo.Activate(context.Background(), next, "ws", p); err != nil {
		t.Fatalf("activate: %v", err)
	}
	if got := connection(t, db, leftover); got.Status != "superseded" {
		t.Errorf("leftover: got %q, want superseded", got.Status)
	}
}

func TestAccountsActivateNeverRevivesARevokedConnection(t *testing.T) {
	db, _ := freshDB(t, false)
	repo := &connectionRepository{db: db}
	p := seedProvider(t, db)

	c := seedConnection(t, db, "ws", p, "pending", "0 seconds")
	if _, err := db.Exec(`UPDATE connections SET status = 'revoked', revoked_at = NOW() WHERE id = $1`, c); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Activate(context.Background(), c, "ws", p); err != nil {
		t.Fatalf("activate: %v", err)
	}
	if got := connection(t, db, c); got.Status != "revoked" {
		t.Errorf("revoked connection: got %q, want it to stay revoked", got.Status)
	}
}

func TestAccountsHoldOneActiveConnectionPerAccount(t *testing.T) {
	db, _ := freshDB(t, false)
	repo := &connectionRepository{db: db}
	p := seedProvider(t, db)

	c := seedConnection(t, db, "ws", p, "pending", "0 seconds")
	accountID, err := repo.Activate(context.Background(), c, "ws", p)
	if err != nil {
		t.Fatalf("activate: %v", err)
	}
	d := seedConnection(t, db, "ws", p, "pending", "0 seconds")
	_, err = db.Exec(`UPDATE connections SET status = 'active', account_id = $2 WHERE id = $1`, d, accountID)
	if err == nil || !strings.Contains(err.Error(), "connections_one_active_per_account") {
		t.Errorf("a second active connection on one account: got %v, want the unique index to refuse it", err)
	}
}

func TestAccountsConcurrentConsentsShareOneDefault(t *testing.T) {
	db, _ := freshDB(t, false)
	repo := &connectionRepository{db: db}
	p := seedProvider(t, db)

	const n = 8
	conns := make([]uuid.UUID, n)
	for i := range conns {
		conns[i] = seedConnection(t, db, "ws", p, "pending", "0 seconds")
	}
	errs := make(chan error, n)
	for _, c := range conns {
		go func(c uuid.UUID) {
			_, err := repo.Activate(context.Background(), c, "ws", p)
			errs <- err
		}(c)
	}
	for range conns {
		if err := <-errs; err != nil {
			t.Errorf("concurrent activate: %v", err)
		}
	}
	var accounts, active int
	_ = db.QueryRow(`SELECT COUNT(*) FROM provider_accounts WHERE workspace_id = 'ws'`).Scan(&accounts)
	_ = db.QueryRow(`SELECT COUNT(*) FROM connections WHERE workspace_id = 'ws' AND status = 'active'`).Scan(&active)
	if accounts != 1 || active != 1 {
		t.Errorf("after %d concurrent consents: %d accounts and %d active connections, want 1 and 1", n, accounts, active)
	}
}
