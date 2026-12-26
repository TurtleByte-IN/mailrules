package store

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/TurtleByte-IN/mailrules/internal/mail"
)

// atMost is a limit of n mailboxes, whatever the plan.
func atMost(n int) MailboxLimit { return func(MailboxPlan) int { return n } }

func TestCreateAccountWithin(t *testing.T) {
	s, _ := open(t)
	ctx := t.Context()
	signIn := func(sub, org string) User {
		u, err := s.SignInIdentity(ctx, Identity{Provider: "workos", Subject: sub, Email: sub + "@example.test", Tenant: org}, 10, nil)
		if err != nil {
			t.Fatal(err)
		}
		return u
	}
	mate, leaver, other := signIn("mate", "org_team"), signIn("leaver", "org_team"), signIn("other", "org_other")
	add := func(u User, name string, max int) error {
		_, err := s.CreateAccountWithin(ctx, Account{UserID: u.ID, Label: name, Preset: "generic", Host: "imap.test",
			Port: 993, TLSMode: "implicit", Username: name + "@imap.test"}, "pw", atMost(max), 0)

		return err
	}
	// The team has two mailboxes, one of them private to the leaver: both count.
	if err := add(mate, "a", 3); err != nil {
		t.Fatal(err)
	}
	if err := add(leaver, "b", 3); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name string
		who  User
		max  int
		want string // the refusal's sentence; empty = added
	}{
		{"the last place", mate, 3, ""},
		{"over the limit", mate, 3, "Your plan allows 3 mailboxes, and 3 are connected already. Remove one to connect another."},
		{"a limit lowered below the count", leaver, 2, "Your plan allows 2 mailboxes, and 3 are connected already. Remove one to connect another."},
		{"one mailbox", leaver, 1, "Your plan allows 1 mailbox, and it is connected already. Remove it to connect another."},
		{"none at all", leaver, 0, "Your plan does not include a mailbox, so this one was not connected."},
		{"no limit", leaver, NoLimit, ""},
		{"another tenant counts its own", other, 1, ""},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			before, _ := s.TenantAccounts(ctx, tt.who.TenantID)
			err := add(tt.who, fmt.Sprint("m", i), tt.max)
			after, _ := s.TenantAccounts(ctx, tt.who.TenantID)
			if tt.want == "" {
				if err != nil || len(after) != len(before)+1 {
					t.Fatalf("add = %v, %d → %d mailboxes", err, len(before), len(after))
				}
				return
			}
			if !errors.Is(err, ErrMailboxLimit) || err.Error() != tt.want {
				t.Fatalf("add = %v, want %q", err, tt.want)
			}
			if len(after) != len(before) {
				t.Errorf("a refused mailbox was stored: %d → %d", len(before), len(after))
			}
		})
	}
}

