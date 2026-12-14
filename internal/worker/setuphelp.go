package worker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/TurtleByte-IN/mailrules/internal/mailer"
	"github.com/TurtleByte-IN/mailrules/internal/store"
)

// SetupHelp is the setup-help job of a hosted build that asks for it (ext.Module.SetupHelp):
// it emails the owner of a new tenant three times in its first days, each only while it
// still helps.
//
//  1. As the account is made: connect a mailbox and pick starter rules. Not when a mailbox
//     is connected already.
//  2. On day 3: connect a mailbox, to a tenant that has none; or switch dry-run off, to one
//     whose dry-run is still on. Neither to a tenant that sorts already.
//  3. On day 7: what the trial includes and where the prices are. Only in the trial.
//
// The days are store.SetupHelpDays. What is due is read from the database every tick, so a
// restart loses nothing; the tenant's state is read when its email is due, so a step done
// meanwhile is not written about; and a tenant whose trial or plan has ended gets none. Each
// email is taken in the database before it is sent (store.ClaimSetupHelp): of two daemons
// only one sends it, and one stopped between the two never sends it again. Only a mail
// server that failed for every owner gives it back, to be tried next tick. An email more
// than store.SetupHelpLateDays late is never sent. They go to the owner who made the tenant
// (store.SetupHelpOwners), never to someone who joined it.
type SetupHelp struct {
	Store *store.Store
	// Sender sends the emails (the summary email's mail server). Without one nothing is
	// taken, so the emails go once there is one, while they are not too late.
	Sender     mailer.Sender
	PublicURL  string // where the links into the app lead (MAILRULES_PUBLIC_URL)
	PricingURL string // the page of plans and prices email 3 links to
	Trial      TrialTerms
	// DryRunDefault is whether a tenant that never set its dry-run switch runs dry
	// (MAILRULES_DRY_RUN).
	DryRunDefault bool
	Now           func() time.Time // nil = time.Now
	Every         time.Duration    // 0 = every minute
}

// TrialTerms is what the build's trial includes, as email 3 says it.
type TrialTerms struct {
	Mailboxes, AIEmails int // store.NoLimit = any number
	// SameAs is the name of the paid plan that allows the same; empty when none does.
	SameAs string
}

func (j SetupHelp) now() time.Time {
	if j.Now != nil {
		return j.Now()
	}
	return time.Now()
}

// Once sends the setup-help emails due by now, and returns how many tenants were sent one.
// A tenant that fails does not keep the others from their turn; the failures are returned
// joined.
func (j SetupHelp) Once(ctx context.Context) (int, error) {
	now := j.now()
	due, err := j.Store.SetupHelpDue(ctx, now.Unix())
	if err != nil || len(due) == 0 {
		return 0, err
	}
	if j.Sender == nil {
		return 0, errors.New("send setup-help emails: no mail server is set (MAILRULES_SMTP_*)")
	}
	sent := 0
	var errs []error
	for _, d := range due {
		ok, err := j.step(ctx, d, now)
		if ok {
			sent++
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("tenant %d: setup-help email %d: %w", d.TenantID, d.Step, err))
		}
	}
	return sent, errors.Join(errs...)
}

// step takes the tenant's email d for this daemon and, when the tenant still needs it,
// sends it to its owners; it reports whether an owner got it. Taken by another daemon, it
// does nothing. A failure that sent it to nobody gives it back.
func (j SetupHelp) step(ctx context.Context, d store.SetupHelp, now time.Time) (sent bool, err error) {
	mine, err := j.Store.ClaimSetupHelp(ctx, d.TenantID, d.Step)
	if err != nil || !mine {
		return false, err
	}
	defer func() {
		if err != nil && !sent {
			// Also when the daemon is stopping: the next start tries again.
			if rerr := j.Store.ReleaseSetupHelp(context.WithoutCancel(ctx), d.TenantID, d.Step); rerr != nil {
				err = errors.Join(err, rerr)
			}
		}
	}()
	msg, needed, err := j.message(ctx, d, now)
	if err != nil || !needed {
		return false, err
	}
	to, err := j.Store.SetupHelpOwners(ctx, d.TenantID)
	if err != nil {
		return false, err
	}
	got := 0
	var errs []error
	for _, addr := range to {
		msg.To = addr
		switch err := j.Sender.Send(ctx, msg); {
		case err == nil:
			got++
		case errors.Is(err, mailer.ErrAddress):
			slog.WarnContext(ctx, "an owner's address cannot take a setup-help email", "tenant_id", d.TenantID, "email", d.Step)
		default:
			errs = append(errs, err)
		}
	}
	// Some got it: it is not sent to them again for the sake of the rest.
	if got == 0 {
		return false, errors.Join(errs...)
	}
	slog.InfoContext(ctx, "sent a setup-help email", "tenant_id", d.TenantID, "email", d.Step, "owners", got, "failed", len(errs))
	return true, nil
}

