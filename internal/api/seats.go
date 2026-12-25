package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/TurtleByte-IN/mailrules/ext"
	"github.com/TurtleByte-IN/mailrules/internal/store"
)

// The seats of a plan sold by the seat follow the team (MAI-247). A seat is a member or an
// invitation waiting (store.SeatsUsed). An invitation past the paid seats buys the seats the
// team then needs at once, before it is kept (invite), and is refused past the most the plan
// sells; a seat freed, by a member who left or an invitation revoked, withdrawn
// or expired, is given back by the seat worker (LowerSeats), never below the plan's least.
// Both change the seats alone (ext.PlanChange.SeatsOnly): the plan and period are the ones the
// subscription has at the billing service, which an Owner may have changed since the last report.
// Joining without an invitation buys none: it is refused while every seat is taken (signInSeated).
//
// Whatever counts the team's people and has the subscription changed for that count takes the
// tenant's turn (SeatTurns): an invitation until it is kept, an Owner's change of plan and the seat
// worker. So does someone who joins without an invitation. So each counts what the one before it
// did, and none leaves more people than seats (MAI-396, MAI-405).
//
// What only frees a seat takes no turn: a removal, by its request or finished later (LeavingJob),
// a revoked invitation. It queues a check in the transaction that frees the seat, and the seat
// worker counts again in a turn. A count made just before is one too many, never one too few.

// SeatTurns gives one caller at a time the turn to count a tenant's people and change its paid
// seats. The API and the seat worker must share one. It is this process's alone, which is enough:
// one daemon serves a database, and a deploy stops the old one first.
//
// A turn is held across the call to the billing service. Inside it the billing module takes locks
// of its own; nothing that holds one of those may wait for a turn, so Host.SetPlan never does.
type SeatTurns struct {
	mu    sync.Mutex
	taken map[int64]chan struct{} // by tenant; closed when the turn ends
}

// take waits for the tenant's turn and returns what ends it, or ctx's error when ctx ends first.
func (t *SeatTurns) take(ctx context.Context, tenantID int64) (end func(), err error) {
	for {
		t.mu.Lock()
		busy, ok := t.taken[tenantID]
		if !ok {
			mine := make(chan struct{})
			if t.taken == nil {
				t.taken = map[int64]chan struct{}{}
			}
			t.taken[tenantID] = mine
			t.mu.Unlock()
			return func() {
				t.mu.Lock()
				delete(t.taken, tenantID)
				t.mu.Unlock()
				close(mine)
			}, nil
		}
		t.mu.Unlock()
		select {
		case <-busy:
		case <-ctx.Done():
			return nil, fmt.Errorf("waiting for another change of the tenant's seats: %w", ctx.Err())
		}
	}
}

// perSeat returns the terms of the tenant's plan in p when the daemon may change its seats:
// a plan sold by the seat that the tenant subscribed to and that has not ended.
func perSeat(b *ext.Billing, p store.PlanState) (ext.PlanTerms, bool) {
	if b == nil || p.Ended() || p.Record == "" || p.Seats <= 0 {
		return ext.PlanTerms{}, false
	}
	t := b.Plans[p.Plan.Plan]
	return t, t.PerSeat
}

// sameSubscription reports whether two records of a tenant's plan are of one subscription
// (ext.Billing.Subscription).
func sameSubscription(b *ext.Billing, one, other string) bool {
	if one == other {
		return true
	}
	id := b.Subscription(one)
	return id != "" && id == b.Subscription(other)
}

// about recognises the subscription of record by the record its tenant's plan has later.
func about(b *ext.Billing, record string) func(string) bool {
	return func(now string) bool { return sameSubscription(b, record, now) }
}

// errOtherSubscription is an answer about a subscription that the tenant's plan is no longer from: it
// says nothing of the plan (MAI-413).
var errOtherSubscription = errors.New("the billing service answered about a subscription that the plan is no longer from")

