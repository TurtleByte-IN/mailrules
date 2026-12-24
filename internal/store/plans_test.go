package store

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"
)

// The company sign-in add-on is kept with the Team plan as the module reports it, refused
// with any other plan, and its coming and going is in the audit log.
func TestSetPlanCompanySignInAddOn(t *testing.T) {
	s, _ := open(t)
	ctx := WithActor(t.Context(), Actor{Name: "Billing service"})
	id, err := s.CreateTenant(context.Background(), "workos", "org", 0)
	if err != nil {
		t.Fatal(err)
	}
	team := Plan{Plan: PlanTeam, Interval: IntervalMonth, Status: StatusActive, Record: "sub", Seats: 3, CompanySignInAddOn: true}
	if _, after, err := s.SetPlan(ctx, id, team, 10); err != nil || !after.CompanySignInAddOn {
		t.Fatalf("SetPlan = %+v, %v; want the add-on", after, err)
	}
	if got, err := s.TenantPlan(ctx, id, 11); err != nil || !got.CompanySignInAddOn || got.Seats != 3 {
		t.Errorf("TenantPlan = %+v, %v", got, err)
	}
	if _, _, err := s.SetPlan(ctx, id, Plan{Plan: PlanPro, Interval: IntervalMonth, Status: StatusActive, CompanySignInAddOn: true}, 12); !errors.Is(err, ErrBadPlan) {
		t.Errorf("the add-on on Pro = %v, want ErrBadPlan", err)
	}
	team.CompanySignInAddOn = false
	if _, after, err := s.SetPlan(ctx, id, team, 13); err != nil || after.CompanySignInAddOn {
		t.Fatalf("SetPlan = %+v, %v; want no add-on", after, err)
	}
	if err := s.Audit(WithActor(ctx, Actor{UserID: 1, Name: "owner@team.test"}), id, AuditCompanySignInAddOn, "Company sign-in add-on", "asked by owner@team.test"); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"plan.changed team: trial to team, month, active, 3 seats, company sign-in add-on (Billing service)",
		"plan.changed team: team, month, active, 3 seats, company sign-in add-on to team, month, active, 3 seats (Billing service)",
		"company_sign_in.add_on Company sign-in add-on: asked by an address (owner@team.test)",
	}
	if got := audited(t, s, id); !slices.Equal(got, want) {
		t.Errorf("audit log = %q, want %q", got, want)
	}
}

