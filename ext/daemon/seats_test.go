package daemon

import (
	"context"
	"errors"
	"fmt"
	"math"
	"reflect"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/TurtleByte-IN/mailrules/ext"
	"github.com/TurtleByte-IN/mailrules/internal/api"
	"github.com/TurtleByte-IN/mailrules/internal/events"
	"github.com/TurtleByte-IN/mailrules/internal/store"
	"github.com/TurtleByte-IN/mailrules/internal/store/storetest"
)

// The seat worker gives back the seats a team freed (MAI-247): it asks the billing module
// for the seats then used, never below the plan's least, keeps a check the module refused
// for later, and drops one in a build that sells no plans.
func TestSeatWorker(t *testing.T) {
	ctx := t.Context()
	st, _ := storetest.New(t)
	sign := func(sub string, at int64) store.User {
		t.Helper()
		u, err := st.SignInIdentity(ctx, store.Identity{Provider: "workos", Subject: sub, Email: sub + "@team.test", Tenant: "org_team"}, at, nil)
		if err != nil {
			t.Fatal(err)
		}
		return u
	}
	tenant := sign("owner", 1).TenantID
	for _, sub := range []string{"m1", "m2", "m3"} {
		sign(sub, 2)
	}
	if _, _, err := st.SetPlan(ctx, tenant, store.Plan{Plan: store.PlanTeam, Interval: store.IntervalMonth, Status: store.StatusActive,
		Record: "sub_t", Seats: 4}, 3); err != nil {
		t.Fatal(err)
	}
	var asked []int
	refuse := 1
	billing := &ext.Billing{
		Plans:        map[string]ext.PlanTerms{store.PlanTeam: {Name: "Team", PerSeat: true, MinSeats: 2}},
		Subscription: func(record string) string { return record },
		ChangePlan: func(_ context.Context, c ext.PlanChange) (int, error) {
			if c.TenantID != tenant || c.Record != "sub_t" || c.Plan != store.PlanTeam || c.Interval != store.IntervalMonth {
				t.Errorf("change = %+v", c)
			}
			asked = append(asked, c.Seats)
			if refuse > 0 {
				refuse--
				return 0, errors.New("billing service down")
			}
			return c.Seats, nil
		},
	}
	now := time.Unix(1000, 0)
	w := &seatWorker{store: st, lower: api.LowerSeats(st, []ext.Module{{Name: "plans", Billing: billing}}, &api.SeatTurns{}), now: func() time.Time { return now }}
	waiting := func(at time.Time) []store.SeatCheck {
		t.Helper()
		cs, err := st.WaitingSeatChecks(ctx, at.Unix(), 10)
		if err != nil {
			t.Fatal(err)
		}
		return cs
	}

	if _, err := st.RemoveMember(ctx, "workos", "m1", now.Unix()); err != nil {
		t.Fatal(err)
	}
	if err := w.once(ctx); err != nil {
		t.Fatal(err)
	}
	if cs := waiting(now); !slices.Equal(asked, []int{3}) || len(cs) != 0 {
		t.Fatalf("asked %v; waiting now %+v; want 3 asked, refused, and the check kept for later", asked, cs)
	}
	now = now.Add(time.Minute)
	if cs := waiting(now); len(cs) != 1 || cs[0].Attempts != 1 {
		t.Fatalf("waiting after the refusal = %+v", cs)
	}
	if err := w.once(ctx); err != nil {
		t.Fatal(err)
	}
	if cs := waiting(now.Add(time.Hour)); !slices.Equal(asked, []int{3, 3}) || len(cs) != 0 {
		t.Fatalf("asked %v; waiting %+v; want 3 asked again and the check gone", asked, cs)
	}

	// Down to one person: never below the plan's least.
	for _, sub := range []string{"m2", "m3"} {
		if _, err := st.RemoveMember(ctx, "workos", sub, now.Unix()); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.once(ctx); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(asked, []int{3, 3, 2}) {
		t.Errorf("asked %v; want 2 last, the plan's least", asked)
	}

	// A build that sells no plans drops what is queued.
	if err := st.QueueSeatCheck(ctx, tenant, now.Unix()); err != nil {
		t.Fatal(err)
	}
	if err := (&seatWorker{store: st, now: w.now}).once(ctx); err != nil {
		t.Fatal(err)
	}
	if cs := waiting(now.Add(time.Hour)); len(cs) != 0 || len(asked) != 3 {
		t.Errorf("waiting %+v, asked %v; want the check dropped unasked", cs, asked)
	}
}

// A freed seat the billing module refuses for as long as the subscription stands as it does,
// cancelled or with a payment due (MAI-375), is asked about once, then not again until the
// module reports the subscription active or the paid period is over; about once a day while a
// payment is due or refused, and after half an hour while it is about to renew (MAI-395).
func TestSeatWorkerWaitsOutARefusal(t *testing.T) {
	const paidUntil = 5_000_000
	for _, c := range []struct {
		name    string
		refusal error
		status  string // the plan's, as reported
		again   int64  // seconds until it is asked again; 0: not before the paid period is over
	}{
		{"cancelled", ext.ErrCancellationScheduled, store.StatusCancelsAtPeriodEnd, 0},
		{"cancelled, not reported yet", ext.ErrCancellationScheduled, store.StatusActive, 0},
		// Paid on any day, and the report may be lost.
		{"payment due", ext.ErrPaymentDue, store.StatusPastDue, 24 * 3600},
		{"payment declined", ext.ErrPaymentDeclined, store.StatusActive, 24 * 3600},
		{"charged too often", ext.ErrChargeLimit, store.StatusActive, 24 * 3600},
		{"more seats than are sold", ext.ErrSeatsNotSold, store.StatusActive, 24 * 3600},
		{"about to pause", ext.ErrPauseScheduled, store.StatusActive, 0},
		{"about to renew", ext.ErrRenewing, store.StatusActive, 30 * 60},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx := t.Context()
			st, _ := storetest.New(t)
			u, err := st.SignInIdentity(ctx, store.Identity{Provider: "workos", Subject: "owner", Email: "owner@team.test", Tenant: "org_team"}, 1, nil)
			if err != nil {
				t.Fatal(err)
			}
			report := func(p store.Plan) {
				t.Helper()
				if _, _, err := st.SetPlan(ctx, u.TenantID, p, 3); err != nil {
					t.Fatal(err)
				}
			}
			plan := store.Plan{Plan: store.PlanTeam, Interval: store.IntervalMonth, Status: c.status, PeriodEnd: paidUntil, Record: "sub_t", Seats: 4}
			report(plan)
			asked, refusal := 0, c.refusal
			billing := &ext.Billing{
				Plans:        map[string]ext.PlanTerms{store.PlanTeam: {Name: "Team", PerSeat: true, MinSeats: 2}},
				Subscription: func(record string) string { return record },
				ChangePlan: func(context.Context, ext.PlanChange) (int, error) {
					asked++
					return 3, refusal
				},
			}
			now := time.Unix(1000, 0)
			w := &seatWorker{store: st, lower: api.LowerSeats(st, []ext.Module{{Name: "plans", Billing: billing}}, &api.SeatTurns{}), now: func() time.Time { return now }}
			run := func(at int64, want int, why string) {
				t.Helper()
				now = time.Unix(at, 0)
				if err := w.once(ctx); err != nil {
					t.Fatal(err)
				}
				if asked != want {
					t.Fatalf("%s: asked %d times, want %d", why, asked, want)
				}
			}
			if err := st.QueueSeatCheck(ctx, u.TenantID, 1000); err != nil {
				t.Fatal(err)
			}
			run(1000, 1, "a seat was freed")
			before := 1
			if c.again != 0 {
				run(1000+c.again-1, 1, "before it is time")
				run(1000+c.again, 2, "when it is time")
				run(1000+c.again+60, 2, "a minute after that")
				before = 3
			}
			run(paidUntil-1, before, "nothing changed until the paid period's last second")

			// The cancellation is undone, or the payment made: the seat goes back at once.
			refusal, plan.Status = nil, store.StatusActive
			report(plan)
			run(paidUntil-1, before+1, "the subscription is active again")
			run(paidUntil+1, before+1, "the seat was given back")

			// The plan ends instead: the check goes with it, and never lowers seats bought later.
			refusal = c.refusal
			if err := st.QueueSeatCheck(ctx, u.TenantID, paidUntil-1); err != nil {
				t.Fatal(err)
			}
			run(paidUntil-1, before+2, "another seat was freed")
			report(store.Plan{Plan: store.PlanEnded, Record: "sub_t"})
			report(plan)
			run(paidUntil+1, before+2, "Team was bought again")
		})
	}
}