// seatsConfirmed is the build's seat limit (seatLimit), but on a plan sold by the seat only the
// seats confirmed for this invitation, of the subscription of record: those last reported may be
// behind (MAI-396), and those of another subscription are not the plan's (MAI-413).
func (s *server) seatsConfirmed(seats int, record string) store.SeatLimit {
	limit := s.seatLimit()
	if limit == nil {
		return nil
	}
	return func(p store.PlanState) int {
		if _, ok := perSeat(s.billing(), p); ok {
			if !sameSubscription(s.billing(), record, p.Record) {
				return 0
			}
			return seats
		}
		return limit(p)
	}
}

// signInSeated is store.SignIn. Someone who joins a team on a plan sold by the seat without an invitation
// takes one of its seats: that is counted in the tenant's turn, and by the seats the billing service
// last agreed to. Those last reported may be more, when a seat was given back or an Owner chose
// fewer moments ago (MAI-405). While the answer to an Owner's change, or to a freed seat given back,
// is lost they may be fewer still: those asked for (store.PlanAsked, MAI-448, MAI-457). Nobody else
// waits for a turn: a first try without one finds out who has to.
func (s *server) signInSeated(ctx context.Context, in store.Identity) (store.SignedIn, error) {
	limit := s.seatLimit()
	if limit == nil {
		return s.store.SignIn(ctx, in, s.now().Unix(), nil)
	}
	joins := false
	made, err := s.store.SignIn(ctx, in, s.now().Unix(), func(p store.PlanState) int {
		if _, ok := perSeat(s.billing(), p); ok {
			joins = true
			return 0
		}
		return limit(p)
	})
	var full *store.SeatLimitError
	if !joins || !errors.As(err, &full) {
		return made, err
	}
	end, err := s.SeatTurns.take(ctx, full.TenantID)
	if err != nil {
		return store.SignedIn{}, err
	}
	defer end()
	plan, err := s.store.MailboxPlan(ctx, full.TenantID, s.now().Unix())
	if err != nil {
		return store.SignedIn{}, err
	}
	return s.store.SignIn(ctx, in, s.now().Unix(), func(p store.PlanState) int {
		if _, ok := perSeat(s.billing(), p); !ok {
			return limit(p)
		}
		seats := p.SeatsAgreed
		for _, a := range plan.Asked {
			if n := limit(store.PlanState{Plan: store.Plan{Plan: a.Plan, Seats: a.Seats}}); !a.Agreed && n >= 0 { // one agreed to is in SeatsAgreed
				seats = min(seats, n)
			}
		}
		return seats
	})
}

// seatsAgreed stores the seats the billing module says the subscription of record has now.
func (s *server) seatsAgreed(ctx context.Context, tenantID int64, record string, seats int) {
	if _, err := s.store.SetSeatsAgreed(context.WithoutCancel(ctx), tenantID, about(s.billing(), record), seats, s.now()); err != nil {
		slog.ErrorContext(ctx, "could not store the seats the billing service agreed to", "error", err.Error())
	}
}

// seatsRefused reports whether err is the billing module's clear refusal of a change of seats: it
// looked at the subscription, which has too few and gets no more now: nothing was bought. Any other error may be
// silence, that tells nothing of the seats.
func seatsRefused(err error) bool {
	for _, refusal := range []error{ext.ErrPaymentDue, ext.ErrPaymentDeclined, ext.ErrNoPaymentMethod, ext.ErrChargeLimit, ext.ErrSeatsNotSold, ext.ErrNotSoldBySeat, ext.ErrPaused, ext.ErrPauseScheduled, ext.ErrCancellationScheduled, ext.ErrRenewing} {
		if errors.Is(err, refusal) {
			return true
		}
	}
	return false
}

// seatBuyingFor is how long a seat may be bought for an invitation before the seat worker takes it
// for one bought in vain: longer than an invitation can take, so only after the daemon stopped
// half-way (store.SeatBuying).
const seatBuyingFor = 10 * time.Minute

