package api

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/TurtleByte-IN/mailrules/internal/mail"
	"github.com/TurtleByte-IN/mailrules/internal/mail/mailtest"
	"github.com/TurtleByte-IN/mailrules/internal/models"
	"github.com/TurtleByte-IN/mailrules/internal/schedule"
	"github.com/TurtleByte-IN/mailrules/internal/store"
	"github.com/TurtleByte-IN/mailrules/internal/worker"
)

// plan is the daemon with two made-up mailboxes and a clock that a test sets: what a schedule
// does over days is run in a moment. Account 1 is env's own mailbox, account 2 is second.
type plan struct {
	*env
	svc    *schedule.Service
	start  time.Time
	second *mailtest.Mailbox
	down   map[int64]bool // accounts that cannot be reached
	opts   Options
}

const ageRules = `{"rules":[
	{"name":"Login codes","conditions":{"all":[{"field":"from_domain","op":"eq","value":"codes.example"},{"field":"age_hours","op":"gt","value":24}]},"actions":[{"type":"trash"}]},
	{"name":"Offers","intent":"Old offers","conditions":{"all":[{"field":"from_domain","op":"eq","value":"shop.example"},{"field":"age_days","op":"gt","value":2}]},"actions":[{"type":"move","folder":"Offers"}]}]}`

func newPlan(t *testing.T) *plan {
	t.Helper()
	p := &plan{down: map[int64]bool{}, second: mailtest.New(2)}
	p.env = newEnvWith(t, func(o *Options) {
		p.svc = NewSchedules(*o)
		open := p.svc.Mailbox
		p.svc.Mailbox = func(id int64) (mail.Mailbox, error) {
			if p.down[id] {
				return nil, fmt.Errorf("account %d: %w", id, worker.ErrNotConnected)
			}
			return open(id)
		}
		o.Schedules, p.opts = p.svc, *o
	})
	p.start = p.ck.t // 2027-01-15 08:00 UTC, 1:30 pm in India
	p.mb.AddFolder("Codes", "")
	p.second.AddFolder("Codes", "")
	p.boxes["two@example.test"] = p.second
	p.connect()
	p.call(http.MethodPost, "/api/accounts", strings.ReplaceAll(accountBody, "me@", "two@"), http.StatusCreated)
	eventually(t, "the second account to be live", func() bool { _, err := p.mgr.Mailbox(2); return err == nil })
	p.call(http.MethodPost, "/api/rules/batch", ageRules, http.StatusCreated)
	return p
}

// put puts an email that arrived age ago, by the test's first clock, in a mailbox's Codes folder:
// not in INBOX, where live sorting would take it.
func (p *plan) put(box *mailtest.Mailbox, from, subject string, age time.Duration) {
	p.t.Helper()
	eml := "From: " + from + "\r\nTo: me@example.test\r\nSubject: " + subject + "\r\nMessage-ID: <" + subject + "@example.test>\r\n\r\nThe body.\r\n"
	if _, err := box.Append(p.t.Context(), "Codes", []byte(eml), nil, p.start.Add(-age)); err != nil {
		p.t.Fatal(err)
	}
}

// in lists the subjects a folder of a mailbox holds, in order of name.
func (p *plan) in(box *mailtest.Mailbox, folder string) string {
	p.t.Helper()
	refs, _, err := box.FetchSince(p.t.Context(), folder, time.Time{}, 0)
	if err != nil {
		return ""
	}
	raws, err := box.FetchMany(p.t.Context(), refs, 0)
	if err != nil {
		p.t.Fatal(err)
	}
	var out []string
	for _, r := range raws {
		_, rest, _ := strings.Cut(string(r.Header), "Subject: ")
		s, _, _ := strings.Cut(rest, "\r\n")
		out = append(out, s)
	}
	slices.Sort(out)
	return strings.Join(out, " ")
}

// at moves the clock and lets everything that is due then run to its end.
func (p *plan) at(after time.Duration) {
	p.t.Helper()
	p.ck.t = p.start.Add(after)
	if err := p.svc.Tick(p.t.Context()); err != nil {
		p.t.Fatal(err)
	}
	p.svc.Wait()
}

// check checks a schedule's emails and returns the check once it has settled, with the subjects it found.
func (p *plan) check(config string) (map[string]any, []string) {
	p.t.Helper()
	p.call(http.MethodPost, "/api/cleanup/schedules/check", config, http.StatusAccepted)
	p.svc.Wait()
	chk := p.call(http.MethodGet, "/api/cleanup/schedules/check", "", http.StatusOK)["check"].(map[string]any)
	conform(p.t, p.doc, "CleanupScheduleCheck", chk)
	var subjects []string
	for _, r := range rowsOf(chk) {
		subjects = append(subjects, r["subject"].(string))
	}
	return chk, subjects
}

