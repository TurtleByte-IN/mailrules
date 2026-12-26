package api

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/TurtleByte-IN/mailrules/ext"
	"github.com/TurtleByte-IN/mailrules/internal/events"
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
	after          func()                 // runs once, when the next change is made and not answered yet
	err            error                  // every change is refused with it
	lost           bool                   // a change is made, and its answer lost
}

var errLost = errors.New("the billing service did not answer")

func (s *seatService) change(ctx context.Context, c ext.PlanChange) (int, error) {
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
		return 0, s.err
	}
	if ctx.Err() != nil {
		return 0, ctx.Err() // whoever asked is gone, and so is the change
	}
	seats := c.Seats
	switch c.SeatsOnly {
	case ext.SeatsAdded:
		if s.plan != store.PlanTeam {
			return 0, ext.ErrNotSoldBySeat
		}
		seats = max(s.seats, c.Seats)
	case ext.SeatsFreed:
		if s.plan != store.PlanTeam {
			return 0, nil
		}
		seats = min(s.seats, c.Seats)
		if slices.Contains(c.Kept, ext.SeatChoice{Record: "sub_t", Interval: s.interval, Seats: s.seats}) {
			seats = s.seats
		}
	default:
		if s.plan == c.Plan && s.interval == c.Interval && s.seats == c.Seats {
			return 0, ext.ErrSamePlan
		}
		s.plan, s.interval = c.Plan, c.Interval
	}
	s.bought += max(0, seats-s.seats)
	s.seats = seats
	if after := s.after; after != nil {
		s.after = nil
		s.mu.Unlock()
		after()
		s.mu.Lock()
	}
	if s.lost {
		return 0, errLost
	}
	return s.seats, nil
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
	w.reportAt(t, time.Time{})
}

// reportAt is report, of the moment at (ext.Plan.At), zero when it is not known.
func (w seatWorld) reportAt(t *testing.T, at time.Time) {
	t.Helper()
	w.svc.mu.Lock()
	p := storedPlan(ext.Plan{At: at, Plan: w.svc.plan, Interval: w.svc.interval, Status: store.StatusActive, Record: "sub_t", Seats: w.svc.seats})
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
		err := LowerSeats(st, w.modules, w.owner.turns)(t.Context(), c.TenantID, now, func(c store.SeatCheck, err error) error {
			if err != nil {
				return err
			}
			return st.SeatCheckDone(t.Context(), c)
		})
		if err != nil {
			t.Error(err)
		}
	}
}

// lowerOnly is LowerSeats without settling the check.
func lowerOnly(st *store.Store, modules []ext.Module, turns *SeatTurns) func(ctx context.Context, tenantID int64, now time.Time) error {
	lower := LowerSeats(st, modules, turns)
	return func(ctx context.Context, tenantID int64, now time.Time) error {
		return lower(ctx, tenantID, now, func(_ store.SeatCheck, err error) error { return err })
	}
}

