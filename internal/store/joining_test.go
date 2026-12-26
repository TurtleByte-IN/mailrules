package store

import (
	"context"
	"database/sql"
	"errors"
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

// Someone being removed signs in under another organisation while it is not known whether the
// sign-in service has let go of them (MAI-428): they are to try again, not to use the team's.
func TestSignInElsewhereWhileLeaving(t *testing.T) {
	tm, second, _, _ := leavingTeam(t)
	s, ctx := tm.s, t.Context()
	elsewhere := func(sub string) (User, error) {
		return s.SignInIdentity(ctx, identity(sub, sub+"@team.test", "org_"+sub), 201, nil)
	}
	l, err := s.StartRemoval(ctx, tm.tenant, tm.owner.ID, second.ID, 200)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := elsewhere("user_second"); !errors.Is(err, ErrStillLeaving) {
		t.Errorf("while they are leaving = %v, want ErrStillLeaving", err)
	}
	if _, err := elsewhere("user_member"); !errors.Is(err, ErrTenantMismatch) {
		t.Errorf("someone else of the team = %v, want ErrTenantMismatch", err)
	}
	if err := s.StopLeaving(ctx, l); err != nil {
		t.Fatal(err)
	}
	if _, err := elsewhere("user_second"); !errors.Is(err, ErrTenantMismatch) {
		t.Errorf("they stay = %v, want ErrTenantMismatch", err)
	}
	if _, err := s.RemoveMember(ctx, "workos", "user_second", 202); err != nil {
		t.Fatal(err)
	}
	if u, err := elsewhere("user_second"); err != nil || u.TenantID == tm.tenant || u.Role != RoleOwner {
		t.Errorf("once they are gone = %+v, %v, want a team of their own", u, err)
	}
}

// Several people sign in first to an organisation at once (MAI-452): one makes its team and owns it,
// the others join it as anyone does.
func TestFirstSignInsAtOnce(t *testing.T) {
	if pgtest.DSN() == "" {
		t.Skip("needs Postgres: SQLite has one writer at a time, which finds the team as it is")
	}
	type result struct {
		in  SignedIn
		err error
	}
	// signIns signs ids in, each of which has seen that there is no team before any makes one.
	signIns := func(t *testing.T, s *Store, db *sql.DB, seats SeatLimit, ids ...Identity) []result {
		t.Helper()
		hold, err := db.BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = hold.Rollback() }()
		if _, err := hold.ExecContext(t.Context(), `LOCK TABLE tenants IN SHARE MODE`); err != nil { // read, and not written
			t.Fatal(err)
		}
		signed := make(chan result, len(ids))
		for _, id := range ids {
			go func() {
				in, err := s.SignIn(t.Context(), id, 100, seats)
				signed <- result{in, err}
			}()
		}
		waitForLock(t, db, len(ids))
		if err := hold.Rollback(); err != nil {
			t.Fatal(err)
		}
		var out []result
		for range ids {
			out = append(out, <-signed)
		}
		return out
	}
	person := func(name string) Identity { return identity("user_"+name, name+"@team.test", "org_team") }

	t.Run("four people", func(t *testing.T) {
		s, db := open(t)
		made, roles, tenants := 0, map[string]int{}, map[int64]bool{}
		for _, r := range signIns(t, s, db, nil, person("a"), person("b"), person("c"), person("d")) {
			if r.err != nil {
				t.Fatal(r.err)
			}
			if r.in.NewTenant != (r.in.User.Role == RoleOwner) || !r.in.NewUser {
				t.Errorf("signed in = %+v, want whoever made the team as its owner", r.in)
			}
			if r.in.NewTenant {
				made++
			}
			roles[r.in.User.Role]++
			tenants[r.in.User.TenantID] = true
		}
		if made != 1 || roles[RoleOwner] != 1 || roles[RoleMember] != 3 || len(tenants) != 1 {
			t.Errorf("%d made the team; roles %v in teams %v; want one owner and three members of one", made, roles, tenants)
		}
	})
	t.Run("one seat", func(t *testing.T) {
		s, db := open(t)
		in, full := 0, 0
		var tenant int64
		for _, r := range signIns(t, s, db, func(PlanState) int { return 1 }, person("a"), person("b"), person("c")) {
			switch {
			case r.err == nil:
				in, tenant = in+1, r.in.User.TenantID
			case errors.Is(r.err, ErrSeatLimit):
				full++
			default:
				t.Fatal(r.err)
			}
		}
		if ms, err := s.Members(t.Context(), tenant); err != nil || in != 1 || full != 2 || len(ms) != 1 {
			t.Errorf("%d signed in, %d refused for seats, members %v, %v; want 1, 2 and the owner", in, full, ms, err)
		}
	})
	t.Run("one person twice", func(t *testing.T) {
		s, db := open(t)
		rs := signIns(t, s, db, nil, person("a"), person("a"))
		if rs[0].err != nil || rs[1].err != nil || rs[0].in.User.ID != rs[1].in.User.ID || rs[0].in.NewUser == rs[1].in.NewUser {
			t.Errorf("signed in = %+v, want one user, made once", rs)
		}
	})
}

