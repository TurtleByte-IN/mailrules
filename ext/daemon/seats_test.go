package daemon

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/TurtleByte-IN/mailrules/ext"
	"github.com/TurtleByte-IN/mailrules/internal/api"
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
		Plans: map[string]ext.PlanTerms{store.PlanTeam: {Name: "Team", PerSeat: true, MinSeats: 2}},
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
// payment is due (MAI-395).
func TestSeatWorkerWaitsOutARefusal(t *testing.T) {
	const paidUntil = 5_000_000
	for _, c := range []struct {
		name    string
		refusal error
		status  string // the plan's, as reported
	}{
		{"cancelled", ext.ErrCancellationScheduled, store.StatusCancelsAtPeriodEnd},
		{"cancelled, not reported yet", ext.ErrCancellationScheduled, store.StatusActive},
		{"payment due", ext.ErrPaymentDue, store.StatusPastDue},
		{"about to pause", ext.ErrPauseScheduled, store.StatusActive},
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
				Plans: map[string]ext.PlanTerms{store.PlanTeam: {Name: "Team", PerSeat: true, MinSeats: 2}},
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
			const day = 24 * 3600
			before := 1
			if errors.Is(c.refusal, ext.ErrPaymentDue) {
				// Paid on any day, and the report may be lost: asked once a day.
				run(1000+day-1, 1, "not a day later")
				run(1000+day, 2, "a day later")
				run(1000+day+60, 2, "a minute after that")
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
				Plans: map[string]ext.PlanTerms{store.PlanTeam: {Name: "Team", PerSeat: true, MinSeats: 2}},
				ChangePlan: func(_ context.Context, ch ext.PlanChange) (int, error) {
					asked = append(asked, ch)
					return ch.Seats, answer
				},
			}
			now := time.Unix(1000, 0)
			w := &seatWorker{store: st, lower: api.LowerSeats(st, []ext.Module{{Name: "plans", Billing: billing}}, &api.SeatTurns{}), now: func() time.Time { return now }}
			run := func(at int64, want int) {
				t.Helper()
				now = time.Unix(at, 0)
				if err := w.once(ctx); err != nil {
					t.Fatal(err)
				}
				if len(asked) != want {
					t.Fatalf("at %d: asked %d times, want %d", at, len(asked), want)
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
			if asked[1] != want {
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
				Plans: map[string]ext.PlanTerms{store.PlanTeam: {Name: "Team", PerSeat: true, MinSeats: 2}, store.PlanPro: {Name: "Pro"}},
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
			if len(asked) != c.asked || c.asked > 0 && asked[0] != want {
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
				Plans: map[string]ext.PlanTerms{store.PlanTeam: {Name: "Team", PerSeat: true, MinSeats: 2}},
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
	started, handled := make(chan struct{}, 10), make(chan int64, 10)
	w := &seatWorker{store: st, every: 10 * time.Millisecond, lower: func(ctx context.Context, tenant int64, _ time.Time) error {
		if tenant == tenants[0] {
			started <- struct{}{}
			<-ctx.Done()
			return ctx.Err()
		}
		handled <- tenant
		return nil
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
	if len(started) != 1 {
		t.Errorf("the stuck check was started %d times, want once", len(started))
	}
	stop()
	<-ended
}
