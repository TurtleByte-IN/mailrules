package worker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/TurtleByte-IN/mailrules/internal/mailer"
	"github.com/TurtleByte-IN/mailrules/internal/mailer/mailertest"
	"github.com/TurtleByte-IN/mailrules/internal/rules"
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
func captureLog(t *testing.T) *lockedLog {
	t.Helper()
	out := &lockedLog{}
	old := slog.Default()
	t.Cleanup(func() { slog.SetDefault(old) })
	slog.SetDefault(slog.New(slog.NewTextHandler(out, nil)))
	return out
}

// lockedLog is a log that a test reads while the mailboxes of its supervisors still write to it.
type lockedLog struct {
	mu  sync.Mutex
	out bytes.Buffer
}

func (l *lockedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.out.Write(p)
}

func (l *lockedLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.out.String()
}

// both runs, at end+days, the job and the one that removes forgotten people's data, and returns
// the job's error.
func (w *planWorld) both(t *testing.T, j PlanEnd, days float64) error {
	t.Helper()
	w.now = time.Unix(w.end+int64(days*day), 0)
	_, err := j.Once(t.Context())
	r := Removal{Store: w.st, Stop: j.Stop, Start: j.Start, Now: func() time.Time { return w.now }}
	if _, rerr := r.Once(t.Context()); rerr != nil {
		t.Fatalf("day %v: removal: %v", days, rerr)
	}
	return err
}

// Whoever deleted their sign-in has everything back by signing in again within
// store.ForgetDays, however long ago the plan ended and whatever warnings went out before; they
// are then warned, and nothing goes sooner than the notice that gives (MAI-305).
func TestPlanEndEverybodyLeftAndOneComesBack(t *testing.T) {
	for _, c := range []struct {
		name       string
		fail       error // what every send meets until they leave
		left, back int64 // days from the plan's end
	}{
		{"never warned, the mail server down", errors.New("connection refused"), 95, 96},
		{"never warned, no address takes email", errNoSuchUser, 95, 96},
		{"warned twice, back after day 90", nil, 82, 91},
		{"warned three times, back after day 90", nil, 84, 100},
		{"back on the last day", nil, 82, 82 + store.ForgetDays - 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := newPlanWorld(t)
			j := w.job(w.sender)
			owner, err := w.st.UserByEmail(t.Context(), "owner@example.com")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := w.st.CreateRule(t.Context(), w.team, rules.Rule{UserID: owner.ID, Name: "Kept", Intent: "x", Enabled: true,
				Actions: []rules.Action{{Type: rules.ActKeep}}}, planT0); err != nil {
				t.Fatal(err)
			}
			w.sender.SetErr(c.fail)
			for d := int64(0); d < c.left; d++ {
				_ = w.both(t, j, float64(d)) // a mail server that is down fails it
			}
			w.sender.SetErr(nil)
			w.leave(t, c.left)
			before := len(w.sender.Sent())
			for d := float64(c.left); d < float64(c.back); d += 0.5 {
				if err := w.both(t, j, d); err != nil {
					t.Fatalf("day %v: %v, want no failure with nobody left", d, err)
				}
			}
			if n := len(w.sender.Sent()) - before; n != 0 {
				t.Errorf("%d emails sent to nobody", n)
			}
			w.comeBack(t, c.back)
			for _, d := range []float64{float64(c.back), float64(c.back) + 0.01, float64(c.back) + 6.9} {
				if err := w.both(t, j, d); err != nil {
					t.Fatal(err)
				}
				if !w.teamExists(t) {
					t.Fatalf("day %v: the team is gone", d)
				}
			}
			if rs, err := w.st.Rules(t.Context(), w.team); err != nil || len(rs) != 1 {
				t.Errorf("rules = %v, %v; want the one they had", rs, err)
			}
			want := "owner@example.com: MailRules will delete your data on " + date(w.end+(c.back+NoticeDays)*day)
			if got := subjects(w.sender)[before:]; !slices.Equal(got, []string{want}) {
				t.Fatalf("sent %q, want %q", got, want)
			}
			if err := w.both(t, j, float64(c.back+NoticeDays)); err != nil {
				t.Fatal(err)
			}
			if w.teamExists(t) {
				t.Error("the team was not removed after the notice")
			}
		})
	}
}