// message is the tenant's email d as its state at now calls for, and whether it calls for
// one at all: not when the tenant is gone or its trial or plan has ended, nor when the step
// the email is about is done.
func (j SetupHelp) message(ctx context.Context, d store.SetupHelp, now time.Time) (mailer.Message, bool, error) {
	p, err := j.Store.TenantPlan(ctx, d.TenantID, now.Unix())
	if errors.Is(err, store.ErrNotFound) {
		return mailer.Message{}, false, nil
	}
	if err != nil || p.Ended() {
		return mailer.Message{}, false, err
	}
	var h help
	switch d.Step {
	case 1, 2:
		accounts, err := j.Store.TenantAccounts(ctx, d.TenantID)
		if err != nil {
			return mailer.Message{}, false, err
		}
		switch {
		case d.Step == 1 && len(accounts) == 0:
			h = welcomeHelp(j.PublicURL)
		case d.Step == 1:
			return mailer.Message{}, false, nil
		case len(accounts) == 0:
			h = noMailboxHelp(j.PublicURL)
		default:
			dry, err := j.Store.DryRun(ctx, d.TenantID, j.DryRunDefault)
			if err != nil || !dry {
				return mailer.Message{}, false, err
			}
			h = dryRunHelp(j.PublicURL)
		}
	case 3:
		if p.Plan.Plan != store.PlanTrial {
			return mailer.Message{}, false, nil
		}
		h = trialHelp(j.Trial, j.PricingURL)
	default:
		return mailer.Message{}, false, fmt.Errorf("there are %d", len(store.SetupHelpDays))
	}
	msg, err := h.message()
	return msg, err == nil, err
}

// help is one setup-help email's content, shared by its text and HTML: the paragraphs, a
// numbered list, the link, and the paragraphs after it. None names a mailbox, an address or
// an email.
type help struct {
	Subject string
	Lead    []string
	Steps   []string
	Label   string
	URL     string
	Tail    []string
}

func welcomeHelp(base string) help {
	return help{
		Subject: "Welcome to MailRules: connect your first mailbox",
		Lead:    []string{"Your MailRules account is ready. Two steps start it."},
		Steps: []string{
			"Connect a mailbox. Pick your provider and sign in. MailRules starts in dry-run: it shows in Activity what it would do with new mail, and nothing in your mailbox changes.",
			"Pick a few starter rules. Setup offers them once the mailbox is connected. You can change or remove any of them later.",
		},
		Label: "Connect a mailbox", URL: appURL(base, "accounts"),
	}
}

func noMailboxHelp(base string) help {
	return help{
		Subject: "Connect a mailbox to start MailRules",
		Lead: []string{
			"Your MailRules account has no mailbox connected yet, so nothing is being sorted.",
			"Open Mailboxes, pick your provider and sign in. Most providers need an app password, and the screen shows how to make one. MailRules then watches the mailbox in dry-run: new mail is previewed in Activity, and nothing moves.",
			"When the preview looks right, switch dry-run off and MailRules starts sorting.",
		},
		Label: "Mailboxes", URL: appURL(base, "accounts"),
	}
}

func dryRunHelp(base string) help {
	return help{
		Subject: "MailRules is still in dry-run",
		Lead: []string{
			"Your mailbox is connected, and MailRules is still in dry-run. It shows in Activity what it would do with new mail, and moves nothing.",
			"Check Activity. When the preview looks right, switch dry-run off and MailRules starts sorting new mail. Every action stays in Activity, where you can undo it.",
		},
		Label: "Activity", URL: appURL(base, "activity"),
	}
}