// tryLower is the seat worker's try while the billing service is out of reach: the check stays.
func (w seatWorld) tryLower(t *testing.T) {
	t.Helper()
	if err := lowerOnly(w.owner.st, w.modules, w.owner.turns)(t.Context(), w.tenant, w.owner.ck.t); err == nil {
		t.Fatal("the billing service is out of reach, and the check was handled")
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

// invitation is the id of the invitation of who that waits.
func (w seatWorld) invitation(t *testing.T, who string) int64 {
	t.Helper()
	list, err := w.owner.st.Invitations(t.Context(), w.tenant, w.owner.ck.t.Unix())
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range list {
		if v.Email == who+"@team.test" {
			return v.ID
		}
	}
	t.Fatalf("no invitation of %s", who)
	return 0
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
	t := w.owner.t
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
	return func() {
		t.Helper()
		select {
		case <-done:
		case <-time.After(20 * time.Second):
			t.Fatal("what was to happen beside a change did not end: no change was asked for, or it is stuck")
		}
	}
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

// join signs in someone without an invitation and returns where that sent them: "/" when they joined.
func (w seatWorld) join(who string) string {
	q := url.Values{"sub": {"user_" + who}, "email": {who + "@team.test"}, "org": {"org_team"}}
	return w.owner.browser().do(http.MethodGet, teamStart+"?"+q.Encode(), "").header.Get("Location")
}

const seatsFull = "/?signin_error=" + ext.SignInSeatsFull

// Someone joins without an invitation at the moment of a plan change or a freed seat (MAI-405):
// whichever is second counts the first.
func TestJoiningBesideAChangeOfSeats(t *testing.T) {
	joinedAs := func(t *testing.T, w seatWorld, got, want string, paid int) {
		t.Helper()
		if got != want {
			t.Errorf("joining led to %q, want %q", got, want)
		}
		w.covered(t)
		if _, now := w.svc.stands(); now != paid || w.svc.bought != 0 {
			t.Errorf("%d seats paid for, %d bought; want %d and none", now, w.svc.bought, paid)
		}
	}
	for _, reported := range []bool{false, true} {
		t.Run(fmt.Sprintf("the Owner takes fewer seats, reported at once: %v", reported), func(t *testing.T) {
			w := newSeatWorld(t)
			w.remove("member") // two people on 3 seats
			var to string
			wait := w.beside(func() { to = w.join("new") })
			if reported {
				w.svc.set(func(s *seatService) { s.after = func() { w.report(t) } })
			}
			if r := w.switchTo(monthlyFor2); r.status != http.StatusAccepted {
				t.Fatalf("change = %d %s", r.status, r.raw)
			}
			wait()
			joinedAs(t, w, to, seatsFull, 2)
		})
	}
	t.Run("a freed seat is given back", func(t *testing.T) {
		w := newSeatWorld(t)
		w.remove("member")
		var to string
		wait := w.beside(func() { to = w.join("new") })
		w.seatWorker(t)
		wait()
		joinedAs(t, w, to, seatsFull, 2)
	})
	t.Run("joining before the freed seat is given back", func(t *testing.T) {
		w := newSeatWorld(t)
		w.remove("member")
		to := w.join("new")
		w.seatWorker(t)
		joinedAs(t, w, to, "/", 3)
	})
	t.Run("the change is refused", func(t *testing.T) {
		w := newSeatWorld(t)
		w.remove("member")
		w.svc.set(func(s *seatService) { s.err = ext.ErrPaymentDue })
		var to string
		wait := w.beside(func() { to = w.join("new") })
		w.switchTo(monthlyFor2)
		wait()
		joinedAs(t, w, to, "/", 3)
	})
	// Those who take no seat wait for nobody.
	t.Run("a member and someone invited sign in", func(t *testing.T) {
		w := newSeatWorld(t)
		w.remove("member")
		if r := w.invite("third"); r.status != http.StatusCreated {
			t.Fatalf("invitation = %d %s", r.status, r.raw)
		}
		end, err := w.owner.turns.take(t.Context(), w.tenant)
		if err != nil {
			t.Fatal(err)
		}
		defer end()
		signedIn := make(chan [2]string, 1)
		go func() { signedIn <- [2]string{w.join("a"), w.join("third")} }()
		select {
		case to := <-signedIn:
			if to != [2]string{"/", "/"} {
				t.Errorf("signing in led to %q", to)
			}
		case <-time.After(20 * time.Second):
			t.Error("signing in waits for a change of seats")
		}
	})
}

// The answer to an Owner's change is lost, and someone joins without an invitation before the change
// is reported (MAI-448): they are held to the seats the Owner asked for, until it is known.
func TestJoiningAfterALostAnswer(t *testing.T) {
	for _, c := range []struct {
		name, choice string
		answer       func(*seatService)
		status       int
		then         func(t *testing.T, w seatWorld) // before they join
		to           string
	}{
		{"fewer seats, made", monthlyFor2, func(s *seatService) { s.lost = true }, http.StatusServiceUnavailable, nil, seatsFull},
		{"fewer seats, not made", monthlyFor2, func(s *seatService) { s.err = errLost }, http.StatusServiceUnavailable, nil, seatsFull},
		{"fewer seats, not made, and reported", monthlyFor2, func(s *seatService) { s.err = errLost }, http.StatusServiceUnavailable, func(t *testing.T, w seatWorld) {
			w.reportAt(t, w.owner.ck.t.Add(time.Second))
		}, "/"},
		{"fewer seats, not made, an hour later", monthlyFor2, func(s *seatService) { s.err = errLost }, http.StatusServiceUnavailable, func(_ *testing.T, w seatWorld) {
			w.owner.ck.t = w.owner.ck.t.Add(store.AskedFor)
		}, "/"},
		{"fewer seats, refused", monthlyFor2, func(s *seatService) { s.err = ext.ErrPaymentDue }, http.StatusConflict, nil, "/"},
		{"as many seats, made", yearlyFor3, func(s *seatService) { s.lost = true }, http.StatusServiceUnavailable, nil, "/"},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := newSeatWorld(t)
			w.remove("member") // two people on 3 seats
			w.svc.set(c.answer)
			if r := w.switchTo(c.choice); r.status != c.status {
				t.Fatalf("change = %d %s, want %d", r.status, r.raw, c.status)
			}
			w.svc.set(func(s *seatService) { s.lost, s.err = false, nil })
			if c.then != nil {
				c.then(t, w)
			}
			if to := w.join("new"); to != c.to {
				t.Errorf("joining led to %q, want %q", to, c.to)
			}
			w.covered(t)
		})
	}
	t.Run("a move to Pro, made", func(t *testing.T) {
		w := newSeatWorld(t)
		w.remove("member")
		w.remove("admin")
		w.svc.set(func(s *seatService) { s.lost = true })
		if r := w.switchTo(toPro); r.status != http.StatusServiceUnavailable {
			t.Fatalf("change = %d %s", r.status, r.raw)
		}
		if to := w.join("new"); to != seatsFull {
			t.Errorf("joining led to %q, want %q", to, seatsFull)
		}
		w.covered(t)
	})
	// More seats asked for are none until the billing service says so.
	t.Run("more seats, not made", func(t *testing.T) {
		w := newSeatWorld(t) // three people on 3 seats
		w.svc.set(func(s *seatService) { s.err = errLost })
		if r := w.switchTo(`{"plan":"team","interval":"month","seats":4}`); r.status != http.StatusServiceUnavailable {
			t.Fatalf("change = %d %s", r.status, r.raw)
		}
		if to := w.join("new"); to != seatsFull {
			t.Errorf("joining led to %q, want %q", to, seatsFull)
		}
		w.covered(t)
	})
	// A plan asked for that has no limit of people does not lift the one of the plan it is on.
	t.Run("a move to a plan without a limit, not made", func(t *testing.T) {
		w := newSeatWorld(t)
		plans := billingOf(w.modules).Plans
		pro := plans[store.PlanPro]
		pro.Limits.Seats = ext.NoLimit
		plans[store.PlanPro] = pro
		w.svc.set(func(s *seatService) { s.err = errLost })
		if r := w.switchTo(toPro); r.status != http.StatusServiceUnavailable {
			t.Fatalf("change = %d %s", r.status, r.raw)
		}
		if to := w.join("new"); to != seatsFull {
			t.Errorf("joining led to %q, want %q", to, seatsFull)
		}
		w.covered(t)
	})
	// The billing service agreed to fewer seats, and to one more since: that one is there to take.
	t.Run("fewer seats, agreed to, and a seat bought since", func(t *testing.T) {
		w := newSeatWorld(t)
		w.remove("member")
		if r := w.switchTo(monthlyFor2); r.status != http.StatusAccepted {
			t.Fatalf("change = %d %s", r.status, r.raw)
		}
		if r := w.invite("third"); r.status != http.StatusCreated {
			t.Fatalf("invitation = %d %s", r.status, r.raw)
		}
		w.owner.call(http.MethodDelete, "/api/invitations/"+strconv.FormatInt(w.invitation(t, "third"), 10), "", http.StatusNoContent)
		if to := w.join("new"); to != "/" {
			t.Errorf("joining led to %q, want %q", to, "/")
		}
		w.covered(t)
	})
	// An invitation asks the billing service, and buys the seat that is missing.
	t.Run("with an invitation", func(t *testing.T) {
		w := newSeatWorld(t)
		w.remove("member")
		w.svc.set(func(s *seatService) { s.lost = true })
		w.switchTo(monthlyFor2)
		w.svc.set(func(s *seatService) { s.lost = false })
		if r := w.invite("new"); r.status != http.StatusCreated {
			t.Fatalf("invitation = %d %s", r.status, r.raw)
		}
		if to := w.join("new"); to != "/" {
			t.Errorf("joining led to %q", to)
		}
		w.covered(t)
	})
}

// The seat worker asks for a freed seat to be given back and the answer is lost, and someone joins
// without an invitation before the subscription is reported (MAI-457): they are held to the seats asked
// for, until it is known. A seat that was not asked about, or was clearly refused, is there to take.
func TestJoiningAfterAFreedSeatsLostAnswer(t *testing.T) {
	try := func(t *testing.T, w seatWorld, answer func(*seatService)) error {
		t.Helper()
		w.svc.set(answer)
		err := lowerOnly(w.owner.st, w.modules, w.owner.turns)(t.Context(), w.tenant, w.owner.ck.t)
		w.svc.set(func(s *seatService) { s.lost, s.err = false, nil })
		return err
	}
	made := func(s *seatService) { s.lost = true }
	notMade := func(s *seatService) { s.err = errLost }
	for _, c := range []struct {
		name string
		do   func(t *testing.T, w seatWorld) // the freed seat waits to be given back
		to   string
	}{
		{"not asked about yet", func(*testing.T, seatWorld) {}, "/"},
		{"made", func(t *testing.T, w seatWorld) { _ = try(t, w, made) }, seatsFull},
		{"not made", func(t *testing.T, w seatWorld) { _ = try(t, w, notMade) }, seatsFull},
		{"made, and reported", func(t *testing.T, w seatWorld) {
			_ = try(t, w, made)
			w.reportAt(t, w.owner.ck.t.Add(time.Minute))
		}, seatsFull},
		{"not made, and reported", func(t *testing.T, w seatWorld) {
			_ = try(t, w, notMade)
			w.reportAt(t, w.owner.ck.t.Add(time.Minute))
		}, "/"},
		{"made, and a report from before", func(t *testing.T, w seatWorld) {
			w.svc.set(func(s *seatService) {
				s.during = func(ext.PlanChange) { w.reportAt(t, w.owner.ck.t.Add(-time.Second)) }
			})
			_ = try(t, w, made)
		}, seatsFull},
		{"not made, an hour later", func(t *testing.T, w seatWorld) {
			_ = try(t, w, notMade)
			w.owner.ck.t = w.owner.ck.t.Add(store.AskedFor + time.Minute)
		}, "/"},
		{"made, and the next answer comes", func(t *testing.T, w seatWorld) {
			_ = try(t, w, made)
			w.seatWorker(t)
		}, seatsFull},
		// The first may have been made: only an answer about the seats, or a report, says so.
		{"made, and the next try refused", func(t *testing.T, w seatWorld) {
			_ = try(t, w, made)
			_ = try(t, w, func(s *seatService) { s.err = ext.ErrPaymentDue })
		}, seatsFull},
		{"refused, a payment is due", func(t *testing.T, w seatWorld) {
			_ = try(t, w, func(s *seatService) { s.err = ext.ErrPaymentDue })
		}, "/"},
		{"refused, about to renew", func(t *testing.T, w seatWorld) {
			_ = try(t, w, func(s *seatService) { s.err = ext.ErrRenewing })
		}, "/"},
		{"refused, cancelled", func(t *testing.T, w seatWorld) {
			_ = try(t, w, func(s *seatService) { s.err = ext.ErrCancellationScheduled })
		}, "/"},
		// An invitation asks the billing service, which has the seat bought again.
		{"made, and a seat bought since", func(t *testing.T, w seatWorld) {
			_ = try(t, w, made)
			if r := w.invite("third"); r.status != http.StatusCreated {
				t.Fatalf("invitation = %d %s", r.status, r.raw)
			}
			w.owner.call(http.MethodDelete, "/api/invitations/"+strconv.FormatInt(w.invitation(t, "third"), 10), "", http.StatusNoContent)
		}, "/"},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := newSeatWorld(t)
			w.remove("member") // two people on 3 seats
			c.do(t, w)
			if to := w.join("new"); to != c.to {
				t.Errorf("joining led to %q, want %q", to, c.to)
			}
			w.covered(t)
		})
	}
	// Someone who joins while the answer is on its way waits for it, and finds it lost.
	t.Run("beside it", func(t *testing.T) {
		w := newSeatWorld(t)
		w.remove("member")
		var to string
		wait := w.beside(func() { to = w.join("new") })
		if err := try(t, w, made); !errors.Is(err, errLost) {
			t.Fatalf("the seat worker = %v, want the answer lost", err)
		}
		wait()
		if to != seatsFull {
			t.Errorf("joining led to %q, want %q", to, seatsFull)
		}
		w.covered(t)
	})
	// The worker waited for its turn while a change was made: the report of that change is older than
	// what the worker asks for after it, and settles nothing of it.
	t.Run("after a long wait for the turn", func(t *testing.T) {
		w := newSeatWorld(t)
		w.remove("member")
		end, err := w.owner.turns.take(t.Context(), w.tenant)
		if err != nil {
			t.Fatal(err)
		}
		w.svc.set(made)
		ctx := &toldDone{Context: t.Context(), asked: make(chan struct{})}
		done := make(chan error, 1)
		go func() {
			done <- lowerOnly(w.owner.st, w.modules, w.owner.turns)(ctx, w.tenant, w.owner.ck.t)
		}()
		<-ctx.asked // it waits
		time.Sleep(10 * time.Millisecond)
		end()
		if err := <-done; !errors.Is(err, errLost) {
			t.Fatalf("the seat worker = %v, want the answer lost", err)
		}
		w.svc.set(func(s *seatService) { s.seats, s.lost = 3, false }) // as it was then
		w.reportAt(t, w.owner.ck.t.Add(5*time.Millisecond))
		w.svc.set(func(s *seatService) { s.seats = 2 })
		if to := w.join("new"); to != seatsFull {
			t.Errorf("joining led to %q, want %q", to, seatsFull)
		}
		w.covered(t)
	})
}

// toldDone tells when it is first asked for what ends it: whoever does waits from then on.
type toldDone struct {
	context.Context
	once  sync.Once
	asked chan struct{}
}

func (c *toldDone) Done() <-chan struct{} {
	c.once.Do(func() { close(c.asked) })
	return c.Context.Done()
}

// It is written down that a freed seat is asked to be given back before the billing service is asked,
// for a daemon that stops before the answer; if it cannot be, the service is not asked.
func TestFreedSeatIsWrittenDownFirst(t *testing.T) {
	asked := func(t *testing.T, w seatWorld) []store.PlanAsked {
		t.Helper()
		p, err := w.owner.st.MailboxPlan(t.Context(), w.tenant, w.owner.ck.t.Unix())
		if err != nil {
			t.Fatal(err)
		}
		return p.Asked
	}
	t.Run("written first, and settled by the answer", func(t *testing.T) {
		w := newSeatWorld(t)
		w.remove("member")
		var during []store.PlanAsked
		w.svc.set(func(s *seatService) { s.during = func(ext.PlanChange) { during = asked(t, w) } })
		w.seatWorker(t)
		if len(during) != 1 || during[0].Seats != 2 || during[0].Plan != store.PlanTeam || !during[0].Freed || during[0].Agreed {
			t.Errorf("asked for while the billing service is asked: %+v, want the 2 seats", during)
		}
		if after := asked(t, w); len(after) != 0 {
			t.Errorf("asked for once it answered: %+v, want none", after)
		}
	})
	t.Run("not written", func(t *testing.T) {
		w := newSeatWorld(t)
		w.remove("member")
		if _, err := w.owner.db.ExecContext(t.Context(), `ALTER TABLE plans ADD COLUMN refuse INTEGER DEFAULT 0 CHECK (refuse = 1 OR asked = '')`); err != nil {
			t.Fatal(err)
		}
		before := len(w.svc.asked)
		w.tryLower(t)
		if len(w.svc.asked) != before {
			t.Error("the billing service was asked")
		}
	})
}

// onRead does before once, when the body is first read.
type onRead struct {
	io.ReadCloser
	before func()
}

func (b *onRead) Read(p []byte) (int, error) {
	if b.before != nil {
		b.before()
		b.before = nil
	}
	return b.ReadCloser.Read(p)
}