// Mailboxes added at the same moment cannot together pass the limit: the count and the
// insert are one write transaction.
// A person who is gone for good leaves their mailbox places to the team. One whose sign-in was
// deleted keeps them: they may come back, and the plan's limit holds then too.
func TestMailboxPlacesOfPeopleWhoLeft(t *testing.T) {
	tests := []struct {
		name  string
		leave func(s *Store, ctx context.Context, provider, subject string, now int64) (Forget, error)
		back  bool // signing in again gives them their mailboxes back
	}{
		{"removed from the team", (*Store).RemoveMember, false},
		{"deleted their own account", (*Store).DeleteOwnAccount, false},
		{"their sign-in was deleted", (*Store).ForgetIdentity, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, _ := open(t)
			ctx := t.Context()
			signIn := func(sub string) User {
				u, err := s.SignInIdentity(ctx, Identity{Provider: "workos", Subject: sub, Email: sub + "@example.test", Tenant: "org_team"}, 10, nil)
				if err != nil {
					t.Fatal(err)
				}
				return u
			}
			const max = 2
			add := func(u User, name string) error {
				_, err := s.CreateAccountWithin(ctx, Account{UserID: u.ID, Label: name, Preset: "generic", Host: "imap.test",
					Port: 993, TLSMode: "implicit", Username: name + "@imap.test"}, "pw", atMost(max), 0)
				return err
			}
			owner, leaver := signIn("owner"), signIn("leaver")
			for i := range max {
				if err := add(leaver, fmt.Sprint("theirs", i)); err != nil {
					t.Fatal(err)
				}
			}
			had, err := s.PlacedAccounts(ctx, owner.TenantID)
			if err != nil || len(had) != max {
				t.Fatalf("their mailboxes = %+v, %v", had, err)
			}
			theirs := had[0].ID
			if _, err := tt.leave(s, ctx, "workos", "leaver", 20); err != nil {
				t.Fatal(err)
			}

			// A new password that was on its way when they were deleted is not stored.
			if err := s.SetAccountSecretWithin(ctx, theirs, "late", nil, 0); !errors.Is(err, ErrNotFound) {
				t.Errorf("a new password for a deleted person's mailbox = %v, want ErrNotFound", err)
			}
			if _, err := s.AccountSecret(ctx, theirs); !errors.Is(err, ErrNoSecret) {
				t.Errorf("its secret: %v, want none", err)
			}
			// Their places are free at once, for the team to use.
			if placed, err := s.PlacedAccounts(ctx, owner.TenantID); err != nil || len(placed) != 0 {
				t.Fatalf("places taken = %d, %v; want none", len(placed), err)
			}
			if err := add(owner, "mine"); err != nil {
				t.Fatalf("the owner's mailbox in a freed place: %v", err)
			}
			if !tt.back {
				return
			}
			if again := signIn("leaver"); again.ID != leaver.ID {
				t.Fatalf("came back as user %d, want %d", again.ID, leaver.ID)
			}

			// Back in time they have every mailbox again, stopped, and each runs while there is
			// a place: one has gone to the owner meanwhile.
			placed, err := s.PlacedAccounts(ctx, owner.TenantID)
			if err != nil || len(placed) != max+1 || !placed[0].SecretGone || !placed[1].SecretGone {
				t.Fatalf("mailboxes once they are back = %+v, %v; want their %d stopped and the owner's", placed, err, max)
			}
			first, second, mine := placed[0], placed[1], placed[2]
			if err := s.SetAccountSecretWithin(ctx, first.ID, "new", atMost(max), 0); err != nil {
				t.Errorf("a new password while a place is free: %v", err)
			}
			err = s.SetAccountSecretWithin(ctx, second.ID, "new", atMost(max), 0)
			const want = "This mailbox stays stopped: your plan allows 2 mailboxes, and 2 others are connected. Ask an Owner of your team for more room."
			if !errors.Is(err, ErrNoPlace) || !errors.Is(err, ErrMailboxLimit) || err.Error() != want {
				t.Errorf("a new password with no place = %v, want %q", err, want)
			}
			if a, err := s.Account(ctx, second.ID); err != nil || !a.SecretGone {
				t.Errorf("the refused mailbox = %+v, %v; want it kept without a password", a, err)
			}
			// One that runs may change its password whatever the count.
			if err := s.SetAccountSecretWithin(ctx, first.ID, "newer", atMost(0), 0); err != nil {
				t.Errorf("a new password for a running mailbox: %v", err)
			}
			// Room made, by whatever way, lets it back in.
			if _, err := s.DeleteAccount(ctx, mine.ID, 30); err != nil {
				t.Fatal(err)
			}
			if err := s.SetAccountSecretWithin(ctx, second.ID, "new", atMost(max), 0); err != nil {
				t.Errorf("a new password once there is room: %v", err)
			}
		})
	}
}

