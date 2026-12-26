package worker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"strings"
	"time"

	"github.com/TurtleByte-IN/mailrules/internal/events"
	"github.com/TurtleByte-IN/mailrules/internal/mailer"
	"github.com/TurtleByte-IN/mailrules/internal/store"
)

// The end-of-plan schedule, in days from the moment a tenant's plan ended (store.PlanState
// .EndedAt). Warning 1 goes on the day; warning 2 NoticeDays before the mailbox passwords
// and tokens and the model keys go (store.EndedSecretsDays); warning 3 NoticeDays before
// everything else goes (store.EndedRemovalDays).
const (
	// NoticeDays is the least time between a warning and the deletion it announces.
	NoticeDays    = store.EndedNoticeDays
	warn2Days     = store.EndedSecretsDays - NoticeDays
	warn3Days     = store.EndedRemovalDays - NoticeDays
	planEndPeriod = time.Minute
	day           = 24 * 3600
)

// PlanEnd is the end-of-plan job of a build that sells plans (ext.Module.Billing). For each
// tenant but the self-host one whose plan has ended (store.TenantPlan) it keeps its
// mailboxes stopped, emails its members the three warnings (an owner is told to subscribe,
// everyone else whom to ask), deletes its mailbox passwords and tokens and its model keys after store.EndedSecretsDays, and removes the tenant after
// store.EndedRemovalDays. Each step is recorded, so it is taken once,
// across ticks and restarts; a plan bought again clears them, and stops the schedule. One that
// another plan followed (store.WithNextPlan) has not ended: the job stores the plan it is on now.
// Before that, it emails the owners of a tenant still in its trial, once,
// store.TrialReminderDays before the trial ends (remindTrials).
//
// A warning missed (the daemon was down) is sent late only while no later one is due:
// only the latest due warning goes, so a tenant first seen 25 days after its end gets
// warning 2, not 1 then 2. And a deletion never comes sooner than NoticeDays after the
// warning that announces it reached everyone who is in the team as it is made (warning 2 for the
// secrets, 3 for the removal; 3 announces both when 2 was skipped), which the store looks at in the
// deletion's own transaction (store.PlanNotice). So a tenant first seen late is warned first, and so
// is whoever comes to the team later, or back to it, without having had the warning: they alone are
// sent it, and the deletions wait the notice it gives. Nothing goes before the date any of the
// warnings states.
//
// A member whose address refuses a warning for the moment is sent it again, every refusedEvery once
// a teammate has it; the deletions wait for them until store.RefusedNoticeDays past the planned day.
// One whose address clearly takes no email is not waited for once a teammate has it. But nothing goes
// within NoticeDays of the last time its warning was sent to anyone, reached or not, or gone since: the
// app may have named that day to the team (store.Deletions).
//
// A tenant with nobody left to tell (every member deleted their sign-in, store.PlanReaders)
// is no failure, and this job does nothing more to it: nothing is sent and nothing deleted.
// Its passwords and keys went with the last sign-in, and the rest goes store.ForgetDays after
// it (Removal), because until then whoever signs in again gets everything back. When one does,
// the latest warning due goes to them, though they had it before, and the deletions wait its
// notice.
//
// A tenant with members none of whose addresses can take an email is different: they were
// never warned, so nothing of theirs is deleted. That is reported once (unreachable), and the
// warning is tried again until an address takes it.
type PlanEnd struct {
	Store *store.Store
	// Stop stops an account's supervisor and waits until it has; stopping one that is not
	// running does nothing. Start starts one again, for a mailbox stopped as a plan was
	// bought at that moment (ext.Host.SetPlan starts them once the plan is stored, which may
	// be just before the job stopped them).
	Stop  func(accountID int64)
	Start func(store.Account)
	Hub   *events.Hub // tells the tenant's open screens its mailboxes lost their secrets, and what is deleted when; may be nil
	// Sender sends the warnings (the summary email's mail server); the daemon does not start
	// a build that sells plans without one. A warning that reaches no member is not recorded
	// and is tried again next tick, so no deletion comes before a warning was delivered.
	Sender    mailer.Sender
	PublicURL string           // where links in the warnings lead (MAILRULES_PUBLIC_URL)
	Now       func() time.Time // nil = time.Now
	Every     time.Duration    // 0 = every minute
}

func (j PlanEnd) now() time.Time {
	if j.Now != nil {
		return j.Now()
	}
	return time.Now()
}