// An Owner's change of plan waits for its turn, and they stop being one meanwhile (MAI-449): the
// billing service is asked for nothing.
func TestPlanChangeByAFormerOwner(t *testing.T) {
	for _, c := range []struct {
		name string
		lose func(t *testing.T, w seatWorld) error
	}{
		{"made an Admin", func(t *testing.T, w seatWorld) error {
			return w.owner.st.SetRole(t.Context(), w.tenant, w.ids["admin"], w.ids["owner"], store.RoleAdmin, w.owner.ck.t.Unix())
		}},
		{"removed", func(t *testing.T, w seatWorld) error {
			_, err := w.owner.st.RemoveMember(t.Context(), testProvider, "user_o", w.owner.ck.t.Unix())
			return err
		}},
		{"being removed", func(t *testing.T, w seatWorld) error {
			_, err := w.owner.st.StartRemoval(t.Context(), w.tenant, w.ids["admin"], w.ids["owner"], w.owner.ck.t.Unix())
			return err
		}},
		{"still an Owner", func(*testing.T, seatWorld) error { return nil }},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := newSeatWorld(t)
			if err := w.owner.st.SetRole(t.Context(), w.tenant, w.ids["owner"], w.ids["admin"], store.RoleOwner, w.owner.ck.t.Unix()); err != nil {
				t.Fatal(err)
			}
			end, err := w.owner.turns.take(t.Context(), w.tenant)
			if err != nil {
				t.Fatal(err)
			}
			h, reading := w.owner.h, make(chan struct{})
			w.owner.h = http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
				// The body is read once they were let in as an Owner, and before the turn.
				r.Body = &onRead{r.Body, func() { close(reading) }}
				h.ServeHTTP(rw, r)
			})
			changed := make(chan reply, 1)
			go func() { changed <- w.switchTo(yearlyFor3) }()
			<-reading
			err = c.lose(t, w)
			end()
			r := <-changed
			if err != nil {
				t.Fatal(err)
			}
			if c.name == "still an Owner" {
				if r.status != http.StatusAccepted || len(w.svc.asked) != 1 {
					t.Errorf("change = %d %s, asked for %v", r.status, r.raw, w.svc.asked)
				}
				return
			}
			if r.status != http.StatusForbidden || r.body.Error.Code != "role_required" || len(w.svc.asked) != 0 {
				t.Errorf("change = %d %s, asked for %v; want 403 role_required and nothing", r.status, r.raw, w.svc.asked)
			}
		})
	}
}