// A secret the provider renews is stored only in place of the one the login used: not once the
// mailbox's secret was deleted, nor over one stored meanwhile.
func TestRenewAccountSecret(t *testing.T) {
	s, _ := open(t)
	ctx := t.Context()
	u, err := s.SignInIdentity(ctx, Identity{Provider: "workos", Subject: "ana", Email: "ana@example.test", Tenant: "org_a"}, 10, nil)
	if err != nil {
		t.Fatal(err)
	}
	a, err := s.CreateAccount(ctx, Account{UserID: u.ID, Label: "m", Preset: "gmail", Host: "imap.test", Port: 993, TLSMode: "implicit",
		Username: "m@imap.test", OAuth: true}, "one")
	if err != nil {
		t.Fatal(err)
	}
	holds := func(want string) {
		t.Helper()
		if got, err := s.AccountSecret(ctx, a.ID); err != nil || got != want {
			t.Errorf("secret = %q, %v; want %q", got, err, want)
		}
	}
	if err := s.RenewAccountSecret(ctx, a.ID, "one", "two"); err != nil {
		t.Fatal(err)
	}
	holds("two")
	if err := s.RenewAccountSecret(ctx, a.ID, "one", "late"); err != nil {
		t.Errorf("a renewal of a secret replaced since = %v", err)
	}
	holds("two")
	if _, err := s.ForgetIdentity(ctx, "workos", "ana", 20); err != nil {
		t.Fatal(err)
	}
	if err := s.RenewAccountSecret(ctx, a.ID, "two", "late"); !errors.Is(err, ErrNoSecret) {
		t.Errorf("a renewal of a deleted secret = %v, want ErrNoSecret", err)
	}
	if _, err := s.AccountSecret(ctx, a.ID); !errors.Is(err, ErrNoSecret) {
		t.Errorf("the deleted secret = %v, want it still gone", err)
	}
}

// Two people whose sign-ins were deleted come back at once to one place: one of them gets it.
func TestSetAccountSecretWithinConcurrently(t *testing.T) {
	s, _ := open(t)
	ctx := t.Context()
	signIn := func(sub string) User {
		u, err := s.SignInIdentity(ctx, Identity{Provider: "workos", Subject: sub, Email: sub + "@example.test", Tenant: "org_team"}, 10, nil)
		if err != nil {
			t.Fatal(err)
		}
		return u
	}
	box := func(u User, name string) int64 {
		a, err := s.CreateAccount(ctx, Account{UserID: u.ID, Label: name, Preset: "generic", Host: "imap.test",
			Port: 993, TLSMode: "implicit", Username: name + "@imap.test"}, "pw")
		if err != nil {
			t.Fatal(err)
		}
		return a.ID
	}
	const max = 3
	owner := signIn("owner")
	box(owner, "o1")
	box(owner, "o2")
	var back []int64
	for _, sub := range []string{"ana", "bo"} {
		u := signIn(sub)
		back = append(back, box(u, sub+"1"), box(u, sub+"2"))
		if _, err := s.ForgetIdentity(ctx, "workos", sub, 20); err != nil {
			t.Fatal(err)
		}
	}
	signIn("ana")
	signIn("bo")
	var in, refused atomic.Int32
	start := make(chan struct{})
	var wg sync.WaitGroup
	for _, id := range back {
		wg.Go(func() {
			<-start
			switch err := s.SetAccountSecretWithin(ctx, id, "new", atMost(max), 0); {
			case err == nil:
				in.Add(1)
			case errors.Is(err, ErrNoPlace):
				refused.Add(1)
			default:
				t.Errorf("SetAccountSecretWithin: %v", err)
			}
		})
	}
	close(start)
	wg.Wait()
	if in.Load() != 1 || refused.Load() != 3 {
		t.Errorf("%d mailboxes came back and %d were refused, want 1 and 3", in.Load(), refused.Load())
	}
}

