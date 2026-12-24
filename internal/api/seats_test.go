package api

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/TurtleByte-IN/mailrules/ext"
	"github.com/TurtleByte-IN/mailrules/internal/store"
)

// seatService is the billing service with a memory: the subscription is on a plan with a number
// of seats, which only an accepted change moves. The daemon hears of none of it until the test
// reports it (seatWorld.report), as when a webhook is still on its way.
type seatService struct {
	mu             sync.Mutex
	plan, interval string
	seats          int
	bought         int // seats added over time, whoever asked
	asked          []ext.PlanChange
	during         func(c ext.PlanChange) // runs once, inside the next change, before it is made
	err            error                  // every change is refused with it
	lost           bool                   // a change is made, and its answer lost
}

var errLost = errors.New("the billing service did not answer")

func (s *seatService) change(_ context.Context, c ext.PlanChange) error {
	s.mu.Lock()
	during := s.during
	s.during = nil
	s.asked = append(s.asked, c)
	s.mu.Unlock()
	if during != nil {
		during(c)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return s.err
	}
	seats := c.Seats
	switch c.SeatsOnly {
	case ext.SeatsAdded:
		if s.plan != store.PlanTeam {
			return ext.ErrNotSoldBySeat
		}
		seats = max(s.seats, c.Seats)
	case ext.SeatsFreed:
		if s.plan != store.PlanTeam {
			return nil
		}
		seats = min(s.seats, c.Seats)
	default:
		s.plan, s.interval = c.Plan, c.Interval
	}
	s.bought += max(0, seats-s.seats)
	s.seats = seats
	if s.lost {
		return errLost
	}
	return nil
}

// stands is where the subscription is: its plan and how many people that pays for.
func (s *seatService) stands() (plan string, people int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.plan, max(s.seats, 1)
}

func (s *seatService) set(change func(*seatService)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	change(s)
}

// seatWorld is a team on 3 monthly seats, all taken, whose billing service is a seatService.
type seatWorld struct {
	teamWorld
	svc *seatService
}

func newSeatWorld(t *testing.T) seatWorld {
	t.Helper()
	svc := &seatService{plan: store.PlanTeam, interval: store.IntervalMonth, seats: 3}
	w := newTeamWorldOf(t, func(ft *fakeTeam, fb *fakeBilling) []ext.Module {
		ms := teamModules(ft, fb)
		ms[1].Billing.ChangePlan = svc.change
		return ms
	})
	svc.set(func(s *seatService) { s.bought, s.asked = 0, nil })
	return seatWorld{teamWorld: w, svc: svc}
}

// report tells the daemon where the subscription is.
func (w seatWorld) report(t *testing.T) {
	t.Helper()
	w.svc.mu.Lock()
	p := store.Plan{Plan: w.svc.plan, Interval: w.svc.interval, Status: store.StatusActive, Record: "sub_t", Seats: w.svc.seats}
	w.svc.mu.Unlock()
	if _, _, err := w.owner.st.SetPlan(t.Context(), w.tenant, p, w.owner.ck.t.Unix()); err != nil {
		t.Fatal(err)
	}
}

// seatWorker handles the seat checks due, as the daemon's worker does.
func (w seatWorld) seatWorker(t *testing.T) {
	t.Helper()
	st, now := w.owner.st, w.owner.ck.t
	checks, err := st.WaitingSeatChecks(t.Context(), now.Unix(), 10)
	if err != nil {
		t.Error(err)
	}
	for _, c := range checks {
		if err := LowerSeats(st, w.modules, w.owner.turns)(t.Context(), c.TenantID, now); err != nil {
			t.Error(err)
		}
		if err := st.SeatCheckDone(t.Context(), c); err != nil {
			t.Error(err)
		}
	}
}

