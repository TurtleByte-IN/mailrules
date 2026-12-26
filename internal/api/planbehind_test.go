package api

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/TurtleByte-IN/mailrules/ext"
	"github.com/TurtleByte-IN/mailrules/internal/store"
)

// connect adds a mailbox of the Owner's.
func (w seatWorld) connect(name string) reply {
	return w.owner.do(http.MethodPost, "/api/accounts", strings.ReplaceAll(accountBody, "me@example.test", name+"@example.test"))
}

// alone leaves the Owner alone in the team, on seats seats that nobody is to give back.
func (w seatWorld) alone(t *testing.T, seats int) {
	t.Helper()
	w.remove("member")
	w.remove("admin")
	w.seatsStay(t)
	w.svc.set(func(s *seatService) { s.seats = seats })
	w.report(t)
}

func (w seatWorld) limit(t *testing.T) int {
	t.Helper()
	return int(w.owner.call(http.MethodGet, "/api/limits", "", http.StatusOK)["mailboxes"].(map[string]any)["limit"].(float64))
}

// From the moment an Owner asks for a smaller plan no mailbox starts that it has no place for
// (MAI-407), whichever comes first and whatever becomes of the answer. A clear refusal ends that.
func TestMailboxBesideASmallerPlan(t *testing.T) {
	full := func(t *testing.T, r reply) {
		t.Helper()
		if r.status != http.StatusConflict || r.body.Error.Code != "mailbox_limit" ||
			r.body.Error.Message != "Your plan allows 3 mailboxes, and 3 are connected already. Remove one to connect another." {
			t.Errorf("a fourth mailbox on the way to a plan with 3 = %d %s, want 409 mailbox_limit", r.status, r.raw)
		}
	}
	for _, c := range []struct {
		name   string
		set    func(*seatService)
		status int // of the change
		after  func(t *testing.T, w seatWorld)
	}{
		{"accepted, not reported yet", func(*seatService) {}, http.StatusAccepted, func(t *testing.T, w seatWorld) {
			full(t, w.connect("after"))
			w.reportAt(t, w.owner.ck.t.Add(time.Second))
			full(t, w.connect("reported"))
		}},
		{"made, and the answer lost", func(s *seatService) { s.lost = true }, http.StatusServiceUnavailable, func(t *testing.T, w seatWorld) {
			full(t, w.connect("after"))
			w.reportAt(t, w.owner.ck.t.Add(time.Second))
			full(t, w.connect("reported"))
		}},
		{"not made, and no answer", func(s *seatService) { s.err = errLost }, http.StatusServiceUnavailable, func(t *testing.T, w seatWorld) {
			full(t, w.connect("after"))
			w.owner.ck.t = w.owner.ck.t.Add(store.AskedFor)
			if r := w.connect("later"); r.status != http.StatusCreated {
				t.Errorf("a mailbox long after a change that was not made = %d %s", r.status, r.raw)
			}
		}},
		{"clearly refused", func(s *seatService) { s.err = ext.ErrPaymentDue }, http.StatusConflict, func(t *testing.T, w seatWorld) {
			if r := w.connect("after"); r.status != http.StatusCreated {
				t.Errorf("a mailbox after a change that was refused = %d %s", r.status, r.raw)
			}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := newSeatWorld(t)
			w.alone(t, 3)
			for i := range 3 {
				if r := w.connect(fmt.Sprint("m", i)); r.status != http.StatusCreated {
					t.Fatalf("mailbox = %d %s", r.status, r.raw)
				}
			}
			var beside reply
			w.svc.set(func(s *seatService) {
				c.set(s)
				s.during = func(ext.PlanChange) { beside = w.connect("beside") }
			})
			if r := w.switchTo(toPro); r.status != c.status {
				t.Fatalf("change = %d %s, want %d", r.status, r.raw, c.status)
			}
			full(t, beside)
			c.after(t, w)
		})
	}
	t.Run("the mailbox first", func(t *testing.T) {
		w := newSeatWorld(t)
		w.alone(t, 3)
		for i := range 4 {
			w.connect(fmt.Sprint("m", i))
		}
		if r := w.switchTo(toPro); r.status != http.StatusConflict || r.body.Error.Code != "downgrade_refused" {
			t.Fatalf("change = %d %s, want 409 downgrade_refused", r.status, r.raw)
		}
		if r := w.connect("fifth"); r.status != http.StatusCreated {
			t.Errorf("a mailbox after a change nobody asked the billing service for = %d %s", r.status, r.raw)
		}
	})
	t.Run("connected while the change is made", func(t *testing.T) {
		w := newSeatWorld(t)
		w.alone(t, 3)
		for i := range 3 {
			w.connect(fmt.Sprint("m", i))
		}
		// Its room was looked at before the change, and its login ends after it.
		changed := false
		w.owner.onDial(func() {
			if !changed {
				changed = true
				if r := w.switchTo(toPro); r.status != http.StatusAccepted {
					t.Errorf("change = %d %s", r.status, r.raw)
				}
			}
		})
		full(t, w.connect("slow"))
		if !changed {
			t.Error("no login was tried")
		}
	})
}