// Someone who is only leaving (StartLeaving, not yet forgotten) keeps their mailboxes, their
// passwords and their places: also when the leaving comes to nothing.
func TestMailboxPlacesOfPeopleLeaving(t *testing.T) {
	s, _ := open(t)
	ctx := t.Context()
	var users []User
	for _, sub := range []string{"owner", "mate"} {
		u, err := s.SignInIdentity(ctx, Identity{Provider: "workos", Subject: sub, Email: sub + "@example.test", Tenant: "org_team"}, 10, nil)
		if err != nil {
			t.Fatal(err)
		}
		users = append(users, u)
	}
	mate := users[1]
	a, err := s.CreateAccount(ctx, Account{UserID: mate.ID, Label: "m", Preset: "generic", Host: "imap.test",
		Port: 993, TLSMode: "implicit", Username: "m@imap.test"}, "pw")
	if err != nil {
		t.Fatal(err)
	}
	check := func(when string) {
		t.Helper()
		placed, err := s.PlacedAccounts(ctx, mate.TenantID)
		if err != nil || len(placed) != 1 || placed[0].SecretGone {
			t.Errorf("%s: %+v, %v; want the mailbox as it was", when, placed, err)
		}
		if pw, err := s.AccountSecret(ctx, a.ID); err != nil || pw != "pw" {
			t.Errorf("%s: password %q, %v", when, pw, err)
		}
	}
	l, err := s.StartLeaving(ctx, mate.TenantID, mate.ID, 20)
	if err != nil {
		t.Fatal(err)
	}
	check("leaving")
	if err := s.StopLeaving(ctx, l); err != nil {
		t.Fatal(err)
	}
	check("stayed")
}

func TestCreateAccountWithinConcurrently(t *testing.T) {
	s, _ := open(t) // file-backed, in WAL mode: every goroutine has its own connection
	ctx := t.Context()
	u, err := s.CreateFirstUser(ctx, "me@example.test", "hash", 1)
	if err != nil {
		t.Fatal(err)
	}
	const max, tries = 3, 12
	var added, refused atomic.Int32
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range tries {
		wg.Go(func() {
			<-start
			_, err := s.CreateAccountWithin(ctx, Account{UserID: u.ID, Label: "m", Preset: "generic", Host: "imap.test",
				Port: 993, TLSMode: "implicit", Username: fmt.Sprintf("m%d@imap.test", i)}, "pw", atMost(max), 0)

			switch {
			case err == nil:
				added.Add(1)
			case errors.Is(err, ErrMailboxLimit):
				refused.Add(1)
			default:
				t.Errorf("add %d: %v", i, err)
			}
		})
	}
	close(start)
	wg.Wait()
	all, err := s.TenantAccounts(ctx, u.TenantID)
	if err != nil {
		t.Fatal(err)
	}
	if added.Load() != max || refused.Load() != tries-max || len(all) != max {
		t.Errorf("added %d, refused %d, stored %d; want %d added and stored", added.Load(), refused.Load(), len(all), max)
	}
}

func TestAIEmailsCountOncePerEmailAndMonth(t *testing.T) {
	s, _ := open(t)
	ctx := t.Context()
	a := newAccount(t, s, "me@icloud.com", "pw")
	octLast := time.Date(2026, 10, 31, 23, 59, 59, 0, time.UTC)
	novFirst := octLast.Add(time.Second)
	uid := uint32(0)
	decide := func(at time.Time, metered bool, again int) {
		t.Helper()
		uid++
		m, _, err := s.IngestMessage(ctx, mail.MsgRef{AccountID: a.ID, Folder: "INBOX", UIDValidity: 1, UID: uid}, at.Unix())
		if err != nil {
			t.Fatal(err)
		}
		// A message decided again (tried again after its actions failed) is counted once.
		for range 1 + again {
			if _, err := s.AddDecision(ctx, Decision{MessageID: m.ID, Stage: "decider", CreatedAt: at.Unix(), Metered: metered}, StateDecided); err != nil {
				t.Fatal(err)
			}
		}
		if got, _ := s.Message(ctx, m.ID); got.Metered != metered {
			t.Errorf("message %d Metered = %v, want %v", m.ID, got.Metered, metered)
		}
	}
	decide(octLast, true, 2)
	decide(octLast, false, 0) // the tenant's own key, or no model
	decide(octLast, true, 0)
	decide(novFirst, true, 0)                                             // a new month starts from nothing
	if err := s.SpendAIEmails(ctx, a.TenantID, novFirst, 5); err != nil { // a cleanup check
		t.Fatal(err)
	}
	for month, want := range map[string]int{"2026-10": 2, "2026-11": 6, "2026-12": 0} {
		if got, err := s.AIEmails(ctx, a.TenantID, month); err != nil || got != want {
			t.Errorf("AIEmails(%s) = %d, %v; want %d", month, got, err, want)
		}
	}
	if got, _ := s.AIEmails(ctx, a.TenantID+1, "2026-10"); got != 0 {
		t.Errorf("another tenant has %d", got)
	}
	if Month(time.Date(2026, 11, 1, 0, 30, 0, 0, time.FixedZone("IST", 19800))) != "2026-10" {
		t.Error("Month is not in UTC")
	}
}