func trialHelp(t TrialTerms, pricing string) help {
	lead := fmt.Sprintf("Your MailRules trial is free for %d days.", store.TrialDays)
	var includes []string
	switch {
	case t.Mailboxes == 1:
		includes = append(includes, "1 mailbox")
	case t.Mailboxes > 1:
		includes = append(includes, thousands(t.Mailboxes)+" mailboxes")
	case t.Mailboxes == store.NoLimit:
		includes = append(includes, "any number of mailboxes")
	}
	switch {
	case t.AIEmails > 0:
		includes = append(includes, thousands(t.AIEmails)+" AI-sorted emails a month")
	case t.AIEmails == store.NoLimit:
		includes = append(includes, "any number of AI-sorted emails")
	}
	if len(includes) > 0 {
		lead += " It includes " + strings.Join(includes, " and ")
		if t.SameAs != "" {
			lead += ", the same as the " + t.SameAs + " plan"
		}
		lead += "."
	}
	return help{
		Subject: "What your MailRules trial includes",
		Lead:    []string{lead},
		Label:   "Plans and prices", URL: pricing,
		Tail: []string{fmt.Sprintf("There is nothing to do now. We email you %d days before the trial ends.", store.TrialReminderDays)},
	}
}

func appURL(base, screen string) string { return strings.TrimRight(base, "/") + "/#/" + screen }

// thousands writes n with a comma between its thousands: 3,000.
func thousands(n int) string {
	s := strconv.Itoa(n)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

// message renders the email, without its recipient.
func (h help) message() (mailer.Message, error) {
	var t strings.Builder
	for _, p := range h.Lead {
		t.WriteString(p + "\n\n")
	}
	for i, s := range h.Steps {
		fmt.Fprintf(&t, "%d. %s\n", i+1, s)
	}
	if len(h.Steps) > 0 {
		t.WriteString("\n")
	}
	t.WriteString(h.Label + ": " + h.URL + "\n")
	for _, p := range h.Tail {
		t.WriteString("\n" + p + "\n")
	}
	var b bytes.Buffer
	if err := helpPage.Execute(&b, h); err != nil {
		return mailer.Message{}, fmt.Errorf("render setup-help email: %w", err)
	}
	return mailer.Message{Subject: h.Subject, Text: t.String(), HTML: b.String()}, nil
}

var helpPage = template.Must(template.New("help").Parse(`<!DOCTYPE html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1"><title>{{.Subject}}</title></head>
<body style="margin:0;padding:0;background:#ffffff;color:#1c1c1c;font-family:-apple-system,BlinkMacSystemFont,'Segoe UI',Roboto,Helvetica,Arial,sans-serif;font-size:15px;line-height:1.5;">
<div style="max-width:600px;margin:0 auto;padding:24px 16px;">
<h1 style="margin:0 0 16px;font-size:20px;font-weight:600;">{{.Subject}}</h1>
{{range .Lead}}<p style="margin:0 0 16px;">{{.}}</p>
{{end}}{{if .Steps}}<ol style="margin:0 0 16px;padding-left:20px;">{{range .Steps}}<li style="margin:0 0 8px;">{{.}}</li>{{end}}</ol>
{{end}}<p style="margin:0 0 16px;"><a href="{{.URL}}" style="color:#1a4fd6;font-weight:600;">{{.Label}}</a></p>
{{range .Tail}}<p style="margin:0 0 16px;">{{.}}</p>
{{end}}</div>
</body></html>
`))

// Run runs the job now and then every Every, until ctx is done.
func (j SetupHelp) Run(ctx context.Context) {
	tick := time.NewTicker(or(j.Every, planEndPeriod))
	defer tick.Stop()
	for {
		switch sent, err := j.Once(ctx); {
		case err != nil && ctx.Err() == nil:
			slog.ErrorContext(ctx, "the setup-help job failed", "error", err.Error())
		case sent > 0:
			slog.InfoContext(ctx, "setup help", "tenants", sent)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}