// A cancelled team's freed seat waits; the cancellation is undone at the billing service and no
// report of it arrives. The paid period's end ends the plan only by its date in our record, so
// the check is not dropped: the seat goes back then, or, while the billing service still
// refuses, once the renewal is reported.
func TestSeatWorkerOutlivesAMissedReport(t *testing.T) {
	const paidUntil = 5_000_000
	for _, c := range []struct {
		name     string
		atTheEnd error // the billing module's answer once the paid period is over
		renewed  int   // how often it was asked once the renewal is reported
	}{
		{"undone when the period ends", nil, 2},
		{"still refused when the period ends", ext.ErrCancellationScheduled, 3},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx := t.Context()
			st, _ := storetest.New(t)
			u, err := st.SignInIdentity(ctx, store.Identity{Provider: "workos", Subject: "owner", Email: "owner@team.test", Tenant: "org_team"}, 1, nil)
			if err != nil {
				t.Fatal(err)
			}
			plan := store.Plan{Plan: store.PlanTeam, Interval: store.IntervalMonth, Status: store.StatusCancelsAtPeriodEnd, PeriodEnd: paidUntil, Record: "sub_t", Seats: 4}
			if _, _, err := st.SetPlan(ctx, u.TenantID, plan, 3); err != nil {
				t.Fatal(err)
			}
			var asked []ext.PlanChange
			answer := ext.ErrCancellationScheduled
			billing := &ext.Billing{
				Plans:        map[string]ext.PlanTerms{store.PlanTeam: {Name: "Team", PerSeat: true, MinSeats: 2}},
				Subscription: func(record string) string { return record },
				ChangePlan: func(_ context.Context, ch ext.PlanChange) (int, error) {
					asked = append(asked, ch)
					return ch.Seats, answer
				},
			}
			now, hub := time.Unix(1000, 0), events.NewHub()
			w := &seatWorker{store: st, lower: api.LowerSeats(st, []ext.Module{{Name: "plans", Billing: billing}}, &api.SeatTurns{}), hub: hub, now: func() time.Time { return now }}
			run := func(at int64, want int) {
				t.Helper()
				now = time.Unix(at, 0)
				if err := w.once(ctx); err != nil {
					t.Fatal(err)
				}
				if len(asked) != want {
					t.Fatalf("at %d: asked %d times, want %d", at, len(asked), want)
				}
				// Open screens hear of a check that was handled, and of no refusal (MAI-430).
				handled := 0
				if _, err := st.SeatCheck(ctx, u.TenantID); errors.Is(err, store.ErrNotFound) {
					handled = 1
				}
				told, _, stop := hub.Subscribe(math.MaxInt64) // everything so far
				stop()
				if len(told) != handled || handled == 1 && (told[0].Name != events.PlanChanged || told[0].TenantID != u.TenantID) {
					t.Errorf("at %d: told %+v, want %d plan.changed", at, told, handled)
				}
			}
			if err := st.QueueSeatCheck(ctx, u.TenantID, 1000); err != nil {
				t.Fatal(err)
			}
			run(1000, 1)
			answer = c.atTheEnd
			run(paidUntil, 2)
			run(paidUntil+60, 2)
			want := ext.PlanChange{TenantID: u.TenantID, Record: "sub_t", Plan: store.PlanTeam, Interval: store.IntervalMonth, Seats: 2, SeatsOnly: ext.SeatsFreed}
			if !reflect.DeepEqual(asked[1], want) {
				t.Errorf("asked for %+v, want %+v", asked[1], want)
			}

			// The renewal is the first report that arrives.
			answer, plan.Status, plan.PeriodEnd = nil, store.StatusActive, 2*paidUntil
			if _, _, err := st.SetPlan(ctx, u.TenantID, plan, paidUntil+100); err != nil {
				t.Fatal(err)
			}
			run(paidUntil+100, c.renewed)
			run(2*paidUntil+1, c.renewed)
		})
	}
}

