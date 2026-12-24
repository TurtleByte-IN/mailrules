package store

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"

	"github.com/TurtleByte-IN/mailrules/internal/store/migrations"
	"github.com/TurtleByte-IN/mailrules/internal/store/pgtest"
)

// Who may call the functions that work across tenants (MAI-384). They run as
// mailrules_definer whoever calls them, so row-level security does not hold a caller back.

// definerCalls is a call of each such function, by its signature.
var definerCalls = map[string]string{
	"mailrules_tenants(text)":                   `SELECT count(*) FROM mailrules_tenants('all')`,
	"mailrules_tenant_of(text,text,text)":       `SELECT mailrules_tenant_of('first_user', '')`,
	"mailrules_email_in_use(text,bigint)":       `SELECT mailrules_email_in_use('nobody@example.test', 0)`,
	"mailrules_create_tenant(text,text,bigint)": `SELECT mailrules_create_tenant('test', 'org', 1)`,
}

// migrator connects to db as the login url names, and collects the warnings Postgres answers
// with: a GRANT or REVOKE without effect is one, and no error.
func migrator(t *testing.T, url string) (*sql.DB, *[]string) {
	t.Helper()
	cfg, err := pgx.ParseConfig(url)
	if err != nil {
		t.Fatal(err)
	}
	warnings := &[]string{}
	cfg.OnNotice = func(_ *pgconn.PgConn, n *pgconn.Notice) {
		if n.SeverityUnlocalized == "WARNING" {
			*warnings = append(*warnings, n.Message)
		}
	}
	db := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { _ = db.Close() })
	return db, warnings
}

// migrateTo brings db to version, as an earlier build would have.
func migrateTo(t *testing.T, db *sql.DB, version int64) {
	t.Helper()
	p, err := goose.NewProvider(goose.DialectPostgres, db, migrations.Postgres())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.UpTo(t.Context(), version); err != nil {
		t.Fatal(err)
	}
}

// openToEveryone lists the SECURITY DEFINER functions of the schema that PUBLIC may execute.
func openToEveryone(t *testing.T, db *sql.DB) string {
	t.Helper()
	var open string
	if err := db.QueryRowContext(t.Context(), `SELECT coalesce(string_agg(p.oid::regprocedure::text, ' ' ORDER BY p.proname), '')
		FROM pg_proc p WHERE p.pronamespace = 'public'::regnamespace AND p.prosecdef AND has_function_privilege('public', p.oid, 'EXECUTE')`).Scan(&open); err != nil {
		t.Fatal(err)
	}
	return open
}