// Someone is removed from their team at the moment they sign in under another organisation: the
// sign-in found them in the team, and starts over when they are gone from it.
func TestSignInElsewhereAsTheyGo(t *testing.T) {
	if pgtest.DSN() == "" {
		t.Skip("needs Postgres: SQLite has one writer at a time, which finds the person as they are")
	}
	tm, db := teamOn(t)
	s, ctx := tm.s, t.Context()
	if _, err := s.SignIn(ctx, identity("user_member", "member@team.test", "org_team"), 110, nil); err != nil {
		t.Fatal(err)
	}
	release := holdLook(t, s, db, ofIdentity)
	type result struct {
		in  SignedIn
		err error
	}
	signed := make(chan result, 1)
	go func() {
		in, err := s.SignIn(ctx, identity("user_member", "member@team.test", "org_own"), 201, nil)
		signed <- result{in, err}
	}()
	waitForLock(t, db, 1)
	if _, err := s.RemoveMember(ctx, "workos", "user_member", 200); err != nil {
		t.Fatal(err)
	}
	release()
	if r := <-signed; r.err != nil || !r.in.NewTenant || r.in.User.TenantID == tm.tenant || r.in.User.Role != RoleOwner {
		t.Errorf("signed in = %+v, %v, want the owner of a team of their own", r.in, r.err)
	}
}

// One person's first sign-in is sent twice at the same moment, and the second is done between two looks
// of the first (MAI-458): both get in. What it looked for is not theirs, and it is still refused.
func TestSignInBesideAnother(t *testing.T) {
	if pgtest.DSN() == "" {
		t.Skip("needs Postgres: SQLite has one writer at a time, which finds the person as they are")
	}
	me := identity("user_me", "me@team.test", "org_team")
	for _, c := range []struct {
		name   string
		team   bool   // somebody is in the organisation's team already
		after  string // the look the first sign-in has its answer to when the other is done
		beside Identity
		want   error
	}{
		{"a new organisation, before the person is looked for", false, ofExternal, me, nil},
		{"a new organisation, before the email is looked for", false, ofIdentity, me, nil},
		{"a team, before the person is looked for", true, ofExternal, me, nil},
		{"a team, before the email is looked for", true, ofIdentity, me, nil},
		{"another person with the email", false, ofIdentity, identity("user_other", "me@team.test", "org_other"), ErrEmailInUse},
		{"another person of the team with the email", true, ofIdentity, identity("user_other", "me@team.test", "org_team"), ErrEmailInUse},
		{"another organisation", false, ofExternal, identity("user_me", "me@team.test", "org_other"), ErrTenantMismatch},
		{"another organisation than the team's", true, ofExternal, identity("user_me", "me@team.test", "org_other"), ErrTenantMismatch},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, db := open(t)
			ctx := t.Context()
			if c.team {
				if _, err := s.SignIn(ctx, identity("user_owner", "owner@team.test", "org_team"), 90, nil); err != nil {
					t.Fatal(err)
				}
			}
			release := holdLook(t, s, db, c.after)
			type result struct {
				in  SignedIn
				err error
			}
			signed := make(chan result, 1)
			go func() {
				in, err := s.SignIn(ctx, me, 100, nil)
				signed <- result{in, err}
			}()
			waitForLock(t, db, 1)
			beside, err := s.SignIn(ctx, c.beside, 100, nil)
			if err != nil {
				t.Fatal(err)
			}
			release()
			r := <-signed
			if !errors.Is(r.err, c.want) {
				t.Fatalf("signed in = %+v, %v, want error %v", r.in, r.err, c.want)
			}
			if c.want == nil && (r.in.User.ID != beside.User.ID || r.in.User.TenantID != beside.User.TenantID || r.in.NewUser || !beside.NewUser) {
				t.Errorf("signed in = %+v beside %+v, want one user, made once", r.in, beside)
			}
		})
	}
}