// An Owner who is leaving the team manages no plan while another Owner stays (MAI-459); the only one
// who stays, and all of them when nobody does, manages it as before.
func TestPlanOfALeavingOwner(t *testing.T) {
	const (
		removed  = "You are being removed from this team, so you can't manage its plan and billing. Ask another Owner."
		deleting = "Your account is being deleted, so you can't manage the plan and billing. Ask another Owner."
	)
	for _, c := range []struct {
		name  string
		leave func(t *testing.T, w seatWorld, start func(by, who string) store.Leaving)
		want  string // the refusal of the first Owner; "" = none
	}{
		{"removed", func(_ *testing.T, _ seatWorld, start func(by, who string) store.Leaving) { start("admin", "owner") }, removed},
		{"deleting their account", func(_ *testing.T, _ seatWorld, start func(by, who string) store.Leaving) { start("owner", "owner") }, deleting},
		{"both", func(_ *testing.T, _ seatWorld, start func(by, who string) store.Leaving) {
			start("owner", "owner")
			start("admin", "owner")
		}, removed},
		{"deleting their account while someone else is removed", func(_ *testing.T, _ seatWorld, start func(by, who string) store.Leaving) {
			start("owner", "owner")
			start("admin", "member")
		}, deleting},
		{"they stay after all", func(t *testing.T, w seatWorld, start func(by, who string) store.Leaving) {
			if err := w.owner.st.StopLeaving(t.Context(), start("admin", "owner")); err != nil {
				t.Fatal(err)
			}
		}, ""},
		{"the other is leaving", func(_ *testing.T, _ seatWorld, start func(by, who string) store.Leaving) { start("owner", "admin") }, ""},
		{"the other went meanwhile", func(t *testing.T, w seatWorld, start func(by, who string) store.Leaving) {
			start("admin", "owner")
			// The next Owner is made at once, so there is one to ask only until they step down.
			if _, err := w.owner.db.ExecContext(t.Context(), `UPDATE users SET role = 'admin' WHERE id = ?`, w.ids["admin"]); err != nil {
				t.Fatal(err)
			}
		}, ""},
		{"a mark that cannot be read", func(t *testing.T, w seatWorld, start func(by, who string) store.Leaving) {
			start("admin", "owner")
			if _, err := w.owner.db.ExecContext(t.Context(), `INSERT INTO settings (tenant_id, key, value) VALUES (?, 'leaving.x', 'x')`, w.tenant); err != nil {
				t.Fatal(err)
			}
		}, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := newSeatWorld(t)
			now := w.owner.ck.t.Unix()
			if err := w.owner.st.SetRole(t.Context(), w.tenant, w.ids["owner"], w.ids["admin"], store.RoleOwner, now); err != nil {
				t.Fatal(err)
			}
			c.leave(t, w, func(by, who string) store.Leaving {
				t.Helper()
				start := func() (store.Leaving, error) {
					return w.owner.st.StartRemoval(t.Context(), w.tenant, w.ids[by], w.ids[who], now)
				}
				if by == who {
					start = func() (store.Leaving, error) { return w.owner.st.StartLeaving(t.Context(), w.tenant, w.ids[who], now) }
				}
				l, err := start()
				if err != nil {
					t.Fatal(err)
				}
				return l
			})
			for _, call := range []struct{ method, path, body string }{
				{http.MethodPost, "/api/plan/checkout", `{"plan":"team","interval":"month","seats":3}`},
				{http.MethodPost, "/api/plan/change", yearlyFor3},
				{http.MethodPost, "/api/plan/change", `{"plan":"team","interval":"month","seats":4}`},
				{http.MethodGet, "/api/plan/portal", ""},
				{http.MethodPost, "/api/plan/company-sign-in", `{"add_on":true}`},
			} {
				r := w.owner.do(call.method, call.path, call.body)
				if refused := r.status == http.StatusForbidden; refused != (c.want != "") || refused && (r.body.Error.Code != "role_required" || r.body.Error.Message != c.want) {
					t.Errorf("%s %s = %d %s, want refused with %q", call.path, call.body, r.status, r.raw, c.want)
				}
			}
			if asked := len(w.svc.asked) + len(w.fb.checkouts) + len(w.fb.addOns); (asked > 0) != (c.want == "") {
				t.Errorf("the billing service was asked for %d things", asked)
			}
			if r := w.owner.do(http.MethodGet, "/api/plan", ""); r.status != http.StatusOK {
				t.Errorf("seeing the plan = %d %s", r.status, r.raw)
			}
			if c.want != "" { // the one to ask
				if r := w.admin.do(http.MethodPost, "/api/plan/change", yearlyFor3); r.status != http.StatusAccepted {
					t.Errorf("the other Owner's change = %d %s", r.status, r.raw)
				}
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
		if r := w.invite("fourth"); r.status != statusUpstream || !strings.Contains(r.body.Error.Message, "nobody was invited") {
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
		w.svc.set(func(s *seatService) { s.err = ext.ErrPaymentDue })
		if r := w.invite("fourth"); r.body.Error.Code != "payment_due" {
			t.Fatalf("invitation = %d %s", r.status, r.raw)
		}
		w.svc.set(func(s *seatService) { s.err = nil })
		w.seatWorker(t)
		if _, paid := w.svc.stands(); paid != 8 {
			t.Errorf("%d seats paid for, want the Owner's 8", paid)
		}
	})
	// The billing service was out of reach for the freed seat, and reports the Owner's choice
	// before it answers it, or after.
	for _, order := range []string{"before", "after"} {
		t.Run("chosen while a freed seat waited, reported "+order+" the answer", func(t *testing.T) {
			w := newSeatWorld(t)
			w.remove("member")
			w.svc.set(func(s *seatService) { s.err = errLost })
			w.tryLower(t)
			w.svc.set(func(s *seatService) {
				s.err = nil
				if order == "before" {
					s.after = func() { w.report(t) }
				}
			})
			if r := w.switchTo(`{"plan":"team","interval":"month","seats":8}`); r.status != http.StatusAccepted {
				t.Fatalf("change = %d %s", r.status, r.raw)
			}
			if order == "after" {
				w.report(t)
			}
			w.seatWorker(t)
			if _, paid := w.svc.stands(); paid != 8 {
				t.Errorf("%d seats paid for, want the 8 the Owner chose", paid)
			}
		})
	}
	t.Run("a seat freed while the choice was made is still given back", func(t *testing.T) {
		w := newSeatWorld(t)
		w.remove("member")
		w.svc.set(func(s *seatService) { s.after = func() { w.remove("admin") } })
		if r := w.switchTo(`{"plan":"team","interval":"month","seats":6}`); r.status != http.StatusAccepted {
			t.Fatalf("change = %d %s", r.status, r.raw)
		}
		w.report(t)
		w.seatWorker(t)
		if _, paid := w.svc.stands(); paid != 2 {
			t.Errorf("%d seats paid for, want 2", paid)
		}
	})
	// The worker read the check and waits for its turn while the Owner's choice settles it.
	t.Run("chosen while the worker waited for its turn", func(t *testing.T) {
		w := newSeatWorld(t)
		w.remove("member")
		wait := w.beside(func() { w.seatWorker(t) })
		if r := w.switchTo(`{"plan":"team","interval":"month","seats":6}`); r.status != http.StatusAccepted {
			t.Fatalf("change = %d %s", r.status, r.raw)
		}
		wait()
		if _, paid := w.svc.stands(); paid != 6 || len(w.svc.asked) != 1 {
			t.Errorf("%d seats paid for after %d changes, want the 6 the Owner chose and nothing else asked", paid, len(w.svc.asked))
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
	for name, remove := range map[string]func(*testing.T, seatWorld, string){
		"removed at once":        func(_ *testing.T, w seatWorld, role string) { w.remove(role) },
		"removal finished later": func(t *testing.T, w seatWorld, role string) { w.finishLater(t, role) },
	} {
		t.Run(name, func(t *testing.T) {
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
			remove(t, w, "member")
			w.seatWorker(t)
			if len(svc.asked) != 0 {
				t.Errorf("asked for %+v, want nothing: 7 seats are not sold", svc.asked)
			}
			// Reported as 6 by an old report: the 8 the billing service last spoke of still count.
			svc.set(func(s *seatService) { s.seats = 6 })
			w.reportAt(t, w.owner.ck.t.Add(-time.Second))
			svc.set(func(s *seatService) { s.seats = 8 })
			if r := w.invite("i"); r.status != http.StatusCreated {
				t.Errorf("eighth person, on 8 seats agreed to and 6 reported = %d %s", r.status, r.raw)
			}
			svc.set(func(s *seatService) { s.asked = nil })
			if r := w.owner.do(http.MethodDelete, "/api/invitations/"+strconv.FormatInt(w.invitation(t, "i"), 10), ""); r.status != http.StatusNoContent {
				t.Fatalf("revoke = %d %s", r.status, r.raw)
			}
			remove(t, w, "admin")
			w.seatWorker(t)
			if _, paid := svc.stands(); paid != 6 {
				t.Errorf("%d seats paid for, want 6 once that many are used", paid)
			}
		})
	}
}

// A team on 8 seats where the plan sells 6 may keep its 8 at the other interval (MAI-380), but the
// number it has is the one it has when its change gets its turn (MAI-396): not the 8 reported when
// the seat worker is just giving two of them back, and the 8 agreed to when an old report says 6.
func TestKeptSeatsAreThoseOfTheTurn(t *testing.T) {
	const keep8 = `{"plan":"team","interval":"year","seats":8}`
	svc := &seatService{plan: store.PlanTeam, interval: store.IntervalMonth, seats: 3}
	w := seatWorld{svc: svc, teamWorld: newTeamWorldOf(t, func(ft *fakeTeam, fb *fakeBilling) []ext.Module {
		ms := sixSeatModules(ft, fb)
		ms[1].Billing.ChangePlan = svc.change
		return ms
	})}
	svc.set(func(s *seatService) { s.seats = 8 })
	w.report(t)
	for _, who := range []string{"d", "e", "f"} {
		if r := w.invite(who); r.status != http.StatusCreated {
			t.Fatalf("invitation of %s = %d %s", who, r.status, r.raw)
		}
	}
	if err := w.owner.st.QueueSeatCheck(t.Context(), w.tenant, w.owner.ck.t.Unix()); err != nil {
		t.Fatal(err)
	}
	svc.set(func(s *seatService) { s.bought = 0 })
	var r reply
	wait := w.beside(func() { r = w.switchTo(keep8) })
	w.seatWorker(t) // 8 to 6, not reported yet
	wait()
	if r.status != http.StatusBadRequest || r.body.Error.Message != "Choose from 2 to 6 seats. For more, write to support@mailrules.app." {
		t.Errorf("keeping 8 seats just after two went back = %d %s", r.status, r.raw)
	}
	if plan, paid := svc.stands(); plan != store.PlanTeam || paid != 6 || svc.bought != 0 || svc.interval != store.IntervalMonth {
		t.Errorf("%s, %s, %d seats paid for, %d bought; want 6 monthly and none bought", plan, svc.interval, paid, svc.bought)
	}

	// Support gives them back, and an old report of 6 comes after the 8 were agreed to.
	svc.set(func(s *seatService) { s.seats = 8 })
	w.report(t)
	if r := w.invite("g"); r.status != http.StatusCreated {
		t.Fatalf("seventh person = %d %s", r.status, r.raw)
	}
	svc.set(func(s *seatService) { s.seats = 6 })
	w.reportAt(t, w.owner.ck.t.Add(-time.Second))
	svc.set(func(s *seatService) { s.seats = 8 })
	if r := w.switchTo(`{"plan":"team","interval":"year","seats":9}`); !strings.Contains(r.body.Error.Message, "or keep the 8 you have") {
		t.Errorf("9 seats = %d %s", r.status, r.raw)
	}
	if r := w.switchTo(keep8); r.status != http.StatusAccepted || svc.interval != store.IntervalYear || svc.seats != 8 {
		t.Errorf("keeping 8 seats = %d %s, at the billing service %s %d", r.status, r.raw, svc.interval, svc.seats)
	}
}

// A team on 8 seats where the plan sells 6 keeps them at the other interval while a freed seat
// still waits to be given back: it could not choose 8 again, so they are not lowered for that seat,
// but are for one freed later (MAI-420). Seats it could choose again, up to the most the plan sells,
// go back as ever. A seat is freed by a member who leaves while the billing service is out of reach,
// or by an invitation that expired, which only the hourly clean-up may notice after the change.
func TestKeptSeatsOutliveASeatFreedBefore(t *testing.T) {
	for _, c := range []struct {
		name         string
		seats, after int
		expired      bool
	}{
		{"more than are sold, someone left", 8, 8, false},
		{"the most sold, someone left", 6, 2, false},
		{"fewer, someone left", 4, 2, false},
		{"more than are sold, an invitation expired", 8, 8, true},
		{"the most sold, an invitation expired", 6, 3, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			svc := &seatService{plan: store.PlanTeam, interval: store.IntervalMonth, seats: 3}
			w := seatWorld{svc: svc, teamWorld: newTeamWorldOf(t, func(ft *fakeTeam, fb *fakeBilling) []ext.Module {
				ms := sixSeatModules(ft, fb)
				ms[1].Billing.ChangePlan = svc.change
				return ms
			})}
			svc.set(func(s *seatService) { s.seats = c.seats })
			w.report(t)
			if c.expired {
				if r := w.invite("d"); r.status != http.StatusCreated {
					t.Fatalf("invitation = %d %s", r.status, r.raw)
				}
				w.owner.ck.t = w.owner.ck.t.Add((store.InvitationDays*24 + 1) * time.Hour)
			} else {
				svc.set(func(s *seatService) { s.err = errLost })
				w.remove("member")
				w.tryLower(t)
				svc.set(func(s *seatService) { s.err = nil })
			}
			if r := w.switchTo(`{"plan":"team","interval":"year","seats":` + strconv.Itoa(c.seats) + `}`); r.status != http.StatusAccepted {
				t.Fatalf("keeping %d seats = %d %s", c.seats, r.status, r.raw)
			}
			if _, _, err := w.owner.st.Retain(t.Context(), w.tenant, w.owner.ck.t.Unix(), 30); err != nil {
				t.Fatal(err)
			}
			w.seatWorker(t)
			if _, paid := svc.stands(); paid != c.after {
				t.Errorf("%d seats paid for after the seat worker, want %d", paid, c.after)
			}
			w.report(t)
			if c.expired {
				w.remove("member")
			}
			w.remove("admin")
			w.seatWorker(t)
			if _, paid := svc.stands(); paid != 2 {
				t.Errorf("%d seats paid for once a seat was freed after the change, want 2", paid)
			}
		})
	}
}

// The billing service does not sell the extra seats an Owner keeps at the other interval, and the
// Owner is told to write to support to keep them: a seat freed before does not lower them meanwhile,
// at either interval and however often it is tried, and one freed later does (MAI-425).
func TestExtraSeatsStayWhenTheSwitchIsNotSold(t *testing.T) {
	for _, c := range []struct{ has, asks string }{{store.IntervalMonth, store.IntervalYear}, {store.IntervalYear, store.IntervalMonth}} {
		for _, later := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s to %s, a seat freed later %t", c.has, c.asks, later), func(t *testing.T) {
				svc := &seatService{plan: store.PlanTeam, interval: c.has, seats: 8}
				w := seatWorld{svc: svc, teamWorld: newTeamWorldOf(t, func(ft *fakeTeam, fb *fakeBilling) []ext.Module {
					ms := sixSeatModules(ft, fb)
					ms[1].Billing.ChangePlan = svc.change
					return ms
				})}
				svc.set(func(s *seatService) { s.plan, s.interval, s.seats = store.PlanTeam, c.has, 8 })
				w.report(t)
				svc.set(func(s *seatService) { s.err = errLost })
				w.remove("member")
				w.tryLower(t)
				svc.set(func(s *seatService) { s.err = ext.ErrSeatsNotSold })
				for range 2 {
					if r := w.switchTo(`{"plan":"team","interval":"` + c.asks + `","seats":8}`); r.status != http.StatusConflict || r.body.Error.Code != "seats_not_sold" {
						t.Fatalf("switch = %d %s, want 409 seats_not_sold", r.status, r.raw)
					}
				}
				svc.set(func(s *seatService) { s.err = nil })
				want := 8
				if later {
					w.remove("admin")
					want = 2
				}
				w.seatWorker(t)
				if _, paid := svc.stands(); paid != want {
					t.Errorf("%d seats paid for after the seat worker, want %d", paid, want)
				}
				if _, err := w.owner.st.SeatCheck(t.Context(), w.tenant); !errors.Is(err, store.ErrNotFound) {
					t.Errorf("the check is still there: %v", err)
				}
			})
		}
	}
}

// A browser that is slow to send its change does not hold the team's turn: others may invite.
func TestSlowChangeDoesNotHoldTheTurn(t *testing.T) {
	w := newSeatWorld(t)
	body, send := io.Pipe()
	reading, done := make(chan struct{}), make(chan int, 1)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/plan/change", nil)
	req.Body = readTold{body, sync.OnceFunc(func() { close(reading) })}
	req.ContentLength = -1
	for name, value := range w.owner.cookies {
		req.AddCookie(&http.Cookie{Name: name, Value: value})
	}
	req.Header.Set(csrfHeader, w.owner.cookies[csrfCookie])
	go func() {
		rec := httptest.NewRecorder()
		w.owner.h.ServeHTTP(rec, req)
		done <- rec.Code
	}()
	select {
	case <-reading:
	case code := <-done:
		t.Fatalf("the change was answered %d before its body was read", code)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if r := w.owner.send(ctx, http.MethodPost, "/api/invitations", `{"email":"d@team.test","role":"member"}`, nil); r.status != http.StatusCreated {
		t.Errorf("an invitation while a change is still being sent = %d %s", r.status, r.raw)
	}
	_, _ = io.WriteString(send, `{"plan":"team","interval":"year","seats":4}`)
	_ = send.Close()
	if code := <-done; code != http.StatusAccepted {
		t.Errorf("the change, once sent = %d", code)
	}
}

// readTold is a body that tells when it is first read.
type readTold struct {
	io.ReadCloser
	told func()
}

func (r readTold) Read(p []byte) (int, error) {
	r.told()
	return r.ReadCloser.Read(p)
}

// The seats the billing service agreed to count, not those it reported last (MAI-396): a seat it
// sold for an invitation that was not kept is given back though the report still says it was paid
// for all along.
func TestSeatBoughtInVainBeforeAReport(t *testing.T) {
	for _, how := range []string{"the answer is lost", "the browser leaves"} {
		t.Run(how, func(t *testing.T) {
			w := newSeatWorld(t)
			w.remove("member")
			w.seatWorker(t) // 2 seats now, and 3 reported
			ctx, leave := context.WithCancel(t.Context())
			defer leave()
			w.svc.set(func(s *seatService) {
				s.bought = 0
				if how == "the browser leaves" {
					s.during = func(ext.PlanChange) { leave() }
				} else {
					s.lost = true
				}
			})
			if r := w.owner.send(ctx, http.MethodPost, "/api/invitations", `{"email":"third@team.test","role":"member"}`, nil); r.status == http.StatusCreated {
				t.Fatalf("invitation = %d %s", r.status, r.raw)
			}
			if _, paid := w.svc.stands(); paid != 3 || w.svc.bought != 1 {
				t.Fatalf("%d seats paid for, %d bought; want the seat bought in vain", paid, w.svc.bought)
			}
			w.svc.set(func(s *seatService) { s.lost = false })
			w.seatWorker(t)
			if _, paid := w.svc.stands(); paid != 2 || w.people(t) != 2 {
				t.Errorf("%d seats paid for, %d people; want 2 and 2", paid, w.people(t))
			}
		})
	}
}

// A plan change goes through though the browser leaves: its turn must not end before it does.
func TestPlanChangeWhenTheBrowserLeaves(t *testing.T) {
	w := newSeatWorld(t)
	ctx, leave := context.WithCancel(t.Context())
	defer leave()
	w.svc.set(func(s *seatService) { s.during = func(ext.PlanChange) { leave() } })
	w.owner.send(ctx, http.MethodPost, "/api/plan/change", `{"plan":"team","interval":"year","seats":5}`, nil)
	if _, paid := w.svc.stands(); w.svc.interval != store.IntervalYear || paid != 5 {
		t.Errorf("%s with %d seats, want the change made", w.svc.interval, paid)
	}
	p, err := w.owner.st.TenantPlan(t.Context(), w.tenant, w.owner.ck.t.Unix())
	if err != nil || p.Seats != 3 || p.SeatsAgreed != 5 {
		t.Errorf("plan = %+v, %v; want 3 seats reported and 5 agreed to", p, err)
	}
}

// While the billing service does not answer, an invitation that needs no new seat is kept, by the
// seats it last agreed to, and nothing says a seat could not be added. The worker makes sure later.
func TestInvitationWhileBillingIsOutOfReach(t *testing.T) {
	down := func(s *seatService) { s.err = errLost }
	up := func(s *seatService) { s.err = nil }
	for _, c := range []struct {
		name   string
		before func(t *testing.T, w seatWorld)
		status int
		paid   int // in the end, once it answers again
	}{
		{"a member left just now", func(t *testing.T, w seatWorld) { w.remove("member"); w.svc.set(down); w.tryLower(t) }, http.StatusCreated, 3},
		{"seats bought ahead, reported", func(t *testing.T, w seatWorld) {
			w.svc.set(func(s *seatService) { s.seats = 8 })
			w.report(t)
		}, http.StatusCreated, 8},
		{"seats bought ahead, not reported", func(t *testing.T, w seatWorld) {
			w.switchTo(`{"plan":"team","interval":"month","seats":8}`)
		}, http.StatusCreated, 8},
		{"seats bought ahead, and a report from before them", func(t *testing.T, w seatWorld) {
			w.switchTo(`{"plan":"team","interval":"month","seats":8}`)
			// Neither 8 nor the 3 reported last: without its moment this report would count.
			w.svc.set(func(s *seatService) { s.seats = 2 })
			w.reportAt(t, w.owner.ck.t.Add(-time.Millisecond))
			w.svc.set(func(s *seatService) { s.seats = 8 })
		}, http.StatusCreated, 8},
		{"a seat bought for an invitation, not reported, and freed", func(t *testing.T, w seatWorld) {
			if r := w.invite("fourth"); r.status != http.StatusCreated {
				t.Fatalf("invitation = %d %s", r.status, r.raw)
			}
			w.remove("member")
		}, http.StatusCreated, 4},
		{"every seat taken", func(*testing.T, seatWorld) {}, statusUpstream, 3},
		{"a freed seat was given back, and not reported", func(t *testing.T, w seatWorld) { w.remove("member"); w.seatWorker(t) }, statusUpstream, 2},
		{"fewer seats reported since", func(t *testing.T, w seatWorld) {
			w.switchTo(`{"plan":"team","interval":"month","seats":8}`)
			w.svc.set(func(s *seatService) { s.seats = 3 })
			w.reportAt(t, w.owner.ck.t.Add(time.Second))
		}, statusUpstream, 3},
		// The Owner's change to 2 seats was made and its answer lost: nobody could know that the
		// invitation needs a seat. The worker adds it.
		{"fewer seats than anyone knows", func(t *testing.T, w seatWorld) {
			w.remove("member")
			w.svc.set(func(s *seatService) { s.lost = true })
			if r := w.switchTo(monthlyFor2); r.status != http.StatusServiceUnavailable {
				t.Fatalf("change = %d %s", r.status, r.raw)
			}
			w.svc.set(func(s *seatService) { s.lost = false })
		}, http.StatusCreated, 3},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := newSeatWorld(t)
			c.before(t, w)
			w.svc.set(down)
			if r := w.invite("next"); r.status != c.status {
				t.Fatalf("invitation = %d %s, want %d", r.status, r.raw, c.status)
			}
			w.svc.set(up)
			w.seatWorker(t)
			w.covered(t)
			if _, paid := w.svc.stands(); paid != c.paid {
				t.Errorf("%d seats paid for in the end, want %d", paid, c.paid)
			}
			if checks, err := w.owner.st.WaitingSeatChecks(t.Context(), 1<<40, 10); err != nil || len(checks) != 0 {
				t.Errorf("still waiting: %+v, %v", checks, err)
			}
		})
	}
	// A clear refusal says the subscription has too few seats, whatever was agreed to before.
	t.Run("a payment is due", func(t *testing.T) {
		w := newSeatWorld(t)
		w.remove("member")
		w.svc.set(func(s *seatService) { s.err = ext.ErrPaymentDue })
		if r := w.invite("next"); r.status != http.StatusConflict || r.body.Error.Code != "payment_due" {
			t.Errorf("invitation = %d %s", r.status, r.raw)
		}
	})
}