// closed checks that the functions that run as their owner are the four in definerCalls, and
// that each is executable by mailrules_app, mailrules_worker and its owner alone; then that
// the app's two logins can call each one, and a login of the cluster that monitors it cannot.
func closed(t *testing.T, db *pgtest.DB) {
	t.Helper()
	ctx := t.Context()
	rows, err := db.Admin.QueryContext(ctx, `SELECT p.oid::regprocedure::text, string_agg(CASE a.grantee WHEN 0 THEN 'PUBLIC' ELSE pg_get_userbyid(a.grantee) END, ' ' ORDER BY pg_get_userbyid(a.grantee))
		FROM pg_proc p, aclexplode(coalesce(p.proacl, acldefault('f', p.proowner))) a
		WHERE p.pronamespace = 'public'::regnamespace AND p.prosecdef GROUP BY p.oid`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	seen := 0
	for rows.Next() {
		var f, may string
		if err := rows.Scan(&f, &may); err != nil {
			t.Fatal(err)
		}
		if definerCalls[f] == "" {
			t.Errorf("%s runs as its owner and is not in this test", f)
		}
		if may != "mailrules_app mailrules_definer mailrules_worker" {
			t.Errorf("%s may be executed by: %s", f, may)
		}
		seen++
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if seen != len(definerCalls) {
		t.Errorf("%d functions run as their owner, want %d", seen, len(definerCalls))
	}

	// Like the metrics login of production's cluster: it may connect and read the server's
	// statistics, and was granted nothing of the app's. Roles outlive the database, so its
	// name is this test's own.
	metrics := strings.Replace(db.Name, "mailrules_t_", "mailrules_test_metrics_", 1)
	var password string
	if cfg, err := pgx.ParseConfig(db.URL(metrics)); err != nil {
		t.Fatal(err)
	} else {
		password = cfg.Password
	}
	if _, err := db.Admin.ExecContext(ctx, fmt.Sprintf(`CREATE ROLE %s LOGIN PASSWORD '%s' IN ROLE pg_monitor`, metrics, password)); err != nil {
		t.Fatal(err)
	}
	monitor, _ := migrator(t, db.URL(metrics))
	defer func() {
		_ = monitor.Close()
		if _, err := db.Admin.ExecContext(context.WithoutCancel(ctx), `DROP ROLE `+metrics); err != nil {
			t.Error(err)
		}
	}()
	for f, call := range definerCalls {
		for name, login := range map[string]*sql.DB{"app": db.App, "worker": db.Worker} {
			if _, err := login.ExecContext(ctx, call); err != nil {
				t.Errorf("the %s login calls %s: %v", name, f, err)
			}
		}
		if _, err := monitor.ExecContext(ctx, call); err == nil || !strings.Contains(err.Error(), "permission denied for function") {
			t.Errorf("the metrics login calls %s: %v, want permission denied", f, err)
		}
	}
}

// A new database and one an earlier build left at schema 37, migrated by an owner like
// production's or by a superuser: afterwards nobody but the app may call the functions.
//
// Any warning of Postgres fails the test, but for those 0023 is known for: its grants on the
// functions it has just given away, which 0038 makes again. So a later migration that grants
// or revokes without effect fails here.
func TestDefinerFunctionsAreClosed(t *testing.T) {
	pgOnly(t)
	for _, owner := range []struct {
		name  string
		super bool
	}{{"owner like production's", false}, {"superuser", true}} {
		t.Run(owner.name, func(t *testing.T) {
			db := pgtest.OpenEmpty(t)
			url := db.URL(pgtest.AsOwner)
			if owner.super {
				url = db.SuperURL()
			}
			as, warnings := migrator(t, url)

			migrateTo(t, as, 37)
			var known []string
			if !owner.super {
				// What makes the owner like production's: it may act as mailrules_definer and
				// does not have its rights without doing so.
				var super, createRole, set, inherits bool
				if err := as.QueryRowContext(t.Context(), `SELECT rolsuper, rolcreaterole, pg_has_role(oid, 'mailrules_definer', 'SET'), pg_has_role(oid, 'mailrules_definer', 'USAGE')
					FROM pg_roles WHERE rolname = current_user`).Scan(&super, &createRole, &set, &inherits); err != nil {
					t.Fatal(err)
				}
				if super || !createRole || !set || inherits {
					t.Fatalf("the owner: superuser %v, CREATEROLE %v, SET %v, INHERIT %v; want false, true, true, false", super, createRole, set, inherits)
				}
				for f := range definerCalls {
					name, _, _ := strings.Cut(f, "(")
					known = append(known, fmt.Sprintf("no privileges could be revoked for %q", name), fmt.Sprintf("no privileges were granted for %q", name))
				}
				if open := openToEveryone(t, db.Admin); len(strings.Fields(open)) != len(definerCalls) {
					t.Fatalf("open to everyone at schema 37: %q; want all, or this proves nothing", open)
				}
			}
			slices.Sort(known)
			slices.Sort(*warnings)
			if !slices.Equal(*warnings, known) {
				t.Errorf("warnings up to schema 37:\n%s\nwant:\n%s", strings.Join(*warnings, "\n"), strings.Join(known, "\n"))
			}

			*warnings = nil
			if err := Migrate(t.Context(), as); err != nil {
				t.Fatal(err)
			}
			if len(*warnings) != 0 {
				t.Errorf("warnings after schema 37:\n%s", strings.Join(*warnings, "\n"))
			}
			closed(t, db)
		})
	}
	// Migrated as a whole by the owner: what every other test on Postgres runs on.
	t.Run("the tests' own database", func(t *testing.T) { closed(t, pgtest.Open(t)) })
}