// Two sign-ins store the same address at the same moment, each having found it free (MAI-461, MAI-462):
// one gets in, and the other is told why not, as it would be a moment later. Nobody gets into an
// account that is not theirs.
func TestSignInsWithOneAddress(t *testing.T) {
	if pgtest.DSN() == "" {
		t.Skip("needs Postgres: SQLite has one writer at a time, which finds the other's address")
	}
	ana := identity("user_ana", "Ana@team.test", "org_ana")
	for _, c := range []struct {
		name   string
		before []Identity // signed in long ago
		a, b   Identity
		want   error // the later one's
	}{
		{"spelled in another case", nil, ana, identity("user_other", "ana@team.test", "org_other"), ErrEmailInUse},
		{"spelled in another case, in one team", []Identity{identity("user_owner", "owner@team.test", "org_ana")}, ana, identity("user_other", "ana@team.test", "org_ana"), ErrEmailInUse},
		{"spelled the same", nil, ana, identity("user_other", "Ana@team.test", "org_other"), ErrEmailInUse},
		{"one person under two organisations", nil, ana, identity("user_ana", "Ana@team.test", "org_other"), ErrTenantMismatch},
		{"one person under two organisations, with another address", nil, ana, identity("user_ana", "new@team.test", "org_other"), ErrTenantMismatch},
		{"someone who has changed theirs to it", []Identity{identity("user_other", "other@team.test", "org_other")}, ana, identity("user_other", "ana@team.test", "org_other"), ErrEmailInUse},
		{"two who have changed theirs to it", []Identity{identity("user_ana", "old@team.test", "org_ana"), identity("user_other", "other@team.test", "org_other")},
			ana, identity("user_other", "ana@team.test", "org_other"), ErrEmailInUse},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, db := open(t)
			ctx := t.Context()
			for _, id := range c.before {
				if _, err := s.SignIn(ctx, id, 90, nil); err != nil {
					t.Fatal(err)
				}
			}
			hold, err := db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = hold.Rollback() }()
			if _, err := hold.ExecContext(ctx, `LOCK TABLE users IN SHARE MODE`); err != nil { // read, and not written
				t.Fatal(err)
			}
			type result struct {
				id  Identity
				in  SignedIn
				err error
			}
			signed := make(chan result, 2)
			for i, id := range []Identity{c.a, c.b} {
				go func() {
					in, err := s.SignIn(ctx, id, 100, nil)
					signed <- result{id, in, err}
				}()
				waitForLock(t, db, i+1)
			}
			if err := hold.Rollback(); err != nil {
				t.Fatal(err)
			}
			in, out := <-signed, <-signed
			if in.err != nil {
				in, out = out, in
			}
			if in.err != nil || !errors.Is(out.err, c.want) {
				t.Fatalf("signed in = %v and %v, want one in and the other %v", in.err, out.err, c.want)
			}
			if in.in.User.Email != in.id.Email {
				t.Errorf("%s got into the account of %s", in.id.Email, in.in.User.Email)
			}
			again, err := s.SignIn(ctx, in.id, 101, nil)
			if err != nil || again.User.ID != in.in.User.ID || again.NewUser {
				t.Errorf("the one who got in signs in again = %+v, %v, want the same user", again, err)
			}
			if _, err := s.SignIn(ctx, out.id, 101, nil); !errors.Is(err, c.want) {
				t.Errorf("the other tries again = %v, want %v still", err, c.want)
			}
			var twice int
			if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM (SELECT 1 FROM users GROUP BY lower(email) HAVING COUNT(*) > 1) d`).Scan(&twice); err != nil || twice != 0 {
				t.Errorf("%d addresses of more than one user, %v, want none", twice, err)
			}
		})
	}
}

// slowKMS is a key service that says when it is asked to wrap a key, and answers once let go.
type slowKMS struct {
	*fakeKMS
	asked, answer chan struct{}
}

func (k slowKMS) Wrap(ctx context.Context, tenantID int64, key []byte) ([]byte, error) {
	close(k.asked)
	select {
	case <-k.answer:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return k.fakeKMS.Wrap(ctx, tenantID, key)
}

// Someone makes a team, and the key service takes its time over the team's key. Whoever signs in to
// another team with the same address meanwhile does not wait for it, which would hold up that team's
// writes: they are first, and get in.
func TestSignInWhileATeamsKeyIsMade(t *testing.T) {
	if pgtest.DSN() == "" {
		t.Skip("needs Postgres: SQLite has one writer at a time, which everyone waits for")
	}
	for _, c := range []struct {
		name string
		sub  string // who signs in to the other team, which has user_owner and user_member
	}{
		{"someone who joins", "user_new"},
		{"a member who has changed theirs to it", "user_member"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, _ := open(t)
			for _, sub := range []string{"user_owner", "user_member"} {
				if _, err := s.SignIn(t.Context(), identity(sub, sub+"@team.test", "org_team"), 90, nil); err != nil {
					t.Fatal(err)
				}
			}
			kms := slowKMS{newFakeKMS(), make(chan struct{}), make(chan struct{})}
			slow := (&Store{db: s.db}).WithKeyring(NewKeyring(kms, time.Hour))
			made := make(chan error, 1)
			go func() {
				_, err := slow.SignIn(t.Context(), identity("user_ana", "Ana@team.test", "org_ana"), 100, nil)
				made <- err
			}()
			select {
			case <-kms.asked:
			case err := <-made:
				t.Fatalf("made a team = %v, before the key service was asked", err)
			}

			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second) // the key service answers only after it
			defer cancel()
			in, err := s.SignIn(ctx, identity(c.sub, "ana@team.test", "org_team"), 100, nil)
			if err != nil || in.User.Email != "ana@team.test" {
				t.Errorf("signed in while the key service is asked = %+v, %v, want in at once", in, err)
			}
			close(kms.answer)
			if err := <-made; err == nil || (in.User.ID != 0 && !errors.Is(err, ErrEmailInUse)) {
				t.Errorf("made a team with an address taken meanwhile = %v, want %v", err, ErrEmailInUse)
			}
		})
	}
}

// holdLook has the first look for a tenant of kind (findTenant), the next sign-in's, wait once it has
// its answer, until release is called. Those after it do not wait.
func holdLook(t *testing.T, s *Store, db *sql.DB, kind string) (release func()) {
	t.Helper()
	const held = int64(1) << 40 // no tenant's lock
	for _, q := range []string{
		`ALTER FUNCTION mailrules_tenant_of(text, text, text) RENAME TO tenant_of_now`,
		`CREATE SEQUENCE looks`,
		`CREATE FUNCTION mailrules_tenant_of(kind text, key text, key2 text) RETURNS bigint
			LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path = public, pg_temp AS $$
			DECLARE t bigint := tenant_of_now(kind, key, key2);
			BEGIN
				IF kind = '` + kind + `' AND nextval('looks') = 1 THEN PERFORM pg_advisory_xact_lock(1::bigint << 40); END IF;
				RETURN t;
			END $$`,
	} {
		if _, err := db.ExecContext(t.Context(), q); err != nil {
			t.Fatal(err)
		}
	}
	hold, err := s.db.BeginTx(WithTenant(t.Context(), held), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = hold.Rollback() }) // a no-op after release
	return func() {
		t.Helper()
		if err := hold.Rollback(); err != nil {
			t.Fatal(err)
		}
	}
}

// waitForLock waits until n transactions wait for a lock of a tenant or a table.
func waitForLock(t *testing.T, db *sql.DB, n int) {
	t.Helper()
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		var got int
		if err := db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM pg_locks WHERE NOT granted
			AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got == n {
			return
		}
	}
	t.Fatalf("not %d waiting for the lock", n)
}