// Once sends the trial reminders due by now, then takes, for every tenant whose plan has
// ended, the steps due by now, and returns how many it took. A tenant that fails does not
// keep the others from their turn; the failures are returned joined.
func (j PlanEnd) Once(ctx context.Context) (steps int, err error) {
	var errs []error
	reminded, err := j.remindTrials(ctx, j.now())
	steps += reminded
	if err != nil {
		errs = append(errs, err)
	}
	ids, err := j.Store.PlanEndTenants(ctx, j.now().Unix())
	if err != nil {
		return steps, errors.Join(append(errs, err)...)
	}
	for _, id := range ids {
		if id == store.SelfHostTenant { // never listed; the self-host tenant has no plan
			continue
		}
		n, err := j.tenant(ctx, id, j.now())
		steps += n
		if err != nil {
			errs = append(errs, fmt.Errorf("tenant %d: %w", id, err))
		}
	}
	return steps, errors.Join(errs...)
}

// tenant takes one tenant's steps due by now. A plan bought again meanwhile
// (store.ErrPlanNotEnded), or its last member gone (store.ErrNobodyLeft), or a member
// without their notice in full (store.ErrNotWarned), ends it, with nothing more done.
func (j PlanEnd) tenant(ctx context.Context, tenantID int64, now time.Time) (int, error) {
	n, err := j.steps(ctx, tenantID, now)
	if errors.Is(err, store.ErrPlanNotEnded) || errors.Is(err, store.ErrNobodyLeft) || errors.Is(err, store.ErrNotWarned) || errors.Is(err, store.ErrNotFound) {
		return n, nil
	}
	return n, err
}

func (j PlanEnd) steps(ctx context.Context, tenantID int64, now time.Time) (int, error) {
	at := now.Unix()
	p, err := j.Store.EndedPlan(ctx, tenantID, at)
	if err != nil {
		return 0, err
	}
	if !p.Ended() {
		// Another plan followed at once (store.TenantPlan): nothing stopped, nothing is due.
		changed, err := j.Store.FollowPlan(store.WithActor(ctx, store.Actor{Name: "Billing service"}), tenantID, at)
		if changed {
			j.planChanged(tenantID)
		}
		return 0, err
	}
	if p.Warned == 0 {
		if _, err := j.Store.EndTrial(ctx, tenantID, at); err != nil {
			return 0, err
		}
	}
	// Sorting stopped when the plan ended (pipeline.Pipeline.Halted); the mailboxes stop too.
	if err := j.stopAll(ctx, tenantID); err != nil {
		return 0, err
	}
	to, owners, err := j.Store.PlanReaders(ctx, tenantID)
	if err != nil {
		return 0, err
	}
	if len(to) == 0 {
		return 0, nil
	}
	steps := 0
	due := dueWarning(p.EndedAt, at)
	if due == 2 && p.SecretsDeleted {
		due = 1 // what warning 2 announces is done already
	}
	if due > 1 || p.Warned == 0 { // warning 1 announces no deletion soon: whoever comes later gets the next
		told, sent, err := j.warn(ctx, tenantID, to, owners, p.PlanState, due)
		if sent {
			steps++
			j.planChanged(tenantID) // the deletions may wait for it
		}
		if err != nil || !told {
			return steps, err // no deletion either: one waits for the warning
		}
	}
	if !p.SecretsDeleted && at >= secretsAt(p.EndedAt) {
		if err := j.stopAll(ctx, tenantID); err != nil {
			return steps, err
		}
		ids, err := j.Store.DeleteTenantSecrets(ctx, tenantID, p.EndedAt, at)
		if err != nil {
			return steps, err
		}
		for _, id := range ids {
			j.Stop(id) // one started meanwhile can no longer log in; this ends its session
			if a, err := j.Store.Account(ctx, id); err == nil && j.Hub != nil {
				j.Hub.Publish(tenantID, id, events.AccountStatus, a)
			}
		}
		j.planChanged(tenantID)
		slog.InfoContext(ctx, "deleted the secrets of a tenant whose plan ended", "tenant_id", tenantID, "mailboxes", len(ids))
		steps++
	}
	if at >= removeAt(p.EndedAt) {
		if err := j.stopAll(ctx, tenantID); err != nil {
			return steps, err
		}
		gone, err := j.Store.RemoveEndedTenant(ctx, tenantID, p.EndedAt, at)
		if err != nil {
			return steps, err
		}
		slog.InfoContext(ctx, "removed a tenant whose plan ended", "tenant_id", tenantID, "mailboxes", len(gone.Accounts))
		steps++
	}
	return steps, nil
}