// When nobody comes back, the job reports and deletes nothing: the passwords and keys went with
// the last sign-in, and everything else goes store.ForgetDays after it, so nothing is kept for
// ever.
func TestPlanEndNobodyLeftToTell(t *testing.T) {
	for _, c := range []struct {
		name string
		left int64
	}{{"left during the trial", -1}, {"left after warning 1", 5}, {"left near day 90", 85}} {
		t.Run(c.name, func(t *testing.T) {
			w := newPlanWorld(t)
			j := w.job(w.sender)
			for d := int64(0); d < c.left; d++ {
				if err := w.both(t, j, float64(d)); err != nil {
					t.Fatal(err)
				}
			}
			w.leave(t, c.left)
			before := len(w.sender.Sent())
			log := captureLog(t)
			for d := float64(max(c.left, 0)); d < float64(c.left+store.ForgetDays); d++ {
				if err := w.both(t, j, d); err != nil {
					t.Fatalf("day %v: %v", d, err)
				}
				if !w.teamExists(t) || !w.plan(t).Ended() {
					t.Fatalf("day %v: team kept %v, want it kept with its plan ended", d, w.teamExists(t))
				}
				if !w.secretsGone(t) {
					t.Fatalf("day %v: passwords or keys kept with nobody left", d)
				}
			}
			if err := w.both(t, j, float64(c.left+store.ForgetDays)); err != nil {
				t.Fatal(err)
			}
			if w.teamExists(t) {
				t.Error("the team was not removed store.ForgetDays after its last member left")
			}
			if n := len(w.sender.Sent()) - before; n != 0 {
				t.Errorf("%d emails sent to nobody", n)
			}
			if s := log.String(); strings.Contains(s, "level=ERROR") || strings.Contains(s, "level=WARN") || strings.Contains(s, "whose plan ended") {
				t.Errorf("log = %s\nwant no error and nothing done by the end-of-plan job", s)
			}
		})
	}
}

// The last members leaving after the job looked, just before it deletes, keep everything too.
func TestPlanEndEverybodyLeavesDuringTheDeletion(t *testing.T) {
	for _, c := range []struct {
		name string
		day  float64
	}{{"the secrets", 30}, {"the removal", 90}} {
		t.Run(c.name, func(t *testing.T) {
			w := newPlanWorld(t)
			j := w.job(w.sender)
			for _, d := range []float64{0, 23, 30, 83} {
				if d < c.day {
					w.at(t, j, d)
				}
			}
			stop, stops := j.Stop, 0
			j.Stop = func(id int64) {
				stop(id)
				// Both mailboxes are stopped as the run begins and again before the deletion.
				if stops++; stops == 3 {
					w.leave(t, int64(c.day))
				}
			}
			log := captureLog(t)
			w.now = time.Unix(w.end+int64(c.day*day), 0)
			if _, err := j.Once(t.Context()); err != nil || stops < 3 {
				t.Fatalf("err = %v after %d stops, want no failure and the members gone before the deletion", err, stops)
			}
			if !w.teamExists(t) || strings.Contains(log.String(), "whose plan ended") {
				t.Errorf("team kept %v, log %s; want nothing deleted", w.teamExists(t), log.String())
			}
		})
	}
}

// A member who comes back when the secrets went on their day, warned about, is not told again
// that they will go.
func TestPlanEndMemberComesBackAfterTheSecretsWent(t *testing.T) {
	w := newPlanWorld(t)
	j := w.job(w.sender)
	for _, d := range []float64{0, 23, 30} {
		w.at(t, j, d)
	}
	w.leave(t, 40)
	w.at(t, j, 45)
	before := len(w.sender.Sent())
	w.comeBack(t, 50)
	w.at(t, j, 50)
	if got := subjects(w.sender)[before:]; len(got) != 0 {
		t.Errorf("sent %q, want nothing before warning 3", got)
	}
	w.at(t, j, 83)
	want := "owner@example.com: MailRules will delete your data on " + date(w.end+90*day)
	if got := subjects(w.sender)[before:]; !slices.Equal(got, []string{want}) {
		t.Errorf("sent %q, want %q", got, want)
	}
}