// A freed seat waits out the cancellation of the tenant's first subscription, and the second
// takes over as that ends (ext.Billing.Next): the seat is given back on the second, at its
// interval, whether the seat worker or the end-of-plan job looks first. A second one that is not
// sold by the seat is asked for nothing.
func TestSeatWorkerAfterATakeover(t *testing.T) {
	const paidUntil = 5_000_000
	team := store.Plan{Plan: store.PlanTeam, Interval: store.IntervalYear, Status: store.StatusActive, Record: "sub_b", Seats: 5}
	pro := store.Plan{Plan: store.PlanPro, Interval: store.IntervalYear, Status: store.StatusActive, Record: "sub_b"}
	for _, c := range []struct {
		name     string
		second   store.Plan
		jobFirst bool
		asked    int
	}{
		{"team, the seat worker first", team, false, 1},
		{"team, the end-of-plan job first", team, true, 1},
		{"pro, the seat worker first", pro, false, 0},
		{"pro, the end-of-plan job first", pro, true, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx := t.Context()
			st, _ := storetest.New(t)
			st = st.WithNextPlan(func(record string, _ int64) (store.Plan, bool) { return c.second, record == "sub_a" })
			u, err := st.SignInIdentity(ctx, store.Identity{Provider: "workos", Subject: "owner", Email: "owner@team.test", Tenant: "org_team"}, 1, nil)
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := st.SetPlan(ctx, u.TenantID, store.Plan{Plan: store.PlanTeam, Interval: store.IntervalMonth, Status: store.StatusCancelsAtPeriodEnd,
				PeriodEnd: paidUntil, Record: "sub_a", Seats: 4}, 3); err != nil {
				t.Fatal(err)
			}
			var asked []ext.PlanChange
			billing := &ext.Billing{
				Plans:        map[string]ext.PlanTerms{store.PlanTeam: {Name: "Team", PerSeat: true, MinSeats: 2}, store.PlanPro: {Name: "Pro"}},
				Subscription: func(record string) string { return record },
				ChangePlan: func(_ context.Context, ch ext.PlanChange) (int, error) {
					asked = append(asked, ch)
					if ch.Record == "sub_a" {
						return 0, ext.ErrCancellationScheduled
					}
					return ch.Seats, nil
				},
			}
			now := time.Unix(1000, 0)
			w := &seatWorker{store: st, lower: api.LowerSeats(st, []ext.Module{{Name: "plans", Billing: billing}}, &api.SeatTurns{}), now: func() time.Time { return now }}
			run := func() {
				t.Helper()
				if err := w.once(ctx); err != nil {
					t.Fatal(err)
				}
			}
			if err := st.QueueSeatCheck(ctx, u.TenantID, 1000); err != nil {
				t.Fatal(err)
			}
			run()
			if len(asked) != 1 || asked[0].Record != "sub_a" {
				t.Fatalf("before the end asked %+v, want the first subscription", asked)
			}
			asked, now = nil, time.Unix(paidUntil, 0)
			follow := func() {
				t.Helper()
				if ok, err := st.FollowPlan(ctx, u.TenantID, paidUntil); err != nil || !ok {
					t.Fatalf("FollowPlan = %t, %v", ok, err)
				}
			}
			if c.jobFirst {
				follow()
			}
			run()
			if !c.jobFirst {
				follow()
			}
			run()
			want := ext.PlanChange{TenantID: u.TenantID, Record: "sub_b", Plan: store.PlanTeam, Interval: store.IntervalYear, Seats: 2, SeatsOnly: ext.SeatsFreed}
			if len(asked) != c.asked || c.asked > 0 && !reflect.DeepEqual(asked[0], want) {
				t.Errorf("after the takeover asked %+v, want %d of %+v", asked, c.asked, want)
			}
			if cs, err := st.WaitingSeatChecks(ctx, 2*paidUntil, 10); err != nil || len(cs) != 0 {
				t.Errorf("still waiting: %+v, %v", cs, err)
			}
		})
	}
}