// planChanged has the tenant's open screens read its plan again: what is deleted, and when, is in it.
func (j PlanEnd) planChanged(tenantID int64) {
	if j.Hub != nil {
		j.Hub.Publish(tenantID, 0, events.PlanChanged, nil)
	}
}

// stopAll stops every mailbox of the tenant. When the plan no longer ended by then (one
// bought meanwhile, whose start the stop may have undone), it starts again those that may
// run and answers store.ErrPlanNotEnded.
func (j PlanEnd) stopAll(ctx context.Context, tenantID int64) error {
	accounts, err := j.Store.TenantAccounts(ctx, tenantID)
	if err != nil {
		return err
	}
	for _, a := range accounts {
		j.Stop(a.ID)
	}
	p, err := j.Store.TenantPlan(ctx, tenantID, j.now().Unix())
	if err != nil || p.Ended() {
		return err
	}
	if accounts, err = j.Store.TenantAccounts(ctx, tenantID); err != nil {
		return err
	}
	for _, a := range accounts {
		if a.Status != StatusPaused && !a.SecretGone {
			j.Start(a)
		}
	}
	return store.ErrPlanNotEnded
}

func secretsAt(endedAt int64) int64 { return endedAt + store.EndedSecretsDays*day }
func removeAt(endedAt int64) int64  { return endedAt + store.EndedRemovalDays*day }

// dueWarning is the latest warning whose day has come by now: 1 from the end, 2 from
// warn2Days after, 3 from warn3Days after.
func dueWarning(endedAt, now int64) int {
	switch {
	case now >= endedAt+warn3Days*day:
		return 3
	case now >= endedAt+warn2Days*day:
		return 2
	case now >= endedAt:
		return 1
	}
	return 0
}

// refusedEvery is how often a warning is sent again to a member whose address refused it for the
// moment, once a teammate has it. Until one has, it is tried again every tick.
const refusedEvery = time.Hour

// warn sends warning n to those of to, the tenant's members (at least one), that it has not reached,
// naming owners to those who cannot buy a plan themselves, and records what came of each
// (store.PlanWarned, store.PlanWarningRefused). told is whether it has reached one of them, now or
// before; sent, whether now. While it has reached none of them the schedule waits, and it is tried
// again next tick: when none of their addresses can take it, that is reported once (unreachable) and
// is no error; when nobody got it for any other reason (no mail server, a send that failed), it is.
// An address that has refused it for NoticeDays is logged as an error, once for the tenant and the
// warning: from then the deletion waits store.RefusedNoticeDays, then goes on without that member.
func (j PlanEnd) warn(ctx context.Context, tenantID int64, to []store.PlanReader, owners []string, p store.PlanState, n int) (told, sent bool, err error) {
	notices, err := j.Store.PlanNotices(ctx, tenantID, p.EndedAt)
	if err != nil {
		return false, false, err
	}
	overdue := func(h store.PlanNotice, at int64) bool {
		return h.Refused >= n && !h.Lasting && at >= h.Since+NoticeDays*day
	}
	reported := false
	for _, r := range to {
		told = told || notices[r.ID].Warning >= n
		reported = reported || overdue(notices[r.ID], notices[r.ID].Tried)
	}
	var got, unusable int
	var errs []error
	for _, r := range to {
		had := notices[r.ID]
		if had.Warning >= n || told && had.Refused >= n && (had.Lasting || j.now().Unix() < had.Tried+int64(refusedEvery/time.Second)) {
			continue
		}
		if j.Sender == nil {
			return told, false, fmt.Errorf("send end-of-plan warning %d: no mail server is set (MAILRULES_SMTP_*)", n)
		}
		msg, err := warning(p, n, j.now(), j.PublicURL, r.Owner, owners)
		if err != nil {
			return told, got > 0, err
		}
		g, u, e := j.sendAll(ctx, []string{r.Email}, msg)
		if ctx.Err() != nil && g == 0 {
			return told, got > 0, ctx.Err() // stopping says nothing of the address
		}
		got, unusable, errs = got+g, unusable+u, append(errs, e...)
		if g > 0 {
			err = j.Store.PlanWarned(ctx, tenantID, p.EndedAt, n, r.ID, j.now().Unix())
		} else {
			err = j.Store.PlanWarningRefused(ctx, tenantID, p.EndedAt, n, r.ID, r.Email, u > 0, j.now().Unix())
		}
		if err != nil {
			return told, got > 0, err
		}
		if g == 0 && u == 0 && !reported && overdue(had, j.now().Unix()) {
			reported = true
			slog.ErrorContext(ctx, "an end-of-plan warning has not reached a member for days: their data will be deleted without it unless the mail server delivers it in time",
				"tenant_id", tenantID, "warning", n, "waits_until", time.Unix(had.Since+(NoticeDays+store.RefusedNoticeDays)*day, 0).UTC().Format(time.DateOnly))
		}
	}
	told = told || got > 0
	switch {
	case told && got+unusable+len(errs) > 0:
		slog.InfoContext(ctx, "sent an end-of-plan warning", "tenant_id", tenantID, "warning", n, "members", got,
			"unusable_addresses", unusable, "failed", len(errs))
	case told:
	case len(errs) > 0:
		return false, false, fmt.Errorf("send end-of-plan warning %d: %w", n, errors.Join(errs...))
	default:
		return false, false, j.unreachable(ctx, tenantID, p.EndedAt)
	}
	return told, got > 0, nil
}

