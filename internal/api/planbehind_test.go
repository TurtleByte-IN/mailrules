package api

import (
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