func (w seatWorld) people(t *testing.T) int {
	t.Helper()
	n, err := w.owner.st.SeatsUsed(t.Context(), w.tenant, w.owner.ck.t.Unix())
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// covered checks that the subscription pays for everyone in the team and invited to it.
func (w seatWorld) covered(t *testing.T) {
	t.Helper()
	if plan, paid := w.svc.stands(); w.people(t) > paid {
		t.Errorf("%d people in the team and invited to it, and the subscription, %s, pays for %d", w.people(t), plan, paid)
	}
}

func (w seatWorld) remove(role string) {
	w.owner.call(http.MethodDelete, "/api/members/"+strconv.FormatInt(w.ids[role], 10), "", http.StatusNoContent)
}

func (w seatWorld) invite(who string) reply {
	return w.owner.do(http.MethodPost, "/api/invitations", `{"email":"`+who+`@team.test","role":"member"}`)
}

func (w seatWorld) switchTo(choice string) reply {
	return w.owner.do(http.MethodPost, "/api/plan/change", choice)
}

const (
	yearlyFor3  = `{"plan":"team","interval":"year","seats":3}`
	monthlyFor2 = `{"plan":"team","interval":"month","seats":2}`
	toPro       = `{"plan":"pro","interval":"month"}`
)

// beside starts do while the billing service is making the next change, gives it time to get as
// far as it can, and lets the change go on. The returned function waits for do to end.
func (w seatWorld) beside(do func()) (wait func()) {
	done := make(chan struct{})
	w.svc.set(func(s *seatService) {
		s.during = func(ext.PlanChange) {
			go func() { defer close(done); do() }()
			select {
			case <-done:
			case <-time.After(500 * time.Millisecond): // it waits for the change
			}
		}
	})
	return func() { <-done }
}

// An Owner changes the plan at the moment an invitation is buying a seat, and the other way
// round (MAI-396): whichever is second counts the first, so one is refused or the seats cover
// everyone, and no seat is bought twice.
func TestPlanChangeBesideAnInvitation(t *testing.T) {
	t.Run("the invitation first", func(t *testing.T) {
		w := newSeatWorld(t)
		var change reply
		wait := w.beside(func() { change = w.switchTo(yearlyFor3) })
		if r := w.invite("fourth"); r.status != http.StatusCreated {
			t.Fatalf("invitation = %d %s", r.status, r.raw)
		}
		wait()
		w.covered(t)
		if change.status != http.StatusConflict || change.body.Error.Code != "downgrade_refused" {
			t.Errorf("the change to fewer seats than people = %d %s, want it refused", change.status, change.raw)
		}
		if w.svc.bought != 1 {
			t.Errorf("%d seats bought, want 1", w.svc.bought)
		}
	})
	t.Run("the change first", func(t *testing.T) {
		w := newSeatWorld(t)
		var invited reply
		wait := w.beside(func() { invited = w.invite("fourth") })
		if r := w.switchTo(yearlyFor3); r.status != http.StatusAccepted {
			t.Fatalf("change = %d %s", r.status, r.raw)
		}
		wait()
		w.covered(t)
		if invited.status != http.StatusCreated || w.svc.interval != store.IntervalYear || w.svc.bought != 1 {
			t.Errorf("invitation = %d %s; %s with %d seats bought, want it kept, yearly, 1", invited.status, invited.raw, w.svc.interval, w.svc.bought)
		}
	})
}

// The seat worker counts the team while an invitation is under way (MAI-396, the second path).
func TestFreedSeatBesideAnInvitation(t *testing.T) {
	t.Run("the worker first", func(t *testing.T) {
		w := newSeatWorld(t)
		w.remove("member") // two people on 3 seats
		var invited reply
		wait := w.beside(func() { invited = w.invite("third") })
		w.seatWorker(t)
		wait()
		if invited.status != http.StatusCreated {
			t.Fatalf("invitation = %d %s", invited.status, invited.raw)
		}
		w.covered(t)
	})
	t.Run("the invitation first", func(t *testing.T) {
		w := newSeatWorld(t)
		wait := w.beside(func() { w.remove("member"); w.seatWorker(t) })
		if r := w.invite("fourth"); r.status != http.StatusCreated {
			t.Fatalf("invitation = %d %s", r.status, r.raw)
		}
		wait()
		w.covered(t)
		if _, paid := w.svc.stands(); paid != 3 {
			t.Errorf("%d seats paid for in the end, want the 3 used", paid)
		}
	})
}

// The billing service made a change the daemon has not heard of: an invitation that fits the
// seats last reported is held to those the subscription has.
func TestInvitationBeforeAChangeIsReported(t *testing.T) {
	for _, c := range []struct {
		name    string
		before  func(t *testing.T, w seatWorld)
		status  int
		code    string
		endPlan string
	}{
		{"a freed seat was given back", func(t *testing.T, w seatWorld) { w.remove("member"); w.seatWorker(t) }, http.StatusCreated, "", store.PlanTeam},
		{"the Owner took fewer seats", func(t *testing.T, w seatWorld) {
			w.remove("member")
			if r := w.switchTo(monthlyFor2); r.status != http.StatusAccepted {
				t.Fatalf("change = %d %s", r.status, r.raw)
			}
		}, http.StatusCreated, "", store.PlanTeam},
		{"the Owner switched to Pro", func(t *testing.T, w seatWorld) {
			w.remove("member")
			w.remove("admin")
			if r := w.switchTo(toPro); r.status != http.StatusAccepted {
				t.Fatalf("change = %d %s", r.status, r.raw)
			}
		}, http.StatusForbidden, "plan_required", store.PlanPro},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := newSeatWorld(t)
			c.before(t, w)
			r := w.invite("next")
			if r.status != c.status || r.body.Error.Code != c.code {
				t.Errorf("invitation = %d %s, want %d %s", r.status, r.raw, c.status, c.code)
			}
			w.covered(t)
			if plan, _ := w.svc.stands(); plan != c.endPlan {
				t.Errorf("the subscription is on %s, want %s", plan, c.endPlan)
			}
		})
	}
}