// sendAll sends msg to each address, and returns how many got it, how many addresses cannot
// be used (mailer.ErrAddress), and the other failures.
func (j PlanEnd) sendAll(ctx context.Context, to []string, msg mailer.Message) (got, unusable int, errs []error) {
	for _, addr := range to {
		msg.To = addr
		switch err := j.Sender.Send(ctx, msg); {
		case err == nil:
			got++
		case errors.Is(err, mailer.ErrAddress):
			unusable++
		default:
			errs = append(errs, err)
		}
	}
	return got, unusable, errs
}

// unreachable reports, once for the trial or plan that ends at end and across restarts
// (store.ReportUnreachable), that no address of a tenant can take the emails about it. It has
// a log line of its own, so that it never stands in for the job's failures.
func (j PlanEnd) unreachable(ctx context.Context, tenantID, end int64) error {
	return j.Store.ReportUnreachable(ctx, tenantID, end, func() {
		slog.ErrorContext(ctx, "nobody in a tenant can be emailed about its plan: none of their addresses takes email, so its data is kept until one does",
			"tenant_id", tenantID)
	})
}

// notice is one warning's content, shared by its text and HTML.
type notice struct {
	Title   string
	Lead    string
	Still   string
	Deletes []string
	Action  string
	Link    string // what the link at the end is called
	URL     string
}

const dateLayout = "2 January 2006"

func date(at int64) string { return time.Unix(at, 0).UTC().Format(dateLayout) }

// warning renders warning n (1 to 3), sent at now, about the plan that ended at p.EndedAt.
// It states the dates the job keeps to: a deletion comes on its day, or NoticeDays after
// the warning announcing it, whichever is later. It names no mailbox and no email. owner is
// whether its reader may buy a plan; anyone else is told to ask owners, the addresses of those
// who may, and gets a link to the app, since they have no Plan and billing.
func warning(p store.PlanState, n int, now time.Time, base string, owner bool, owners []string) (mailer.Message, error) {
	what := "plan"
	if p.EndedAt == p.TrialEnd {
		what = "trial"
	}
	ended, at := date(p.EndedAt), now.Unix()
	secrets, removal := secretsAt(p.EndedAt), removeAt(p.EndedAt)
	if n >= 2 {
		secrets = max(secrets, at+NoticeDays*day)
	}
	if n == 3 {
		removal = max(removal, at+NoticeDays*day)
	}
	c := notice{
		Still: "You can still sign in and read Activity, your rules and your settings. Nothing in your mailboxes was changed.",
		Link:  "Plan and billing",
		URL:   strings.TrimRight(base, "/") + "/#/plan",
	}
	secretsLine := "On " + date(secrets) + ", the passwords and sign-ins of your mailboxes and your saved AI model keys."
	removalLine := "On " + date(removal) + ", everything else: what MailRules kept of your mailboxes and your email, your rules, your settings and your sign-in."
	switch n {
	case 1:
		c.Title = "Your MailRules " + what + " has ended"
		c.Lead = "Your MailRules " + what + " ended on " + ended + ", so MailRules has stopped sorting your email."
	case 2:
		c.Title = "MailRules will delete your mailbox passwords on " + date(secrets)
		c.Lead = "Your MailRules " + what + " ended on " + ended + ", so MailRules sorts nothing. In " + days(secrets-at) +
			", on " + date(secrets) + ", it deletes the passwords and sign-ins of your mailboxes and your saved AI model keys."
	case 3:
		c.Title = "MailRules will delete your data on " + date(removal)
		c.Lead = "Your MailRules " + what + " ended on " + ended + ", so MailRules sorts nothing. In " + days(removal-at) +
			", on " + date(removal) + ", it deletes everything it kept for you."
	default:
		return mailer.Message{}, fmt.Errorf("end-of-plan warning %d: there are 3", n)
	}
	if p.SecretsDeleted {
		c.Still += " The passwords and sign-ins of your mailboxes and your saved AI model keys were deleted already."
	} else {
		c.Deletes = append(c.Deletes, secretsLine)
	}
	c.Deletes = append(c.Deletes, removalLine)
	if owner {
		c.Action = "Subscribe on Plan and billing before " + date(removal) + " to sort again and keep everything."
	} else {
		c.Action = askOwner(owners, date(removal))
		c.Link, c.URL = "MailRules", strings.TrimRight(base, "/")+"/"
	}
	if p.SecretsDeleted {
		c.Action += " You will need to enter your mailbox passwords again."
	} else {
		c.Action += " After " + date(secrets) + " you will need to enter your mailbox passwords again."
	}

	var t strings.Builder
	line := func(s string) { t.WriteString(s + "\n") }
	line(c.Lead)
	line("")
	line(c.Still)
	line("")
	line("What will be deleted:")
	for _, d := range c.Deletes {
		line("- " + d)
	}
	line("")
	line(c.Action)
	line(c.Link + ": " + c.URL)
	var h bytes.Buffer
	if err := warningPage.Execute(&h, c); err != nil {
		return mailer.Message{}, fmt.Errorf("render end-of-plan warning: %w", err)
	}
	return mailer.Message{Subject: c.Title, Text: t.String(), HTML: h.String()}, nil
}

