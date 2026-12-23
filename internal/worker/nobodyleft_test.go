package worker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/TurtleByte-IN/mailrules/internal/mailer"
	"github.com/TurtleByte-IN/mailrules/internal/mailer/mailertest"
	"github.com/TurtleByte-IN/mailrules/internal/store"
	"github.com/TurtleByte-IN/mailrules/internal/store/storetest"
)

// leave has every member of the team delete their sign-in, days after its plan ended.
func (w *planWorld) leave(t *testing.T, days int64) {
	t.Helper()
	for _, sub := range []string{"user_owner", "user_mate"} {
		if _, err := w.st.ForgetIdentity(t.Context(), "workos", sub, w.end+days*day); err != nil {
			t.Fatal(err)
		}
	}
}

// comeBack has the team's owner sign in again, days after its plan ended.
func (w *planWorld) comeBack(t *testing.T, days int64) {
	t.Helper()
	if _, err := w.st.SignInIdentity(t.Context(), store.Identity{Provider: "workos", Subject: "user_owner",
		Email: "owner@example.com", Tenant: "org_team"}, w.end+days*day, nil); err != nil {
		t.Fatal(err)
	}
}

// captureLog has the default logger write to the returned buffer until the test ends.
func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var out bytes.Buffer
	old := slog.Default()
	t.Cleanup(func() { slog.SetDefault(old) })
	slog.SetDefault(slog.New(slog.NewTextHandler(&out, nil)))
	return &out
}

// A tenant whose every member deleted their sign-in is no failure: nothing is sent or
// reported, its plan ends, and its secrets and its data still go on their days (MAI-305).
func TestPlanEndNobodyLeftToTell(t *testing.T) {
	for _, c := range []struct {
		name string
		left int64 // the day they left, counted from the plan's end
	}{{"left during the trial", -1}, {"left after warning 1", 5}} {
		t.Run(c.name, func(t *testing.T) {
			w := newPlanWorld(t)
			j := w.job(w.sender)
			if c.left > 0 {
				w.at(t, j, 0)
			}
			w.leave(t, c.left)
			before := len(w.sender.Sent())
			log := captureLog(t)
			for _, d := range []float64{5, 23, 29.9, 30, 83, 89.9} {
				w.at(t, j, d) // fails the test on an error
				if p := w.plan(t); !p.Ended() || p.EndedAt != w.end || p.SecretsDeleted != (d >= 30) {
					t.Errorf("day %v: plan = %+v, want it ended, secrets deleted from day 30", d, p)
				}
				if !w.teamExists(t) {
					t.Fatalf("day %v: the team was removed before its day", d)
				}
			}
			w.at(t, j, 90)
			if w.teamExists(t) {
				t.Error("the team was not removed on day 90")
			}
			if n := len(w.sender.Sent()) - before; n != 0 {
				t.Errorf("%d emails sent to nobody", n)
			}
			if s := log.String(); strings.Contains(s, "level=ERROR") || strings.Contains(s, "level=WARN") ||
				strings.Count(s, "deleted the secrets of a tenant") != 1 || strings.Count(s, "removed a tenant") != 1 {
				t.Errorf("log = %s\nwant each deletion once and no error", s)
			}
		})
	}
}

// A member who signs in again in time is warned before anything goes, and the removal waits
// the notice that warning gives.
func TestPlanEndMemberComesBack(t *testing.T) {
	w := newPlanWorld(t)
	j := w.job(w.sender)
	w.at(t, j, 0)
	w.at(t, j, 23)
	w.at(t, j, 30)
	w.leave(t, 60)
	w.at(t, j, 84)
	before := len(w.sender.Sent())
	w.comeBack(t, 85)
	w.at(t, j, 85)
	want := "owner@example.com: MailRules will delete your data on " + date(w.end+92*day)
	if got := subjects(w.sender)[before:]; !slices.Equal(got, []string{want}) {
		t.Fatalf("sent %q, want %q", got, want)
	}
	w.at(t, j, 91.9)
	if !w.teamExists(t) {
		t.Fatal("the team was removed sooner than the notice its warning gave")
	}
	w.at(t, j, 92)
	if w.teamExists(t) {
		t.Error("the team was not removed after the notice")
	}
}

// A member who comes back when the secrets are gone already is not told they will go.
func TestPlanEndMemberComesBackAfterTheSecretsWent(t *testing.T) {
	w := newPlanWorld(t)
	j := w.job(w.sender)
	w.at(t, j, 0)
	w.leave(t, 20)
	w.at(t, j, 30)
	before := len(w.sender.Sent())
	w.comeBack(t, 45)
	w.at(t, j, 45)
	if got := subjects(w.sender)[before:]; len(got) != 0 {
		t.Errorf("sent %q, want nothing before warning 3", got)
	}
	w.at(t, j, 83)
	want := "owner@example.com: MailRules will delete your data on " + date(w.end+90*day)
	if got := subjects(w.sender)[before:]; !slices.Equal(got, []string{want}) {
		t.Errorf("sent %q, want %q", got, want)
	}
}

