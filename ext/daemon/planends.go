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

// once handles the plans due, longest waiting first. One that fails does not hold up the rest;
// the errors are returned joined.
func (w *planEndWorker) once(ctx context.Context) error {
	waiting, err := w.store.WaitingPlanEnds(ctx, w.clock().Unix(), planEndsBatch)
	if err != nil {
		return err
	}
	var errs []error
	for _, e := range waiting {
		if ctx.Err() != nil {
			break
		}
		if err := w.endOne(ctx, e); err != nil {
			errs = append(errs, fmt.Errorf("plan of tenant %d: %w", e.TenantID, err))
		}
	}
	return errors.Join(errs...)
}

// endOne asks the module to end one plan and records its answer, also while the daemon stops:
// what the module keeps (its state) must not be lost.
func (w *planEndWorker) endOne(ctx context.Context, e store.PlanEnd) error {
	keep := context.WithoutCancel(ctx)
	if w.end == nil {
		return w.store.PlanEnded(keep, e, e.State, 0)
	}
	callCtx, cancel := context.WithTimeout(ctx, planEndTimeout)
	a, err := w.end(callCtx, ext.PlanEnd{TenantID: e.TenantID, Records: e.Records, AtPeriodEnd: e.AtPeriodEnd, Since: time.Unix(e.Since, 0), State: e.State})
	cancel()
	if err == nil {
		var again int64
		if !a.Again.IsZero() {
			again = a.Again.Unix()
		}
		return w.store.PlanEnded(keep, e, a.State, again)
	}
	wait := retryAfter(e.Attempts)
	if ctx.Err() == nil {
		// By the longest pause it has failed for over an hour: the billing service is down, or
		// refuses for a reason that does not pass by itself.
		level, msg := slog.LevelWarn, "the plan of a deleted team is not ended yet; it is tried again"
		if wait >= noticeRetryMax {
			level, msg = slog.LevelError, "the plan of a deleted team still cannot be ended at the billing service, and may be charged; it is tried again every hour"
		}
		slog.Log(ctx, level, msg, "tenant_id", e.TenantID, "attempts", e.Attempts+1, "error", err.Error())
	} else {
		wait = 0 // stopping: it is asked again after the restart
	}
	return w.store.PlanEndRetry(keep, e, a.State, w.clock().Add(wait).Unix())
}
