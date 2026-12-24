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
	if look() != 1 || !strings.Contains(log.String(), "level=ERROR") || !strings.Contains(log.String(), "still cannot be ended") {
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
