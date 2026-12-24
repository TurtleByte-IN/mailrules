package api

import (
	"context"
	"errors"
	"time"

	"github.com/TurtleByte-IN/mailrules/ext"
	"github.com/TurtleByte-IN/mailrules/internal/store"
)

// The seats of a plan sold by the seat follow the team (MAI-247). A seat is a member or an
// invitation waiting (store.SeatsUsed). An invitation past the paid seats buys the seats the
// team then needs at once, before it is kept (handleInvitationCreate), and is refused past the
// most the plan sells; a seat freed, by a member who left or an invitation revoked, withdrawn
// or expired, is given back by the seat worker (LowerSeats), never below the plan's least.
// Both change the seats alone (ext.PlanChange.SeatsOnly): the plan and period are the ones the
// subscription has at the billing service, which an Owner may have changed since the last report.
// Joining without an invitation buys none: it is refused while every seat is taken.

// perSeat returns the terms of the tenant's plan in p when the daemon may change its seats:
// a plan sold by the seat that the tenant subscribed to and that has not ended.
func perSeat(b *ext.Billing, p store.PlanState) (ext.PlanTerms, bool) {
	if b == nil || p.Ended() || p.Record == "" || p.Seats <= 0 {
		return ext.PlanTerms{}, false
	}
	t := b.Plans[p.Plan.Plan]
	return t, t.PerSeat
}

// seatsAtLeast is the build's seat limit (seatLimit), but at least seats: the seats the
// billing module was just asked for, which the plan has before the module reports them.
func (s *server) seatsAtLeast(seats int) store.SeatLimit {
	limit := s.seatLimit()
	if limit == nil || seats == 0 {
		return limit
	}
	return func(p store.PlanState) int {
		if l := limit(p); l < 0 || l > seats {
			return l
		}
		return seats
	}
}

// seatsNeeded is how many seats a tenant in p whose invitation was refused by full asks the
// billing module for, to keep it: one more than it uses, at least the plan's least. 0 when
// its plan cannot gain seats that way: not sold by the seat, not subscribed, or at the most it
// sells (maxSeats), which full then says (SeatLimitError.Most).
func seatsNeeded(b *ext.Billing, p store.PlanState, full *store.SeatLimitError) int {
	t, ok := perSeat(b, p)
	if !ok {
		return 0
	}
	need := max(full.Used+1, minSeats(t))
	if need > maxSeats(t) {
		full.Most = maxSeats(t)
		return 0
	}
	return need
}

// SeatsHeld is LowerSeats refused for as long as the subscription stands as it does: it is
// cancelled or about to pause, or a renewal is unpaid. Asking again before Until is no use, unless the module
// reports the subscription active first (store.SetPlan makes the check due then).
type SeatsHeld struct {
	Until time.Time
	Err   error
}

func (e SeatsHeld) Error() string { return e.Err.Error() }
func (e SeatsHeld) Unwrap() error { return e.Err }

// seatsHeldFor is how long a check is held when the end of the paid period is not known, or
// has passed.
const seatsHeldFor = 24 * time.Hour

// LowerSeats is, for the seat worker, how a tenant's paid seats come down once a seat is
// freed (store.SeatCheck): when its plan is sold by the seat, it asks the billing module for
// the seats the tenant uses, never fewer than the plan's least, and for nothing else to change
// (ext.SeatsFreed). It asks even when that is the number the daemon last heard of: seats
// bought for an invitation moments ago may not be reported yet (Host.SetPlan), and asking
// for the number the subscription has already changes nothing (ext.Billing.ChangePlan), so
// asking twice is safe. The seats are not kept up for company sign-in: fewer than it comes
// with, and no add-on, end it once reported (companySignInAllowed). A refusal that stands
// is a SeatsHeld. Nil in a build that sells no plans.
//
// A cancelled plan whose paid period is over has ended for the daemon by its date alone. The
// subscription may run on all the same, its cancellation undone and the report of that lost, so
// the billing module is still asked: only a reported end settles the check (store.SetPlan).
func LowerSeats(st *store.Store, modules []ext.Module) func(ctx context.Context, tenantID int64, now time.Time) error {
	b := billingOf(modules)
	if b == nil {
		return nil
	}
	return func(ctx context.Context, tenantID int64, now time.Time) error {
		p, err := st.TenantPlan(ctx, tenantID, now.Unix())
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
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
		err = b.ChangePlan(ctx, ext.PlanChange{TenantID: tenantID, Record: p.Record, Plan: p.Plan.Plan, Interval: p.Interval, Seats: target,
			CompanySignIn: p.CompanySignInAddOn, SeatsOnly: ext.SeatsFreed})
		if errors.Is(err, ext.ErrCancellationScheduled) || errors.Is(err, ext.ErrPauseScheduled) || errors.Is(err, ext.ErrPaymentDue) {
			until := time.Unix(p.PeriodEnd, 0)
			if !until.After(now) {
				until = now.Add(seatsHeldFor)
			}
			return SeatsHeld{Until: until, Err: err}
		}
		return err
	}
}