// The daemon stops between buying a seat and storing its invitation (MAI-406): what is stored by
// then has the next daemon give the seat back. Kept, the invitation leaves no such trace, also when
// a seat freed before still waits.
func TestStopWhileBuyingASeat(t *testing.T) {
	w := newSeatWorld(t)
	st, now := w.owner.st, w.owner.ck.t
	paid := 0
	w.svc.set(func(s *seatService) {
		s.after = func() {
			if checks, err := st.WaitingSeatChecks(t.Context(), now.Unix(), 10); err != nil || len(checks) != 0 {
				t.Errorf("due while the invitation is under way: %+v, %v", checks, err)
			}
			later := now.Add(seatBuyingFor)
			if checks, err := st.WaitingSeatChecks(t.Context(), later.Unix(), 10); err != nil || len(checks) != 1 {
				t.Errorf("due after a stop: %+v, %v; want one", checks, err)
				return
			}
			// The next daemon has turns of its own.
			if err := lowerOnly(st, w.modules, &SeatTurns{})(t.Context(), w.tenant, later); err != nil {
				t.Error(err)
			}
			_, paid = w.svc.stands()
		}
	})
	w.invite("fourth")
	if paid != 3 {
		t.Errorf("after a stop %d seats are paid for, want 3", paid)
	}

	w = newSeatWorld(t)
	if r := w.invite("fourth"); r.status != http.StatusCreated {
		t.Fatalf("invitation = %d %s", r.status, r.raw)
	}
	if _, err := w.owner.st.SeatCheck(t.Context(), w.tenant); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("after an invitation kept the check is %v, want none", err)
	}
	w.remove("member")
	w.svc.set(func(s *seatService) { s.err = ext.ErrCancellationScheduled })
	w.tryLower(t)
	w.svc.set(func(s *seatService) { s.err, s.seats = nil, 3 })
	w.report(t)
	w.svc.set(func(s *seatService) { s.after = func() { w.remove("admin") } })
	if r := w.invite("fifth"); r.status != http.StatusCreated {
		t.Fatalf("invitation = %d %s", r.status, r.raw)
	}
	if c, err := w.owner.st.SeatCheck(t.Context(), w.tenant); err != nil || c.Freed != 2 {
		t.Errorf("two seats freed beside an invitation kept: %+v, %v", c, err)
	}
}

// A renewal is unpaid, or the payment for a missing seat is refused: whoever invited is told what can be done about it, the
// invitation is not kept though the seats last agreed to would be enough, and nobody else tries the
// card for it. An Owner whose own change is declined reads the same as for a payment due.
func TestPaymentForASeatDeclined(t *testing.T) {
	const owner = "Your last payment failed, so your plan can't be changed yet. Update the payment method in Manage billing, then try again."
	const admin = "The last payment for your team's plan failed, so no seat could be added and nobody was invited. Ask an Owner to update the payment method in Manage billing, then try again."
	w := newSeatWorld(t)
	st, now := w.owner.st, w.owner.ck.t
	invited := func(e *env, code int, name, message string) {
		t.Helper()
		before := w.people(t)
		r := e.do(http.MethodPost, "/api/invitations", `{"email":"next@team.test","role":"member"}`)
		if r.status != code || r.body.Error.Code != name || message != "" && r.body.Error.Message != message {
			t.Errorf("invitation = %d %s, want %d %s %q", r.status, r.raw, code, name, message)
		}
		if n := w.people(t); n != before {
			t.Errorf("%d people after the refusal, want %d", n, before)
		}
	}
	waits := func(want bool, why string) {
		t.Helper()
		if _, err := st.SeatCheck(t.Context(), w.tenant); errors.Is(err, store.ErrNotFound) == want {
			t.Errorf("%s: seat check %v, want one waiting %t", why, err, want)
		}
	}
	for _, refusal := range []error{ext.ErrPaymentDue, ext.ErrPaymentDeclined} { // every seat is taken
		w.svc.set(func(s *seatService) { s.err = refusal })
		invited(w.owner, http.StatusConflict, "payment_due", owner)
		invited(w.admin, http.StatusConflict, "payment_due", admin)
		waits(false, "nothing was bought")
	}
	if r := w.switchTo(`{"plan":"team","interval":"month","seats":5}`); r.status != http.StatusConflict || r.body.Error.Code != "payment_due" || r.body.Error.Message != owner {
		t.Errorf("change = %d %s", r.status, r.raw)
	}
	clear := map[error]string{ext.ErrNoPaymentMethod: "no_payment_method", ext.ErrChargeLimit: "charge_limit", ext.ErrSeatsNotSold: "seats_not_sold"}
	for refusal, code := range clear {
		w.svc.set(func(s *seatService) { s.err = refusal })
		invited(w.owner, http.StatusConflict, code, "")
		waits(false, "nothing was bought")
	}

	// Five seats agreed to and three used, but the billing service has only three.
	w.svc.set(func(s *seatService) { s.err = nil })
	if r := w.switchTo(`{"plan":"team","interval":"month","seats":5}`); r.status != http.StatusAccepted {
		t.Fatalf("change = %d %s", r.status, r.raw)
	}
	for _, refusal := range []error{ext.ErrPaymentDeclined, ext.ErrNoPaymentMethod, ext.ErrChargeLimit, ext.ErrSeatsNotSold} {
		w.svc.set(func(s *seatService) { s.seats, s.err = 3, refusal })
		if errors.Is(refusal, ext.ErrPaymentDeclined) {
			invited(w.owner, http.StatusConflict, "payment_due", owner)
		} else {
			invited(w.owner, http.StatusConflict, clear[refusal], "")
		}
		waits(false, "a clear refusal")
	}

	// A check that waits out a day for a declined card is not brought forward by an invitation
	// refused for the same card.
	if err := st.CoverSeats(t.Context(), w.tenant, now.Unix()); err != nil {
		t.Fatal(err)
	}
	c, err := st.SeatCheck(t.Context(), w.tenant)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SeatCheckRetry(t.Context(), c, now.Add(seatsHeldFor).Unix()); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SetSeatsAgreed(t.Context(), w.tenant, func(string) bool { return true }, 3, now); err != nil {
		t.Fatal(err)
	}
	w.svc.set(func(s *seatService) { s.err = ext.ErrPaymentDeclined })
	invited(w.owner, http.StatusConflict, "payment_due", owner)
	waits(true, "the check from before")
	if due, err := st.WaitingSeatChecks(t.Context(), now.Add(seatsHeldFor).Unix()-1, 10); err != nil || len(due) != 0 {
		t.Errorf("due within the day: %+v, %v", due, err)
	}
}

