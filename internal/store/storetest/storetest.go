// Package storetest gives tests outside the store a fresh, migrated database, so that the
// backend a test runs against is chosen in one place rather than in every test file:
// Postgres when MAILRULES_TEST_POSTGRES_DSN is set (see pgtest), SQLite otherwise.
package storetest

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/TurtleByte-IN/mailrules/internal/crypto"
	"github.com/TurtleByte-IN/mailrules/internal/store"
	"github.com/TurtleByte-IN/mailrules/internal/store/pgtest"
)

// Master is the master key the stores New and InDir return seal and open secrets with: a
// fixed 32-byte test key, never one a real install has. A test that hands the data
// directory to the daemon writes it as master.key (crypto.MasterKeyFile) or sets it as
// cfg.MasterKey, so the daemon opens what the test sealed.
var Master = bytes.Repeat([]byte{0x5a}, 32)

// New opens an empty, migrated database for the test and returns the store over it, with
// the raw handle for tests that seed or inspect rows directly. Both close when the test
// ends. The store seals and opens secrets with Master.
//
// On Postgres the store runs as the app role, under row-level security, and the raw handle
// is the superuser, which row-level security does not apply to; it takes SQLite's ? and ?N
// placeholders, so seeding SQL runs on either backend.
func New(t testing.TB) (*store.Store, *sql.DB) {
	t.Helper()
	if pgtest.DSN() != "" {
		db := pgtest.Open(t)
		return store.New(db.App).WithKeys(crypto.MasterKey(Master)), db.Admin
	}
	return InDir(t, t.TempDir())
}

// InDir is New for a test that needs the database in a given data directory: one that
// later hands the directory to the daemon, or reopens it. The directory's database is
// migrated if it is not yet, and closed when the test ends.
//
// InDir is always SQLite, whatever the DSN: it is the database a daemon opens in its data
// directory. A daemon test on Postgres hands the daemon a URL from pgtest instead.
func InDir(t testing.TB, dir string) (*store.Store, *sql.DB) {
	t.Helper()
	ctx := t.Context()
	if err := place(dir); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := store.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	return store.New(db).WithKeys(crypto.MasterKey(Master)), db
}

// migrated is the file of an empty, migrated database, made once for the test binary: running
// every migration for each test took most of the time of the packages that open one in each.
var migrated = sync.OnceValues(func() (file []byte, err error) {
	dir, err := os.MkdirTemp("", "storetest")
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(dir)) }()
	ctx := context.Background()
	db, err := store.Open(ctx, dir)
	if err != nil {
		return nil, err
	}
	if err := errors.Join(store.Migrate(ctx, db), db.Close()); err != nil { // closing puts the WAL into the file
		return nil, err
	}
	return os.ReadFile(filepath.Join(dir, "mailrules.db"))
})

// place puts a copy of migrated in the data directory dir, unless it has a database already.
func place(dir string) error {
	path := filepath.Join(dir, "mailrules.db")
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	file, err := migrated()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return os.WriteFile(path, file, 0o600)
}

// SQLiteOnly skips the test when it would run on Postgres; why says what it needs SQLite
// for.
func SQLiteOnly(t testing.TB, why string) {
	t.Helper()
	if pgtest.DSN() != "" {
		t.Skip("needs SQLite: " + why)
	}
}

// Postgres reports whether New gives tests a Postgres database.
func Postgres() bool { return pgtest.DSN() != "" }