// Fewer seats, by the Owner's choice or because one is freed, give no more mailboxes than they have,
// before the billing service has reported or even heard of it (MAI-407).
func TestMailboxOnAFreedSeat(t *testing.T) {
	w := newSeatWorld(t) // 2 mailboxes a seat
	if n := w.limit(t); n != 6 {
		t.Fatalf("%d mailboxes on 3 seats", n)
	}
	w.remove("member")
	if n := w.limit(t); n != 4 {
		t.Errorf("%d mailboxes with a seat to give back, want 4", n)
	}
	for i := range 4 {
		if r := w.connect(fmt.Sprint("m", i)); r.status != http.StatusCreated {
			t.Fatalf("mailbox = %d %s", r.status, r.raw)
		}
	}
	refused := func(when string) {
		t.Helper()
		if r := w.connect("fifth"); r.status != http.StatusConflict || r.body.Error.Code != "mailbox_limit" {
			t.Errorf("%s, a fifth mailbox on two seats = %d %s, want 409 mailbox_limit", when, r.status, r.raw)
		}
	}
	refused("the seat not given back yet")
	w.seatWorker(t)
	if _, seats := w.svc.stands(); seats != 2 {
		t.Fatalf("%d seats after one was given back", seats)
	}
	refused("the seat given back, not reported yet")
	w.report(t)
	refused("reported")
	// A new seat brings its mailboxes with the report of it.
	if r := w.invite("next"); r.status != http.StatusCreated {
		t.Fatalf("invitation = %d %s", r.status, r.raw)
	}
	w.reportAt(t, w.owner.ck.t.Add(time.Second))
	if r := w.connect("fifth"); r.status != http.StatusCreated {
		t.Errorf("a fifth mailbox on three seats = %d %s", r.status, r.raw)
	}
}

// takeOver has another subscription, of seats seats, become the plan's when the next change is made
// and not answered yet.
func (w seatWorld) takeOver(t *testing.T, seats int) {
	w.svc.set(func(s *seatService) {
		s.after = func() {
			w.svc.set(func(s *seatService) { s.plan, s.interval, s.seats = store.PlanTeam, store.IntervalMonth, seats })
			if _, _, err := w.owner.st.SetPlan(t.Context(), w.tenant, store.Plan{Plan: store.PlanTeam, Interval: store.IntervalMonth, Status: store.StatusActive,
				Record: "sub_2@1", Seats: seats, AtMilli: w.owner.ck.t.UnixMilli() + 1}, w.owner.ck.t.Unix()); err != nil {
				t.Error(err)
			}
		}
	})
}