// Whoever leaves last and is back before the job runs again is warned anew, and nothing goes sooner
// than the notice that gives; also when that happens between the job's look and its deletion
// (MAI-389).
func TestPlanEndBackBeforeTheNextRun(t *testing.T) {
	for _, during := range []bool{false, true} {
		t.Run(fmt.Sprintf("during a run %v", during), func(t *testing.T) {
			w := newPlanWorld(t)
			j := w.job(w.sender)
			for _, d := range []float64{0, 23, 30, 83, 89} {
				w.at(t, j, d)
			}
			before := len(w.sender.Sent())
			stop, stops := j.Stop, 0
			j.Stop = func(id int64) {
				stop(id)
				// Both mailboxes are stopped as the run begins and again before the deletion.
				if stops++; during && stops == 3 {
					w.leave(t, 90)
					w.comeBack(t, 90)
				}
			}
			if !during {
				w.leave(t, 89)
				w.comeBack(t, 89)
			}
			w.at(t, j, 90)
			if !w.teamExists(t) {
				t.Fatal("the team was removed on day 90 without a new notice")
			}
			want := "owner@example.com: MailRules will delete your data on " + date(w.end+97*day)
			if got := subjects(w.sender)[before:]; !slices.Equal(got, []string{want}) {
				t.Fatalf("sent %q, want %q", got, want)
			}
			w.at(t, j, 96.9)
			if !w.teamExists(t) {
				t.Fatal("the team was removed within the notice")
			}
			w.at(t, j, 97)
			if w.teamExists(t) {
				t.Error("the team was not removed after the notice")
			}
		})
	}
}

// mailsTo is how many emails went to addr.
func (w *planWorld) mailsTo(addr string) (n int) {
	for _, m := range w.sender.Sent() {
		if m.To == addr {
			n++
		}
	}
	return n
}

func (w *planWorld) forget(t *testing.T, sub string, at int64) {
	t.Helper()
	if _, err := w.st.ForgetIdentity(t.Context(), "workos", sub, at); err != nil {
		t.Fatal(err)
	}
}

// Whoever was away as the last warning went out and comes back is sent it, they alone, and has the
// notice in full, though the teammate who had it before leaves. Leaving and coming back again after
// that puts nothing off (MAI-453).
func TestPlanEndBackAfterTheWarning(t *testing.T) {
	w := newPlanWorld(t)
	j := w.job(w.sender)
	for _, d := range []float64{0, 23, 30} {
		w.at(t, j, d)
	}
	w.forget(t, "user_owner", w.end+80*day)
	w.at(t, j, 83)
	before := len(w.sender.Sent())
	w.comeBack(t, 84)
	w.at(t, j, 84)
	want := []string{"owner@example.com: MailRules will delete your data on " + date(w.end+91*day)}
	if got := subjects(w.sender)[before:]; !slices.Equal(got, want) {
		t.Fatalf("sent %q, want %q", got, want)
	}
	// The owner had it now: away and back while the teammate is there.
	w.forget(t, "user_owner", w.end+85*day)
	w.comeBack(t, 86)
	w.forget(t, "user_mate", w.end+87*day)
	w.at(t, j, 90.9)
	if n := len(w.sender.Sent()) - before; n != 1 || !w.teamExists(t) {
		t.Fatalf("%d emails, team there %v; want no more emails and the team kept until day 91", n, w.teamExists(t))
	}
	w.at(t, j, 91)
	if w.teamExists(t) {
		t.Error("the deletion was put off again")
	}
}

// hookSender runs hook before each email.
type hookSender struct {
	next mailer.Sender
	hook func()
}

func (s hookSender) Send(ctx context.Context, m mailer.Message) error {
	s.hook()
	return s.next.Send(ctx, m)
}

// Someone who comes back while a warning is being sent to the others, or leaves just before the job
// lists whom to send it to, is sent it, and nothing goes sooner than the notice it gives: neither the
// passwords nor everything else (MAI-453, the two gaps its check found).
func TestPlanEndComesAndGoesAsTheJobRuns(t *testing.T) {
	for _, warned := range []int64{23, 83} {
		for _, mateLeaves := range []bool{false, true} {
			t.Run(fmt.Sprintf("back during the sending on day %d, the teammate leaves %v", warned, mateLeaves), func(t *testing.T) {
				w := newPlanWorld(t)
				armed := false
				j := w.job(hookSender{w.sender, func() {
					if armed {
						armed = false
						w.comeBack(t, warned)
						if mateLeaves {
							w.forget(t, "user_mate", w.end+warned*day)
						}
					}
				}})
				w.untilDay(t, j, warned)
				w.forget(t, "user_owner", w.end+(warned-3)*day)
				before := w.mailsTo("owner@example.com")
				armed = true
				w.at(t, j, float64(warned))
				w.toldInTime(t, j, warned, warned, before)
			})
		}
		t.Run(fmt.Sprintf("gone just before the list on day %d", warned), func(t *testing.T) {
			w := newPlanWorld(t)
			j := w.job(w.sender)
			w.untilDay(t, j, warned)
			before := w.mailsTo("owner@example.com")
			stop, armed := j.Stop, true
			j.Stop = func(id int64) {
				if armed {
					armed = false
					w.forget(t, "user_owner", w.now.Unix()+1)
				}
				stop(id)
			}
			w.at(t, j, float64(warned))
			w.comeBack(t, warned+1)
			w.toldInTime(t, j, warned, warned+1, before)
		})
	}
}