// An Owner chooses a number of seats while one freed before still waits to be given back, and the
// billing service's answer is lost (MAI-408, MAI-424): what it made stays, and what it did not make
// leaves the freed seat to be given back. Two of the team's three people are left.
func TestSeatsChosenOutliveALostAnswer(t *testing.T) {
	const (
		year8  = `{"plan":"team","interval":"year","seats":8}`
		month5 = `{"plan":"team","interval":"month","seats":5}`
		year5  = `{"plan":"team","interval":"year","seats":5}`
	)
	lose := func(w seatWorld, choice string, made bool) {
		w.svc.set(func(s *seatService) {
			if s.lost = made; !made {
				s.err = errLost
			}
		})
		if r := w.switchTo(choice); r.status != http.StatusServiceUnavailable {
			t.Errorf("%s with its answer lost = %d %s", choice, r.status, r.raw)
		}
		w.svc.set(func(s *seatService) { s.lost, s.err = false, nil })
	}
	try := func(w seatWorld, choice string, status int) {
		if r := w.switchTo(choice); r.status != status {
			t.Errorf("%s = %d %s, want %d", choice, r.status, r.raw, status)
		}
	}
	for _, c := range []struct {
		name  string
		seats int // before; the plan sells 6
		do    func(t *testing.T, w seatWorld)
		paid  int
	}{
		{"more seats, made", 3, func(_ *testing.T, w seatWorld) { lose(w, month5, true) }, 5},
		{"more seats, not made", 3, func(_ *testing.T, w seatWorld) { lose(w, month5, false) }, 2},
		{"more seats, made and asked for again", 3, func(_ *testing.T, w seatWorld) {
			lose(w, month5, true)
			try(w, month5, http.StatusAccepted)
		}, 5},
		{"more seats, made, reported and asked for again", 3, func(t *testing.T, w seatWorld) {
			lose(w, month5, true)
			w.report(t)
			try(w, month5, http.StatusConflict)
		}, 5},
		{"more seats, not made and asked for again", 3, func(_ *testing.T, w seatWorld) {
			lose(w, month5, false)
			try(w, month5, http.StatusAccepted)
		}, 5},
		{"more seats, made, then the other interval", 3, func(t *testing.T, w seatWorld) {
			lose(w, month5, true)
			w.report(t)
			try(w, year5, http.StatusAccepted)
		}, 5},
		{"more seats, made, then another number refused", 3, func(_ *testing.T, w seatWorld) {
			lose(w, month5, true)
			w.svc.set(func(s *seatService) { s.err = ext.ErrPaymentDeclined })
			try(w, `{"plan":"team","interval":"month","seats":6}`, http.StatusConflict)
			w.svc.set(func(s *seatService) { s.err = nil })
		}, 5},
		{"more seats, made, then another number not made", 3, func(_ *testing.T, w seatWorld) {
			lose(w, month5, true)
			lose(w, `{"plan":"team","interval":"month","seats":6}`, false)
		}, 5},
		{"a number refused, had later without the Owner", 3, func(_ *testing.T, w seatWorld) {
			w.svc.set(func(s *seatService) { s.err = ext.ErrPaymentDeclined })
			try(w, month5, http.StatusConflict)
			w.svc.set(func(s *seatService) { s.err, s.seats = nil, 5 })
		}, 2},
		{"more seats, made, then a seat freed", 3, func(_ *testing.T, w seatWorld) {
			lose(w, month5, true)
			w.remove("admin")
		}, 2},
		// Nobody left a seat: the one bought in vain is all there is to give back.
		{"more seats, made, then an invitation kept and one that fails", 3, func(t *testing.T, w seatWorld) {
			lose(w, month5, true)
			w.svc.set(func(s *seatService) { s.err = errLost })
			if r := w.invite("d"); r.status != http.StatusCreated {
				t.Errorf("the invitation the seats cover = %d %s", r.status, r.raw)
			}
			if r := w.invite("e"); r.status != http.StatusServiceUnavailable {
				t.Errorf("the invitation that needs one more = %d %s", r.status, r.raw)
			}
			w.svc.set(func(s *seatService) { s.err = nil })
		}, 5},
		{"extra seats kept, made", 8, func(_ *testing.T, w seatWorld) { lose(w, year8, true) }, 8},
		{"extra seats kept, made, reported and asked for again", 8, func(t *testing.T, w seatWorld) {
			lose(w, year8, true)
			w.report(t)
			try(w, year8, http.StatusConflict)
		}, 8},
		{"extra seats kept, not made", 8, func(_ *testing.T, w seatWorld) { lose(w, year8, false) }, 2},
		{"extra seats kept, not made and asked for again", 8, func(_ *testing.T, w seatWorld) {
			lose(w, year8, false)
			try(w, year8, http.StatusAccepted)
		}, 8},
		{"the number it had, at the other interval", 3, func(_ *testing.T, w seatWorld) { lose(w, yearlyFor3, true) }, 2},
	} {
		t.Run(c.name, func(t *testing.T) {
			svc := &seatService{plan: store.PlanTeam, interval: store.IntervalMonth, seats: 3}
			w := seatWorld{svc: svc, teamWorld: newTeamWorldOf(t, func(ft *fakeTeam, fb *fakeBilling) []ext.Module {
				ms := sixSeatModules(ft, fb)
				ms[1].Billing.ChangePlan = svc.change
				return ms
			})}
			svc.set(func(s *seatService) { s.seats = c.seats })
			w.report(t)
			svc.set(func(s *seatService) { s.err = errLost })
			w.remove("member")
			w.tryLower(t)
			svc.set(func(s *seatService) { s.err = nil })
			c.do(t, w)
			w.seatWorker(t)
			if _, paid := svc.stands(); paid != c.paid {
				t.Errorf("%d seats paid for after the seat worker, want %d", paid, c.paid)
			}
			if _, err := w.owner.st.SeatCheck(t.Context(), w.tenant); !errors.Is(err, store.ErrNotFound) {
				t.Errorf("the check is still there: %v", err)
			}
		})
	}
}

// With no freed seat waiting, more seats an Owner chose whose answer was lost outlive an invitation
// that fails before anyone knows of them (MAI-438). The check that says so is gone whenever it is
// known whether the choice was made.
func TestSeatsChosenOutliveAFailedInvitation(t *testing.T) {
	const month5 = `{"plan":"team","interval":"month","seats":5}`
	fails := func(t *testing.T, w seatWorld) { // the invitation, not the seat worker after it
		w.svc.set(func(s *seatService) { s.err = errLost })
		if r := w.invite("d"); r.status != http.StatusServiceUnavailable {
			t.Errorf("invitation = %d %s, want 503", r.status, r.raw)
		}
		w.svc.set(func(s *seatService) { s.err = nil })
	}
	waits := func(want bool) func(*testing.T, seatWorld) {
		return func(t *testing.T, w seatWorld) {
			t.Helper()
			if _, err := w.owner.st.SeatCheck(t.Context(), w.tenant); errors.Is(err, store.ErrNotFound) == want {
				t.Errorf("seat check: %v, want one waiting %t", err, want)
			}
		}
	}
	for _, c := range []struct {
		name string
		made bool  // the choice, whose answer is lost
		err  error // the clear refusal of it instead
		then []func(*testing.T, seatWorld)
		paid int
	}{
		{"made", true, nil, []func(*testing.T, seatWorld){waits(true), fails}, 5},
		{"not made", false, nil, []func(*testing.T, seatWorld){waits(true), fails}, 3},
		{"made, and the seat worker first", true, nil, []func(*testing.T, seatWorld){func(t *testing.T, w seatWorld) { w.seatWorker(t) }, waits(true), fails}, 5},
		{"refused", false, ext.ErrPaymentDeclined, []func(*testing.T, seatWorld){waits(false), fails}, 3},
		{"made, then a member leaves", true, nil, []func(*testing.T, seatWorld){func(_ *testing.T, w seatWorld) { w.remove("member") }}, 2},
		{"made, then an invitation kept", true, nil, []func(*testing.T, seatWorld){func(t *testing.T, w seatWorld) {
			if r := w.invite("d"); r.status != http.StatusCreated {
				t.Errorf("invitation = %d %s", r.status, r.raw)
			}
		}, waits(false)}, 5},
		{"made, and reported", true, nil, []func(*testing.T, seatWorld){func(t *testing.T, w seatWorld) { w.report(t); w.seatWorker(t) }, waits(false)}, 5},
		{"made, and nothing for a day", true, nil, []func(*testing.T, seatWorld){func(t *testing.T, w seatWorld) {
			asked := len(w.svc.asked)
			w.owner.ck.t = w.owner.ck.t.Add(seatsHeldFor)
			w.seatWorker(t)
			if len(w.svc.asked) != asked {
				t.Error("the billing service was asked, with nothing to ask")
			}
		}, waits(false)}, 5},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := newSeatWorld(t)
			w.svc.set(func(s *seatService) {
				if s.lost = c.made; !c.made {
					s.err = cmp.Or(c.err, errLost)
				}
			})
			if r := w.switchTo(month5); r.status == http.StatusAccepted {
				t.Fatalf("5 seats = %d %s", r.status, r.raw)
			}
			w.svc.set(func(s *seatService) { s.lost, s.err = false, nil })
			for _, then := range c.then {
				then(t, w)
			}
			w.seatWorker(t)
			waits(false)(t, w)
			if _, paid := w.svc.stands(); paid != c.paid {
				t.Errorf("%d seats paid for in the end, want %d", paid, c.paid)
			}
		})
	}
	// Answered, a choice leaves no check; a seat freed while it was made is given back.
	t.Run("answered", func(t *testing.T) {
		w := newSeatWorld(t)
		if r := w.switchTo(month5); r.status != http.StatusAccepted {
			t.Fatalf("5 seats = %d %s", r.status, r.raw)
		}
		waits(false)(t, w)
		w.svc.set(func(s *seatService) { s.during = func(ext.PlanChange) { w.remove("member") } })
		if r := w.switchTo(`{"plan":"team","interval":"month","seats":6}`); r.status != http.StatusAccepted {
			t.Fatalf("6 seats = %d %s", r.status, r.raw)
		}
		w.seatWorker(t)
		if _, paid := w.svc.stands(); paid != 2 {
			t.Errorf("%d seats paid for, want 2: a seat was freed while the Owner chose 6", paid)
		}
	})
}