func (p *plan) switchOn(chk map[string]any, more string) map[string]any {
	p.t.Helper()
	c := p.call(http.MethodPost, "/api/cleanup/schedules", fmt.Sprintf(`{"check_id":%q%s}`, chk["id"], more), http.StatusOK)["schedule"].(map[string]any)
	p.svc.Wait()
	return c
}

// only is the one schedule there is, with its latest run.
func (p *plan) only() (c, run map[string]any) {
	p.t.Helper()
	items := p.call(http.MethodGet, "/api/cleanup/schedules", "", http.StatusOK)["items"].([]any)
	if len(items) != 1 {
		p.t.Fatalf("schedules = %v, want one", items)
	}
	conform(p.t, p.doc, "CleanupSchedule", items[0])
	c = items[0].(map[string]any)
	if runs := c["runs"].([]any); len(runs) > 0 {
		run = runs[0].(map[string]any)
	}
	return c, run
}

func want(t *testing.T, what string, got, want any) {
	t.Helper()
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("%s = %v, want %v", what, got, want)
	}
}

// words joins values with spaces, strings too.
func words(v ...any) string { return strings.TrimSpace(fmt.Sprintln(v...)) }

const (
	daily = `{"rule_ids":[1],"account_ids":[1,2],"folders":["Codes","Nowhere"],"every":"day","at":"15:00","time_zone":"Asia/Kolkata","limit":50%s}`
	// threePM is when that first runs after the test's first clock.
	threePM = 90 * time.Minute
	oneDay  = 24 * time.Hour
)