// seatsNeeded is how many seats a tenant in p whose invitation was refused by full asks the
// billing module for, to keep it: one more than it uses, at least the plan's least. 0 when
// its plan cannot gain seats that way: not sold by the seat, not subscribed, or past the most it
// sells (maxSeats) and the seats it has, which full then says (SeatLimitError.Most).
func seatsNeeded(b *ext.Billing, p store.PlanState, full *store.SeatLimitError) int {
	t, ok := perSeat(b, p)
	if !ok {
		return 0
	}
	need := max(full.Used+1, minSeats(t))
	if most := max(maxSeats(t), p.Seats, p.SeatsAgreed); need > most {
		full.Limit, full.Most = most, maxSeats(t)
		return 0
	}
	return need
}

// SeatsHeld is LowerSeats refused for as long as the subscription stands as it does: it is
// cancelled, paused or about to be, a payment is due or was refused, or it has fewer seats than the
// team needs and its price sells no more. Asking again before Until is no use,
// unless the module reports the subscription active first (store.SetPlan makes the check due then).
type SeatsHeld struct {
	Until time.Time
	Err   error
}

func (e SeatsHeld) Error() string { return e.Err.Error() }
func (e SeatsHeld) Unwrap() error { return e.Err }

// seatsHeldFor is how long a check is held when what refused it may pass on any day, with a
// report that may be lost: a payment is made, a card replaced, a pause ends, a price sells more seats. So it is when the end of the paid
// period, which a cancellation waits for, is not known or has passed.
const seatsHeldFor = 24 * time.Hour

// renewingFor is how long a check is held while the subscription is about to renew.
const renewingFor = 30 * time.Minute

// LowerSeats is, for the seat worker, how a tenant's paid seats come down once a seat is
// freed (store.SeatCheck), in the tenant's turn (turns, the API's): when its plan is sold by the
// seat, it asks the billing module for the seats the tenant uses, never fewer than the plan's
// least, and for nothing else to change
// (ext.SeatsFreed), unless the subscription has what the Owner chose since, whose answer was lost
// (store.SeatCheck.Kept): then the choice was made, and stands. It asks even when that is the number the daemon last heard of: seats
// bought for an invitation moments ago may not be reported yet (Host.SetPlan), and asking
// for the number the subscription has already changes nothing (ext.Billing.ChangePlan), so
// asking twice is safe. settle is told of the check as it was in this turn and what came of it (nil:
// handled), and its error returned, before the turn ends: a check that is gone by then cannot be
// taken for one queued in the next turn. It is not called when there is no check any more, or the
// turn did not come. The seats are not kept up for company sign-in: fewer than it comes
// with, and no add-on, end it once reported (companySignInAllowed). A team larger than the plan
// sells (support arranged its seats) keeps them: a number that is not sold can only be refused. A
// refusal that stands is a SeatsHeld. Nil in a build that sells no plans.
//
// A cancelled plan whose paid period is over has ended for the daemon by its date alone. The
// subscription may run on all the same, its cancellation undone and the report of that lost, so
// the billing module is still asked: only a reported end settles the check (store.SetPlan). A
// paused subscription is not asked about while it is reported so, nor is a check settled meanwhile.
//
// A check that is to cover the team (store.CoverSeats) then asks for a seat for everyone, when it is
// not known that they have one: an invitation was kept while the module did not answer.
func LowerSeats(st *store.Store, modules []ext.Module, turns *SeatTurns) func(ctx context.Context, tenantID int64, now time.Time, settle func(store.SeatCheck, error) error) error {
	b := billingOf(modules)
	if b == nil {
		return nil
	}
	lower := lowerSeats(st, b)
	return func(ctx context.Context, tenantID int64, now time.Time, settle func(store.SeatCheck, error) error) error {
		began := time.Now()
		end, err := turns.take(ctx, tenantID)
		if err != nil {
			return err
		}
		defer end()
		check, err := st.SeatCheck(ctx, tenantID)
		if errors.Is(err, store.ErrNotFound) {
			return nil // settled while this waited (handlePlanChange)
		}
		if err != nil {
			return err
		}
		return settle(check, lower(ctx, check, now, func() time.Time { return now.Add(time.Since(began)) }))
	}
}

