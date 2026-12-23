package daemon

import (
	"context"
	"errors"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/emersion/go-imap/v2"
	"github.com/jackc/pgx/v5"
	"github.com/pressly/goose/v3"

	"github.com/TurtleByte-IN/mailrules/internal/config"
	"github.com/TurtleByte-IN/mailrules/internal/mail/imap/imaptest"
	"github.com/TurtleByte-IN/mailrules/internal/store"
	"github.com/TurtleByte-IN/mailrules/internal/store/migrations"
	"github.com/TurtleByte-IN/mailrules/internal/store/pgtest"
)

func postgresOnly(t *testing.T) *pgtest.DB {
	t.Helper()
	if pgtest.DSN() == "" {
		t.Skip("needs Postgres: set " + pgtest.EnvDSN)
	}
	return pgtest.Open(t)
}

// The hosted build end to end on Postgres: the daemon runs as the app role with the mailbox
// workers on the worker role, connects a mailbox, and sorts an email, and what it stored is
// its tenant's alone.
func TestPostgresEndToEnd(t *testing.T) {
	db := postgresOnly(t)
	srv := imaptest.Start(t, imap.CapSet{imap.CapIMAP4rev1: {}, imap.CapMove: {}, imap.CapUIDPlus: {}})
	if err := srv.User.Create("Receipts", nil); err != nil {
		t.Fatal(err)
	}
	d := serveWithEnv(t, srv.TLS, map[string]string{
		"MAILRULES_DATABASE_URL":        db.URL(pgtest.AsApp),
		"MAILRULES_WORKER_DATABASE_URL": db.URL(pgtest.AsWorker),
	})
	c := d.c
	c.do(http.MethodPost, "/api/accounts", map[string]any{"preset": "generic", "host": srv.Host, "port": srv.Port, "tls_mode": "implicit",
		"username": imaptest.Username, "password": imaptest.Password}, http.StatusCreated)
	c.do(http.MethodPatch, "/api/settings", map[string]any{"dry_run": false}, http.StatusOK)
	c.do(http.MethodPost, "/api/rules/batch", map[string]any{"rules": []map[string]any{{"name": "Receipts",
		"conditions": map[string]any{"field": "subject", "op": "contains_any", "value": []string{"Receipt"}},
		"actions":    []map[string]any{{"type": "move", "folder": "Receipts"}}}}}, http.StatusCreated)
	eventually(t, "the mailbox goes live", func() (bool, string) { a := c.account(1); return a.Status == "live", a.Status })
	srv.Append(t, "INBOX", receipt(1))
	eventually(t, "the receipt is sorted", func() (bool, string) {
		n := count(t, srv, "Receipts")
		return n == 1, strconv.Itoa(int(n)) + " in Receipts"
	})

	// The workers ran as the worker role, the rest as the app role.
	ctx := t.Context()
	for _, role := range []string{pgtest.AsApp, pgtest.AsWorker} {
		var n int
		if err := db.Admin.QueryRowContext(ctx, `SELECT COUNT(*) FROM pg_stat_activity WHERE datname = $1 AND usename = $2`, db.Name, role).Scan(&n); err != nil || n == 0 {
			t.Errorf("no connection as %s (%d, %v)", role, n, err)
		}
	}
	// The rows are the self-host tenant's: the app role sees them in its scope and none in
	// another tenant's or in none.
	messages := func(tenant string) int {
		tx, err := db.App.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback() }()
		if tenant != "" {
			if _, err := tx.ExecContext(ctx, `SELECT set_config('app.tenant_id', $1, true)`, tenant); err != nil {
				t.Fatal(err)
			}
		}
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM messages`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if got := messages(strconv.FormatInt(store.SelfHostTenant, 10)); got != 1 {
		t.Errorf("the tenant's own messages: %d, want 1", got)
	}
	if got := messages("2"); got != 0 {
		t.Errorf("another tenant sees %d messages", got)
	}
	if got := messages(""); got != 0 {
		t.Errorf("no tenant sees %d messages", got)
	}
}

// Migrations run as the owner, only through `mailrules migrate` and
// MAILRULES_MIGRATE_DATABASE_URL; a daemon on Postgres refuses a schema it was not built for.
func TestPostgresMigrateAndSchemaCheck(t *testing.T) {
	db := postgresOnly(t)
	ctx := t.Context()
	load := func(env map[string]string) *config.Config {
		cfg, err := config.Load(nil, func(k string) string { return env[k] })
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	app := map[string]string{"MAILRULES_DATA_DIR": t.TempDir(), "MAILRULES_DATABASE_URL": db.URL(pgtest.AsApp)}
	if err := migrate(ctx, load(app)); err == nil {
		t.Error("migrate ran with the app's URL alone")
	}
	if err := migrate(ctx, load(map[string]string{"MAILRULES_MIGRATE_DATABASE_URL": db.URL(pgtest.AsOwner)})); err != nil {
		t.Fatalf("migrate as the owner: %v", err)
	}
	dbs, err := openDatabases(ctx, load(app))
	if err != nil {
		t.Fatalf("open a migrated database: %v", err)
	}
	dbs.Close()
	// One migration short: as a database migrated by an older build would be. The newest
	// migration is rolled back rather than only struck from the history, which would leave
	// its changes in place for migrating again to run into.
	owner, err := store.OpenPostgres(ctx, db.URL(pgtest.AsOwner))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = owner.Close() }()
	p, err := goose.NewProvider(goose.DialectPostgres, owner, migrations.Postgres())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.Down(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := openDatabases(ctx, load(app)); !errors.Is(err, store.ErrSchema) {
		t.Fatalf("a schema one migration behind: %v, want ErrSchema", err)
	}
	if err := migrate(context.Background(), load(map[string]string{"MAILRULES_MIGRATE_DATABASE_URL": db.URL(pgtest.AsOwner)})); err != nil {
		t.Fatalf("migrate it again: %v", err)
	}
	if dbs, err := openDatabases(ctx, load(app)); err != nil {
		t.Errorf("after migrating: %v", err)
	} else {
		dbs.Close()
	}
	// A migration ahead: as a newer build would leave it.
	if _, err := db.Admin.ExecContext(ctx, `INSERT INTO goose_db_version (version_id, is_applied) VALUES (9999, TRUE)`); err != nil {
		t.Fatal(err)
	}
	if _, err := openDatabases(ctx, load(app)); !errors.Is(err, store.ErrSchema) {
		t.Errorf("a schema from a newer build: %v, want ErrSchema", err)
	}
}

// The step the install guide gives for going back from schema 37, as written there: it
// leaves the schema version 36 had and every row, refuses a second run, and the database
// can be upgraded again.
func TestPostgresGoingBackFrom37(t *testing.T) {
	db := postgresOnly(t)
	ctx := t.Context()
	guide, err := os.ReadFile("../../docs/guide/install.md")
	if err != nil {
		t.Fatal(err)
	}
	_, section, _ := strings.Cut(string(guide), "### Going back from schema version 37")
	_, block, _ := strings.Cut(section, "```sql\n")
	step, _, ok := strings.Cut(block, "```")
	if !ok {
		t.Fatal("the guide has no step for going back from schema 37")
	}
	owner, err := store.OpenPostgres(ctx, db.URL(pgtest.AsOwner))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = owner.Close() }()
	p, err := goose.NewProvider(goose.DialectPostgres, owner, migrations.Postgres())
	if err != nil {
		t.Fatal(err)
	}
	columns := func() string {
		t.Helper()
		var out string
		if err := db.Admin.QueryRowContext(ctx, `SELECT string_agg(table_name || '.' || column_name || ' ' || data_type, ',' ORDER BY table_name, column_name)
			FROM information_schema.columns WHERE table_schema = 'public'`).Scan(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	to := func(up bool, version int64) {
		t.Helper()
		var err error
		if up {
			_, err = p.UpTo(ctx, version)
		} else {
			_, err = p.DownTo(ctx, version)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	to(false, 36)
	at36 := columns()
	to(true, 37)

	reasons := []string{"Gave up after 6 retries: decide: the decision model failed: x", "Gave up after 1 retry: decide: the decision model failed: x", "Might be a newsletter"}
	conn, err := db.Admin.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if _, err := conn.ExecContext(ctx, `SET session_replication_role = replica`); err != nil { // rows without their parents
		t.Fatal(err)
	}
	for i, r := range reasons {
		if _, err := conn.ExecContext(ctx, `INSERT INTO decisions (tenant_id, message_id, stage, reason, created_at, model_failed) VALUES (1, $1, 'none', $2, 1, $3)`, i+1, r, i < 2); err != nil {
			t.Fatal(err)
		}
	}
	back := func() error {
		cfg, err := pgx.ParseConfig(db.URL(pgtest.AsOwner))
		if err != nil {
			t.Fatal(err)
		}
		c, err := pgx.ConnectConfig(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = c.Close(ctx) }()
		_, err = c.PgConn().Exec(ctx, step).ReadAll()
		return err
	}
	if err := back(); err != nil {
		t.Fatalf("the guide's step: %v", err)
	}
	if v, err := p.GetDBVersion(ctx); v != 36 || err != nil || columns() != at36 {
		t.Errorf("at version %d, %v, with the columns of 36: %v", v, err, columns() == at36)
	}
	rows := func(where string) int {
		t.Helper()
		var n int
		if err := db.Admin.QueryRowContext(ctx, `SELECT COUNT(*) FROM decisions WHERE `+where).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := rows("reason IS NOT NULL"); n != len(reasons) {
		t.Errorf("%d decisions left, want %d", n, len(reasons))
	}
	if err := back(); err == nil || !strings.Contains(err.Error(), "nothing was changed") {
		t.Errorf("run a second time: %v", err)
	}
	to(true, 37)
	if n := rows("model_failed"); n != 2 {
		t.Errorf("%d decisions marked after upgrading again, want 2", n)
	}
}