// A choice that could not be stored was never asked of the billing service, so nothing counts it as
// asked for (MAI-407).
func TestSeatsChosenNotStored(t *testing.T) {
	w := newSeatWorld(t)
	if _, err := w.owner.db.ExecContext(t.Context(), `ALTER TABLE seat_checks ADD COLUMN refuse INTEGER DEFAULT 1 CHECK (refuse = 0)`); err != nil {
		t.Fatal(err)
	}
	asked := len(w.svc.asked)
	if r := w.switchTo(`{"plan":"team","interval":"month","seats":5}`); r.status != http.StatusInternalServerError {
		t.Fatalf("5 seats that could not be stored = %d %s, want 500", r.status, r.raw)
	}
	if len(w.svc.asked) != asked {
		t.Error("the billing service was asked for them")
	}
	p, err := w.owner.st.MailboxPlan(t.Context(), w.tenant, w.owner.ck.t.Unix())
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Asked) != 0 {
		t.Errorf("asked for still: %+v", p.Asked)
	}
}

// What an Owner chooses is stored before the billing service is asked, so that a daemon that stops
// before the answer still knows it (MAI-408).
func TestSeatsChosenAreStoredFirst(t *testing.T) {
	w := newSeatWorld(t)
	w.svc.set(func(s *seatService) { s.err = errLost })
	w.remove("member")
	w.tryLower(t)
	var stored []store.SeatsChosen
	w.svc.set(func(s *seatService) {
		s.err = nil
		s.during = func(ext.PlanChange) {
			c, err := w.owner.st.SeatCheck(t.Context(), w.tenant)
			if err != nil {
				t.Error(err)
			}
			stored = c.Kept
		}
	})
	if r := w.switchTo(`{"plan":"team","interval":"month","seats":6}`); r.status != http.StatusAccepted {
		t.Fatalf("change = %d %s", r.status, r.raw)
	}
	if want := []store.SeatsChosen{{Record: "sub_t", Interval: store.IntervalMonth, Seats: 6}}; !slices.Equal(stored, want) {
		t.Errorf("stored while the billing service was asked: %+v, want %+v", stored, want)
	}
}

// A seat was given back and the report of it has not arrived (MAI-421): Plan and billing offers the
// number last agreed to, which the daemon accepts, and leaving it as it is buys nothing back, nor
// keeps a seat freed since.
func TestSeatsShownAreThoseAgreedTo(t *testing.T) {
	w := newSeatWorld(t)
	w.svc.set(func(s *seatService) { s.seats = 5 })
	w.report(t)
	shown := func(reported, agreed int) {
		t.Helper()
		p := w.owner.call(http.MethodGet, "/api/plan", "", http.StatusOK)
		if p["seats"] != float64(reported) || p["seats_agreed"] != float64(agreed) {
			t.Errorf("seats %v, agreed to %v; want %d and %d", p["seats"], p["seats_agreed"], reported, agreed)
		}
		// Members says by it whether an invitation buys a seat (MAI-430).
		if s := w.owner.call(http.MethodGet, "/api/members", "", http.StatusOK)["seats"].(map[string]any); s["limit"] != float64(agreed) {
			t.Errorf("Members says %v seats, want %d", s["limit"], agreed)
		}
	}
	shown(5, 5)
	if r := w.invite("d"); r.status != http.StatusCreated {
		t.Fatalf("invitation = %d %s", r.status, r.raw)
	}
	w.remove("member")
	w.seatWorker(t) // 5 to 3
	shown(5, 3)
	w.svc.set(func(s *seatService) { s.bought = 0 })
	if r := w.invite("e"); r.status != http.StatusCreated || w.svc.bought != 1 {
		t.Errorf("an invitation past the seats shown = %d %s, %d bought; want one", r.status, r.raw, w.svc.bought)
	}
	shown(5, 4)
	w.owner.call(http.MethodDelete, "/api/invitations/"+strconv.FormatInt(w.invitation(t, "e"), 10), "", http.StatusNoContent)
	w.seatWorker(t)
	shown(5, 3)
	w.svc.set(func(s *seatService) { s.bought = 0 })
	if r := w.switchTo(`{"plan":"team","interval":"month","seats":3}`); r.status != http.StatusConflict || r.body.Error.Code != "same_plan" {
		t.Errorf("the plan and seats it has = %d %s", r.status, r.raw)
	}
	w.svc.set(func(s *seatService) { s.err = errLost })
	w.remove("admin")
	w.tryLower(t)
	w.svc.set(func(s *seatService) { s.err = nil })
	if r := w.switchTo(yearlyFor3); r.status != http.StatusAccepted {
		t.Fatalf("the other interval with the number shown = %d %s", r.status, r.raw)
	}
	if _, paid := w.svc.stands(); paid != 3 || w.svc.bought != 0 {
		t.Errorf("%d seats paid for, %d bought; want 3 and none", paid, w.svc.bought)
	}
	w.seatWorker(t)
	if _, paid := w.svc.stands(); paid != 2 {
		t.Errorf("%d seats paid for once the seat freed before is given back, want 2", paid)
	}
	w.report(t)
	shown(2, 2)
	// Another number is a change, also the one last reported.
	if r := w.switchTo(`{"plan":"team","interval":"year","seats":5}`); r.status != http.StatusAccepted {
		t.Errorf("5 seats = %d %s", r.status, r.raw)
	}
	shown(2, 5)
	if r := w.switchTo(`{"plan":"team","interval":"year","seats":2}`); r.status != http.StatusAccepted {
		t.Errorf("back to 2 seats before the 5 are reported = %d %s", r.status, r.raw)
	}
}

// Whether a choice is the plan the team has already is the billing service's to say, whatever was
// reported by then, and dated before, at or after its answers: a change is never taken for the plan
// the team has, and is not made twice. Once the report is there too, asking again is refused.
func TestSamePlanIsForTheBillingServiceToSay(t *testing.T) {
	const (
		month3 = `{"plan":"team","interval":"month","seats":3}`
		month5 = `{"plan":"team","interval":"month","seats":5}`
	)
	switchTo := func(choice string) func(*testing.T, seatWorld) {
		return func(t *testing.T, w seatWorld) {
			t.Helper()
			if r := w.switchTo(choice); r.status != http.StatusAccepted {
				t.Fatalf("%s = %d %s", choice, r.status, r.raw)
			}
		}
	}
	lost := func(choice string) func(*testing.T, seatWorld) {
		return func(t *testing.T, w seatWorld) {
			t.Helper()
			w.svc.set(func(s *seatService) { s.lost = true })
			if r := w.switchTo(choice); r.status != http.StatusServiceUnavailable {
				t.Fatalf("%s with its answer lost = %d %s", choice, r.status, r.raw)
			}
			w.svc.set(func(s *seatService) { s.lost = false })
		}
	}
	leave := func(t *testing.T, w seatWorld) { w.remove("member"); w.seatWorker(t) } // a newer answer, of the seats alone
	type steps []func(*testing.T, seatWorld)
	for _, c := range []struct {
		name  string
		solo  bool // the plan before is Pro, for one person
		do    steps
		last  string // what the subscription is then
		other string // a real change from there
	}{
		{"the other interval, then back", false, steps{switchTo(month5), switchTo(yearlyFor3), switchTo(month3)}, month3, yearlyFor3},
		{"the other interval", false, steps{switchTo(yearlyFor3)}, yearlyFor3, month3},
		{"Pro to Team", true, steps{switchTo(monthlyFor2)}, monthlyFor2, toPro},
		{"Team to Pro", true, steps{switchTo(monthlyFor2), func(t *testing.T, w seatWorld) {
			w.reportAt(t, w.owner.ck.t.Add(time.Millisecond))
		}, switchTo(toPro)}, toPro, monthlyFor2},
		{"yearly, then monthly with its answer lost", false, steps{switchTo(yearlyFor3), lost(month3)}, month3, yearlyFor3},
		{"yearly, then monthly with its answer lost, then a seat given back", false, steps{switchTo(yearlyFor3), lost(month3), leave}, monthlyFor2, `{"plan":"team","interval":"year","seats":2}`},
	} {
		for _, after := range []time.Duration{-time.Millisecond, 0, time.Millisecond} {
			t.Run(fmt.Sprintf("%s, the event %v from the answer", c.name, after), func(t *testing.T) {
				w := newSeatWorld(t)
				if c.solo {
					w.remove("member")
					w.remove("admin")
					w.seatWorker(t)
					switchTo(toPro)(t, w)
					w.reportAt(t, w.owner.ck.t.Add(-time.Minute))
				}
				for _, do := range c.do {
					do(t, w)
				}
				asked := func() (plan string, bought int) {
					w.svc.mu.Lock()
					defer w.svc.mu.Unlock()
					return fmt.Sprint(w.svc.plan, w.svc.interval, w.svc.seats), w.svc.bought
				}
				plan, bought := asked()
				w.reportAt(t, w.owner.ck.t.Add(after))
				if r := w.switchTo(c.last); r.status != http.StatusConflict || r.body.Error.Code != "same_plan" {
					t.Errorf("%s again, once reported = %d %s, want 409 same_plan", c.last, r.status, r.raw)
				}
				if again, b := asked(); again != plan || b != bought {
					t.Errorf("asking again made it %s with %d seats bought, was %s and %d", again, b, plan, bought)
				}
				p := w.owner.call(http.MethodGet, "/api/plan", "", http.StatusOK)
				if got := fmt.Sprint(p["plan"], p["interval"]); !strings.HasPrefix(plan, got) {
					t.Errorf("Plan and billing says %s, the subscription is %s", got, plan)
				}
				if r := w.switchTo(c.other); r.status != http.StatusAccepted {
					t.Errorf("%s after it = %d %s, want 202", c.other, r.status, r.raw)
				}
			})
		}
	}
}

