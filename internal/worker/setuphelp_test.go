package worker

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/TurtleByte-IN/mailrules/internal/mailer"
	"github.com/TurtleByte-IN/mailrules/internal/mailer/mailertest"
	"github.com/TurtleByte-IN/mailrules/internal/store"
	"github.com/TurtleByte-IN/mailrules/internal/store/storetest"
)

const (
	helpWelcome   = "Welcome to MailRules: connect your first mailbox"
	helpNoMailbox = "Connect a mailbox to start MailRules"
	helpDryRun    = "MailRules is still in dry-run"
	helpTrial     = "What your MailRules trial includes"
)

// helpWorld is a hosted daemon's database with the self-host tenant and a team made at
// planT0: its owner, and a mate who joined it.
type helpWorld struct {
	t      *testing.T
	st     *store.Store
	team   int64
	owner  store.User
	sender *mailertest.Sender
}

func newHelpWorld(t *testing.T) *helpWorld {
	t.Helper()
	ctx := t.Context()
	st, _ := storetest.New(t)
	// The self-host tenant is as new as the team, and is never written to.
	if _, err := st.CreateFirstUser(ctx, "admin@self.test", "hash", planT0); err != nil {
		t.Fatal(err)
	}
	w := &helpWorld{t: t, st: st, sender: &mailertest.Sender{}}
	w.owner = w.signIn("user_owner", "owner@example.com", "org_team")
	w.team = w.owner.TenantID
	if mate := w.signIn("user_mate", "mate@example.com", "org_team"); mate.Role == store.RoleOwner || mate.TenantID != w.team {
		t.Fatalf("mate = %+v, want a member of the team", mate)
	}
	return w
}

func (w *helpWorld) signIn(sub, email, org string) store.User {
	w.t.Helper()
	u, err := w.st.SignInIdentity(w.t.Context(), store.Identity{Provider: "workos", Subject: sub, Email: email, Tenant: org}, planT0, nil)
	if err != nil {
		w.t.Fatal(err)
	}
	return u
}

// connect gives the team a mailbox.
func (w *helpWorld) connect() {
	w.t.Helper()
	if _, err := w.st.CreateAccount(w.t.Context(), store.Account{UserID: w.owner.ID, Label: "owner", Preset: "generic",
		Host: "h", Port: 993, TLSMode: "implicit", Username: "owner@example.com"}, "pw"); err != nil {
		w.t.Fatal(err)
	}
}

func (w *helpWorld) dryRun(on bool) {
	w.t.Helper()
	if err := w.st.SetDryRun(w.t.Context(), w.team, on); err != nil {
		w.t.Fatal(err)
	}
}

func (w *helpWorld) plan(p store.Plan, at int64) {
	w.t.Helper()
	if _, _, err := w.st.SetPlan(w.t.Context(), w.team, p, at); err != nil {
		w.t.Fatal(err)
	}
}

// job is a daemon's setup-help job at days after the team was made: a new one each time, as
// after a restart.
func (w *helpWorld) job(days float64) SetupHelp {
	now := time.Unix(planT0+int64(days*day), 0)
	return SetupHelp{Store: w.st, Sender: w.sender, PublicURL: "https://mail.example/", PricingURL: "https://mailrules.app/pricing",
		Trial: TrialTerms{Mailboxes: 3, AIEmails: 3000, SameAs: "Personal"}, DryRunDefault: true,
		Now: func() time.Time { return now }}
}

// at runs the job at days, which must not fail.
func (w *helpWorld) at(days float64) {
	w.t.Helper()
	if _, err := w.job(days).Once(w.t.Context()); err != nil {
		w.t.Fatalf("day %v: %v", days, err)
	}
}

// got lists what was sent so far, as "address: subject".
func (w *helpWorld) got() []string {
	var out []string
	for _, m := range w.sender.Sent() {
		out = append(out, m.To+": "+m.Subject)
	}
	return out
}

const minute = 1.0 / (24 * 60)