// untilDay runs the job on the days of the schedule before day.
func (w *planWorld) untilDay(t *testing.T, j PlanEnd, day int64) {
	t.Helper()
	for _, d := range []int64{0, 23, 30} {
		if d < day {
			w.at(t, j, float64(d))
		}
	}
}

// toldInTime checks that the owner, back on day back, gets one email more than before, and that what
// the warning of day warned announces goes NoticeDays after it and not sooner.
func (w *planWorld) toldInTime(t *testing.T, j PlanEnd, warned, back int64, before int) {
	t.Helper()
	kept := func() bool {
		if warned == 83 {
			return w.teamExists(t)
		}
		return !w.plan(t).SecretsDeleted
	}
	w.at(t, j, float64(back))
	if n := w.mailsTo("owner@example.com") - before; n != 1 {
		t.Errorf("%d emails to the owner, want the warning", n)
	}
	w.at(t, j, float64(back+NoticeDays)-0.1)
	if !kept() {
		t.Fatal("deleted within the owner's notice")
	}
	w.at(t, j, float64(back+NoticeDays))
	if kept() {
		t.Error("not deleted after the notice")
	}
}

// An address that refuses a warning for the moment is tried again, though a teammate has it: the
// deletion waits for them, and not for ever. One that takes no email is not tried again (MAI-453).
func TestPlanEndOneAddressRefusesTheWarning(t *testing.T) {
	const owner = "owner@example.com"
	start := func(t *testing.T, err error) (w *planWorld, tries *int, bad PlanEnd) {
		t.Helper()
		w, tries = newPlanWorld(t), new(int)
		for _, d := range []float64{0, 23, 30} {
			w.at(t, w.job(w.sender), d)
		}
		bad = w.job(countFor{brokenFor{w.sender, owner, err}, owner, tries})
		w.at(t, bad, 83)
		return w, tries, bad
	}
	t.Run("taken on day 88", func(t *testing.T) {
		w, tries, bad := start(t, nil)
		w.at(t, bad, 83.02) // half an hour later
		if *tries != 1 {
			t.Errorf("tried %d times within the hour, want 1", *tries)
		}
		w.at(t, bad, 83.05)
		if *tries != 2 {
			t.Errorf("tried %d times after the hour, want 2", *tries)
		}
		before := w.mailsTo(owner)
		w.at(t, w.job(w.sender), 88)
		if w.mailsTo(owner) != before+1 || w.mailsTo("mate@example.com") != 3 {
			t.Errorf("sent %q, want the owner's last and nothing twice", subjects(w.sender))
		}
		w.at(t, w.job(w.sender), 94.9)
		if !w.teamExists(t) {
			t.Fatal("removed within the owner's notice")
		}
		w.at(t, w.job(w.sender), 95)
		if w.teamExists(t) {
			t.Error("not removed after it")
		}
	})
	t.Run("never taken", func(t *testing.T) {
		w, _, bad := start(t, nil)
		w.at(t, bad, 90+store.RefusedNoticeDays-0.1)
		if !w.teamExists(t) {
			t.Fatal("removed before the time given to the address")
		}
		w.at(t, bad, 90+store.RefusedNoticeDays)
		if w.teamExists(t) {
			t.Error("a full mailbox holds the deletion for ever")
		}
	})
	t.Run("takes no email", func(t *testing.T) {
		w, tries, bad := start(t, errNoSuchUser)
		w.at(t, bad, 89.9)
		if *tries != 1 || !w.teamExists(t) {
			t.Fatalf("tried %d times, team there %v; want 1 and true", *tries, w.teamExists(t))
		}
		w.at(t, bad, 90)
		if w.teamExists(t) {
			t.Error("not removed on its day")
		}
	})
}