// A seat freed before or during a pause is given back once the subscription runs again, and the
// billing module is not asked while it is paused. Seats an Owner bought ahead stay when nothing was
// freed, and so do those of a subscription bought instead of resuming (MAI-395).
func TestSeatWorkerAcrossAPause(t *testing.T) {
	const day = 24 * 3600
	for _, c := range []struct {
		name          string
		before        bool // a seat is freed before the pause
		during        bool // a seat is freed during the pause
		pauseUnheard  bool // the report of the pause never arrives
		boughtInstead bool
		seats         int // paid for in the end, of 5
	}{
		{"freed before", true, false, false, false, 3},
		{"freed during", false, true, false, false, 3},
		{"freed before and during", true, true, false, false, 2},
		{"nothing freed", false, false, false, false, 5},
		{"freed before, the pause not reported", true, false, true, false, 3},
		{"another subscription bought", true, true, false, true, 5},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx := t.Context()
			st, _ := storetest.New(t)
			var tenant int64
			for _, sub := range []string{"owner", "m1", "m2", "m3"} {
				u, err := st.SignInIdentity(ctx, store.Identity{Provider: "workos", Subject: sub, Email: sub + "@team.test", Tenant: "org_team"}, 1, nil)
				if err != nil {
					t.Fatal(err)
				}
				tenant = u.TenantID
			}
			now := time.Unix(1000, 0)
			report := func(p store.Plan) {
				t.Helper()
				if _, _, err := st.SetPlan(ctx, tenant, p, now.Unix()); err != nil {
					t.Fatal(err)
				}
			}
			free := func(sub string) {
				t.Helper()
				if _, err := st.RemoveMember(ctx, "workos", sub, now.Unix()); err != nil {
					t.Fatal(err)
				}
			}
			seats, asked := 5, 0
			answer := ext.ErrPauseScheduled
			billing := &ext.Billing{
				Plans:        map[string]ext.PlanTerms{store.PlanTeam: {Name: "Team", PerSeat: true, MinSeats: 2}},
				Subscription: func(record string) string { return record },
				ChangePlan: func(_ context.Context, ch ext.PlanChange) (int, error) {
					asked++
					if answer == nil {
						seats = min(seats, ch.Seats)
					}
					return seats, answer
				},
			}
			w := &seatWorker{store: st, lower: api.LowerSeats(st, []ext.Module{{Name: "plans", Billing: billing}}, &api.SeatTurns{}), now: func() time.Time { return now }}
			run := func() {
				t.Helper()
				if err := w.once(ctx); err != nil {
					t.Fatal(err)
				}
			}
			team := store.Plan{Plan: store.PlanTeam, Interval: store.IntervalMonth, Status: store.StatusActive, PeriodEnd: 10 * day, Record: "sub_t", Seats: 5}
			report(team)
			if c.before {
				free("m1")
				run()
			}

			now, answer = time.Unix(10*day, 0), ext.ErrPaused
			if !c.pauseUnheard {
				report(store.Plan{Plan: store.PlanEnded, Status: store.StatusPaused, Record: "sub_t"})
			}
			if p, err := st.TenantPlan(ctx, tenant, now.Unix()); err != nil || p.Ended() == c.pauseUnheard {
				t.Fatalf("plan while paused = %+v, %v", p, err)
			}
			was := asked
			if c.during {
				free("m2")
			}
			for range 5 {
				run()
				now = now.Add(day * time.Second)
			}
			if want := map[bool]int{true: 5}[c.pauseUnheard]; asked-was != want {
				t.Errorf("asked %d times in 5 days of the pause, want %d", asked-was, want)
			}

			answer = nil
			if c.boughtInstead {
				report(store.Plan{Plan: store.PlanEnded, Record: "sub_t"})
				team.Record = "sub_new"
			}
			team.PeriodEnd = now.Unix() + 30*day
			report(team)
			run()
			if seats != c.seats {
				t.Errorf("%d seats paid for in the end, want %d", seats, c.seats)
			}
			if cs, err := st.WaitingSeatChecks(ctx, 1<<40, 10); err != nil || len(cs) != 0 {
				t.Errorf("still waiting: %+v, %v", cs, err)
			}
		})
	}
}