// MAI-506: what a daily schedule does over a week with two mailboxes: an email is taken once it
// reaches the age and not before; a kept sender and an email the person unticked stay; mail put
// back with undo is not taken again; a mailbox that is offline is left for the next run while the
// other is sorted; pause stops it and a check resumes it; a changed rule pauses it.
func TestScheduledCleanupOverAWeek(t *testing.T) {
	p := newPlan(t)
	p.put(p.mb, "no-reply@codes.example", "old", 25*time.Hour)
	p.put(p.mb, "no-reply@codes.example", "nearly", 23*time.Hour)
	p.put(p.mb, "no-reply@codes.example", "fresh", time.Hour)
	p.put(p.mb, "no-reply@codes.example", "unticked", 30*time.Hour)
	p.put(p.mb, "vip@codes.example", "kept", 50*time.Hour)
	p.put(p.mb, "friend@example.org", "lunch", 500*time.Hour) // no rule names it
	p.put(p.second, "no-reply@codes.example", "two", 26*time.Hour)
	p.call(http.MethodPut, "/api/senders/address/vip@codes.example", `{"verdict":"keep"}`, http.StatusOK)

	for body, path := range map[string]string{
		`{"rule_ids":[],"account_ids":[1],"folders":["Codes"],"every":"hour","time_zone":"UTC","limit":50}`:              "rule_ids",
		`{"rule_ids":[1],"account_ids":[],"folders":["Codes"],"every":"hour","time_zone":"UTC","limit":50}`:              "account_ids",
		`{"rule_ids":[1],"account_ids":[1],"folders":[" "],"every":"hour","time_zone":"UTC","limit":50}`:                 "folders",
		`{"rule_ids":[1],"account_ids":[1],"folders":["Codes"],"every":"week","time_zone":"UTC","limit":50}`:             "every",
		`{"rule_ids":[1],"account_ids":[1],"folders":["Codes"],"every":"day","at":"24:00","time_zone":"UTC","limit":50}`: "at",
		`{"rule_ids":[1],"account_ids":[1],"folders":["Codes"],"every":"hour","time_zone":"Mars/Base","limit":50}`:       "time_zone",
		`{"rule_ids":[1],"account_ids":[1],"folders":["Codes"],"every":"hour","time_zone":"UTC","limit":0}`:              "limit",
	} {
		p.refuse(http.MethodPost, "/api/cleanup/schedules/check", body, http.StatusBadRequest, "invalid_input", path)
	}
	p.refuse(http.MethodPost, "/api/cleanup/schedules", `{}`, http.StatusBadRequest, "invalid_input", "check_id")
	p.refuse(http.MethodPost, "/api/cleanup/schedules", `{"check_id":"9"}`, http.StatusConflict, "preview_stale", "")

	chk, found := p.check(fmt.Sprintf(daily, ""))
	want(t, "the check", found, []string{"old", "two", "unticked"})
	want(t, "kept", chk["kept"].(map[string]any)["subject"], "kept")
	want(t, "next_at", id(chk["next_at"]), p.start.Add(threePM).Unix())
	c := p.switchOn(chk, `,"exclude":[2]`)
	conform(t, p.doc, "CleanupSchedule", c)
	want(t, "the check after it was used", p.call(http.MethodGet, "/api/cleanup/schedules/check", "", http.StatusOK)["check"], nil)

	p.at(threePM - time.Minute)
	want(t, "the trash before three", p.in(p.mb, "MailRules Trash"), "")
	p.at(threePM) // "nearly" is a day and a half hour old by now
	want(t, "trash 1", p.in(p.mb, "MailRules Trash"), "nearly old")
	want(t, "trash 2", p.in(p.second, "MailRules Trash"), "two")
	want(t, "folder 1", p.in(p.mb, "Codes"), "fresh kept lunch unticked")
	c, run := p.only()
	conform(t, p.doc, "Batch", run["batches"].([]any)[0])
	want(t, "the run", words(run["status"], run["matched"], len(run["batches"].([]any))), "done 3 2")
	want(t, "next_at", id(c["next_at"]), p.start.Add(threePM+oneDay).Unix())

	// What a run took can be looked at, and undone.
	batch := id(run["batches"].([]any)[0].(map[string]any)["id"])
	emails := p.call(http.MethodGet, fmt.Sprintf("/api/batches/%d/emails", batch), "", http.StatusOK)["items"].([]any)
	conform(t, p.doc, "BatchEmail", emails[0])
	e := emails[0].(map[string]any)
	want(t, "the first email", words(e["subject"], e["folder"], e["action"], e["to"], e["rule_name"], e["status"]), "old Codes trash MailRules Trash Login codes done")
	p.call(http.MethodPost, fmt.Sprintf("/api/batches/%d/undo", batch), "", http.StatusOK)
	want(t, "folder 1 after undo", p.in(p.mb, "Codes"), "fresh kept lunch nearly old unticked")

	// The next day mailbox 2 is offline. What was undone stays; "fresh" is old enough now.
	p.put(p.second, "no-reply@codes.example", "two-b", 10*time.Hour)
	p.down[2] = true
	p.at(threePM + oneDay)
	want(t, "trash 1", p.in(p.mb, "MailRules Trash"), "fresh")
	_, run = p.only()
	want(t, "the run with mailbox 2 offline", words(run["status"], run["matched"], run["offline"]), "done 1 [2]")
	p.down[2] = false
	p.at(threePM + 2*oneDay)
	want(t, "trash 2 once it is back", p.in(p.second, "MailRules Trash"), "two two-b")
	want(t, "folder 1", p.in(p.mb, "Codes"), "kept lunch nearly old unticked")

	// Paused, nothing runs; resumed through a check, what waited is taken, and what was unticked or undone is not.
	p.put(p.mb, "no-reply@codes.example", "late", 0)
	p.call(http.MethodPost, "/api/cleanup/schedules/1/pause", "", http.StatusOK)
	p.at(threePM + 3*oneDay)
	want(t, "trash 1 while paused", p.in(p.mb, "MailRules Trash"), "fresh")
	chk, found = p.check(fmt.Sprintf(daily, `,"schedule_id":1`))
	want(t, "the check to resume", found, []string{"late"})
	p.switchOn(chk, "")
	p.at(threePM + 4*oneDay)
	want(t, "trash 1 after resuming", p.in(p.mb, "MailRules Trash"), "fresh late")

	// A rule that changed pauses it, and nothing moves until it was checked again.
	p.put(p.mb, "no-reply@codes.example", "later", 0)
	p.call(http.MethodPatch, "/api/rules/1", `{"actions":[{"type":"archive"}]}`, http.StatusOK)
	p.at(threePM + 5*oneDay)
	c, _ = p.only()
	want(t, "after the rule changed", words(c["status"], c["reason"], c["next_at"]), "paused rules <nil>")
	want(t, "the archive", p.in(p.mb, "Archive"), "")
	chk, found = p.check(fmt.Sprintf(daily, `,"schedule_id":1`))
	want(t, "the check of the changed rule", found, []string{"later"})
	p.switchOn(chk, "")
	p.at(threePM + 6*oneDay)
	want(t, "the archive", p.in(p.mb, "Archive"), "later")

	// Deleting it moves nothing, and its batches stay.
	p.call(http.MethodDelete, "/api/cleanup/schedules/1", "", http.StatusNoContent)
	p.refuse(http.MethodDelete, "/api/cleanup/schedules/1", "", http.StatusNotFound, "not_found", "")
	p.call(http.MethodGet, fmt.Sprintf("/api/batches/%d", batch), "", http.StatusOK)
	want(t, "folder 1 at the end", p.in(p.mb, "Codes"), "kept lunch nearly old unticked")
}

