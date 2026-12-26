package store

import (
	"slices"
	"strings"
	"testing"
	"time"
)

// A plan an Owner asked for counts until it is clearly refused, a report tells of a later moment, or
// its time is over with no answer (MAI-407).
func TestPlansAskedFor(t *testing.T) {
	const min = 60_000 // in milliseconds
	small := PlanAsked{Plan: PlanPersonal, At: 10 * min}
	agreed := PlanAsked{Plan: PlanPersonal, At: 11 * min, Agreed: true}
	pro := Plan{Plan: PlanPro, Status: StatusActive, Record: "sub_1@1"}
	at := func(p Plan, milli int64) Plan { p.AtMilli = milli; return p }
	personal := Plan{Plan: PlanPersonal, Status: StatusActive, Record: "sub_1@2"}
	const wait = int64(AskedFor / time.Second)
	for _, c := range []struct {
		name string
		do   func(t *testing.T, s *Store, id int64)
		now  int64 // seconds
		want []PlanAsked
	}{
		{"asked, no answer yet", func(*testing.T, *Store, int64) {}, 700, []PlanAsked{small}},
		{"no answer, to the end of its time", func(*testing.T, *Store, int64) {}, 600 + wait - 1, []PlanAsked{small}},
		{"no answer, its time over", func(*testing.T, *Store, int64) {}, 600 + wait, nil},
		{"refused", func(t *testing.T, s *Store, id int64) { must(t, s.PlanRefused(t.Context(), id, small)) }, 700, nil},
		{"agreed to, long ago", func(t *testing.T, s *Store, id int64) { agree(t, s, id, "sub_1", true) }, 600 + 2*wait, []PlanAsked{agreed}},
		{"agreed to, and a later one refused", func(t *testing.T, s *Store, id int64) {
			agree(t, s, id, "sub_1", true)
			back := PlanAsked{Plan: PlanPro, At: 12 * min}
			must(t, s.AskPlan(t.Context(), id, back))
			must(t, s.PlanRefused(t.Context(), id, back))
		}, 800, []PlanAsked{agreed}},
		{"agreed to for another subscription", func(t *testing.T, s *Store, id int64) { agree(t, s, id, "sub_2", false) }, 700, []PlanAsked{small}},
		{"a report from before", func(t *testing.T, s *Store, id int64) { report(t, s, id, at(pro, 10*min-1)) }, 700, []PlanAsked{small}},
		{"the report of it", func(t *testing.T, s *Store, id int64) { report(t, s, id, at(personal, 10*min+1)) }, 700, nil},
		{"a later report that it was not made", func(t *testing.T, s *Store, id int64) { report(t, s, id, at(pro, 10*min+1)) }, 700, nil},
		{"the same plan again, of no moment", func(t *testing.T, s *Store, id int64) { report(t, s, id, pro) }, 700, []PlanAsked{small}},
		{"another plan, of no moment", func(t *testing.T, s *Store, id int64) { report(t, s, id, personal) }, 700, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, _ := open(t)
			id, err := s.CreateTenant(t.Context(), "workos", "org", 0)
			must(t, err)
			report(t, s, id, at(pro, 1))
			must(t, s.AskPlan(t.Context(), id, small))
			c.do(t, s, id)
			p, err := s.MailboxPlan(t.Context(), id, c.now)
			must(t, err)
			if !slices.Equal(p.Asked, c.want) {
				t.Errorf("the plans asked for = %+v, want %+v", p.Asked, c.want)
			}
		})
	}
}

// What was asked of a subscription says nothing of the one that follows it by the clock.
func TestPlansAskedForEndWithTheSubscription(t *testing.T) {
	s, _ := open(t)
	s = s.WithNextPlan(func(record string, _ int64) (Plan, bool) {
		return Plan{Plan: PlanPro, Status: StatusActive, Record: "sub_2"}, record == "sub_1"
	})
	id, err := s.CreateTenant(t.Context(), "workos", "org", 0)
	must(t, err)
	report(t, s, id, Plan{Plan: PlanPro, Status: StatusCancelsAtPeriodEnd, PeriodEnd: 100, Record: "sub_1"})
	must(t, s.AskPlan(t.Context(), id, PlanAsked{Plan: PlanPersonal, At: 99_000}))
	none := func(when string) {
		t.Helper()
		if p, err := s.MailboxPlan(t.Context(), id, 100); err != nil || p.Record != "sub_2" || len(p.Asked) != 0 {
			t.Errorf("%s: %+v, %v", when, p, err)
		}
	}
	none("at the first one's end")
	if _, err := s.FollowPlan(t.Context(), id, 100); err != nil {
		t.Fatal(err)
	}
	none("once that is stored")
}