// An answer about a subscription that the plan is no longer from says nothing of the one it is from
// (MAI-413).
func TestAnswerAboutAnotherSubscription(t *testing.T) {
	agreed := func(t *testing.T, w seatWorld, want int) {
		t.Helper()
		if p, err := w.owner.st.TenantPlan(t.Context(), w.tenant, w.owner.ck.t.Unix()); err != nil || p.Record != "sub_2@1" || p.SeatsAgreed != want {
			t.Errorf("%d seats agreed to on %s, %v; want %d on the second subscription", p.SeatsAgreed, p.Record, err, want)
		}
	}
	t.Run("an invitation", func(t *testing.T) {
		w := newSeatWorld(t)
		w.takeOver(t, 3)
		if r := w.invite("fourth"); r.status != http.StatusCreated {
			t.Fatalf("invitation = %d %s", r.status, r.raw)
		}
		if n := len(w.svc.asked); n != 2 || w.svc.asked[1].Record != "sub_2@1" || w.svc.asked[1].Seats != 4 {
			t.Errorf("asked %+v; want the fourth seat of the second subscription too", w.svc.asked)
		}
		w.covered(t)
		agreed(t, w, 4)
	})
	t.Run("an invitation the second one sells no seat for", func(t *testing.T) {
		w := newSeatWorld(t)
		w.svc.set(func(s *seatService) { s.seats = 4 }) // bought ahead at the first, not reported
		if _, err := w.owner.st.SetSeatsAgreed(t.Context(), w.tenant, func(string) bool { return true }, 4, w.owner.ck.t); err != nil {
			t.Fatal(err)
		}
		w.takeOver(t, 3)
		w.svc.set(func(s *seatService) {
			over := s.after
			s.after = func() { over(); w.svc.set(func(s *seatService) { s.err = errLost }) }
		})
		if r := w.invite("fourth"); r.status == http.StatusCreated {
			t.Error("the invitation is kept on the strength of the first subscription's seats")
		}
		agreed(t, w, 3)
	})
	t.Run("a freed seat", func(t *testing.T) {
		w := newSeatWorld(t)
		w.remove("member")
		w.takeOver(t, 5)
		c, err := w.owner.st.SeatCheck(t.Context(), w.tenant)
		if err != nil {
			t.Fatal(err)
		}
		if err := lowerOnly(w.owner.st, w.modules, w.owner.turns)(t.Context(), c.TenantID, w.owner.ck.t); err == nil {
			t.Error("the check counts as handled, and nothing was asked of the second subscription")
		}
		agreed(t, w, 5)
		w.seatWorker(t)
		if _, seats := w.svc.stands(); seats != 2 {
			t.Errorf("%d seats paid for in the end, want 2", seats)
		}
	})
	t.Run("the Owner's change", func(t *testing.T) {
		w := newSeatWorld(t)
		w.takeOver(t, 5)
		if r := w.switchTo(yearlyFor3); r.status != http.StatusServiceUnavailable || r.body.Error.Message != changeFailed {
			t.Errorf("change = %d %s, want 503: the plan it was made to is not the team's any more", r.status, r.raw)
		}
		agreed(t, w, 5)
	})
	t.Run("a report of the same one", func(t *testing.T) {
		w := newSeatWorld(t)
		w.svc.set(func(s *seatService) {
			s.after = func() {
				if _, _, err := w.owner.st.SetPlan(t.Context(), w.tenant, store.Plan{Plan: store.PlanTeam, Interval: store.IntervalMonth, Status: store.StatusActive,
					Record: "sub_t@2", Seats: 3, AtMilli: w.owner.ck.t.UnixMilli() - 1}, w.owner.ck.t.Unix()); err != nil {
					t.Error(err)
				}
			}
		})
		if r := w.invite("fourth"); r.status != http.StatusCreated {
			t.Fatalf("invitation = %d %s", r.status, r.raw)
		}
		if p, err := w.owner.st.TenantPlan(t.Context(), w.tenant, w.owner.ck.t.Unix()); err != nil || p.SeatsAgreed != 4 || len(w.svc.asked) != 1 {
			t.Errorf("%d seats agreed to after %d calls, %v; want the answer's 4 after one", p.SeatsAgreed, len(w.svc.asked), err)
		}
	})
}