// The three setup-help emails go to a new tenant's owners, each on its day and only while
// its step is not done: read when the email is due, never repeated by a later sweep or a
// restart, never to the team's other members or the self-host tenant, never to an account
// that is closed, and never more than two days late.
func TestSetupHelp(t *testing.T) {
	owner := func(subjects ...string) []string {
		var out []string
		for _, s := range subjects {
			out = append(out, "owner@example.com: "+s)
		}
		return out
	}
	tests := []struct {
		name string
		run  func(w *helpWorld)
		want []string
	}{
		{"email 1 at sign-up", func(w *helpWorld) { w.at(0) }, owner(helpWelcome)},
		{"email 1 once, whatever follows", func(w *helpWorld) { w.at(0); w.at(minute); w.at(1); w.at(1.9) }, owner(helpWelcome)},
		{"no email 1 with a mailbox connected", func(w *helpWorld) { w.connect(); w.at(0); w.at(minute) }, nil},
		{"no email 2 before day 3", func(w *helpWorld) { w.at(0); w.at(2.99) }, owner(helpWelcome)},
		{"email 2 with no mailbox", func(w *helpWorld) { w.at(3) }, owner(helpNoMailbox)},
		{"email 2 with dry-run still on", func(w *helpWorld) { w.connect(); w.at(3) }, owner(helpDryRun)},
		{"email 2 with dry-run switched on again", func(w *helpWorld) { w.connect(); w.dryRun(false); w.dryRun(true); w.at(3.5) }, owner(helpDryRun)},
		{"no email 2 once sorting", func(w *helpWorld) {
			w.connect()
			w.dryRun(false)
			w.at(3)
			w.dryRun(true) // read when it was due: not written about a day later
			w.at(4)
		}, nil},
		{"email 3 on day 7, in the trial", func(w *helpWorld) { w.at(7) }, owner(helpTrial)},
		{"no email 3 before day 7", func(w *helpWorld) { w.at(6.99) }, nil},
		{"no email 3 with a plan bought", func(w *helpWorld) {
			w.plan(store.Plan{Plan: store.PlanPro, Interval: store.IntervalMonth, Status: store.StatusActive}, planT0+day)
			w.at(7)
		}, nil},
		{"emails 1 and 2 with a plan bought", func(w *helpWorld) {
			w.plan(store.Plan{Plan: store.PlanPro, Interval: store.IntervalMonth, Status: store.StatusActive}, planT0)
			w.at(0)
			w.at(3)
		}, owner(helpWelcome, helpNoMailbox)},
		{"all three, across sweeps and restarts", func(w *helpWorld) {
			for _, d := range []float64{0, minute, 1, 3, 3 + minute, 4.5, 7, 7 + minute, 8.9, 9, 30} {
				w.at(d)
			}
		}, owner(helpWelcome, helpNoMailbox, helpTrial)},
		{"nothing once the plan has ended", func(w *helpWorld) {
			w.plan(store.Plan{Plan: store.PlanEnded}, planT0+day)
			w.at(3)
			w.at(7)
		}, nil},
		{"nothing to an owner who was forgotten, nor to the member made owner in their place", func(w *helpWorld) {
			if _, err := w.st.ForgetIdentity(w.t.Context(), "workos", "user_owner", planT0+day); err != nil {
				w.t.Fatal(err)
			}
			w.at(3)
			w.at(7)
		}, nil},
		{"more than two days late is skipped", func(w *helpWorld) { w.at(2); w.at(5); w.at(9) }, nil},
		{"up to two days late still goes", func(w *helpWorld) { w.at(1.99); w.at(4.99); w.at(8.99) }, owner(helpWelcome, helpNoMailbox, helpTrial)},
		{"an account older than these emails gets those ahead of it", func(w *helpWorld) { w.at(5.5); w.at(7) }, owner(helpTrial)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := newHelpWorld(t)
			tt.run(w)
			if got := w.got(); !slices.Equal(got, tt.want) {
				t.Errorf("sent %q; want %q", got, tt.want)
			}
		})
	}
}

// Two daemons on one database send an email once between them: it is taken before it is sent.
func TestSetupHelpTwoInstances(t *testing.T) {
	for _, days := range []float64{0, 3, 7} {
		t.Run(fmt.Sprint("day ", days), func(t *testing.T) {
			w := newHelpWorld(t)
			var wg sync.WaitGroup
			errs := make([]error, 4)
			for i := range errs {
				wg.Go(func() { _, errs[i] = w.job(days).Once(t.Context()) })
			}
			wg.Wait()
			if err := errors.Join(errs...); err != nil {
				t.Fatal(err)
			}
			if got := w.got(); len(got) != 1 {
				t.Errorf("sent %q; want one email", got)
			}
		})
	}
}