// An answer counts for the subscription it is about and no other, and a report that came first does
// not throw it away (MAI-413).
func TestSeatsAgreedToForAnotherSubscription(t *testing.T) {
	team := Plan{Plan: PlanTeam, Status: StatusActive, Record: "sub_1@1", Seats: 3, AtMilli: 1000}
	for _, c := range []struct {
		name     string
		meantime Plan
		same     bool
		want     int
	}{
		{"nothing in between", team, true, 5},
		{"a report of the same subscription", Plan{Plan: PlanTeam, Status: StatusActive, Record: "sub_1@2", Seats: 3, AtMilli: 2000}, true, 5},
		{"another subscription took over", Plan{Plan: PlanTeam, Status: StatusActive, Record: "sub_2@1", Seats: 2, AtMilli: 2000}, false, 2},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, _ := open(t)
			id, err := s.CreateTenant(t.Context(), "workos", "org", 0)
			must(t, err)
			report(t, s, id, team)
			report(t, s, id, c.meantime)
			same, err := s.SetSeatsAgreed(t.Context(), id, ofSub("sub_1"), 5, time.UnixMilli(3000))
			must(t, err)
			p, err := s.TenantPlan(t.Context(), id, 4)
			must(t, err)
			if same != c.same || p.SeatsAgreed != c.want {
				t.Errorf("the answer is about the plan: %t, %d seats agreed to; want %t, %d", same, p.SeatsAgreed, c.same, c.want)
			}
		})
	}
}

// An answer about the subscription's seats settles the freed seats asked to be given back, and says
// nothing of the plan an Owner asked for (MAI-457).
func TestSeatsAnswerSettlesFreedSeats(t *testing.T) {
	owner := PlanAsked{Plan: PlanPro, At: 2000}
	freed := PlanAsked{Plan: PlanTeam, Seats: 2, At: 3000, Freed: true}
	for _, c := range []struct {
		name, sub string
		want      []PlanAsked
	}{
		{"of the plan's subscription", "sub_1", []PlanAsked{owner}},
		{"of another", "sub_2", []PlanAsked{owner, freed}},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, _ := open(t)
			id, err := s.CreateTenant(t.Context(), "workos", "org", 0)
			must(t, err)
			report(t, s, id, Plan{Plan: PlanTeam, Status: StatusActive, Record: "sub_1@1", Seats: 3, AtMilli: 1000})
			must(t, s.AskPlan(t.Context(), id, owner))
			must(t, s.AskPlan(t.Context(), id, freed))
			_, err = s.SetSeatsAgreed(t.Context(), id, ofSub(c.sub), 2, time.UnixMilli(4000))
			must(t, err)
			p, err := s.MailboxPlan(t.Context(), id, 5)
			must(t, err)
			if !slices.Equal(p.Asked, c.want) {
				t.Errorf("the plans asked for = %+v, want %+v", p.Asked, c.want)
			}
		})
	}
}

// ofSub recognises the records "sub@…" of a subscription.
func ofSub(sub string) func(string) bool {
	return func(record string) bool { return strings.HasPrefix(record+"@", sub+"@") }
}

func agree(t *testing.T, s *Store, id int64, sub string, want bool) {
	t.Helper()
	same, err := s.SetPlanAgreed(t.Context(), id, ofSub(sub), PlanPersonal, 0, time.Unix(660, 0))
	if must(t, err); same != want {
		t.Errorf("the answer is about the plan: %t, want %t", same, want)
	}
}

func report(t *testing.T, s *Store, id int64, p Plan) {
	t.Helper()
	_, _, err := s.SetPlan(t.Context(), id, p, 1)
	must(t, err)
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// An answer about the subscription that took over by the clock is of the plan now, and is not put on
// the one still stored: that one's follower is stored with its own.
func TestAnswerAfterATakeoverByTheClock(t *testing.T) {
	s, db := open(t)
	s = s.WithNextPlan(func(record string, _ int64) (Plan, bool) {
		return Plan{Plan: PlanTeam, Status: StatusActive, Record: "sub_2", Seats: 5}, record == "sub_1"
	})
	id, err := s.CreateTenant(t.Context(), "workos", "org", 0)
	must(t, err)
	report(t, s, id, Plan{Plan: PlanTeam, Status: StatusCancelsAtPeriodEnd, PeriodEnd: 100, Record: "sub_1", Seats: 3})
	for sub, want := range map[string]bool{"sub_1": false, "sub_2": true} {
		same, err := s.SetPlanAgreed(t.Context(), id, ofSub(sub), PlanTeam, 7, time.Unix(101, 0))
		if must(t, err); same != want {
			t.Errorf("an answer about %s is about the plan: %t, want %t", sub, same, want)
		}
		var agreed *int
		var asked string
		must(t, db.QueryRowContext(WithTenant(t.Context(), id), `SELECT seats_agreed, asked FROM plans WHERE tenant_id = ?`, id).Scan(&agreed, &asked))
		if agreed != nil || asked != "" {
			t.Errorf("after an answer about %s, the ended subscription has %v seats agreed to and %q asked for", sub, agreed, asked)
		}
	}
	if _, err := s.FollowPlan(t.Context(), id, 101); err != nil {
		t.Fatal(err)
	}
	if p, err := s.TenantPlan(t.Context(), id, 101); err != nil || p.Record != "sub_2" || p.SeatsAgreed != 5 {
		t.Errorf("then %+v, %v; want the second one with its 5 seats", p, err)
	}
}