// A run that would take more than the limit takes nothing and pauses; the person can allow it
// once, and the limit holds again after.
func TestScheduledCleanupStopsAboveItsLimit(t *testing.T) {
	p := newPlan(t)
	hourly := `{"rule_ids":[1],"account_ids":[1],"folders":["Codes"],"every":"hour","time_zone":"Asia/Kolkata","limit":2%s}`
	chk, _ := p.check(fmt.Sprintf(hourly, ""))
	c := p.switchOn(chk, "")
	want(t, "next_at", id(c["next_at"]), p.start.Add(30*time.Minute).Unix()) // the hour as an Indian clock shows it
	for i := range 3 {
		p.put(p.mb, "no-reply@codes.example", fmt.Sprintf("code%d", i), 30*time.Hour)
	}
	p.at(time.Hour)
	c, run := p.only()
	want(t, "over the limit", words(c["status"], c["reason"], c["held"], run["status"], run["matched"]), "paused limit 3 stopped 3")
	want(t, "folder", p.in(p.mb, "Codes"), "code0 code1 code2")
	p.at(2 * time.Hour)
	want(t, "folder while paused", p.in(p.mb, "Codes"), "code0 code1 code2")

	chk, _ = p.check(fmt.Sprintf(hourly, `,"schedule_id":1`))
	p.refuse(http.MethodPost, "/api/cleanup/schedules", fmt.Sprintf(`{"check_id":%q}`, chk["id"]), http.StatusBadRequest, "invalid_input", "limit")
	p.switchOn(chk, `,"allow_once":true`)
	want(t, "trash after allowing it once", p.in(p.mb, "MailRules Trash"), "code0 code1 code2")
	c, run = p.only()
	want(t, "after allowing it once", words(c["status"], c["limit"], run["status"]), "on 2 done")
}

// In dry-run a schedule records what it would do, once, and moves nothing; switching dry-run off
// pauses it until the emails were checked.
func TestScheduledCleanupInDryRun(t *testing.T) {
	p := newPlan(t)
	p.put(p.mb, "no-reply@codes.example", "old", 30*time.Hour)
	p.call(http.MethodPatch, "/api/settings", `{"dry_run":true}`, http.StatusOK)
	chk, _ := p.check(fmt.Sprintf(daily, ""))
	want(t, "dry_run", chk["dry_run"], true)
	p.switchOn(chk, "")
	p.at(threePM)
	_, run := p.only()
	want(t, "the dry run", words(run["status"], run["dry_run"], run["matched"]), "done true 1")
	p.at(threePM + oneDay)
	want(t, "dry-run records", p.count(`SELECT COUNT(*) FROM actions WHERE status = 'dry_run'`), 1)
	p.call(http.MethodPatch, "/api/settings", `{"dry_run":false}`, http.StatusOK)
	p.at(threePM + 2*oneDay)
	c, _ := p.only()
	want(t, "after dry-run was switched off", words(c["status"], c["reason"]), "paused dry_run")
	want(t, "folder", p.in(p.mb, "Codes"), "old")
	chk, found := p.check(fmt.Sprintf(daily, `,"schedule_id":1`))
	want(t, "the check", found, []string{"old"})
	p.switchOn(chk, "")
	p.at(threePM + 3*oneDay)
	want(t, "trash", p.in(p.mb, "MailRules Trash"), "old")
}

