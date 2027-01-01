package daemon

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/TurtleByte-IN/mailrules/ext"
	"github.com/TurtleByte-IN/mailrules/internal/overdue"
	"github.com/TurtleByte-IN/mailrules/internal/store"
)

const (
	// planEndsEvery is how often the worker looks for plans to end: the billing module hears of a
	// deleted team within about this long.
	planEndsEvery = 5 * time.Second
	// planEndsBatch is how many of them one look handles at most.
	planEndsBatch = 20
	// planEndTimeout bounds one call to the billing module.
	planEndTimeout = 2 * time.Minute
	// planEndClaim is how long a worker has a plan to itself: well past planEndTimeout, so that it
	// lapses only when the worker is gone. Another daemon goes on with the plan then.
	planEndClaim = 5 * time.Minute
)

// planEndWorker has the billing module end the plan of each tenant nobody is left in
// (store.PlanEnd), at least once: it stays queued, across restarts and for as long as it takes,
// until the module says that nothing can be charged any more. One that keeps failing is an error
// (report), so that a person can step in. Of several daemons on one database one at a time works on
// a plan (store.ClaimPlanEnd). A build that sells no plans (end is nil) has nothing to end.
type planEndWorker struct {
	store *store.Store
	end   func(ctx context.Context, e ext.PlanEnd) (ext.PlanEndAnswer, error)
	every time.Duration    // 0 = planEndsEvery
	now   func() time.Time // nil = time.Now

	busyUntil time.Time        // the billing service takes no requests before this (ext.BusyError)
	causes    map[int64]string // why the module last failed, by tenant, for those that failed since the start
}

// planEnder is the billing module's End, nil in a build that sells no plans.
func planEnder(modules []ext.Module) func(ctx context.Context, e ext.PlanEnd) (ext.PlanEndAnswer, error) {
	for _, m := range modules {
		if m.Billing != nil {
			return m.Billing.End
		}
	}
	return nil
}

func (w *planEndWorker) clock() time.Time {
	if w.now != nil {
		return w.now()
	}
	return time.Now()
}