// Nobody loses anything before a day the app named to them, when who the deletion waited for turns out
// to take no email or leaves (MAI-447).
func TestPlanEndNothingGoesBeforeADayNamed(t *testing.T) {
	const owner, mate, third = "owner@example.com", "mate@example.com", "third@example.com"
	signIn := func(t *testing.T, w *planWorld, sub, email string, d int64) {
		t.Helper()
		if _, err := w.st.SignInIdentity(t.Context(), store.Identity{Provider: "workos", Subject: sub, Email: email, Tenant: "org_team"}, w.end+d*day, nil); err != nil {
			t.Fatal(err)
		}
	}
	start := func(t *testing.T, days ...float64) *planWorld {
		t.Helper()
		w := newPlanWorld(t)
		for _, d := range days {
			w.at(t, w.job(w.sender), d)
		}
		return w
	}
	// reads checks that the app names the day want now, and goes that nothing is deleted before the day
	// it is given, and all is on it.
	reads := func(t *testing.T, w *planWorld, secrets bool, want int64) {
		t.Helper()
		got, err := w.st.Deletions(t.Context(), w.team, w.now.Unix())
		named := got.RemovedAt
		if secrets {
			named = got.SecretsAt
		}
		if err != nil || named != w.end+want*day {
			t.Errorf("on day %d the app names day %.2f, %v; want %d", (w.now.Unix()-w.end)/day, float64(named-w.end)/day, err, want)
		}
	}
	goes := func(t *testing.T, w *planWorld, j PlanEnd, secrets bool, on int64) {
		t.Helper()
		kept := func() bool { return w.teamExists(t) && (!secrets || !w.plan(t).SecretsDeleted) }
		for d := (w.now.Unix()-w.end)/day + 1; d <= on; d++ {
			w.at(t, j, float64(d)-0.01)
			if !kept() {
				t.Fatalf("deleted before day %d, want day %d", d, on)
			}
		}
		w.at(t, j, float64(on))
		if kept() {
			t.Errorf("not deleted on day %d", on)
		}
	}
	t.Run("an address that refuses for the moment proves dead", func(t *testing.T) {
		w := start(t, 0)
		full := w.job(refuses{w.sender, []string{owner}})
		for d := 23.0; d <= 28; d++ {
			w.at(t, full, d)
		}
		reads(t, w, true, 35)
		dead := w.job(brokenFor{w.sender, owner, errNoSuchUser})
		w.at(t, dead, 32)
		goes(t, w, dead, true, 39)
	})
	t.Run("someone comes back late with a dead address", func(t *testing.T) {
		w := start(t, 0, 23, 30)
		w.forget(t, "user_owner", w.end+80*day)
		dead := w.job(brokenFor{w.sender, owner, errNoSuchUser})
		w.at(t, dead, 83)
		signIn(t, w, "user_owner", owner, 89)
		w.now = time.Unix(w.end+89*day, 0)
		reads(t, w, false, 96) // before the job has seen them
		w.at(t, dead, 89)
		reads(t, w, false, 96)
		goes(t, w, dead, false, 96)
	})
	t.Run("a newcomer who was waited for leaves", func(t *testing.T) {
		w := start(t, 0, 23, 30)
		j := w.job(refuses{brokenFor{w.sender, owner, errNoSuchUser}, []string{third}})
		w.at(t, j, 83)
		signIn(t, w, "user_third", third, 85)
		w.at(t, j, 85)
		reads(t, w, false, 92)
		w.now = w.now.Add(refusedEvery - time.Minute) // before it is sent to them again
		reads(t, w, false, 92)
		w.forget(t, "user_third", w.now.Unix())
		goes(t, w, j, false, 92)
	})
	// While the only one who had the warning is away, it is sent to the dead address again and again.
	t.Run("coming and going every day puts it off to day 104 at most", func(t *testing.T) {
		w := start(t, 0, 23, 30)
		j := w.job(brokenFor{w.sender, owner, errNoSuchUser})
		w.at(t, j, 83)
		for d := int64(84); d < 104; d++ {
			w.forget(t, "user_mate", w.end+d*day)
			w.at(t, j, float64(d)+0.4)
			signIn(t, w, "user_mate", mate, d)
			w.at(t, j, float64(d)+0.5)
			if !w.teamExists(t) {
				t.Fatalf("removed on day %d, though told a later one", d)
			}
		}
		w.at(t, j, 90+store.RefusedNoticeDays)
		if w.teamExists(t) {
			t.Error("put off without end")
		}
	})
}

