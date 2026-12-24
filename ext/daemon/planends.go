package daemon

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/TurtleByte-IN/mailrules/ext"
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
)

// planEndWorker has the billing module end the plan of each tenant nobody is left in
// (store.PlanEnd), at least once: it stays queued, across restarts and for as long as it takes,
// until the module says that nothing can be charged any more. One that keeps failing is an error,
// so that a person can step in. A build that sells no plans (end is nil) has nothing to end.
type planEndWorker struct {
	store *store.Store
	end   func(ctx context.Context, e ext.PlanEnd) (ext.PlanEndAnswer, error)
	every time.Duration    // 0 = planEndsEvery
	now   func() time.Time // nil = time.Now

	busyUntil time.Time // the billing service takes no requests before this (ext.BusyError)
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
// errors are returned joined.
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
		// The calls before may have taken minutes: somebody may have come back meanwhile.
		e, err := w.store.DuePlanEnd(ctx, e.TenantID, w.clock().Unix())
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err == nil {
			err = w.endOne(ctx, e)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("plan of tenant %d: %w", e.TenantID, err))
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
		var again int64
		if !a.Again.IsZero() {
			again = a.Again.Unix()
		}
		return w.store.PlanEnded(keep, e, a.State, again)
	}
	wait := retryAfter(e.Attempts)
	if busy := (*ext.BusyError)(nil); errors.As(err, &busy) {
		w.busyUntil = w.clock().Add(busy.After)
		wait = max(wait, busy.After)
	}
	switch {
	case ctx.Err() != nil:
		wait = 0 // stopping: it is asked again after the restart
	case unwanted: // it stopped as it should; what is wanted now is due
	default:
		// By the longest pause it has failed for over an hour: the billing service is down, or
		// refuses for a reason that does not pass by itself.
		level, msg := slog.LevelWarn, "the plan of a deleted team is not ended yet; it is tried again"
		switch late := wait >= noticeRetryMax; {
		case late && e.CameBack:
			level, msg = slog.LevelError, "the plan of a team somebody came back to still cannot be made to renew again at the billing service; it is tried again every hour"
		case late:
			level, msg = slog.LevelError, "the plan of a deleted team still cannot be ended at the billing service, and may be charged; it is tried again every hour"
		case e.CameBack:
			msg = "the plan of a team somebody came back to does not renew again yet; it is tried again"
		}
		slog.Log(ctx, level, msg, "tenant_id", e.TenantID, "attempts", e.Attempts+1, "error", err.Error())
	}
	return w.store.PlanEndRetry(keep, e, a.State, w.clock().Add(wait).Unix())
}