// A cleanup check's AI-sorted emails draw on the tenant's one-time first-cleanup grant first,
// then on the month's allowance. The grant is kept across restarts, never resets, and checks
// running at once never take more of it than there is.
func TestFirstCleanupGrant(t *testing.T) {
	dir := t.TempDir()
	ctx := t.Context()
	openAt := func() *Store {
		t.Helper()
		db, err := Open(ctx, dir)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		if err := Migrate(ctx, db); err != nil {
			t.Fatal(err)
		}
		return keyed(db)
	}
	s := openAt()
	oct := time.Date(2026, 10, 12, 0, 0, 0, 0, time.UTC)
	spend := func(s *Store, at time.Time, grant int) bool {
		t.Helper()
		fromGrant, err := s.SpendCleanupEmail(ctx, 7, at, grant)
		if err != nil {
			t.Fatal(err)
		}
		return fromGrant
	}
	state := func(s *Store, month string) (grant, monthly int) {
		t.Helper()
		g, err1 := s.FirstCleanupUsed(ctx, 7)
		m, err2 := s.AIEmails(ctx, 7, month)
		if err := errors.Join(err1, err2); err != nil {
			t.Fatal(err)
		}
		return g, m
	}

	// No grant: straight to the month's allowance.
	if spend(s, oct, 0) {
		t.Error("an email drew on a grant of 0")
	}
	// A grant of 3: the next three draw on it, the fourth on the month.
	for i := range 3 {
		if !spend(s, oct, 3) {
			t.Fatalf("email %d did not draw on the grant", i+1)
		}
	}
	if spend(s, oct, 3) {
		t.Error("an email drew on a used-up grant")
	}
	if g, m := state(s, "2026-10"); g != 3 || m != 2 {
		t.Errorf("grant used %d, October %d; want 3 and 2", g, m)
	}

	// After a restart, and in another month, the grant is still used up.
	s = openAt()
	nov := oct.AddDate(0, 1, 0)
	if spend(s, nov, 3) {
		t.Error("the grant came back after a restart or a new month")
	}
	if g, m := state(s, "2026-11"); g != 3 || m != 1 {
		t.Errorf("grant used %d, November %d; want 3 and 1", g, m)
	}

	// A bigger grant (another plan) has room again, and concurrent checks share it exactly.
	var fromGrant atomic.Int32
	var wg sync.WaitGroup
	for range 12 {
		wg.Go(func() {
			if ok, err := s.SpendCleanupEmail(ctx, 7, nov, 8); err != nil {
				t.Error(err)
			} else if ok {
				fromGrant.Add(1)
			}
		})
	}
	wg.Wait()
	if g, m := state(s, "2026-11"); fromGrant.Load() != 5 || g != 8 || m != 1+7 {
		t.Errorf("concurrently: %d from the grant, grant used %d, November %d; want 5, 8, 8", fromGrant.Load(), g, m)
	}
}