// Two invitations at once buy the two seats they need and no more.
func TestTwoInvitationsAtOnce(t *testing.T) {
	w := newSeatWorld(t)
	var second reply
	wait := w.beside(func() {
		second = w.admin.do(http.MethodPost, "/api/invitations", `{"email":"fifth@team.test","role":"member"}`)
	})
	if r := w.invite("fourth"); r.status != http.StatusCreated {
		t.Fatalf("invitation = %d %s", r.status, r.raw)
	}
	wait()
	if _, paid := w.svc.stands(); second.status != http.StatusCreated || paid != 5 || w.svc.bought != 2 {
		t.Errorf("second invitation %d %s; %d seats, %d bought; want 5 and 2", second.status, second.raw, paid, w.svc.bought)
	}
}

// A workspace that already has more people than its plan pays for can get out of it, on Pro too:
// its Owner sees who is there, takes them out, or buys the seats.
func TestTooManyPeopleForThePlan(t *testing.T) {
	over := func(t *testing.T, plan string, seats int) seatWorld {
		w := newSeatWorld(t)
		w.svc.set(func(s *seatService) { s.plan, s.seats = plan, seats })
		w.report(t)
		return w
	}
	t.Run("Pro, taking people out", func(t *testing.T) {
		w := newSeatWorld(t)
		inv := w.invite("fourth").object(t)["invitation"].(map[string]any)
		w.svc.set(func(s *seatService) { s.plan, s.seats = store.PlanPro, 0 })
		w.report(t)
		p := w.owner.call(http.MethodGet, "/api/plan", "", http.StatusOK)
		conform(t, w.owner.doc, "PlanInfo", p)
		if p["seats"] != nil || p["seats_used"] != float64(4) {
			t.Errorf("Pro with 4 people: seats %v, seats_used %v; want none and 4", p["seats"], p["seats_used"])
		}
		if l := w.owner.call(http.MethodGet, "/api/members", "", http.StatusOK)["members"].([]any); len(l) != 3 {
			t.Errorf("members = %v, want 3", l)
		}
		if l := w.owner.call(http.MethodGet, "/api/invitations", "", http.StatusOK)["invitations"].([]any); len(l) != 1 {
			t.Errorf("invitations = %v, want 1", l)
		}
		// Only its Owner, and only to take people out.
		w.admin.refuse(http.MethodGet, "/api/members", "", http.StatusForbidden, "plan_required", "")
		w.admin.refuse(http.MethodDelete, "/api/invitations/"+strconv.FormatInt(id(inv["id"]), 10), "", http.StatusForbidden, "plan_required", "")
		w.owner.refuse(http.MethodPost, "/api/invitations", `{"email":"x@team.test","role":"member"}`, http.StatusForbidden, "plan_required", "")
		w.owner.call(http.MethodDelete, "/api/invitations/"+strconv.FormatInt(id(inv["id"]), 10), "", http.StatusNoContent)
		w.remove("member")
		w.remove("admin")
		w.covered(t)
	})
	t.Run("Pro, moving to Team", func(t *testing.T) {
		w := over(t, store.PlanPro, 0)
		if r := w.switchTo(monthlyFor2); r.status != http.StatusConflict || r.body.Error.Code != "downgrade_refused" {
			t.Errorf("too few seats = %d %s", r.status, r.raw)
		}
		if r := w.switchTo(yearlyFor3); r.status != http.StatusAccepted {
			t.Errorf("enough seats = %d %s", r.status, r.raw)
		}
		w.covered(t)
	})
	t.Run("Team, buying the seat", func(t *testing.T) {
		w := over(t, store.PlanTeam, 2)
		if r := w.switchTo(`{"plan":"team","interval":"month","seats":3}`); r.status != http.StatusAccepted {
			t.Errorf("change = %d %s", r.status, r.raw)
		}
		w.covered(t)
	})
	t.Run("Team, the next invitation buys all that is missing", func(t *testing.T) {
		w := over(t, store.PlanTeam, 2)
		if r := w.invite("fourth"); r.status != http.StatusCreated {
			t.Errorf("invitation = %d %s", r.status, r.raw)
		}
		w.covered(t)
	})
}