// A plan cancelled at its period's end is followed, that very moment, by the one the billing
// module says runs on, and that one by the next. It ended, when it did, at the last one's end.
func TestPlanThatFollowsByTheClock(t *testing.T) {
	s, _ := open(t)
	plans := map[string]Plan{
		"a": {Plan: PlanPersonal, Interval: IntervalYear, Status: StatusCancelsAtPeriodEnd, PeriodEnd: 100, Record: "a"},
		"b": {Plan: PlanTeam, Interval: IntervalMonth, Status: StatusCancelsAtPeriodEnd, PeriodEnd: 200, Record: "b", Seats: 3},
		"c": {Plan: PlanPro, Interval: IntervalMonth, Status: StatusActive, Record: "c"},
	}
	follows := map[string]string{"a": "b"}
	s = s.WithNextPlan(func(record string, at int64) (Plan, bool) {
		p, ok := plans[follows[record]]
		if want := plans[record].PeriodEnd; at != want {
			t.Errorf("asked what follows %s at %d, want its end %d", record, at, want)
		}
		return p, ok
	})
	ctx := WithActor(t.Context(), Actor{Name: "Billing service"})
	id, err := s.CreateTenant(ctx, "workos", "org", 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.SetPlan(ctx, id, plans["a"], 10); err != nil {
		t.Fatal(err)
	}
	want := func(now int64, record string, endedAt int64) {
		t.Helper()
		got, err := s.TenantPlan(ctx, id, now)
		if err != nil || got.Record != record || got.EndedAt != endedAt || (got.Plan.Plan == PlanEnded) != (endedAt != 0) {
			t.Fatalf("at %d = %+v, %v; want %s, ended at %d", now, got, err, record, endedAt)
		}
	}
	follow := func(now int64, changes bool) {
		t.Helper()
		if got, err := s.FollowPlan(ctx, id, now); err != nil || got != changes {
			t.Fatalf("FollowPlan at %d = %t, %v, want %t", now, got, err, changes)
		}
	}
	want(99, "a", 0)
	follow(99, false)
	want(100, "b", 0)
	want(200, "b", 200)
	follow(200, false) // over: the end-of-plan job's
	follows["b"] = "c"
	want(200, "c", 0) // both ended while nothing looked

	follow(150, true)
	follow(150, false)
	want(150, "b", 0)
	if err := s.QueueSeatCheck(ctx, id, 150); err != nil {
		t.Fatal(err)
	}
	if checks, err := s.WaitingSeatChecks(ctx, 150, 10); err != nil || len(checks) != 1 {
		t.Errorf("seat checks = %v, %v, want the team's", checks, err)
	}
	// The module's report is a change from the plan stored, though the clock made it before.
	before, after, err := s.SetPlan(ctx, id, plans["c"], 200)
	if err != nil || before.Record != "b" || after.Record != "c" {
		t.Fatalf("SetPlan = %+v, %+v, %v", before, after, err)
	}
	log := []string{
		"plan.changed personal: trial to personal, year, cancels_at_period_end (Billing service)",
		"plan.changed team: personal, year, cancels_at_period_end to team, month, cancels_at_period_end, 3 seats (Billing service)",
		"plan.changed pro: team, month, cancels_at_period_end, 3 seats to pro, month, active (Billing service)",
	}
	if got := audited(t, s, id); !slices.Equal(got, log) {
		t.Errorf("audit log = %q, want %q", got, log)
	}
}

// A report that arrives while the end-of-plan job stores the plan that followed wins, and what
// lost changes no seat check.
func TestFollowPlanNeverOverwritesAReport(t *testing.T) {
	s, _ := open(t)
	ctx := t.Context()
	id, err := s.CreateTenant(ctx, "workos", "org", 0)
	if err != nil {
		t.Fatal(err)
	}
	first := Plan{Plan: PlanTeam, Status: StatusCancelsAtPeriodEnd, PeriodEnd: 100, Record: "a", Seats: 3}
	if _, _, err := s.SetPlan(ctx, id, first, 10); err != nil {
		t.Fatal(err)
	}
	if err := s.QueueSeatCheck(ctx, id, 10); err != nil {
		t.Fatal(err)
	}
	// The module's report comes just after the job read the plan.
	reported := false
	racing := s.WithNextPlan(func(string, int64) (Plan, bool) {
		if !reported {
			reported = true
			if _, _, err := s.SetPlan(ctx, id, Plan{Plan: PlanTeam, Status: StatusPastDue, Record: "newer", Seats: 5}, 100); err != nil {
				t.Error(err)
			}
		}
		return Plan{Plan: PlanPro, Status: StatusActive, Record: "b"}, true
	})
	if changed, err := racing.FollowPlan(ctx, id, 100); err != nil || changed || !reported {
		t.Errorf("FollowPlan = %t, %v, want nothing stored", changed, err)
	}
	if got, err := s.TenantPlan(ctx, id, 100); err != nil || got.Record != "newer" || got.Seats != 5 {
		t.Errorf("plan = %+v, %v, want the newer report", got, err)
	}
	if checks, err := s.WaitingSeatChecks(ctx, 100, 10); err != nil || len(checks) != 1 {
		t.Errorf("seat checks = %v, %v, want the one waiting", checks, err)
	}
}

// An answer that cannot be a tenant's plan counts as none: it is neither shown nor stored.
func TestPlanThatFollowsIsChecked(t *testing.T) {
	for _, bad := range []Plan{{}, {Plan: "gold"}, {Plan: PlanTrial}, {Plan: PlanTeam}, {Plan: PlanPro, Seats: 2}, {Plan: PlanPro, Interval: "week"}, {Plan: PlanPro, Status: "odd"}} {
		s, _ := open(t)
		s = s.WithNextPlan(func(string, int64) (Plan, bool) { return bad, true })
		ctx := t.Context()
		id, err := s.CreateTenant(ctx, "workos", "org", 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := s.SetPlan(ctx, id, Plan{Plan: PlanPro, Status: StatusCancelsAtPeriodEnd, PeriodEnd: 100, Record: "a"}, 10); err != nil {
			t.Fatal(err)
		}
		if got, err := s.TenantPlan(ctx, id, 100); err != nil || !got.Ended() || got.EndedAt != 100 || got.Record != "a" {
			t.Errorf("after %+v the plan is %+v, %v, want it ended", bad, got, err)
		}
		if changed, err := s.FollowPlan(ctx, id, 100); err != nil || changed {
			t.Errorf("FollowPlan of %+v = %t, %v", bad, changed, err)
		}
	}
}

func TestTenantPlan(t *testing.T) {
	const made, day0 = int64(1_000_000), int64(1_000_000 + TrialDays*day) // the tenant's creation, and its trial's end
	tests := []struct {
		name    string
		reports []Plan // what the billing module reported, in order, at made+1
		now     int64
		plan    string
		endedAt int64
	}{
		{"in the trial", nil, day0 - 1, PlanTrial, 0},
		{"the trial over, nothing bought", nil, day0, PlanEnded, day0},
		{"bought", []Plan{{Plan: PlanPro, Interval: IntervalYear, Status: StatusActive}}, day0 + 100*day, PlanPro, 0},
		{"past due keeps the plan", []Plan{{Plan: PlanPersonal, Status: StatusPastDue, PeriodEnd: day0}}, day0 + day, PlanPersonal, 0},
		{"cancelled, before the period ends", []Plan{{Plan: PlanPro, Status: StatusCancelsAtPeriodEnd, PeriodEnd: day0}}, day0 - 1, PlanPro, 0},
		{"cancelled, the period over", []Plan{{Plan: PlanPro, Status: StatusCancelsAtPeriodEnd, PeriodEnd: day0}}, day0, PlanEnded, day0},
		{"ended by the module", []Plan{{Plan: PlanPersonal}, {Plan: PlanEnded}}, day0 + day, PlanEnded, made + 1},
		{"bought again", []Plan{{Plan: PlanEnded}, {Plan: PlanPersonal, Status: StatusActive}}, day0 + day, PlanPersonal, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, _ := open(t)
			ctx := t.Context()
			id, err := s.CreateTenant(ctx, "workos", "org", made)
			if err != nil {
				t.Fatal(err)
			}
			for _, p := range tt.reports {
				if _, _, err := s.SetPlan(ctx, id, p, made+1); err != nil {
					t.Fatal(err)
				}
			}
			got, err := s.TenantPlan(ctx, id, tt.now)
			if err != nil || got.Plan.Plan != tt.plan || got.EndedAt != tt.endedAt || got.TrialEnd != day0 {
				t.Errorf("TenantPlan = %+v, %v; want %s ended at %d", got, err, tt.plan, tt.endedAt)
			}
		})
	}
}

// Reporting the end again, or a cancelled plan whose period is over again, keeps when it
// ended and how far the end-of-plan job got; buying a plan clears them.
func TestSetPlanKeepsTheEndOfAPlan(t *testing.T) {
	s, db := open(t)
	ctx := t.Context()
	id, err := s.CreateTenant(ctx, "workos", "org", 0)
	if err != nil {
		t.Fatal(err)
	}
	now := int64(TrialDays*day + 5*day) // the trial ended 5 days ago
	progress := func(warned int, deleted bool) {
		t.Helper()
		if _, err := db.ExecContext(ctx, `UPDATE plans SET warned = ?, warned_at = ?, secrets_deleted = ? WHERE tenant_id = ?`, warned, now, deleted, id); err != nil {
			t.Fatal(err)
		}
	}
	before, after, err := s.SetPlan(ctx, id, Plan{Plan: PlanEnded}, now)
	if err != nil || !before.Ended() || before.EndedAt != TrialDays*day || after.EndedAt != TrialDays*day {
		t.Fatalf("ending an ended trial = %+v → %+v, %v; want the trial's end kept", before, after, err)
	}
	progress(2, true)
	for _, p := range []Plan{{Plan: PlanEnded}, {Plan: PlanPro, Status: StatusCancelsAtPeriodEnd, PeriodEnd: now - day}} {
		if _, after, err = s.SetPlan(ctx, id, p, now+day); err != nil {
			t.Fatal(err)
		}
		if !after.Ended() || after.Warned != 2 || !after.SecretsDeleted {
			t.Errorf("after %+v: %+v; want still ended with its progress", p, after)
		}
	}
	if _, after, err = s.SetPlan(ctx, id, Plan{Plan: PlanPersonal, Status: StatusActive, Record: "sub_1"}, now+2*day); err != nil {
		t.Fatal(err)
	}
	if after.Ended() || after.Warned != 0 || after.SecretsDeleted || after.Record != "sub_1" {
		t.Errorf("bought again: %+v", after)
	}
	var warnedAt *int64
	if err := db.QueryRowContext(ctx, `SELECT warned_at FROM plans WHERE tenant_id = ?`, id).Scan(&warnedAt); err != nil || warnedAt != nil {
		t.Errorf("warned_at = %v, %v; want cleared", warnedAt, err)
	}
	for _, bad := range []Plan{{Plan: PlanTrial}, {Plan: "team"}, {Plan: PlanPro, Interval: "week"}, {Plan: PlanPro, Status: "paused"}} {
		if _, _, err := s.SetPlan(ctx, id, bad, now); !errors.Is(err, ErrBadPlan) {
			t.Errorf("SetPlan(%+v) = %v, want ErrBadPlan", bad, err)
		}
	}
	if _, _, err := s.SetPlan(ctx, id+100, Plan{Plan: PlanPro}, now); !errors.Is(err, ErrNotFound) {
		t.Errorf("SetPlan of no tenant = %v", err)
	}
}

// The seats the billing service agreed to stand until a report of a later moment. A report that
// does not say its moment counts when it tells of other seats than the last one did.
func TestSeatsAgreedAndReports(t *testing.T) {
	agreedAt := time.UnixMilli(50_500)
	for _, c := range []struct {
		name  string
		at    int64 // of the report, in milliseconds
		seats int   // reported: 3 before, 8 agreed to since
		want  int
	}{
		{"an earlier moment", 50_499, 3, 8},
		{"an earlier moment, other seats", 50_499, 4, 8},
		{"the same moment", 50_500, 4, 8},
		{"a later moment", 50_501, 4, 4},
		{"a later moment, the seats reported before", 50_501, 3, 3},
		{"no moment, the seats reported before", 0, 3, 8},
		{"no moment, other seats", 0, 4, 4},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, _ := open(t)
			ctx := t.Context()
			id, err := s.CreateTenant(ctx, "workos", "org", 0)
			if err != nil {
				t.Fatal(err)
			}
			team := Plan{Plan: PlanTeam, Status: StatusActive, Record: "a", Seats: 3, AtMilli: 10_000}
			if _, _, err := s.SetPlan(ctx, id, team, 10); err != nil {
				t.Fatal(err)
			}
			if err := s.SetSeatsAgreed(ctx, id, 8, agreedAt); err != nil {
				t.Fatal(err)
			}
			team.Seats, team.AtMilli = c.seats, c.at
			if _, _, err := s.SetPlan(ctx, id, team, 60); err != nil {
				t.Fatal(err)
			}
			if p, err := s.TenantPlan(ctx, id, 60); err != nil || p.Seats != c.seats || p.SeatsAgreed != c.want {
				t.Errorf("%d seats reported and %d agreed to, %v; want %d and %d", p.Seats, p.SeatsAgreed, err, c.seats, c.want)
			}
		})
	}
}