// A mail server that fails for every owner gives the email back, to be sent by a later
// sweep while it is not too late. One that refuses the owner's address does not: the email
// is not tried again.
func TestSetupHelpFailedSend(t *testing.T) {
	t.Run("tried again", func(t *testing.T) {
		w := newHelpWorld(t)
		w.sender.SetErr(errors.New("connection refused"))
		if _, err := w.job(0).Once(t.Context()); err == nil {
			t.Fatal("a failed send was not reported")
		}
		w.sender.SetErr(nil)
		w.at(minute)
		w.at(2 * minute)
		if got, want := w.got(), []string{"owner@example.com: " + helpWelcome}; !slices.Equal(got, want) {
			t.Errorf("sent %q; want %q", got, want)
		}
	})
	t.Run("not after two days", func(t *testing.T) {
		w := newHelpWorld(t)
		w.sender.SetErr(errors.New("connection refused"))
		if _, err := w.job(0).Once(t.Context()); err == nil {
			t.Fatal("a failed send was not reported")
		}
		w.sender.SetErr(nil)
		w.at(2)
		if got := w.got(); len(got) != 0 {
			t.Errorf("sent %q; want nothing", got)
		}
	})
	t.Run("an address refused is not tried again", func(t *testing.T) {
		w := newHelpWorld(t)
		w.sender.SetErr(fmt.Errorf("550 no such user: %w", mailer.ErrAddress))
		w.at(0)
		w.sender.SetErr(nil)
		w.at(minute)
		if got, tries := w.got(), w.sender.Tries(); len(got) != 0 || tries != 1 {
			t.Errorf("sent %q in %d tries; want nothing, in one", got, tries)
		}
	})
	t.Run("no mail server", func(t *testing.T) {
		w := newHelpWorld(t)
		j := w.job(0)
		j.Sender = nil
		if _, err := j.Once(t.Context()); err == nil || !strings.Contains(err.Error(), "MAILRULES_SMTP_") {
			t.Fatalf("Once = %v; want the missing mail server", err)
		}
		w.at(minute) // nothing was taken: it goes once there is one
		if got := w.got(); len(got) != 1 {
			t.Errorf("sent %q; want email 1", got)
		}
	})
	t.Run("the daemon stops mid-send", func(t *testing.T) {
		w := newHelpWorld(t)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		_, _ = w.job(0).Once(ctx)
		w.at(minute)
		if got := w.got(); len(got) != 1 {
			t.Errorf("sent %q; want email 1 after the restart", got)
		}
	})
}

// The emails say what MAI-321 settled, word for word, in text and in HTML, and link where
// they say.
func TestSetupHelpMessages(t *testing.T) {
	const base = "https://mail.example/"
	tests := []struct {
		name    string
		h       help
		subject string
		text    string
		link    string
	}{
		{"welcome", welcomeHelp(base), helpWelcome, `Your MailRules account is ready. Two steps start it.

1. Connect a mailbox. Pick your provider and sign in. MailRules starts in dry-run: it shows in Activity what it would do with new mail, and nothing in your mailbox changes.
2. Pick a few starter rules. Setup offers them once the mailbox is connected. You can change or remove any of them later.

Connect a mailbox: https://mail.example/#/accounts
`, "https://mail.example/#/accounts"},
		{"no mailbox", noMailboxHelp(base), helpNoMailbox, `Your MailRules account has no mailbox connected yet, so nothing is being sorted.

Open Mailboxes, pick your provider and sign in. Most providers need an app password, and the screen shows how to make one. MailRules then watches the mailbox in dry-run: new mail is previewed in Activity, and nothing moves.

When the preview looks right, switch dry-run off and MailRules starts sorting.

Mailboxes: https://mail.example/#/accounts
`, "https://mail.example/#/accounts"},
		{"dry-run", dryRunHelp(base), helpDryRun, `Your mailbox is connected, and MailRules is still in dry-run. It shows in Activity what it would do with new mail, and moves nothing.

Check Activity. When the preview looks right, switch dry-run off and MailRules starts sorting new mail. Every action stays in Activity, where you can undo it.

Activity: https://mail.example/#/activity
`, "https://mail.example/#/activity"},
		{"trial", trialHelp(TrialTerms{Mailboxes: 3, AIEmails: 3000, SameAs: "Personal"}, "https://mailrules.app/pricing"), helpTrial,
			`Your MailRules trial is free for 14 days. It includes 3 mailboxes and 3,000 AI-sorted emails a month, the same as the Personal plan.

Plans and prices: https://mailrules.app/pricing

There is nothing to do now. We email you 3 days before the trial ends.
`, "https://mailrules.app/pricing"},
		{"trial like no paid plan", trialHelp(TrialTerms{Mailboxes: 1, AIEmails: store.NoLimit}, "https://mailrules.app/pricing"), helpTrial,
			`Your MailRules trial is free for 14 days. It includes 1 mailbox and any number of AI-sorted emails.

Plans and prices: https://mailrules.app/pricing

There is nothing to do now. We email you 3 days before the trial ends.
`, "https://mailrules.app/pricing"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m, err := tt.h.message()
			if err != nil {
				t.Fatal(err)
			}
			if m.Subject != tt.subject {
				t.Errorf("subject = %q, want %q", m.Subject, tt.subject)
			}
			if m.Text != tt.text {
				t.Errorf("text =\n%s\nwant\n%s", m.Text, tt.text)
			}
			if !strings.Contains(m.HTML, `<a href="`+tt.link+`"`) {
				t.Errorf("the HTML does not link to %s:\n%s", tt.link, m.HTML)
			}
			// Every sentence of the text is in the HTML too.
			for _, line := range strings.Split(tt.text, "\n") {
				line = strings.TrimLeft(line, "0123456789. ")
				if i := strings.Index(line, ": https://"); i >= 0 {
					line = line[:i]
				}
				if !strings.Contains(m.HTML, line) {
					t.Errorf("the HTML lacks %q", line)
				}
			}
		})
	}
}