// A seat bought for an invitation whose answer was lost is given back; seats the Owner bought
// ahead are not, by an invitation that failed or by a check that was waiting when they chose.
func TestSeatsBoughtAheadStay(t *testing.T) {
	t.Run("the answer to a purchase is lost", func(t *testing.T) {
		w := newSeatWorld(t)
		w.svc.set(func(s *seatService) { s.lost = true })
		if r := w.invite("fourth"); r.status != http.StatusBadGateway || !strings.Contains(r.body.Error.Message, "nobody was invited") {
			t.Fatalf("invitation = %d %s", r.status, r.raw)
		}
		w.svc.set(func(s *seatService) { s.lost = false })
		w.seatWorker(t)
		if _, paid := w.svc.stands(); paid != 3 {
			t.Errorf("%d seats paid for, want the unused one given back", paid)
		}
	})
	t.Run("invitations refused within the seats", func(t *testing.T) {
		w := newSeatWorld(t)
		w.svc.set(func(s *seatService) { s.seats = 8 })
		w.report(t)
		if r := w.invite("admin"); r.body.Error.Code != "already_member" {
			t.Fatalf("invitation = %d %s", r.status, r.raw)
		}
		w.svc.set(func(s *seatService) { s.err = errLost })
		if r := w.invite("fourth"); r.body.Error.Code != "billing_error" {
			t.Fatalf("invitation = %d %s", r.status, r.raw)
		}
		w.svc.set(func(s *seatService) { s.err = nil })
		w.seatWorker(t)
		if _, paid := w.svc.stands(); paid != 8 {
			t.Errorf("%d seats paid for, want the Owner's 8", paid)
		}
	})
	t.Run("chosen while a freed seat waited", func(t *testing.T) {
		w := newSeatWorld(t)
		w.remove("member")
		if r := w.switchTo(`{"plan":"team","interval":"month","seats":6}`); r.status != http.StatusAccepted {
			t.Fatalf("change = %d %s", r.status, r.raw)
		}
		w.report(t)
		w.seatWorker(t)
		if _, paid := w.svc.stands(); paid != 6 {
			t.Errorf("%d seats paid for, want the 6 the Owner chose", paid)
		}
	})
}

// A workspace with more seats than the plan sells, as support may arrange, fills them, and gives
// none back that would leave a number the billing service does not sell.
func TestFillingSeatsAboveTheMost(t *testing.T) {
	svc := &seatService{plan: store.PlanTeam, interval: store.IntervalMonth, seats: 3}
	tw := newTeamWorldOf(t, func(ft *fakeTeam, fb *fakeBilling) []ext.Module {
		ms := sixSeatModules(ft, fb)
		ms[1].Billing.ChangePlan = svc.change
		return ms
	})
	w := seatWorld{teamWorld: tw, svc: svc}
	svc.set(func(s *seatService) { s.seats = 8 })
	w.report(t)
	for _, who := range []string{"d", "e", "f", "g", "h"} {
		if r := w.invite(who); r.status != http.StatusCreated {
			t.Fatalf("invitation of %s = %d %s", who, r.status, r.raw)
		}
	}
	svc.set(func(s *seatService) { s.asked = nil })
	if r := w.invite("i"); r.status != http.StatusConflict || r.body.Error.Code != "seat_limit" || !strings.Contains(r.body.Error.Message, "has 8 seats") {
		t.Errorf("ninth person = %d %s", r.status, r.raw)
	}
	w.remove("member")
	w.seatWorker(t)
	if len(svc.asked) != 0 {
		t.Errorf("asked for %+v, want nothing: 7 seats are not sold", svc.asked)
	}
	w.remove("admin")
	w.seatWorker(t)
	if _, paid := svc.stands(); paid != 6 {
		t.Errorf("%d seats paid for, want 6 once that many are used", paid)
	}
}