// The interval agreed to stands as long as the seats do. A report that does not say its moment
// counts when it tells of another interval or plan than the last one did.
func TestIntervalAgreedAndReports(t *testing.T) {
	for _, c := range []struct {
		name           string
		agreed         string // before: Personal, monthly, no seats
		at             int64
		plan, interval string // reported
		want           string
	}{
		{"an earlier moment", IntervalYear, 50_499, PlanPersonal, IntervalMonth, IntervalYear},
		{"a later moment", IntervalYear, 50_501, PlanPersonal, IntervalMonth, IntervalMonth},
		{"no moment, the interval reported before", IntervalYear, 0, PlanPersonal, IntervalMonth, IntervalYear},
		{"no moment, the other interval", IntervalYear, 0, PlanPersonal, IntervalYear, IntervalYear},
		{"another plan, an earlier moment", "", 50_499, PlanPersonal, IntervalMonth, ""},
		{"another plan, reported without a moment", "", 0, PlanPro, IntervalMonth, IntervalMonth},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, _ := open(t)
			ctx := t.Context()
			id, err := s.CreateTenant(ctx, "workos", "org", 0)
			if err != nil {
				t.Fatal(err)
			}
			p := Plan{Plan: PlanPersonal, Interval: IntervalMonth, Status: StatusActive, Record: "a", AtMilli: 10_000}
			if _, _, err := s.SetPlan(ctx, id, p, 10); err != nil {
				t.Fatal(err)
			}
			if err := s.SetPlanAgreed(ctx, id, c.agreed, 0, time.UnixMilli(50_500)); err != nil {
				t.Fatal(err)
			}
			p.Plan, p.Interval, p.AtMilli = c.plan, c.interval, c.at
			if _, _, err := s.SetPlan(ctx, id, p, 60); err != nil {
				t.Fatal(err)
			}
			if got, err := s.TenantPlan(ctx, id, 60); err != nil || got.Interval != c.interval || got.IntervalAgreed != c.want {
				t.Errorf("%q reported and %q agreed to, %v; want %q and %q", got.Interval, got.IntervalAgreed, err, c.interval, c.want)
			}
		})
	}
}