// stands has the billing service report the subscription with status.
func (w seatWorld) stands(t *testing.T, status string) {
	t.Helper()
	_, seats := w.svc.stands()
	p := store.Plan{Plan: store.PlanTeam, Interval: store.IntervalMonth, Status: status, Record: "sub_t", Seats: seats}
	if status == store.StatusCancelsAtPeriodEnd {
		p.PeriodEnd = w.owner.ck.t.Add(20 * 24 * time.Hour).Unix()
	}
	if _, _, err := w.owner.st.SetPlan(t.Context(), w.tenant, p, w.owner.ck.t.Unix()); err != nil {
		t.Fatal(err)
	}
}

// A cancelled or past-due subscription keeps a freed seat, and so the team its mailbox places. Once
// the plan is active again the seat is given back, and mailboxes connected meanwhile are left alone,
// as whenever a team's seats go down (MAI-455).
func TestMailboxOnAFreedSeatThatStays(t *testing.T) {
	for status, refusal := range map[string]error{store.StatusCancelsAtPeriodEnd: ext.ErrCancellationScheduled, store.StatusPastDue: ext.ErrPaymentDue} {
		t.Run(status, func(t *testing.T) {
			w := newSeatWorld(t) // 3 seats, 2 mailboxes each
			want := func(when string, limit, seats int) {
				t.Helper()
				if n := w.limit(t); n != limit {
					t.Errorf("%s: %d mailboxes allowed, want %d", when, n, limit)
				}
				if _, n := w.svc.stands(); n != seats {
					t.Errorf("%s: %d seats paid for, want %d", when, n, seats)
				}
			}
			full := func(when string) {
				t.Helper()
				if r := w.connect("more"); r.status != http.StatusConflict || r.body.Error.Code != "mailbox_limit" {
					t.Errorf("%s, one more mailbox = %d %s, want 409 mailbox_limit", when, r.status, r.raw)
				}
			}
			w.stands(t, status)
			w.remove("member")
			w.svc.set(func(s *seatService) { s.err = refusal })
			var held SeatsHeld
			if err := lowerOnly(w.owner.st, w.modules, w.owner.turns)(t.Context(), w.tenant, w.owner.ck.t); !errors.As(err, &held) {
				t.Fatalf("giving the seat back = %v, want it held", err)
			}
			want("the seat stays", 6, 3)
			for i := range 6 {
				if r := w.connect(fmt.Sprint("m", i)); r.status != http.StatusCreated {
					t.Fatalf("mailbox %d of the 6 paid for = %d %s", i+1, r.status, r.raw)
				}
			}
			full("the 6 paid for connected")

			w.svc.set(func(s *seatService) { s.err = nil })
			w.stands(t, store.StatusActive)
			want("active again", 4, 3)
			full("active again")
			w.seatWorker(t)
			want("given back", 4, 2)
			if have, err := w.owner.st.PlacedAccounts(t.Context(), w.tenant); err != nil || len(have) != 6 {
				t.Errorf("%d mailboxes, %v; want all 6 left alone", len(have), err)
			}
		})
	}
}

// A mailbox whose secret was deleted is held to the smaller plan asked for too (MAI-407).
func TestSignInAgainBesideASmallerPlan(t *testing.T) {
	w := newSeatWorld(t)
	theirs := w.member.call(http.MethodPost, "/api/accounts", accountBody, http.StatusCreated)["account"].(map[string]any)["id"]
	w.remove("admin")
	w.seatsStay(t)
	if r := w.owner.do(http.MethodPost, teamForget+"?sub=user_m", ""); r.status != http.StatusNoContent {
		t.Fatalf("forget = %d %s", r.status, r.raw)
	}
	w.seatsStay(t)
	for i := range 4 {
		if r := w.connect(fmt.Sprint("m", i)); r.status != http.StatusCreated {
			t.Fatalf("mailbox = %d %s", r.status, r.raw)
		}
	}
	w.svc.set(func(s *seatService) { s.err = errLost })
	if r := w.switchTo(monthlyFor2); r.status != http.StatusServiceUnavailable {
		t.Fatalf("change = %d %s", r.status, r.raw)
	}
	w.member.teamSignIn("user_m", "member@team.test")
	again := func() reply {
		return w.member.do(http.MethodPatch, fmt.Sprint("/api/accounts/", id(theirs)), `{"password":"again"}`)
	}
	if r := again(); r.status != http.StatusConflict {
		t.Errorf("a password for a fifth mailbox on the way to 4 = %d %s, want 409", r.status, r.raw)
	}
	w.owner.ck.t = w.owner.ck.t.Add(store.AskedFor)
	if r := again(); r.status != http.StatusOK {
		t.Errorf("once the change was not made = %d %s", r.status, r.raw)
	}
}