// brokenFor fails every email to one address, with err or a broken connection, and hands the
// rest on.
type brokenFor struct {
	*mailertest.Sender
	addr string
	err  error
}

func (s brokenFor) Send(ctx context.Context, m mailer.Message) error {
	if m.To == s.addr && s.err != nil {
		return s.err
	}
	if m.To == s.addr {
		return errors.New("connection refused")
	}
	return s.Sender.Send(ctx, m)
}

// A tenant with nobody left and one whose warning fails do not hold up a third, listed after
// them; the failure is reported, naming only its tenant, and tried again.
func TestPlanEndBadTenantsHoldUpNobody(t *testing.T) {
	w := newPlanWorld(t)
	w.leave(t, -1)
	signUp := func(sub string) int64 {
		u, err := w.st.SignInIdentity(t.Context(), store.Identity{Provider: "workos", Subject: sub,
			Email: sub + "@example.com", Tenant: "org_" + sub}, planT0, nil)
		if err != nil {
			t.Fatal(err)
		}
		return u.TenantID
	}
	failing, fine := signUp("failing"), signUp("fine")
	j := w.job(brokenFor{w.sender, "failing@example.com", nil})
	w.now = time.Unix(w.end, 0)
	warned := func(tenant int64) int {
		p, err := w.st.EndedPlan(t.Context(), tenant, w.now.Unix())
		if err != nil {
			t.Fatal(err)
		}
		return p.Warned
	}
	for range 2 {
		_, err := j.Once(t.Context())
		if err == nil || !strings.Contains(err.Error(), "connection refused") || strings.Count(err.Error(), "tenant ") != 1 {
			t.Fatalf("err = %v, want only the failed send of tenant %d", err, failing)
		}
		if warned(failing) != 0 || warned(fine) != 1 {
			t.Fatalf("warned: failing %d, fine %d; want 0 and 1", warned(failing), warned(fine))
		}
	}
	j.Sender = w.sender
	w.at(t, j, 0)
	if warned(failing) != 1 {
		t.Error("the failed warning was not sent once the mail server worked")
	}
}