// lowerSeats is what LowerSeats does in the tenant's turn for a check still queued. clock is the
// time as it goes on from now, when the check was begun: the turn and the answer may take long, and a
// report of the time in between is older than what is asked for and agreed to after it.
//
// That a freed seat is asked to be given back is written down first (store.AskPlan): while the answer
// is lost, nobody may join on that seat (signInSeated, MAI-457).
func lowerSeats(st *store.Store, b *ext.Billing) func(ctx context.Context, check store.SeatCheck, now time.Time, clock func() time.Time) error {
	return func(ctx context.Context, check store.SeatCheck, now time.Time, clock func() time.Time) error {
		tenantID := check.TenantID
		p, err := st.TenantPlan(ctx, tenantID, now.Unix())
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if p.Status == store.StatusPaused {
			return SeatsHeld{Until: now.Add(seatsHeldFor), Err: ext.ErrPaused}
		}
		if p.Ended() && p.Seats > 0 { // by its date: a reported end has no seats
			p.Plan.Plan, p.EndedAt = store.PlanTeam, 0
		}
		t, ok := perSeat(b, p)
		if !ok {
			return nil
		}
		used, err := st.SeatsUsed(ctx, tenantID, now.Unix())
		if err != nil {
			return err
		}
		target := max(minSeats(t), used)
		if target > maxSeats(t) {
			return nil
		}
		ask := func(change ext.SeatChange, kept []ext.SeatChoice) (int, error) {
			seats, err := b.ChangePlan(ctx, ext.PlanChange{TenantID: tenantID, Record: p.Record, Plan: p.Plan.Plan, Interval: p.Interval, Seats: target,
				CompanySignIn: p.CompanySignInAddOn, SeatsOnly: change, Kept: kept})
			if err != nil {
				return 0, err
			}
			same, err := st.SetSeatsAgreed(context.WithoutCancel(ctx), tenantID, about(b, p.Record), seats, clock())
			if err == nil && !same {
				err = errOtherSubscription // the check is of the plan's seats, and waits for the next turn
			}
			return seats, err
		}
		seats := 0
		if check.Freed > 0 {
			var kept []ext.SeatChoice
			for _, k := range check.Kept {
				kept = append(kept, ext.SeatChoice{Record: k.Record, Interval: k.Interval, Seats: k.Seats})
			}
			wish := store.PlanAsked{Plan: p.Plan.Plan, Seats: target, At: clock().UnixMilli(), Freed: true}
			if err := st.AskPlan(ctx, tenantID, wish); err != nil {
				return err
			}
			seats, err = ask(ext.SeatsFreed, kept)
			if seatsRefused(err) || errors.Is(err, errOtherSubscription) { // the plan's seats are as they were
				if err := st.PlanRefused(context.WithoutCancel(ctx), tenantID, wish); err != nil { // it counts for store.AskedFor
					slog.ErrorContext(ctx, "could not forget that a freed seat was asked to be given back", "error", err.Error())
				}
			}
		}
		if err == nil && check.Cover && seats < used {
			if _, err = ask(ext.SeatsAdded, nil); errors.Is(err, ext.ErrNotSoldBySeat) {
				return nil // its Owner can take people out (teamOrOwner)
			}
		}
		switch {
		case errors.Is(err, ext.ErrPaymentDue), errors.Is(err, ext.ErrPaymentDeclined), errors.Is(err, ext.ErrNoPaymentMethod), errors.Is(err, ext.ErrChargeLimit), errors.Is(err, ext.ErrSeatsNotSold), errors.Is(err, ext.ErrPaused):
			return SeatsHeld{Until: now.Add(seatsHeldFor), Err: err}
		case errors.Is(err, ext.ErrRenewing):
			return SeatsHeld{Until: now.Add(renewingFor), Err: err}
		case errors.Is(err, ext.ErrCancellationScheduled), errors.Is(err, ext.ErrPauseScheduled):
			until := time.Unix(p.PeriodEnd, 0)
			if !until.After(now) {
				until = now.Add(seatsHeldFor)
			}
			return SeatsHeld{Until: until, Err: err}
		}
		return err
	}
}