// MailRules stops in the middle of a run: the next start takes the rest at once, and nothing twice.
func TestScheduledCleanupAfterARestartDuringARun(t *testing.T) {
	p := newPlan(t)
	for i := range 3 {
		p.put(p.mb, "no-reply@codes.example", fmt.Sprintf("code%d", i), 30*time.Hour)
	}
	chk, _ := p.check(fmt.Sprintf(daily, ""))
	p.switchOn(chk, "")

	// The process that dies: one email was sorted and nothing was heard of the run again.
	ctx, kill := context.WithCancel(t.Context())
	dying := NewSchedules(p.opts)
	dying.Ctx = ctx
	dying.SortAll = func(ctx context.Context, runs []worker.SortRun) ([]store.Batch, error) {
		runs[0].Rows = runs[0].Rows[:1]
		done := runs[0].Done
		runs[0].Done = func(s string) { kill(); done(s) }
		return p.mgr.SortAll(context.WithoutCancel(ctx), runs)
	}
	p.ck.t = p.start.Add(threePM)
	if err := dying.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	dying.Wait()
	_, run := p.only()
	want(t, "the run that was cut off", run["status"], "running")
	p.at(threePM + time.Minute)
	want(t, "trash before the restart", len(strings.Fields(p.in(p.mb, "MailRules Trash"))), 1)

	if err := p.st.RecoverScheduleRuns(t.Context(), p.ck.now().Unix()); err != nil {
		t.Fatal(err)
	}
	_, run = p.only()
	want(t, "the run after the restart", run["status"], "interrupted")
	p.at(threePM + 2*time.Minute) // not a day later
	want(t, "trash", p.in(p.mb, "MailRules Trash"), "code0 code1 code2")
	want(t, "folder", p.in(p.mb, "Codes"), "")
	want(t, "moves", p.count(`SELECT COUNT(*) FROM actions WHERE status = 'done'`), 3)
}

// A model is asked about an email once it is old enough, and once only: a no is remembered, a
// yes is used when the email is taken. While the model fails the email waits for the next run.
func TestScheduledCleanupAsksTheModelOnce(t *testing.T) {
	p := newPlan(t)
	p.decider.DecideFunc = cleanupDeciderFunc // yes to a subject that names the rule
	offers := strings.ReplaceAll(daily, `"rule_ids":[1]`, `"rule_ids":[2]`)
	p.put(p.mb, "hi@shop.example", "offers-old", 60*time.Hour)
	p.put(p.mb, "hi@shop.example", "receipt-old", 60*time.Hour)
	p.put(p.mb, "hi@shop.example", "offers-new", 40*time.Hour)
	chk, found := p.check(fmt.Sprintf(offers, ""))
	want(t, "the check", found, []string{"offers-old"})
	want(t, "asked", len(p.decider.Requests()), 2)
	p.switchOn(chk, "")
	p.at(threePM)
	want(t, "the folder", p.in(p.mb, "Offers"), "offers-old")
	want(t, "asked", len(p.decider.Requests()), 2)

	answer := p.decider.DecideFunc
	p.decider.DecideFunc = func(models.DecideRequest) (models.Decision, models.Usage, error) {
		return models.Decision{}, models.Usage{}, fmt.Errorf("the model is down")
	}
	p.at(threePM + oneDay)
	_, run := p.only()
	want(t, "while the model is down", words(run["status"], run["matched"], run["undecided"]), "done 0 1")
	p.decider.DecideFunc = answer
	p.at(threePM + 2*oneDay)
	want(t, "the folder", p.in(p.mb, "Offers"), "offers-new offers-old")
	asked := map[string]int{}
	for _, r := range p.decider.Requests() {
		asked[r.Email.Subject]++
	}
	want(t, "times asked", asked["receipt-old"], 1)
	want(t, "subjects asked about", len(slices.Collect(maps.Keys(asked))), 3)
	b, _ := json.Marshal(run)
	if strings.Contains(string(b), "model is down") {
		t.Error("a provider's error reached the answer")
	}
}

// While someone sorts the mailbox by hand a run waits, and it is made once they are through, not a
// day later.
func TestScheduledCleanupWaitsForASort(t *testing.T) {
	p := newPlan(t)
	p.put(p.mb, "no-reply@codes.example", "old", 30*time.Hour)
	chk, _ := p.check(fmt.Sprintf(daily, ""))
	p.switchOn(chk, "")
	sortAll := p.svc.SortAll
	p.svc.SortAll = func(context.Context, []worker.SortRun) ([]store.Batch, error) { return nil, worker.ErrCleanupRunning }
	p.at(threePM)
	c, run := p.only()
	want(t, "while the mailbox is being sorted", words(c["status"], len(run), id(c["next_at"]) <= p.ck.now().Unix()), "on 0 true")
	p.svc.SortAll = sortAll
	p.at(threePM + time.Minute)
	want(t, "trash", p.in(p.mb, "MailRules Trash"), "old")
}