// A trial whose every owner deleted their sign-in is owed no reminder and is no failure; an
// owner who signs in again before it ends gets it.
func TestTrialReminderNobodyLeftToTell(t *testing.T) {
	ctx := t.Context()
	st, _ := storetest.New(t)
	id := store.Identity{Provider: "workos", Subject: "user_owner", Email: "owner@example.com", Tenant: "org_team"}
	signIn := func(at int64) store.User {
		u, err := st.SignInIdentity(ctx, id, at, nil)
		if err != nil {
			t.Fatal(err)
		}
		return u
	}
	owner := signIn(planT0)
	if _, err := st.ForgetIdentity(ctx, "workos", "user_owner", planT0+day); err != nil {
		t.Fatal(err)
	}
	p, err := st.TenantPlan(ctx, owner.TenantID, planT0)
	if err != nil {
		t.Fatal(err)
	}
	sender := &mailertest.Sender{}
	now := time.Unix(p.TrialEnd-store.TrialReminderDays*day, 0)
	j := PlanEnd{Store: st, Stop: func(int64) {}, Start: func(store.Account) {}, Sender: sender,
		PublicURL: "https://mail.example/", Now: func() time.Time { return now }}
	log := captureLog(t)
	for range 3 {
		if n, err := j.Once(ctx); n != 0 || err != nil {
			t.Fatalf("steps %d, %v; want none and no failure", n, err)
		}
	}
	if len(sender.Sent()) != 0 || log.Len() != 0 {
		t.Fatalf("sent %q, logged %q; want nothing", subjects(sender), log.String())
	}
	signIn(now.Unix())
	for range 2 {
		if _, err := j.Once(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if got := subjects(sender); len(got) != 1 || !strings.HasPrefix(got[0], "owner@example.com: Your MailRules trial ends on ") {
		t.Errorf("sent %q, want the reminder once", got)
	}
}

// errNoSuchUser is a mail server's answer to an address that does not exist.
var errNoSuchUser = fmt.Errorf("550 5.1.1 no such user: %w", mailer.ErrAddress)

const unreachableLine = "nobody in a tenant can be emailed about its plan"

// Members whose addresses take no email are reported once, however many ticks and restarts
// follow; their plan ends, nothing of theirs is deleted and nobody else waits. Once an address
// works the warning goes out and the deletion waits its notice (MAI-305).
func TestPlanEndNoUsableAddress(t *testing.T) {
	w := newPlanWorld(t)
	fine, err := w.st.SignInIdentity(t.Context(), store.Identity{Provider: "workos", Subject: "fine",
		Email: "fine@example.com", Tenant: "org_fine"}, planT0, nil)
	if err != nil {
		t.Fatal(err)
	}
	// The team is its owner alone, whose address is bad from the trial reminder on.
	if _, err := w.st.ForgetIdentity(t.Context(), "workos", "user_mate", planT0+day); err != nil {
		t.Fatal(err)
	}
	log := captureLog(t)
	bad := brokenFor{w.sender, "owner@example.com", errNoSuchUser}
	for _, d := range []float64{-3, -1, 0, 23, 30, 83, 90, 200} {
		w.at(t, w.job(bad), d) // a new job each time: a restart
		if d < 0 {
			continue
		}
		if p := w.plan(t); !p.Ended() || p.Warned != 0 || p.SecretsDeleted || !w.teamExists(t) {
			t.Fatalf("day %v: plan = %+v; want it ended, unwarned, with everything kept", d, p)
		}
		if w.running(w.teamBoxes[0].ID) {
			t.Fatalf("day %v: the team's mailbox runs", d)
		}
	}
	if s := log.String(); strings.Count(s, "level=ERROR") != 1 || strings.Count(s, unreachableLine) != 1 ||
		strings.Contains(s, "level=WARN") || strings.Contains(s, "example.com") {
		t.Errorf("log = %s\nwant the team reported once, without an address", s)
	}
	if _, err := w.st.TenantPlan(t.Context(), fine.TenantID, w.now.Unix()); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("the other tenant: %v, want it warned and removed on its days", err)
	}
	before := len(w.sender.Sent())
	w.at(t, w.job(w.sender), 201)
	want := "owner@example.com: MailRules will delete your data on " + date(w.end+208*day)
	if got := subjects(w.sender)[before:]; !slices.Equal(got, []string{want}) {
		t.Fatalf("sent %q, want %q", got, want)
	}
	w.at(t, w.job(w.sender), 207.9)
	if w.secretsKept(t) != 1 || !w.teamExists(t) {
		t.Fatal("something was deleted sooner than the notice the warning gave")
	}
	w.at(t, w.job(w.sender), 208)
	if w.teamExists(t) {
		t.Error("the team was not removed after the notice")
	}
}

// secretsKept counts the team's mailboxes that still have their password.
func (w *planWorld) secretsKept(t *testing.T) (n int) {
	t.Helper()
	for _, a := range w.teamBoxes {
		if _, err := w.st.AccountSecret(t.Context(), a.ID); err == nil {
			n++
		}
	}
	return n
}

// Addresses that fail again after a warning was delivered are reported again; one member's bad
// address with another's failed send is a failure of the job, tried again and reported.
func TestPlanEndAddressesFailAgain(t *testing.T) {
	w := newPlanWorld(t)
	log := captureLog(t)
	reports := func() int { return strings.Count(log.String(), unreachableLine) }
	w.sender.SetErr(errNoSuchUser)
	w.at(t, w.job(w.sender), 0)
	w.sender.SetErr(nil)
	w.at(t, w.job(w.sender), 1)
	if p := w.plan(t); p.Warned != 1 || reports() != 1 {
		t.Fatalf("warned %d, reported %d times; want 1 and 1", p.Warned, reports())
	}
	w.sender.SetErr(errNoSuchUser)
	w.at(t, w.job(w.sender), 23)
	if reports() != 2 {
		t.Errorf("reported %d times, want again after a delivered warning", reports())
	}
	w.sender.SetErr(errors.New("connection refused"))
	mixed := w.job(brokenFor{w.sender, "owner@example.com", errNoSuchUser})
	for range 2 {
		if _, err := mixed.Once(t.Context()); err == nil || !strings.Contains(err.Error(), "connection refused") {
			t.Fatalf("err = %v, want the failed send every time", err)
		}
	}
}

// An owner whose address takes no email is reported once by the trial reminder too, and
// reminded once it does.
func TestTrialReminderNoUsableAddress(t *testing.T) {
	w := newPlanWorld(t)
	log := captureLog(t)
	bad := brokenFor{w.sender, "owner@example.com", errNoSuchUser}
	w.at(t, w.job(bad), -3)
	w.at(t, w.job(bad), -2)
	if s := log.String(); strings.Count(s, "level=ERROR") != 1 || !strings.Contains(s, unreachableLine) || strings.Contains(s, "level=WARN") {
		t.Errorf("log = %s\nwant it reported once", s)
	}
	w.at(t, w.job(w.sender), -1)
	if got := subjects(w.sender); len(got) != 1 || !strings.HasPrefix(got[0], "owner@example.com: Your MailRules trial ends on ") {
		t.Errorf("sent %q, want the reminder once", got)
	}
}