// "This is your plan already" settles a smaller plan asked for before with no answer: it was not
// made, and its limit ends then (MAI-455).
func TestSamePlanEndsASmallerOne(t *testing.T) {
	w := newSeatWorld(t)
	w.alone(t, 3)
	w.svc.set(func(s *seatService) { s.err = errLost })
	if r := w.switchTo(toPro); r.status != http.StatusServiceUnavailable {
		t.Fatalf("change = %d %s", r.status, r.raw)
	}
	if n := w.limit(t); n != 3 {
		t.Fatalf("%d mailboxes on the way to Pro, want 3", n)
	}
	w.svc.set(func(s *seatService) { s.err = nil })
	if r := w.switchTo(`{"plan":"team","interval":"month","seats":3}`); r.status != http.StatusConflict || r.body.Error.Code != "same_plan" {
		t.Fatalf("the current plan again = %d %s, want 409 same_plan", r.status, r.raw)
	}
	if n := w.limit(t); n != 6 {
		t.Errorf("%d mailboxes, want the 6 of the plan it is", n)
	}
}

// How many mailboxes each plan gives that a tenant may be on, at the edges.
func TestMailboxesOf(t *testing.T) {
	terms := func(mailboxes int) ext.PlanTerms {
		return ext.PlanTerms{Limits: ext.Limits{Mailboxes: mailboxes, Seats: 1}}
	}
	team := terms(2)
	team.PerSeat, team.MinSeats, team.MaxSeats = true, 2, 6
	b := &ext.Billing{Plans: map[string]ext.PlanTerms{store.PlanTrial: terms(4), store.PlanPersonal: terms(3), store.PlanPro: terms(store.NoLimit), store.PlanTeam: team}}
	on := func(plan string, seats int) store.PlanState {
		return store.PlanState{Plan: store.Plan{Plan: plan, Seats: seats, Status: store.StatusActive}, SeatsAgreed: seats}
	}
	ended := on(store.PlanEnded, 0)
	ended.EndedAt = 1
	small := []store.PlanAsked{{Plan: store.PlanPersonal}}
	due := on(store.PlanTeam, 5)
	due.Status = store.StatusPastDue
	for _, c := range []struct {
		name string
		p    store.MailboxPlan
		want int
	}{
		{"a freed seat", store.MailboxPlan{PlanState: on(store.PlanTeam, 5), SeatFreed: true, SeatsUsed: 3}, 6},
		{"the least number of seats", store.MailboxPlan{PlanState: on(store.PlanTeam, 3), SeatFreed: true, SeatsUsed: 1}, 4},
		{"more people than the plan sells seats", store.MailboxPlan{PlanState: on(store.PlanTeam, 9), SeatFreed: true, SeatsUsed: 7}, 18},
		{"a freed seat asked to be given back, which stays", store.MailboxPlan{PlanState: due, SeatFreed: true, SeatsUsed: 3,
			Asked: []store.PlanAsked{{Plan: store.PlanTeam, Seats: 3, Freed: true}}}, 10},
		{"an ended plan, whatever was asked for", store.MailboxPlan{PlanState: ended, Asked: small}, 4},
		{"no limit", store.MailboxPlan{PlanState: on(store.PlanPro, 0)}, store.NoLimit},
		{"no limit, on the way to one", store.MailboxPlan{PlanState: on(store.PlanPro, 0), Asked: small}, 3},
		{"on the way to none", store.MailboxPlan{PlanState: on(store.PlanPersonal, 0), Asked: []store.PlanAsked{{Plan: store.PlanPro}}}, 3},
	} {
		if n := mailboxesOf(b, c.p); n != c.want {
			t.Errorf("%s: %d mailboxes, want %d", c.name, n, c.want)
		}
	}
}