// A choice the billing service has already and the daemon has no report of is accepted, and not
// made twice.
func TestSamePlanNotReportedYet(t *testing.T) {
	w := newSeatWorld(t)
	for range 2 {
		if r := w.switchTo(yearlyFor3); r.status != http.StatusAccepted {
			t.Errorf("yearly = %d %s, want 202", r.status, r.raw)
		}
	}
	if len(w.svc.asked) != 2 || w.svc.bought != 0 {
		t.Errorf("asked %d times, %d seats bought; want 2 and none", len(w.svc.asked), w.svc.bought)
	}
}

// Asking for the plan the team has says nothing of a freed seat that waits, also when the team has
// more seats than the plan sells: the seat is still given back.
func TestSamePlanKeepsNoSeats(t *testing.T) {
	w := newSeatWorld(t)
	w.svc.set(func(s *seatService) { s.seats = 25 })
	w.report(t)
	w.svc.set(func(s *seatService) { s.err = errLost })
	w.remove("member")
	w.tryLower(t)
	w.svc.set(func(s *seatService) { s.err = nil })
	if r := w.switchTo(`{"plan":"team","interval":"month","seats":25}`); r.status != http.StatusConflict || r.body.Error.Code != "same_plan" {
		t.Fatalf("the plan it has = %d %s", r.status, r.raw)
	}
	w.seatWorker(t)
	if _, paid := w.svc.stands(); paid != 2 {
		t.Errorf("%d seats paid for, want 2", paid)
	}
}

// A move to a plan without seats is agreed to and not reported yet: the team still has its seats,
// and neither screen says it has none.
func TestSeatsShownAfterAMoveToAPlanWithoutSeats(t *testing.T) {
	w := newSeatWorld(t)
	w.remove("member")
	w.remove("admin")
	w.seatWorker(t)
	w.report(t)
	if r := w.switchTo(toPro); r.status != http.StatusAccepted {
		t.Fatalf("change = %d %s", r.status, r.raw)
	}
	p := w.owner.call(http.MethodGet, "/api/plan", "", http.StatusOK)
	if p["plan"] != "team" || p["seats"] == nil || p["seats"] == 0.0 || p["seats_agreed"] != p["seats"] {
		t.Errorf("plan %v with %v seats, agreed to %v; want team, and the seats reported in both", p["plan"], p["seats"], p["seats_agreed"])
	}
	if s := w.owner.call(http.MethodGet, "/api/members", "", http.StatusOK)["seats"].(map[string]any); s["limit"] != p["seats"] {
		t.Errorf("Members says %v seats, want %v", s["limit"], p["seats"])
	}
}

// Open screens hear of an invitation, which may have taken the last seat to spare: the next one
// then says that it buys a seat (MAI-430).
func TestInvitationTellsOpenScreens(t *testing.T) {
	w := newSeatWorld(t)
	_, heard, stop := w.owner.hub.Subscribe(0)
	defer stop()
	if r := w.invite("d"); r.status != http.StatusCreated {
		t.Fatalf("invitation = %d %s", r.status, r.raw)
	}
	for {
		select {
		case e := <-heard:
			if e.Name == events.PlanChanged && e.TenantID == w.tenant {
				return
			}
		case <-time.After(5 * time.Second):
			t.Fatal("no plan.changed after an invitation")
		}
	}
}

// The worker settles a check before its turn ends. An Owner's change that waits for that turn then
// finds it gone, and does not take a seat freed meanwhile for the one it was about.
func TestSeatFreedDuringAChangeAfterACheck(t *testing.T) {
	w := newSeatWorld(t)
	st := w.owner.st
	w.remove("member")
	changed, underWay, settled := make(chan reply, 1), make(chan struct{}), make(chan struct{})
	err := LowerSeats(st, w.modules, w.owner.turns)(t.Context(), w.tenant, w.owner.ck.t, func(c store.SeatCheck, err error) error {
		defer close(settled)
		w.svc.set(func(s *seatService) {
			s.during = func(ext.PlanChange) { close(underWay); <-settled; w.remove("admin") }
		})
		go func() { changed <- w.switchTo(`{"plan":"team","interval":"month","seats":6}`) }()
		select {
		case <-underWay:
			t.Error("the change went ahead before the check was settled")
		case <-time.After(300 * time.Millisecond): // it waits for its turn
		}
		return errors.Join(err, st.SeatCheckDone(t.Context(), c))
	})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case r := <-changed:
		if r.status != http.StatusAccepted {
			t.Fatalf("change = %d %s", r.status, r.raw)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the change is stuck")
	}
	w.seatWorker(t)
	if _, paid := w.svc.stands(); paid != 2 {
		t.Errorf("%d seats paid for, want 2: a seat was freed after the Owner chose 6", paid)
	}
}

// Whoever invites loses the right to while the billing service is adding the seat: nobody is
// invited, and the seat bought is given back. A seat the team had already stays (MAI-393).
func TestRoleLostWhileASeatIsBought(t *testing.T) {
	for _, c := range []struct {
		name string
		lose func(t *testing.T, w seatWorld)
		used int // the people left in the team
	}{
		{"made a member", func(_ *testing.T, w seatWorld) {
			w.owner.call(http.MethodPatch, "/api/members/"+strconv.FormatInt(w.ids["admin"], 10), `{"role":"member"}`, http.StatusOK)
		}, 3},
		{"removed", func(_ *testing.T, w seatWorld) { w.remove("admin") }, 2},
		{"their removal is under way", func(t *testing.T, w seatWorld) {
			if _, err := w.owner.st.StartRemoval(t.Context(), w.tenant, w.ids["owner"], w.ids["admin"], w.owner.ck.t.Unix()); err != nil {
				t.Error(err)
			}
		}, 3},
	} {
		for _, spare := range []bool{false, true} {
			t.Run(c.name+", a seat to spare "+strconv.FormatBool(spare), func(t *testing.T) {
				w := newSeatWorld(t)
				bought, paid := 1, max(c.used, 2) // the least the plan sells
				if spare {
					w.svc.set(func(s *seatService) { s.seats = 4 })
					w.report(t)
					bought = 0
					if c.used == 3 { // nothing was bought or freed, so nothing is given back
						paid = 4
					}
				}
				w.svc.set(func(s *seatService) { s.during = func(ext.PlanChange) { c.lose(t, w) } })
				r := w.admin.do(http.MethodPost, "/api/invitations", `{"email":"fourth@team.test","role":"member"}`)
				if r.status != http.StatusForbidden || r.body.Error.Code != "role_required" {
					t.Errorf("invitation = %d %s, want 403 role_required", r.status, r.raw)
				}
				if w.svc.bought != bought {
					t.Fatalf("%d seats bought, want %d", w.svc.bought, bought)
				}
				if n := w.people(t); n != c.used {
					t.Errorf("%d people in the team and invited to it, want %d", n, c.used)
				}
				w.seatWorker(t)
				if _, got := w.svc.stands(); got != paid {
					t.Errorf("%d seats paid for in the end, want %d", got, paid)
				}
			})
		}
	}
}

// finishLater has a removal, whose request never ended, finished by the job (LeavingJob).
func (w seatWorld) finishLater(t *testing.T, role string) {
	t.Helper()
	e := w.owner
	l, err := e.st.StartRemoval(t.Context(), w.tenant, w.ids["owner"], w.ids[role], e.ck.t.Unix())
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.AskLeavingAt(t.Context(), l, e.ck.t.Unix()); err != nil {
		t.Fatal(err)
	}
	modules := append([]ext.Module(nil), w.modules...)
	team := *modules[0].Team
	team.MemberRemoved = func(context.Context, int64, ext.Identity) (bool, error) { return true, nil }
	modules[0].Team = &team
	job := NewLeavingJob(Options{Store: e.st, Now: e.ck.now, Hub: e.hub, StopAccount: e.mgr.Stop, Modules: modules, SeatTurns: e.turns})
	if err := job.Once(t.Context()); err != nil {
		t.Fatal(err)
	}
}

// A removal finished later by the job frees its seat like one that went through at once.
func TestSeatOfARemovalFinishedLater(t *testing.T) {
	w := newSeatWorld(t)
	w.finishLater(t, "member")
	w.seatWorker(t)
	if _, paid := w.svc.stands(); paid != 2 || w.people(t) != 2 {
		t.Errorf("%d seats paid for, %d people; want 2 and 2", paid, w.people(t))
	}
}

// Whoever invites loses the right to while the billing service refuses the seat, which its price
// does not sell: nobody is invited, and nothing is bought or given back.
func TestRoleLostWhileASeatIsNotSold(t *testing.T) {
	w := newSeatWorld(t)
	w.svc.set(func(s *seatService) {
		s.err = ext.ErrSeatsNotSold
		s.during = func(ext.PlanChange) {
			w.owner.call(http.MethodPatch, "/api/members/"+strconv.FormatInt(w.ids["admin"], 10), `{"role":"member"}`, http.StatusOK)
		}
	})
	body := `{"email":"fourth@team.test","role":"member"}`
	if r := w.admin.do(http.MethodPost, "/api/invitations", body); r.status != http.StatusConflict || r.body.Error.Code != "seats_not_sold" {
		t.Errorf("invitation = %d %s, want 409 seats_not_sold", r.status, r.raw)
	}
	if _, err := w.owner.st.SeatCheck(t.Context(), w.tenant); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("a seat check is queued (%v), want none", err)
	}
	asked := len(w.svc.asked)
	if r := w.admin.do(http.MethodPost, "/api/invitations", body); r.status != http.StatusForbidden || r.body.Error.Code != "role_required" {
		t.Errorf("the next invitation = %d %s, want 403 role_required", r.status, r.raw)
	}
	if len(w.svc.asked) != asked || w.svc.bought != 0 || w.people(t) != 3 {
		t.Errorf("asked %d times more, %d seats bought, %d people; want 0, 0 and 3", len(w.svc.asked)-asked, w.svc.bought, w.people(t))
	}
}