// A check that waits, for its team's turn or for the billing service, holds up no other team's, in
// the same look or a later one.
func TestSeatWorkerStuckOnOneTeam(t *testing.T) {
	ctx, stop := context.WithCancel(t.Context())
	st, _ := storetest.New(t)
	var tenants []int64
	for _, org := range []string{"org_stuck", "org_beside", "org_later"} {
		u, err := st.SignInIdentity(ctx, store.Identity{Provider: "workos", Subject: org, Email: org + "@team.test", Tenant: org}, 1, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := st.SetPlan(ctx, u.TenantID, store.Plan{Plan: store.PlanTeam, Interval: store.IntervalMonth, Status: store.StatusActive, Record: org, Seats: 3}, 1); err != nil {
			t.Fatal(err)
		}
		tenants = append(tenants, u.TenantID)
	}
	free := func(tenant int64) {
		t.Helper()
		if err := st.QueueSeatCheck(ctx, tenant, 1); err != nil {
			t.Fatal(err)
		}
	}
	var started atomic.Int32
	handled := make(chan int64, 10)
	w := &seatWorker{store: st, every: 10 * time.Millisecond, lower: func(ctx context.Context, tenant int64, _ time.Time, settle func(store.SeatCheck, error) error) error {
		if tenant == tenants[0] {
			started.Add(1)
			<-ctx.Done()
			return ctx.Err()
		}
		handled <- tenant
		return doneOnce(ctx, st, tenant, settle)
	}}
	free(tenants[0])
	free(tenants[1])
	ended := make(chan struct{})
	go func() { defer close(ended); w.Run(ctx) }()
	for i, tenant := range tenants[1:] {
		if i == 1 {
			free(tenant)
		}
		select {
		case got := <-handled:
			if got != tenant {
				t.Errorf("handled tenant %d, want %d", got, tenant)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("a stuck team held up another's freed seat")
		}
	}
	time.Sleep(100 * time.Millisecond)
	if n := started.Load(); n != 1 {
		t.Errorf("the stuck check was started %d times, want once", n)
	}
	stop()
	<-ended
}

// A check that ends while a look begins is not started again (MAI-454).
func TestSeatWorkerStartsAnEndedCheckOnce(t *testing.T) {
	ctx := t.Context()
	st, _ := storetest.New(t)
	seatTeams(t, st, 1, false)
	waiting, err := st.WaitingSeatChecks(ctx, 1, 1)
	if err != nil || len(waiting) != 1 {
		t.Fatalf("waiting = %v, %v", waiting, err)
	}
	c := waiting[0]
	var started atomic.Int32
	w := &seatWorker{store: st, lower: func(context.Context, int64, time.Time, func(store.SeatCheck, error) error) error {
		started.Add(1)
		return nil
	}}
	// The check runs, and the look waits for the lock that its end takes.
	w.busy = map[int64]bool{c.TenantID: true}
	w.mu.Lock()
	looked := make(chan error, 1)
	go func() { looked <- w.once(ctx) }()
	time.Sleep(200 * time.Millisecond)
	if err := st.SeatCheckDone(ctx, c); err != nil {
		t.Fatal(err)
	}
	delete(w.busy, c.TenantID)
	w.mu.Unlock()
	if err := <-looked; err != nil {
		t.Fatal(err)
	}
	if n := started.Load(); n != 0 {
		t.Errorf("the ended check was started %d times more", n)
	}
}

// doneOnce settles the tenant's check as handled.
func doneOnce(ctx context.Context, st *store.Store, tenant int64, settle func(store.SeatCheck, error) error) error {
	c, err := st.SeatCheck(ctx, tenant)
	if err != nil {
		return err
	}
	return settle(c, nil)
}

// seatTeams are n teams on 3 seats, one of them freed; cover: and a seat may be missing.
func seatTeams(t *testing.T, st *store.Store, n int, cover bool) {
	t.Helper()
	ctx := t.Context()
	for i := range n {
		org := fmt.Sprintf("org_%d", i)
		u, err := st.SignInIdentity(ctx, store.Identity{Provider: "workos", Subject: org, Email: org + "@team.test", Tenant: org}, 1, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := st.SetPlan(ctx, u.TenantID, store.Plan{Plan: store.PlanTeam, Interval: store.IntervalMonth, Status: store.StatusActive, Record: org, Seats: 3}, 1); err != nil {
			t.Fatal(err)
		}
		if err := st.QueueSeatCheck(ctx, u.TenantID, 1); err != nil {
			t.Fatal(err)
		}
		if cover {
			if err := st.CoverSeats(ctx, u.TenantID, 1); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// However many teams wait, the worker makes at most seatsCalls calls of the billing module at a
// look, 65 in a minute of looks. The hosted module makes two requests for each and Paddle takes 240
// a minute: over half are left. Every team's turn comes.
func TestSeatWorkerManyTeams(t *testing.T) {
	for _, c := range []struct {
		name  string
		teams int
		cover bool // a seat may be missing too, which takes a second call
	}{{"300 teams", 300, false}, {"60 teams with two calls each", 60, true}} {
		t.Run(c.name, func(t *testing.T) {
			ctx := t.Context()
			st, _ := storetest.New(t)
			seatTeams(t, st, c.teams, c.cover)
			var calls atomic.Int32
			billing := &ext.Billing{
				Plans:        map[string]ext.PlanTerms{store.PlanTeam: {Name: "Team", PerSeat: true, MinSeats: 2}},
				Subscription: func(record string) string { return record },
				ChangePlan: func(_ context.Context, ch ext.PlanChange) (int, error) {
					calls.Add(1)
					if ch.SeatsOnly == ext.SeatsFreed && c.cover {
						return 0, nil // as if on no plan with seats: whether everyone has one is asked too
					}
					return ch.Seats, nil
				},
			}
			now := time.Unix(1000, 0)
			w := &seatWorker{store: st, lower: api.LowerSeats(st, []ext.Module{{Name: "plans", Billing: billing}}, &api.SeatTurns{}), now: func() time.Time { return now }}
			var looks []int
			for range c.teams {
				before := calls.Load()
				if err := w.once(ctx); err != nil {
					t.Fatal(err)
				}
				if calls.Load() == before {
					break
				}
				looks = append(looks, int(calls.Load()-before))
				now = now.Add(seatsEvery)
			}
			perMinute := int(time.Minute/seatsEvery) + 1 // looks that fall within one minute
			most := 0
			for i := range looks {
				sum := 0
				for _, n := range looks[i:min(i+perMinute, len(looks))] {
					sum += n
				}
				most = max(most, sum)
			}
			const requests, limit = 2, 240 // a call's, and Paddle's a minute
			t.Logf("%d teams: %d looks, at most %d calls in a minute, %d requests of %d", c.teams, len(looks), most, most*requests, limit)
			if most > 65 || most*requests > limit*6/10 {
				t.Errorf("%d calls in one minute, %d requests: too close to %d", most, most*requests, limit)
			}
			if cs, err := st.WaitingSeatChecks(ctx, 1<<40, 10); err != nil || len(cs) != 0 {
				t.Errorf("still waiting: %+v, %v", cs, err)
			}
		})
	}
}

// The billing service does not answer: no more than seatsAtOnce checks hang at a time.
func TestSeatWorkerAtMostAtOnce(t *testing.T) {
	ctx, stop := context.WithCancel(t.Context())
	st, _ := storetest.New(t)
	seatTeams(t, st, seatsAtOnce+2*seatsCalls, false)
	var hanging atomic.Int32
	w := &seatWorker{store: st, lower: func(ctx context.Context, _ int64, _ time.Time, _ func(store.SeatCheck, error) error) error {
		hanging.Add(1)
		<-ctx.Done()
		return ctx.Err()
	}}
	for range 2 * seatsAtOnce / seatsCalls {
		if err := w.start(ctx, func(err error) { t.Error(err) }); err != nil {
			t.Fatal(err)
		}
	}
	for deadline := time.Now().Add(10 * time.Second); hanging.Load() < seatsAtOnce && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond) // for one too many
	if n := hanging.Load(); n != 20 {
		t.Errorf("%d checks at a time, want 20", n)
	}
	stop()
	w.running.Wait()
}
