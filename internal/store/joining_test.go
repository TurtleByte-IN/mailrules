package store

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/TurtleByte-IN/mailrules/internal/store/pgtest"
)

// The sign-in service deletes everyone in a team, which has nobody left to make its next owner.
// Whoever signs in to it first is one.
func TestSignInToATeamNobodyIsLeftIn(t *testing.T) {
	for _, c := range []struct{ name, sub, email string }{
		{"someone new", "user_new", "new@team.test"},
		{"a member again", "user_member", "member@team.test"},
	} {
		t.Run(c.name, func(t *testing.T) {
			tm := newTeam(t)
			s, ctx := tm.s, t.Context()
			if _, err := s.SignInIdentity(ctx, identity("user_member", "member@team.test", "org_team"), 110, nil); err != nil {
				t.Fatal(err)
			}
			for _, sub := range []string{"user_member", "user_owner"} {
				if _, err := s.ForgetIdentity(ctx, "workos", sub, 200); err != nil {
					t.Fatal(err)
				}
			}
			u, err := s.SignInIdentity(ctx, identity(c.sub, c.email, "org_team"), 201, nil)
			if err != nil {
				t.Fatal(err)
			}
			if u.TenantID != tm.tenant || u.Role != RoleOwner || tm.roles(t)[u.ID] != RoleOwner {
				t.Errorf("signed in to tenant %d as %s, want %d as its owner", u.TenantID, u.Role, tm.tenant)
			}
			// The next one is no owner.
			if u, err = s.SignInIdentity(ctx, identity("user_later", "later@team.test", "org_team"), 202, nil); err != nil || u.Role != RoleMember {
				t.Errorf("the next to join = %s, %v, want a member", u.Role, err)
			}
		})
	}
}

// Someone signs in to a team at the moment its only owner goes (MAI-415): on Postgres the sign-in
// finds the team before it waits for its lock, and the owner has gone once it has it.
func TestSignInAsTheOnlyOwnerGoes(t *testing.T) {
	if pgtest.DSN() == "" {
		t.Skip("needs Postgres: SQLite has one writer at a time, which finds the team as it is")
	}
	type goes func(s *Store, ctx context.Context) error
	own := func(s *Store, ctx context.Context) error {
		_, err := s.DeleteOwnAccount(ctx, "workos", "user_owner", 200)
		return err
	}
	deleted := func(s *Store, ctx context.Context) error {
		_, err := s.ForgetIdentity(ctx, "workos", "user_owner", 200)
		return err
	}
	for _, c := range []struct {
		name  string
		goes  goes
		id    Identity
		joins bool // the team that was, which kept its organisation
	}{
		{"deleted their own account, someone joins", own, identity("user_new", "new@team.test", "org_team"), false},
		{"deleted their own account, and signs in", own, identity("user_owner", "owner@team.test", "org_team"), false},
		{"deleted at the sign-in service, someone joins", deleted, identity("user_new", "new@team.test", "org_team"), true},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, db := open(t)
			ctx := t.Context()
			owner, err := s.SignInIdentity(ctx, identity("user_owner", "owner@team.test", "org_team"), 100, nil)
			if err != nil {
				t.Fatal(err)
			}
			hold, err := s.db.BeginTx(WithTenant(ctx, owner.TenantID), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = hold.Rollback() }()
			gone := make(chan error, 1)
			go func() { gone <- c.goes(s, ctx) }()
			waitForLock(t, db, 1) // the first to wait is the first to get it
			type result struct {
				in  SignedIn
				err error
			}
			signed := make(chan result, 1)
			go func() {
				in, err := s.SignIn(ctx, c.id, 201, nil)
				signed <- result{in, err}
			}()
			waitForLock(t, db, 2)
			if err := hold.Rollback(); err != nil {
				t.Fatal(err)
			}
			if err := <-gone; err != nil {
				t.Fatal(err)
			}
			r := <-signed
			if r.err != nil {
				t.Fatal(r.err)
			}
			if r.in.User.Role != RoleOwner || (r.in.User.TenantID == owner.TenantID) != c.joins || r.in.NewTenant == c.joins {
				t.Errorf("signed in = %+v, want an owner, of the old team: %v", r.in, c.joins)
			}
			again, err := s.SignIn(ctx, c.id, 202, nil)
			if err != nil || again.User.ID != r.in.User.ID || again.User.Role != RoleOwner || again.NewUser {
				t.Errorf("signing in again = %+v, %v, want the same owner", again, err)
			}
		})
	}
}

// waitForLock waits until n transactions wait for a tenant's lock.
func waitForLock(t *testing.T, db *sql.DB, n int) {
	t.Helper()
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		var got int
		if err := db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM pg_locks WHERE locktype = 'advisory' AND NOT granted
			AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got == n {
			return
		}
	}
	t.Fatalf("not %d waiting for the lock", n)
}