// Run handles what is waiting now, and then every few seconds, until ctx is done.
func (w *planEndWorker) Run(ctx context.Context) {
	tick := time.NewTicker(cmp.Or(w.every, planEndsEvery))
	defer tick.Stop()
	for {
		if err := w.once(ctx); err != nil && ctx.Err() == nil {
			slog.ErrorContext(ctx, "ending the plans of deleted teams failed", "error", err.Error())
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// once handles the plans due, longest waiting first. One that fails does not hold up the rest,
// unless the billing service takes no more requests: nothing is asked then until it does. The
// errors are returned joined. What hangs after that is reported.
func (w *planEndWorker) once(ctx context.Context) error {
	if w.clock().Before(w.busyUntil) {
		return nil
	}
	waiting, err := w.store.WaitingPlanEnds(ctx, w.clock().Unix(), planEndsBatch)
	if err != nil {
		return err
	}
	var errs []error
	for _, e := range waiting {
		if ctx.Err() != nil || w.clock().Before(w.busyUntil) {
			break
		}
		// The calls before may have taken minutes: somebody may have come back meanwhile, or another
		// daemon works on it.
		now := w.clock()
		tenant := e.TenantID
		e, err := w.store.ClaimPlanEnd(ctx, tenant, now.Unix(), now.Add(planEndClaim).Unix())
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err == nil {
			err = w.endOne(ctx, e)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("plan of tenant %d: %w", tenant, err))
		}
	}
	if ctx.Err() == nil {
		errs = append(errs, w.report(ctx))
	}
	return errors.Join(errs...)
}

// report logs an error for the plans that cannot be ended, and one for those that cannot be made to
// renew again: they ask for different things of a person. Each names every team it is about, comes
// when one more begins to hang, and otherwise every overdue.Every. Its text says who hangs and for
// how long, so that each is new to whoever is told of errors (package overdue). They are read once
// the look has done its work, so none it settled is in them.
func (w *planEndWorker) report(ctx context.Context) error {
	now := w.clock()
	hanging, err := w.store.HangingPlanEnds(ctx, now.Unix())
	if err != nil {
		return err
	}
	var errs []error
	for _, kind := range []struct {
		cameBack   bool
		what, text string
	}{
		{false, "plan end", ": the plans of these deleted teams cannot be ended at the billing service, and may still be charged; it is tried again"},
		{true, "plan renewal", ": somebody came back to these teams, and their plans cannot be made to renew again at the billing service; it is tried again"},
	} {
		var items []overdue.Item
		var of []store.PlanEnd
		var teams []int64
		var attempts []int
		var causes []string
		for _, e := range hanging {
			if e.CameBack != kind.cameBack {
				continue
			}
			items, of, teams, attempts = append(items, e.Item()), append(of, e), append(teams, e.TenantID), append(attempts, e.Attempts)
			if c := w.causes[e.TenantID]; c != "" && !slices.Contains(causes, c) {
				causes = append(causes, c)
			}
		}
		if !overdue.Due(items, now.Unix()) {
			continue
		}
		slog.ErrorContext(ctx, overdue.Text(kind.what, "team", items, now.Unix())+kind.text, "tenant_ids", teams, "attempts", attempts, "error", strings.Join(causes, "; "))
		for _, e := range of {
			if err := w.store.ReportPlanEndAt(ctx, e, now.Add(overdue.Every).Unix()); err != nil {
				errs = append(errs, fmt.Errorf("plan of tenant %d: %w", e.TenantID, err))
			}
		}
	}
	return errors.Join(errs...)
}

// endOne asks the module to do what e wants and records its answer, also while the daemon stops:
// what the module keeps (its state) must not be lost.
//
// Somebody may come back while the module is asked. It asks again whether to go on right before
// each change (ext.PlanEnd.Keep); what it changes after that is known from its state, and the row,
// due again since, has it undone at the next look.
func (w *planEndWorker) endOne(ctx context.Context, e store.PlanEnd) error {
	keep := context.WithoutCancel(ctx)
	if w.end == nil {
		return w.store.PlanEnded(keep, e, e.State, 0)
	}
	ask := ext.PlanEnd{TenantID: e.TenantID, Made: time.Unix(e.Made, 0), Records: e.Records, AtPeriodEnd: e.Gone == 0 && !e.CameBack, CameBack: e.CameBack,
		Since: time.UnixMilli(e.Since), State: e.State}
	if e.Gone != 0 {
		ask.Gone = time.UnixMilli(e.Gone)
	}
	unwanted := false
	ask.Keep = func(ctx context.Context, state string) error {
		err := w.store.KeepPlanEndState(ctx, e, state)
		unwanted = unwanted || errors.Is(err, store.ErrNotFound)
		return err
	}
	callCtx, cancel := context.WithTimeout(ctx, planEndTimeout)
	a, err := w.end(callCtx, ask)
	cancel()
	if err == nil {
		delete(w.causes, e.TenantID)
		var again int64
		if !a.Again.IsZero() {
			again = a.Again.Unix()
		}
		return w.store.PlanEnded(keep, e, a.State, again)
	}
	wait, failed := retryAfter(e.Attempts), w.clock().Unix()
	if busy := (*ext.BusyError)(nil); errors.As(err, &busy) {
		w.busyUntil = w.clock().Add(busy.After)
		wait = max(wait, busy.After)
	}
	switch {
	case ctx.Err() != nil:
		wait, failed = 0, 0 // stopping: it is asked again after the restart
	case unwanted: // it stopped as it should; what is wanted now is due
	default:
		if w.causes == nil {
			w.causes = map[int64]string{}
		}
		w.causes[e.TenantID] = err.Error()
		msg := "the plan of a deleted team is not ended yet; it is tried again"
		if e.CameBack {
			msg = "the plan of a team somebody came back to does not renew again yet; it is tried again"
		}
		slog.WarnContext(ctx, msg, "tenant_id", e.TenantID, "attempts", e.Attempts+1, "error", err.Error())
	}
	return w.store.PlanEndRetry(keep, e, a.State, failed, w.clock().Add(wait).Unix())
}
