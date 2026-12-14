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
	"time"

	"github.com/Prescott-Data/nexus-framework/nexus-broker/internal/domain"
	"github.com/Prescott-Data/nexus-framework/nexus-broker/internal/migrate"
	"github.com/Prescott-Data/nexus-framework/nexus-broker/internal/repository"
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
	accountID, err := repo.Activate(ctx, first, "ws", p, nil, nil)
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
	again2, err := repo.Activate(ctx, again, "ws", p, nil, nil)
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
	if _, err := repo.Activate(context.Background(), next, "ws", p, nil, nil); err != nil {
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
	if _, err := repo.Activate(context.Background(), c, "ws", p, nil, nil); err != nil {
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
	accountID, err := repo.Activate(context.Background(), c, "ws", p, nil, nil)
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
			_, err := repo.Activate(context.Background(), c, "ws", p, nil, nil)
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

// --- With identities (#130 step 2) -------------------------------------------------

func account(t *testing.T, db *sqlx.DB, id uuid.UUID) (externalID sql.NullString, label sql.NullString, isDefault bool) {
	t.Helper()
	if err := db.QueryRow(`SELECT external_id, label, is_default FROM provider_accounts WHERE id = $1`, id).
		Scan(&externalID, &label, &isDefault); err != nil {
		t.Fatalf("read account: %v", err)
	}
	return
}

func activate(t *testing.T, repo *connectionRepository, db *sqlx.DB, p uuid.UUID, identity *domain.AccountIdentity, earlier *domain.IdentifiedAccount) (connID, accountID uuid.UUID) {
	t.Helper()
	connID = seedConnection(t, db, "ws", p, "pending", "0 seconds")
	accountID, err := repo.Activate(context.Background(), connID, "ws", p, identity, earlier)
	if err != nil {
		t.Fatalf("activate: %v", err)
	}
	return connID, accountID
}

func TestAccountsASecondIdentityIsAddedBesideTheFirst(t *testing.T) {
	db, _ := freshDB(t, false)
	repo := &connectionRepository{db: db}
	p := seedProvider(t, db)

	connA, accA := activate(t, repo, db, p, &domain.AccountIdentity{ExternalID: "sub-a", Label: "a@example.test"}, nil)
	connB, accB := activate(t, repo, db, p, &domain.AccountIdentity{ExternalID: "sub-b", Label: "b@example.test"}, nil)

	if accA == accB {
		t.Fatal("two identities landed on one account")
	}
	if got := connection(t, db, connA); got.Status != "active" {
		t.Errorf("first account's grant: got %q, want it still active", got.Status)
	}
	if got := connection(t, db, connB); got.Status != "active" || got.AccountID.UUID != accB {
		t.Errorf("second account's grant: got %+v", got)
	}
	ext, label, isDefault := account(t, db, accA)
	if ext.String != "sub-a" || label.String != "a@example.test" || !isDefault {
		t.Errorf("first account: %v %v default=%v, want sub-a, its email, default", ext, label, isDefault)
	}
	if _, _, isDefault := account(t, db, accB); isDefault {
		t.Error("the second account became the default; the default changes only when asked")
	}
}

func TestAccountsReconnectingAnIdentitySupersedesOnlyItsGrant(t *testing.T) {
	db, _ := freshDB(t, false)
	repo := &connectionRepository{db: db}
	p := seedProvider(t, db)

	connA, accA := activate(t, repo, db, p, &domain.AccountIdentity{ExternalID: "sub-a", Label: "old@example.test"}, nil)
	connB, _ := activate(t, repo, db, p, &domain.AccountIdentity{ExternalID: "sub-b"}, nil)
	connA2, accA2 := activate(t, repo, db, p, &domain.AccountIdentity{ExternalID: "sub-a", Label: "new@example.test"}, nil)

	if accA2 != accA {
		t.Fatalf("reconnect landed on account %s, want %s", accA2, accA)
	}
	if got := connection(t, db, connA); got.Status != "superseded" {
		t.Errorf("the account's previous grant: got %q, want superseded", got.Status)
	}
	if got := connection(t, db, connA2); got.Status != "active" {
		t.Errorf("the account's new grant: got %q, want active", got.Status)
	}
	if got := connection(t, db, connB); got.Status != "active" {
		t.Errorf("the other account's grant: got %q, want it left active", got.Status)
	}
	if _, label, _ := account(t, db, accA); label.String != "new@example.test" {
		t.Errorf("label: got %q, want it refreshed", label.String)
	}
	// A consent whose identity has no label keeps the label the account has.
	activate(t, repo, db, p, &domain.AccountIdentity{ExternalID: "sub-a"}, nil)
	if _, label, _ := account(t, db, accA); label.String != "new@example.test" {
		t.Errorf("label after a consent without one: got %q, want it kept", label.String)
	}
}

func TestAccountsTheUnidentifiedAccountTakesItsOwnIdentity(t *testing.T) {
	db, _ := freshDB(t, false)
	repo := &connectionRepository{db: db}
	p := seedProvider(t, db)

	// An account from before identities, with its grant.
	legacyConn, legacy := activate(t, repo, db, p, nil, nil)
	u, err := repo.UnidentifiedAccount(context.Background(), "ws", p)
	if err != nil || u.AccountID != legacy || u.ConnectionID != legacyConn {
		t.Fatalf("UnidentifiedAccount: got %+v, %v", u, err)
	}

	// A consent for another account, after the broker learned the legacy one is "sub-a".
	connB, accB := activate(t, repo, db, p, &domain.AccountIdentity{ExternalID: "sub-b"},
		&domain.IdentifiedAccount{AccountID: legacy, ExternalID: "sub-a"})

	if accB == legacy {
		t.Fatal("another account's consent landed on the legacy account")
	}
	if got := connection(t, db, legacyConn); got.Status != "active" {
		t.Errorf("legacy grant: got %q, want it left active", got.Status)
	}
	if got := connection(t, db, connB); got.Status != "active" {
		t.Errorf("new grant: got %q", got.Status)
	}
	if ext, _, isDefault := account(t, db, legacy); ext.String != "sub-a" || !isDefault {
		t.Errorf("legacy account: external id %v default=%v, want sub-a and still the default", ext, isDefault)
	}
	if _, err := repo.UnidentifiedAccount(context.Background(), "ws", p); err != sql.ErrNoRows {
		t.Errorf("after identification: got %v, want no unidentified account", err)
	}
}

func TestAccountsAConsentForTheUnidentifiedAccountReconnectsIt(t *testing.T) {
	db, _ := freshDB(t, false)
	repo := &connectionRepository{db: db}
	p := seedProvider(t, db)

	legacyConn, legacy := activate(t, repo, db, p, nil, nil)
	newConn, acc := activate(t, repo, db, p, &domain.AccountIdentity{ExternalID: "sub-a", Label: "a@example.test"},
		&domain.IdentifiedAccount{AccountID: legacy, ExternalID: "sub-a"})

	if acc != legacy {
		t.Fatalf("the same account's consent landed on %s, want the legacy account %s", acc, legacy)
	}
	if got := connection(t, db, legacyConn); got.Status != "superseded" {
		t.Errorf("legacy grant: got %q, want superseded by the reconnect", got.Status)
	}
	if got := connection(t, db, newConn); got.Status != "active" {
		t.Errorf("new grant: got %q", got.Status)
	}
	var accounts int
	_ = db.QueryRow(`SELECT COUNT(*) FROM provider_accounts WHERE workspace_id = 'ws'`).Scan(&accounts)
	if accounts != 1 {
		t.Errorf("accounts: got %d, want 1", accounts)
	}
}

func TestAccountsAnUnidentifiableLegacyAccountIsLeftAlone(t *testing.T) {
	db, _ := freshDB(t, false)
	repo := &connectionRepository{db: db}
	p := seedProvider(t, db)

	// The broker could not learn which account the legacy one is: no earlier.
	legacyConn, legacy := activate(t, repo, db, p, nil, nil)
	connB, accB := activate(t, repo, db, p, &domain.AccountIdentity{ExternalID: "sub-b"}, nil)

	if accB == legacy {
		t.Fatal("landed on the legacy account without knowing it is the same one")
	}
	if got := connection(t, db, legacyConn); got.Status != "active" {
		t.Errorf("legacy grant: got %q, want it left active (nothing is superseded on a guess)", got.Status)
	}
	if got := connection(t, db, connB); got.Status != "active" {
		t.Errorf("new grant: got %q", got.Status)
	}
	if ext, _, isDefault := account(t, db, legacy); ext.Valid || !isDefault {
		t.Errorf("legacy account: external id %v default=%v, want still unidentified and the default", ext, isDefault)
	}
}

func TestAccountsConcurrentConsentsForTwoIdentities(t *testing.T) {
	db, _ := freshDB(t, false)
	repo := &connectionRepository{db: db}
	p := seedProvider(t, db)

	const perAccount = 5
	type job struct {
		conn uuid.UUID
		sub  string
	}
	var jobs []job
	for i := 0; i < perAccount; i++ {
		for _, sub := range []string{"sub-a", "sub-b"} {
			jobs = append(jobs, job{seedConnection(t, db, "ws", p, "pending", "0 seconds"), sub})
		}
	}
	errs := make(chan error, len(jobs))
	for _, j := range jobs {
		go func(j job) {
			_, err := repo.Activate(context.Background(), j.conn, "ws", p, &domain.AccountIdentity{ExternalID: j.sub}, nil)
			errs <- err
		}(j)
	}
	for range jobs {
		if err := <-errs; err != nil {
			t.Errorf("concurrent activate: %v", err)
		}
	}
	var accounts, active, defaults int
	_ = db.QueryRow(`SELECT COUNT(*) FROM provider_accounts WHERE workspace_id = 'ws'`).Scan(&accounts)
	_ = db.QueryRow(`SELECT COUNT(*) FROM connections WHERE workspace_id = 'ws' AND status = 'active'`).Scan(&active)
	_ = db.QueryRow(`SELECT COUNT(*) FROM provider_accounts WHERE workspace_id = 'ws' AND is_default`).Scan(&defaults)
	if accounts != 2 || active != 2 || defaults != 1 {
		t.Errorf("after %d concurrent consents for two identities: %d accounts, %d active, %d defaults; want 2, 2, 1",
			len(jobs), accounts, active, defaults)
	}
}

// --- Resolve, list, default, disconnect (#130 step 3) -------------------------------

func providerName(t *testing.T, db *sqlx.DB, id uuid.UUID) string {
	t.Helper()
	var name string
	if err := db.QueryRow(`SELECT name FROM provider_profiles WHERE id = $1`, id).Scan(&name); err != nil {
		t.Fatal(err)
	}
	return name
}

func resolveID(t *testing.T, repo *connectionRepository, name, account string) (uuid.UUID, error) {
	t.Helper()
	conn, err := repo.GetActiveByWorkspaceAndProvider(context.Background(), "ws", name, account)
	if err != nil {
		return uuid.Nil, err
	}
	return conn.ID, nil
}

func TestAccountsResolveReturnsTheDefaultNotTheNewest(t *testing.T) {
	db, _ := freshDB(t, false)
	repo := &connectionRepository{db: db}
	p := seedProvider(t, db)
	name := providerName(t, db, p)

	connA, accA := activate(t, repo, db, p, &domain.AccountIdentity{ExternalID: "sub-a", Label: "a@example.test"}, nil)
	connB, accB := activate(t, repo, db, p, &domain.AccountIdentity{ExternalID: "sub-b", Label: "b@example.test"}, nil)

	if got, err := resolveID(t, repo, name, ""); err != nil || got != connA {
		t.Errorf("resolve without account: got %s, %v; want the default account's connection %s (not the newer %s)", got, err, connA, connB)
	}
	for _, by := range []string{accB.String(), "sub-b", "b@example.test"} {
		if got, err := resolveID(t, repo, name, by); err != nil || got != connB {
			t.Errorf("resolve account=%q: got %s, %v; want %s", by, got, err, connB)
		}
	}
	if _, err := resolveID(t, repo, name, "nobody@example.test"); err != sql.ErrNoRows {
		t.Errorf("resolve an unknown account: got %v, want sql.ErrNoRows", err)
	}

	// Moving the default moves what resolve returns.
	if err := repo.SetDefaultAccount(context.Background(), accB); err != nil {
		t.Fatalf("SetDefaultAccount: %v", err)
	}
	if got, _ := resolveID(t, repo, name, ""); got != connB {
		t.Errorf("after making B the default: got %s, want %s", got, connB)
	}
	if _, _, isDefault := account(t, db, accA); isDefault {
		t.Error("A is still marked default")
	}
}

func TestAccountsResolveFallsBackToTheNewest(t *testing.T) {
	db, _ := freshDB(t, false)
	repo := &connectionRepository{db: db}
	p := seedProvider(t, db)
	name := providerName(t, db, p)

	// Before accounts: only unattached connections; the newest wins, as before.
	seedConnection(t, db, "ws", p, "active", "2 days")
	newest := seedConnection(t, db, "ws", p, "active", "1 day")
	if got, err := resolveID(t, repo, name, ""); err != nil || got != newest {
		t.Errorf("unattached connections: got %s, %v; want the newest %s", got, err, newest)
	}

	// A default with no active connection: the newest other account's.
	db2, _ := freshDB(t, false)
	repo2 := &connectionRepository{db: db2}
	p2 := seedProvider(t, db2)
	name2 := providerName(t, db2, p2)
	connA, _ := activate(t, repo2, db2, p2, &domain.AccountIdentity{ExternalID: "sub-a"}, nil)
	connB, _ := activate(t, repo2, db2, p2, &domain.AccountIdentity{ExternalID: "sub-b"}, nil)
	if _, err := db2.Exec(`UPDATE connections SET status = 'revoked', revoked_at = NOW() WHERE id = $1`, connA); err != nil {
		t.Fatal(err)
	}
	if got, err := resolveID(t, repo2, name2, ""); err != nil || got != connB {
		t.Errorf("default without an active connection: got %s, %v; want %s", got, err, connB)
	}
}

func TestAccountsResolveRefusesAnAmbiguousLabel(t *testing.T) {
	db, _ := freshDB(t, false)
	repo := &connectionRepository{db: db}
	p := seedProvider(t, db)
	name := providerName(t, db, p)

	_, accA := activate(t, repo, db, p, &domain.AccountIdentity{ExternalID: "sub-a", Label: "shared"}, nil)
	connB, _ := activate(t, repo, db, p, &domain.AccountIdentity{ExternalID: "sub-b", Label: "shared"}, nil)

	if _, err := resolveID(t, repo, name, "shared"); err != repository.ErrAccountAmbiguous {
		t.Errorf("a label two accounts share: got %v, want ErrAccountAmbiguous", err)
	}
	if got, err := resolveID(t, repo, name, "sub-b"); err != nil || got != connB {
		t.Errorf("the external id still names one: got %s, %v", got, err)
	}
	// A disconnected account no longer matches, so the label is unambiguous again.
	if err := repo.MarkAccountRevoked(context.Background(), accA); err != nil {
		t.Fatal(err)
	}
	if got, err := resolveID(t, repo, name, "shared"); err != nil || got != connB {
		t.Errorf("after disconnecting A: got %s, %v; want %s", got, err, connB)
	}
}

func TestAccountsListShowsEachAccountWithItsConnection(t *testing.T) {
	db, _ := freshDB(t, false)
	repo := &connectionRepository{db: db}
	p := seedProvider(t, db)
	other := seedProvider(t, db)
	name := providerName(t, db, p)

	connA, accA := activate(t, repo, db, p, &domain.AccountIdentity{ExternalID: "sub-a", Label: "a@example.test"}, nil)
	_, accB := activate(t, repo, db, p, &domain.AccountIdentity{ExternalID: "sub-b"}, nil)
	activate(t, repo, db, other, nil, nil)
	revoked, _ := activate(t, repo, db, p, &domain.AccountIdentity{ExternalID: "sub-c"}, nil)
	var accC uuid.UUID
	_ = db.QueryRow(`SELECT account_id FROM connections WHERE id = $1`, revoked).Scan(&accC)
	if err := repo.MarkAccountRevoked(context.Background(), accC); err != nil {
		t.Fatal(err)
	}

	accounts, err := repo.ListAccounts(context.Background(), "ws", name)
	if err != nil {
		t.Fatalf("ListAccounts: %v", err)
	}
	if len(accounts) != 2 {
		t.Fatalf("accounts for the provider: got %d, want 2 (the disconnected one left out)", len(accounts))
	}
	first := accounts[0]
	if first.ID != accA || !first.IsDefault || first.Label == nil || *first.Label != "a@example.test" {
		t.Errorf("first: got %+v, want A, default, labelled", first)
	}
	if first.Connection == nil || first.Connection.ID != connA || first.Connection.Status != "active" {
		t.Errorf("A's connection: got %+v", first.Connection)
	}
	if accounts[1].ID != accB || accounts[1].IsDefault {
		t.Errorf("second: got %+v, want B, not default", accounts[1])
	}
	all, _ := repo.ListAccounts(context.Background(), "ws", "")
	if len(all) != 3 {
		t.Errorf("every provider: got %d accounts, want 3", len(all))
	}

	// Listings of connections name each one's account.
	summaries, err := repo.ListByWorkspace(context.Background(), "ws")
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range summaries {
		if s.ID == connA && (s.AccountID == nil || *s.AccountID != accA || s.AccountLabel == nil || *s.AccountLabel != "a@example.test") {
			t.Errorf("connection summary: got account %v %v", s.AccountID, s.AccountLabel)
		}
	}
}

func TestAccountsDefaultAndLabelOnlyOnAccountsInUse(t *testing.T) {
	db, _ := freshDB(t, false)
	repo := &connectionRepository{db: db}
	p := seedProvider(t, db)

	_, accA := activate(t, repo, db, p, &domain.AccountIdentity{ExternalID: "sub-a"}, nil)
	connB, accB := activate(t, repo, db, p, &domain.AccountIdentity{ExternalID: "sub-b"}, nil)

	if err := repo.SetAccountLabel(context.Background(), accB, "work"); err != nil {
		t.Fatal(err)
	}
	if _, label, _ := account(t, db, accB); label.String != "work" {
		t.Errorf("label: got %q", label.String)
	}
	ids, err := repo.AccountConnectionIDs(context.Background(), accB)
	if err != nil || len(ids) != 1 || ids[0] != connB {
		t.Errorf("AccountConnectionIDs: got %v, %v", ids, err)
	}
	if err := repo.MarkAccountRevoked(context.Background(), accB); err != nil {
		t.Fatal(err)
	}
	if err := repo.SetDefaultAccount(context.Background(), accB); err != sql.ErrNoRows {
		t.Errorf("making a disconnected account the default: got %v, want sql.ErrNoRows", err)
	}
	if err := repo.SetAccountLabel(context.Background(), accB, "x"); err != sql.ErrNoRows {
		t.Errorf("labelling a disconnected account: got %v, want sql.ErrNoRows", err)
	}
	if _, _, isDefault := account(t, db, accA); !isDefault {
		t.Error("A lost the default")
	}
	got, err := repo.GetAccount(context.Background(), accB)
	if err != nil || got.RevokedAt == nil || got.IsDefault {
		t.Errorf("GetAccount of a disconnected account: got %+v, %v", got, err)
	}
}

// The status a caller is told is read with the consent's link lifetime.
func TestGetWithProviderReadsWhenAConsentLapses(t *testing.T) {
	db, _ := freshDB(t, false)
	provider := seedProvider(t, db)
	var id uuid.UUID
	if err := db.QueryRow(`
		INSERT INTO connections (workspace_id, provider_id, return_url, expires_at)
		VALUES ('ws', $1, 'https://app.test/back', NOW() - INTERVAL '1 minute')
		RETURNING id`, provider).Scan(&id); err != nil {
		t.Fatal(err)
	}
	conn, err := NewConnectionRepository(db).GetWithProvider(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if got := conn.StatusAt(time.Now()); got != "expired" {
		t.Fatalf("lapsed pending consent reads %q, want expired", got)
	}
}