// namedOwners is how many owners a warning names.
const namedOwners = 3

// askOwner says to someone who cannot buy a plan who can, by when. It names nobody when there is
// no owner to name (PlanReaders): the only one is leaving just now, or has no address.
func askOwner(owners []string, before string) string {
	names := ""
	if who := owners[:min(len(owners), namedOwners)]; len(who) > 0 {
		names = who[len(who)-1]
		if rest := who[:len(who)-1]; len(rest) > 0 {
			names = strings.Join(rest, ", ") + " or " + names
		}
		names = " (" + names + ")"
	}
	return "Only an Owner of your team can subscribe. Ask an Owner" + names + " to do it before " + before + ", to sort again and keep everything."
}

// days says a span of seconds in whole days, rounded up.
func days(seconds int64) string {
	d := (seconds + day - 1) / day
	if d == 1 {
		return "1 day"
	}
	return fmt.Sprintf("%d days", d)
}

var warningPage = template.Must(template.New("warning").Parse(`<!DOCTYPE html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1"><title>{{.Title}}</title></head>
<body style="margin:0;padding:0;background:#ffffff;color:#1c1c1c;font-family:-apple-system,BlinkMacSystemFont,'Segoe UI',Roboto,Helvetica,Arial,sans-serif;font-size:15px;line-height:1.5;">
<div style="max-width:600px;margin:0 auto;padding:24px 16px;">
<h1 style="margin:0 0 16px;font-size:20px;font-weight:600;">{{.Title}}</h1>
<p style="margin:0 0 16px;">{{.Lead}}</p>
<p style="margin:0 0 16px;">{{.Still}}</p>
<h2 style="margin:0 0 6px;font-size:16px;font-weight:600;">What will be deleted</h2>
<ul style="margin:0 0 16px;padding-left:20px;">{{range .Deletes}}<li>{{.}}</li>{{end}}</ul>
<p style="margin:0 0 20px;">{{.Action}}</p>
<p style="margin:0;"><a href="{{.URL}}" style="color:#1a4fd6;font-weight:600;">Open {{.Link}}</a></p>
</div>
</body></html>
`))

// Run runs the job now and then every Every, until ctx is done.
func (j PlanEnd) Run(ctx context.Context) {
	tick := time.NewTicker(or(j.Every, planEndPeriod))
	defer tick.Stop()
	for {
		switch steps, err := j.Once(ctx); {
		case err != nil && ctx.Err() == nil:
			slog.ErrorContext(ctx, "the end-of-plan job failed", "error", err.Error())
		case steps > 0:
			slog.InfoContext(ctx, "end of plan", "steps", steps)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}
