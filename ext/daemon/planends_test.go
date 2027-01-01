package daemon

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/TurtleByte-IN/mailrules/ext"
	"github.com/TurtleByte-IN/mailrules/internal/store"
	"github.com/TurtleByte-IN/mailrules/internal/store/storetest"
)

// The plan of a deleted team is ended by the billing module, asked until it succeeds: across
// restarts, past the 30 days after which the team's data goes, with an error once it has failed
// for over an hour, and once more when the module wants to look again.
func TestPlanEndWorker(t *testing.T) {
	ctx := t.Context()
	var log bytes.Buffer
	before := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	t.Cleanup(func() { slog.SetDefault(before) })

	st, _ := storetest.New(t)
	u, err := st.SignInIdentity(ctx, store.Identity{Provider: "workos", Subject: "owner", Email: "owner@team.test", Tenant: "org_team"}, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.SetPlan(ctx, u.TenantID, store.Plan{Plan: store.PlanPro, Interval: store.IntervalYear, Status: store.StatusActive, Record: "sub_t"}, 2); err != nil {
		t.Fatal(err)
	}
	left := time.Unix(1_000_000, 0)
	if _, err := st.DeleteOwnAccount(ctx, "workos", "owner", left.Unix()); err != nil {
		t.Fatal(err)
	}

	now := left
	var asked []ext.PlanEnd
	answer, fail := ext.PlanEndAnswer{State: "seen"}, errors.New("billing service down")
	// Each look is a new worker: nothing is kept in memory.
	look := func() int {
		t.Helper()
		n := len(asked)
		w := &planEndWorker{store: st, now: func() time.Time { return now }, end: func(_ context.Context, e ext.PlanEnd) (ext.PlanEndAnswer, error) {
			if e.Keep == nil {
				t.Error("asked with no way to keep the state")
			}
			e.Keep = nil // DeepEqual compares no functions
			asked = append(asked, e)
			return answer, fail
		}}
		if err := w.once(ctx); err != nil {
			t.Fatal(err)
		}
		return len(asked) - n
	}
	gone := time.UnixMilli(left.UnixMilli() + 999) // a second given by hand counts as its end
	want := ext.PlanEnd{TenantID: u.TenantID, Made: time.Unix(1, 0), Records: []string{"sub_t"}, Since: gone, Gone: gone}
	if look() != 1 || !reflect.DeepEqual(asked[0], want) {
		t.Fatalf("asked %+v, want %+v", asked, want)
	}
	if look() != 0 {
		t.Fatal("asked again with no pause")
	}
	for now.Before(left.Add(time.Hour)) {
		if strings.Contains(log.String(), "level=ERROR") {
			t.Fatalf("an error after %s:\n%s", now.Sub(left), log.String())
		}
		now = now.Add(time.Minute)
		look()
	}
	now = left.Add(3 * time.Hour)
	if look() != 1 || !strings.Contains(log.String(), "level=ERROR") || !strings.Contains(log.String(), "cannot be ended at the billing service") {
		t.Fatalf("no error after three hours:\n%s", log.String())
	}

	now = left.Add((store.ForgetDays + 1) * 24 * time.Hour)
	if _, err := st.RemoveForgotten(ctx, u.ID, now.Unix()); err != nil {
		t.Fatal(err)
	}
	now = now.Add(24 * time.Hour)
	fail, answer = nil, ext.PlanEndAnswer{State: "ended", Again: now.Add(72 * time.Hour)}
	want.State = "seen"
	if look() != 1 || !reflect.DeepEqual(asked[len(asked)-1], want) {
		t.Fatalf("asked after the data went: %+v, want %+v", asked[len(asked)-1], want)
	}
	now = now.Add(71 * time.Hour)
	if look() != 0 {
		t.Fatal("asked again before the module wanted")
	}
	now, answer = now.Add(time.Hour), ext.PlanEndAnswer{State: "ended"}
	if look() != 1 {
		t.Fatal("not asked again when the module wanted")
	}
	now = now.Add(1000 * time.Hour)
	if look() != 0 {
		t.Fatal("asked again after nothing was left to do")
	}
}

// leftTeams are n teams whose owner's sign-in was deleted at at, each on a plan.
func leftTeams(t *testing.T, st *store.Store, n int, at time.Time) []store.User {
	t.Helper()
	var out []store.User
	for i := range n {
		sub := fmt.Sprint("owner", i)
		u, err := st.SignInIdentity(t.Context(), teamOwner(sub), 1, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := st.SetPlan(t.Context(), u.TenantID, store.Plan{Plan: store.PlanPro, Interval: store.IntervalYear, Status: store.StatusActive, Record: sub}, 2); err != nil {
			t.Fatal(err)
		}
		if _, err := st.ForgetIdentity(t.Context(), "workos", sub, at.Unix()+int64(i)); err != nil {
			t.Fatal(err)
		}
		out = append(out, u)
	}
	return out
}

func teamOwner(sub string) store.Identity {
	return store.Identity{Provider: "workos", Subject: sub, Email: sub + "@team.test", Tenant: "org_" + sub}
}

// Somebody comes back while the module is busy. With another team: theirs is not touched at all.
// With their own: the module may change nothing after that, and what it had changed is undone.
func TestPlanEndOfAPersonWhoComesBack(t *testing.T) {
	ctx := t.Context()
	st, _ := storetest.New(t)
	at := time.Unix(1_000_000, 0)
	teams := leftTeams(t, st, 2, at)
	comeBack := func(sub string) {
		t.Helper()
		if _, err := st.SignInIdentity(ctx, teamOwner(sub), at.Unix()+10, nil); err != nil {
			t.Fatal(err)
		}
	}
	var did []string
	w := &planEndWorker{store: st, now: func() time.Time { return at.Add(time.Minute) }, end: func(ctx context.Context, e ext.PlanEnd) (ext.PlanEndAnswer, error) {
		who := map[int64]string{teams[0].TenantID: "first", teams[1].TenantID: "second"}[e.TenantID]
		if e.CameBack {
			did = append(did, who+": undo "+e.State)
			if e.AtPeriodEnd {
				t.Error("asked to end and to undo")
			}
			return ext.PlanEndAnswer{}, nil
		}
		if who == "first" && len(did) == 0 {
			if err := e.Keep(ctx, "sub_1"); err != nil {
				t.Fatal(err)
			}
			did = append(did, who+": stop sub_1")
			comeBack("owner1") // the second, still on the worker's list
			comeBack("owner0")
			if err := e.Keep(ctx, "sub_1 sub_2"); err == nil {
				t.Error("told to go on after the person came back")
			} else {
				return ext.PlanEndAnswer{State: "sub_1"}, err
			}
		}
		did = append(did, who+": stop")
		return ext.PlanEndAnswer{}, nil
	}}
	for range 3 {
		if err := w.once(ctx); err != nil {
			t.Fatal(err)
		}
	}
	// The second may have been stopped by a call before; the module knows from its state it was not.
	if want := []string{"first: stop sub_1", "second: undo ", "first: undo sub_1"}; !slices.Equal(did, want) {
		t.Fatalf("the module did %q, want %q", did, want)
	}
}

// Two daemons look at the same moment (MAI-476). One asks the module, and its note that the
// cancellation is ours stays, also when somebody comes back before it is done: the other waits for
// it. A daemon that died holds the plan up only until its claim lapses.
func TestTwoPlanEndWorkersAtOnce(t *testing.T) {
	ctx := t.Context()
	st, _ := storetest.New(t)
	at := time.Unix(1_000_000, 0)
	team := leftTeams(t, st, 1, at)[0]
	now := at.Add(time.Minute)
	var mu sync.Mutex
	var did []string
	done := func(what string) {
		mu.Lock()
		defer mu.Unlock()
		did = append(did, what)
	}
	worker := func(end func(context.Context, ext.PlanEnd) (ext.PlanEndAnswer, error)) *planEndWorker {
		return &planEndWorker{store: st, now: func() time.Time { return now }, end: end}
	}
	asked, others, recorded := make(chan struct{}), make(chan struct{}), make(chan struct{})
	first := worker(func(ctx context.Context, e ext.PlanEnd) (ext.PlanEndAnswer, error) {
		close(asked)
		<-others
		_ = e.Keep(ctx, "ours") // it fails once somebody came back
		done("first: cancel")
		return ext.PlanEndAnswer{State: "ours"}, nil
	})
	// The module finds the subscription cancelled and cannot tell by whom: it notes nothing.
	second := worker(func(_ context.Context, e ext.PlanEnd) (ext.PlanEndAnswer, error) {
		if e.CameBack {
			done("second: undo " + e.State)
			return ext.PlanEndAnswer{}, nil
		}
		done("second: cancelled already")
		go func() { others <- struct{}{} }()
		<-recorded
		return ext.PlanEndAnswer{State: e.State}, nil
	})
	failed := make(chan error, 1)
	go func() {
		defer close(recorded)
		failed <- first.once(ctx)
	}()
	<-asked
	look := func() {
		t.Helper()
		if err := second.once(ctx); err != nil {
			t.Fatal(err)
		}
	}
	look()
	if _, err := st.SignInIdentity(ctx, teamOwner("owner0"), at.Unix()+10, nil); err != nil {
		t.Fatal(err)
	}
	look()
	select {
	case others <- struct{}{}:
	case <-recorded:
	}
	<-recorded
	if err := <-failed; err != nil {
		t.Fatal(err)
	}
	look()
	if want := []string{"first: cancel", "second: undo ours"}; !slices.Equal(did, want) {
		t.Fatalf("the module did %q, want %q", did, want)
	}

	// The next time the first dies in the middle: it records nothing, and what it says long after
	// that changes nothing.
	if _, err := st.ForgetIdentity(ctx, "workos", "owner0", now.Unix()); err != nil {
		t.Fatal(err)
	}
	dead, err := st.ClaimPlanEnd(ctx, team.TenantID, now.Unix(), now.Add(planEndClaim).Unix())
	if err != nil {
		t.Fatal(err)
	}
	did, now = nil, now.Add(planEndClaim-time.Second)
	look()
	if len(did) != 0 {
		t.Fatalf("the module did %q while the plan was another's", did)
	}
	now = now.Add(time.Second)
	second.end = func(context.Context, ext.PlanEnd) (ext.PlanEndAnswer, error) {
		if err := st.PlanEnded(ctx, dead, "old", 0); err != nil {
			t.Error(err)
		}
		if err := st.KeepPlanEndState(ctx, dead, "old"); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("keeping a state under a claim that lapsed = %v", err)
		}
		return ext.PlanEndAnswer{State: "new", Again: now.Add(time.Hour)}, nil
	}
	look()
	if es, err := st.WaitingPlanEnds(ctx, now.Add(time.Hour).Unix(), 10); err != nil || len(es) != 1 || es[0].State != "new" {
		t.Fatalf("after a daemon died: %+v, %v; want the other's answer", es, err)
	}
}

// When the billing service takes no more requests, no team's plan is asked about until its time is
// over: not the rest of the list, nor at the next looks.
func TestPlanEndWaitsForABusyService(t *testing.T) {
	ctx := t.Context()
	st, _ := storetest.New(t)
	at := time.Unix(1_000_000, 0)
	leftTeams(t, st, 3, at)
	now, asked, busy := at.Add(time.Minute), 0, true
	w := &planEndWorker{store: st, now: func() time.Time { return now }, end: func(context.Context, ext.PlanEnd) (ext.PlanEndAnswer, error) {
		asked++
		if busy {
			return ext.PlanEndAnswer{}, fmt.Errorf("end: %w", &ext.BusyError{After: 90 * time.Second, Err: errors.New("too many requests")})
		}
		return ext.PlanEndAnswer{}, nil
	}}
	look := func(after time.Duration, want int) {
		t.Helper()
		now, asked = now.Add(after), 0
		if err := w.once(ctx); err != nil {
			t.Fatal(err)
		}
		if asked != want {
			t.Fatalf("%d teams' plans asked about, want %d", asked, want)
		}
	}
	look(0, 1)
	look(89*time.Second, 0)
	busy = false
	look(time.Second, 3)
	look(time.Hour, 0)
}

// A build that sells no plans asks nobody and says nothing.
func TestPlanEndWorkerSellingNothing(t *testing.T) {
	ctx := t.Context()
	st, _ := storetest.New(t)
	u, err := st.SignInIdentity(ctx, store.Identity{Provider: "workos", Subject: "owner", Email: "owner@team.test", Tenant: "org_team"}, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.SetPlan(ctx, u.TenantID, store.Plan{Plan: store.PlanPro, Interval: store.IntervalYear, Status: store.StatusActive, Record: "sub_t"}, 2); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DeleteOwnAccount(ctx, "workos", "owner", 3); err != nil {
		t.Fatal(err)
	}
	if err := (&planEndWorker{store: st, end: planEnder([]ext.Module{{Name: "sso"}})}).once(ctx); err != nil {
		t.Fatal(err)
	}
	if es, err := st.WaitingPlanEnds(ctx, time.Now().Unix(), 10); err != nil || len(es) != 0 {
		t.Fatalf("still waiting: %+v, %v", es, err)
	}
}

// loggedErrors collects the texts of the errors logged from now on, each cut to the characters an
// error tracker tells them apart by.
type loggedErrors struct {
	slog.Handler
	texts *[]string
}

func (l loggedErrors) Handle(_ context.Context, r slog.Record) error {
	if r.Level >= slog.LevelError {
		*l.texts = append(*l.texts, r.Message[:min(100, len(r.Message))])
	}
	return nil
}

func (l loggedErrors) Enabled(context.Context, slog.Level) bool { return true }

func (l loggedErrors) WithAttrs([]slog.Attr) slog.Handler { return l }

func (l loggedErrors) WithGroup(string) slog.Handler { return l }

func logErrors(t *testing.T) *[]string {
	t.Helper()
	before, texts := slog.Default(), &[]string{}
	slog.SetDefault(slog.New(loggedErrors{slog.DiscardHandler, texts}))
	t.Cleanup(func() { slog.SetDefault(before) })
	return texts
}

// hangWorld is teams whose owner's sign-in was deleted, and a billing module that fails for those
// in failing.
type hangWorld struct {
	t       *testing.T
	st      *store.Store
	teams   []store.User
	start   time.Time
	failing map[int64]bool
	logged  *[]string
}

func newHangWorld(t *testing.T, teams int) *hangWorld {
	t.Helper()
	st, _ := storetest.New(t)
	w := &hangWorld{t: t, st: st, start: time.Unix(1_000_000, 0), failing: map[int64]bool{}, logged: logErrors(t)}
	w.teams = leftTeams(t, st, teams, w.start.Add(-time.Minute))
	return w
}

// look has a new worker look once, as after a restart, and wants these errors, by how each starts.
func (w *hangWorld) look(after time.Duration, want ...string) {
	w.t.Helper()
	*w.logged = nil
	now := w.start.Add(after)
	worker := &planEndWorker{store: w.st, now: func() time.Time { return now }, end: func(_ context.Context, e ext.PlanEnd) (ext.PlanEndAnswer, error) {
		if w.failing[e.TenantID] {
			return ext.PlanEndAnswer{}, errors.New("billing service down")
		}
		return ext.PlanEndAnswer{}, nil
	}}
	if err := worker.once(w.t.Context()); err != nil {
		w.t.Fatal(err)
	}
	if !slices.EqualFunc(*w.logged, want, strings.HasPrefix) {
		w.t.Fatalf("after %s the errors are %q, want %q", after, *w.logged, want)
	}
}

// again queues the end of the team's plan once more, for a payment reported later.
func (w *hangWorld) again(team int, after time.Duration) {
	w.t.Helper()
	if _, left, err := w.st.EndReportedPlan(w.t.Context(), w.teams[team].TenantID, fmt.Sprint("late ", after), w.start.Add(after).Unix()); err != nil || !left {
		w.t.Fatalf("queued again: %v, %v", left, err)
	}
}

// What cannot be ended is one error for all teams, whose first 100 characters are new each time
// (MAI-439): after an hour, as soon as one more hangs, and else once a day, whatever is tried and
// restarted between.
func TestHangingPlanEndsAreReported(t *testing.T) {
	w := newHangWorld(t, 2)
	first, second := w.teams[0].TenantID, w.teams[1].TenantID
	w.failing[first] = true
	for m := range 60 {
		w.look(time.Duration(m) * time.Minute)
	}
	w.look(time.Hour, fmt.Sprintf("1 plan end hangs (team %d; for 1 hour)", first))
	for m := 70; m < 180; m += 10 { // the hourly tries say nothing
		w.look(time.Duration(m) * time.Minute)
	}

	w.failing[second] = true
	w.again(1, 3*time.Hour)
	w.look(3 * time.Hour)
	w.look(4*time.Hour, fmt.Sprintf("2 plan ends hang (teams %d, %d; the oldest for 4 hours)", second, first))
	for h := 5; h < 28; h++ {
		w.look(time.Duration(h) * time.Hour)
	}
	w.look(28*time.Hour, fmt.Sprintf("2 plan ends hang (teams %d, %d; the oldest for 1 day)", second, first))

	// A payment reported for one that hangs already changes nothing for a person.
	w.again(0, 30*time.Hour)
	w.look(30 * time.Hour)
	w.look(32 * time.Hour)

	delete(w.failing, first)
	delete(w.failing, second)
	for h := 33; h < 100; h += 3 {
		w.look(time.Duration(h) * time.Hour)
	}
}

// What a look settles is not in its error, and brings none for the others before their time.
func TestPlanEndSettledInTheSameLookIsNotReported(t *testing.T) {
	w := newHangWorld(t, 2)
	first, second := w.teams[0].TenantID, w.teams[1].TenantID
	w.failing[first], w.failing[second] = true, true
	w.look(0)
	delete(w.failing, second)
	// Both have failed for an hour as this look begins.
	w.look(time.Hour, fmt.Sprintf("1 plan end hangs (team %d; for 1 hour)", first))

	w.failing[second] = true
	w.again(1, 2*time.Hour)
	w.look(2 * time.Hour)
	delete(w.failing, second)
	w.look(3 * time.Hour) // the second would hang from now on

	delete(w.failing, first)
	w.look(25 * time.Hour) // the first is due to be reported again
	w.look(60 * time.Hour)
}

// The plan of a team somebody came back to is an error of its own, since something else is to be
// done; it hangs from its own first failure, not from the end's.
func TestHangingPlanRenewalIsReported(t *testing.T) {
	w := newHangWorld(t, 2)
	first, second := w.teams[0].TenantID, w.teams[1].TenantID
	w.failing[first], w.failing[second] = true, true
	w.look(0)
	w.look(time.Hour, "2 plan ends hang ")
	back := func(after time.Duration) {
		t.Helper()
		if _, err := w.st.SignInIdentity(t.Context(), teamOwner("owner0"), w.start.Add(after).Unix(), nil); err != nil {
			t.Fatal(err)
		}
	}
	back(2 * time.Hour)
	w.look(2 * time.Hour)
	w.look(2*time.Hour + 59*time.Minute)
	w.look(3*time.Hour, fmt.Sprintf("1 plan renewal hangs (team %d; for 1 hour)", first))
	for h := 4; h < 25; h++ {
		w.look(time.Duration(h) * time.Hour)
	}
	w.look(25*time.Hour, fmt.Sprintf("1 plan end hangs (team %d; for 1 day)", second))
	w.look(27*time.Hour, fmt.Sprintf("1 plan renewal hangs (team %d; for 1 day)", first))

	// They leave again: the end is wanted once more, and hangs from its own first failure.
	if _, err := w.st.ForgetIdentity(t.Context(), "workos", "owner0", w.start.Add(28*time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	w.look(28 * time.Hour)
	w.look(29*time.Hour, fmt.Sprintf("2 plan ends hang (teams %d, %d; ", first, second))

	back(30 * time.Hour)
	delete(w.failing, first)
	delete(w.failing, second)
	for h := 30; h < 100; h += 3 {
		w.look(time.Duration(h) * time.Hour)
	}
}

// A daemon that stops while the module is asked has not failed: nothing hangs after a long pause.
func TestPlanEndStoppedIsNoFailure(t *testing.T) {
	w := newHangWorld(t, 1)
	ctx, stop := context.WithCancel(t.Context())
	worker := &planEndWorker{store: w.st, now: func() time.Time { return w.start }, end: func(ctx context.Context, _ ext.PlanEnd) (ext.PlanEndAnswer, error) {
		stop()
		return ext.PlanEndAnswer{}, ctx.Err()
	}}
	if err := worker.once(ctx); err != nil {
		t.Fatal(err)
	}
	w.failing[w.teams[0].TenantID] = true
	w.look(5 * time.Hour)
	w.look(6*time.Hour, "1 plan end hangs ")
}