// refuses takes no email to addrs for the moment.
type refuses struct {
	mailer.Sender
	addrs []string
}

func (s refuses) Send(ctx context.Context, m mailer.Message) error {
	if slices.Contains(s.addrs, m.To) {
		return errors.New("connection refused for " + m.To)
	}
	return s.Sender.Send(ctx, m)
}

// A warning that members do not get for days is reported as the deletion begins to wait for them, 14
// days before it goes on without them: once for the team, and naming nobody (MAI-453).
func TestPlanEndReportsAWarningThatDoesNotArrive(t *testing.T) {
	const says = "an end-of-plan warning has not reached a member"
	for _, delivered := range []bool{false, true} {
		t.Run(fmt.Sprintf("delivered in time %v", delivered), func(t *testing.T) {
			w := newPlanWorld(t)
			for _, d := range []float64{0, 23, 30} {
				w.at(t, w.job(w.sender), d)
			}
			log := captureLog(t)
			bad := w.job(refuses{w.sender, []string{"owner@example.com", "third@example.com"}})
			w.at(t, bad, 83)
			if _, err := w.st.SignInIdentity(t.Context(), store.Identity{Provider: "workos", Subject: "user_third",
				Email: "third@example.com", Tenant: "org_team"}, w.end+84*day, nil); err != nil {
				t.Fatal(err)
			}
			for d := 84.0; d < 90; d += 0.5 {
				w.at(t, bad, d)
			}
			if strings.Contains(log.String(), says) {
				t.Fatalf("reported before the planned day: %s", log)
			}
			if delivered {
				w.at(t, w.job(w.sender), 89.9)
			}
			for d := 90.0; d <= 104; d += 0.5 {
				w.at(t, bad, d)
				if n := strings.Count(log.String(), says); (n == 1) == delivered || n > 1 {
					t.Fatalf("day %v: reported %d times, delivered %v: %s", d, n, delivered, log)
				}
			}
			for line := range strings.Lines(log.String()) {
				if strings.Contains(line, says) && (!strings.Contains(line, "level=ERROR") || strings.Contains(line, "example.com") ||
					!strings.Contains(line, "waits_until="+time.Unix(w.end+104*day, 0).UTC().Format(time.DateOnly))) {
					t.Errorf("reported as %s", line)
				}
			}
		})
	}
}

// countFor counts the emails tried to one address.
type countFor struct {
	mailer.Sender
	addr string
	n    *int
}

func (s countFor) Send(ctx context.Context, m mailer.Message) error {
	if m.To == s.addr {
		*s.n++
	}
	return s.Sender.Send(ctx, m)
}

// Passwords that went with the last sign-in are not announced again to whoever comes back, whether
// they left in the trial or after it (MAI-389).
func TestPlanEndPasswordsWentWithTheSignIn(t *testing.T) {
	for _, c := range []struct {
		name       string
		left, back int64
	}{{"left and back in the trial", -5, -4}, {"left in the trial, back after it", -5, 25}, {"left and back after it", 10, 12}, {"back after day 30", 10, 35}} {
		t.Run(c.name, func(t *testing.T) {
			w := newPlanWorld(t)
			j := w.job(w.sender)
			for d := int64(-6); d <= 83; d++ {
				if d == c.left {
					w.leave(t, d)
				}
				if d == c.back {
					w.comeBack(t, d)
				}
				before := len(w.sender.Sent())
				w.at(t, j, float64(d))
				if d < c.left || d < 0 {
					continue
				}
				for _, m := range w.sender.Sent()[before:] {
					if strings.Contains(m.Subject, "passwords") || strings.Contains(m.Text, ", the passwords") ||
						!strings.Contains(m.Text, "were deleted already") {
						t.Errorf("day %d: %q announces passwords that are gone:\n%s", d, m.Subject, m.Text)
					}
				}
			}
			want := "owner@example.com: MailRules will delete your data on " + date(w.end+90*day)
			if got := subjects(w.sender); len(got) == 0 || got[len(got)-1] != want {
				t.Errorf("sent %q, want %q last", got, want)
			}
		})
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
	if len(sender.Sent()) != 0 || len(log.String()) != 0 {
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