// What was agreed to about a subscription says nothing of the one that follows it by date, not even
// when that has as many seats as were reported of the first.
func TestSeatsAgreedAreTheSubscriptions(t *testing.T) {
	for _, seats := range []int{2, 3} {
		s, _ := open(t)
		s = s.WithNextPlan(func(record string, _ int64) (Plan, bool) {
			return Plan{Plan: PlanTeam, Status: StatusActive, Record: "b", Seats: seats}, record == "a"
		})
		ctx := t.Context()
		id, err := s.CreateTenant(ctx, "workos", "org", 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := s.SetPlan(ctx, id, Plan{Plan: PlanTeam, Status: StatusCancelsAtPeriodEnd, PeriodEnd: 100, Record: "a", Seats: 3}, 10); err != nil {
			t.Fatal(err)
		}
		if err := s.SetSeatsAgreed(ctx, id, 5, time.Unix(99, 0)); err != nil {
			t.Fatal(err)
		}
		agreed := func(when string) {
			t.Helper()
			if p, err := s.TenantPlan(ctx, id, 100); err != nil || p.Record != "b" || p.SeatsAgreed != seats {
				t.Errorf("%s: %+v, %v; want the second subscription's %d seats", when, p, err, seats)
			}
		}
		agreed("at the first one's end")
		if ok, err := s.FollowPlan(ctx, id, 100); err != nil || !ok {
			t.Fatalf("FollowPlan = %t, %v", ok, err)
		}
		agreed("once that is stored")
	}
}

// A seat bought for an invitation settles only its own part of a seat check.
func TestSeatBoughtLeavesTheRest(t *testing.T) {
	for _, c := range []struct {
		name          string
		cover, freed  bool // waiting besides
		waits         bool
		freedInTheEnd int
	}{
		{"nothing else", false, false, false, 0},
		{"a seat may be missing", true, false, true, 0},
		{"a seat was freed", false, true, true, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, _ := open(t)
			ctx := t.Context()
			id, err := s.CreateTenant(ctx, "workos", "org", 0)
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := s.SetPlan(ctx, id, Plan{Plan: PlanTeam, Status: StatusActive, Record: "a", Seats: 3}, 10); err != nil {
				t.Fatal(err)
			}
			if c.cover {
				err = s.CoverSeats(ctx, id, 20)
			}
			if c.freed {
				err = s.QueueSeatCheck(ctx, id, 20)
			}
			if err = errors.Join(err, s.SeatBuying(ctx, id, 20, 620), s.SeatBought(ctx, id)); err != nil {
				t.Fatal(err)
			}
			got, err := s.SeatCheck(ctx, id)
			if errors.Is(err, ErrNotFound) == c.waits || got.Cover != c.cover || got.Freed != c.freedInTheEnd {
				t.Errorf("seat check %+v, %v; want one waiting %t, cover %t, freed %d", got, err, c.waits, c.cover, c.freedInTheEnd)
			}
			if due, err := s.WaitingSeatChecks(ctx, 20, 10); err != nil || (len(due) == 1) != c.waits {
				t.Errorf("due at once: %+v, %v; want the one from before to keep its time", due, err)
			}
		})
	}
}
