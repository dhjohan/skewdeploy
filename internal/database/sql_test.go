package database_test

import (
	"context"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/dhjohan/skewdeploy/internal/database"
)

// TestOpenPGXIsLazy: opening a production session does not dial, so a
// well-formed DSN yields a usable (closed-cleanly) session with no server.
func TestOpenPGXIsLazy(t *testing.T) {
	t.Parallel()

	cred, err := database.NewCredentialFrom(repeatReader('A'))
	if err != nil {
		t.Fatalf("NewCredentialFrom = %v, want nil", err)
	}
	dsn, err := database.BuildDSN(database.RoleMigrator, cred, testHost, database.DatabaseName)
	if err != nil {
		t.Fatalf("BuildDSN = %v, want nil", err)
	}
	session, err := database.OpenPGX(context.Background(), dsn)
	if err != nil {
		t.Fatalf("OpenPGX = %v, want nil (lazy open)", err)
	}
	if session == nil {
		t.Fatal("OpenPGX returned a nil session")
	}
	if err := session.Close(); err != nil {
		t.Fatalf("Close = %v, want nil", err)
	}
}

// TestDSNParsesWithTheRealDriver: the returned DSNs are valid pgx inputs.
func TestDSNParsesWithTheRealDriver(t *testing.T) {
	t.Parallel()

	h := newHarness(t)
	svc, err := h.starter.Start(h.background(), validRequest())
	if err != nil {
		t.Fatalf("Start = %v, want nil; chain: %s", err, errChain(err))
	}
	dsns := svc.DSNs()
	for role, dsn := range map[string]database.DSN{
		database.RoleMigrator:   dsns.Migrator,
		database.RoleAppRuntime: dsns.AppRuntime,
	} {
		cfg, err := pgconn.ParseConfig(dsn.Reveal())
		if err != nil {
			t.Fatalf("%s DSN does not parse: %v", role, err)
		}
		if cfg.User != role {
			t.Fatalf("%s DSN user = %q, want %q", role, cfg.User, role)
		}
		if cfg.Host != testHost || cfg.Port != 5432 {
			t.Fatalf("%s DSN host/port = %q/%d, want %s/5432", role, cfg.Host, cfg.Port, testHost)
		}
		if cfg.Database != database.DatabaseName {
			t.Fatalf("%s DSN database = %q, want %q", role, cfg.Database, database.DatabaseName)
		}
		if cfg.Password == "" || strings.Contains(cfg.Password, "postgres://") {
			t.Fatalf("%s DSN password is empty or the whole DSN", role)
		}
		if len(cfg.Password) != database.CredentialLength {
			t.Fatalf("%s DSN password length = %d, want %d", role, len(cfg.Password), database.CredentialLength)
		}
	}
	if dsns.Migrator.Reveal() == dsns.AppRuntime.Reveal() {
		t.Fatal("migrator and app DSNs are identical, want distinct credentials")
	}
}

// repeatReader yields b forever (tests only).
type repeatReader byte

func (r repeatReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = byte(r)
	}
	return len(p), nil
}
