package daemon

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/TurtleByte-IN/mailrules/internal/api"
	"github.com/TurtleByte-IN/mailrules/internal/events"
	"github.com/TurtleByte-IN/mailrules/internal/store"
)

const (
	// seatsEvery is how often the worker looks for seats to give back: the billing module
	// hears of a freed seat within about this long.
	seatsEvery = 5 * time.Second
	// seatsCalls is how many calls of the billing module (ext.Billing.ChangePlan) the checks begun
	// at one look may make: 65 in any minute, however many teams wait. The hosted module makes two
	// requests for a call, seldom three, and Paddle takes 240 a minute from one address, then none
	// for the next (https://developer.paddle.com/api-reference/about/rate-limiting): this leaves
	// about half for the people changing their plans.
	seatsCalls = 5
	// seatsAtOnce is how many tenants' checks run at a time, and seatsBatch how many due ones a
	// look reads: more, since those running are among them.
	seatsAtOnce = 20
	seatsBatch  = 50
	// seatsTimeout bounds one call to the billing module.
	seatsTimeout = 30 * time.Second
)

// seatWorker gives back the seats a team freed (store.SeatCheck): for each check queued, it
// has the billing module lower the tenant's paid seats to those it uses, never below the
// plan's least (api.LowerSeats), at least once: a check stays queued, across restarts, until
// the module agrees. One refused for as long as the subscription stands as it does
// (api.SeatsHeld) waits for that to change, asked about once a day at most, instead of being asked
// over and over. In a build that sells no plans (lower is nil) a check is dropped.
//
// Each tenant's check runs beside the others', at most seatsAtOnce at a time: one whose turn or
// whose billing service takes long holds up no other team, nor the next look. A look begins only
// as many as seatsCalls allows; the others wait for the next.
type seatWorker struct {
	store *store.Store
	lower func(ctx context.Context, tenantID int64, now time.Time, settle func(store.SeatCheck, error) error) error // api.LowerSeats
	hub   *events.Hub                                                                                               // told of a check handled: the seats agreed to may be others
	every time.Duration                                                                                             // 0 = seatsEvery
	now   func() time.Time                                                                                          // nil = time.Now

	mu      sync.Mutex
	busy    map[int64]bool // the tenants whose check runs now
	running sync.WaitGroup
}

func (w *seatWorker) clock() time.Time {
	if w.now != nil {
		return w.now()
	}
	return time.Now()
}

// Run handles what is waiting now, and then every few seconds, until ctx is done.
func (w *seatWorker) Run(ctx context.Context) {
	tick := time.NewTicker(cmp.Or(w.every, seatsEvery))
	defer tick.Stop()
	defer w.running.Wait()
	failed := func(err error) {
		if ctx.Err() == nil {
			slog.ErrorContext(ctx, "giving back freed seats failed", "error", err.Error())
		}
	}
	for {
		if err := w.start(ctx, failed); err != nil {
			failed(err)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// once handles the checks due and waits for them. The errors are returned joined.
func (w *seatWorker) once(ctx context.Context) error {
	var mu sync.Mutex
	var errs []error
	err := w.start(ctx, func(err error) {
		mu.Lock()
		defer mu.Unlock()
		errs = append(errs, err)
	})
	w.running.Wait()
	return errors.Join(append(errs, err)...)
}

// start starts the checks due, the longest due first, without waiting for them: as many as
// seatsAtOnce and seatsCalls leave room for. The rest are due still at the next look. failed is told of each
// that failed.
func (w *seatWorker) start(ctx context.Context, failed func(error)) error {
	// Read under the lock: a check that ends while the list is read is settled and not busy any more,
	// and would be started again from an older list.
	w.mu.Lock()
	defer w.mu.Unlock()
	waiting, err := w.store.WaitingSeatChecks(ctx, w.clock().Unix(), seatsBatch)
	if err != nil {
		return err
	}
	if w.busy == nil {
		w.busy = map[int64]bool{}
	}
	calls := 0
	for _, c := range waiting {
		if len(w.busy) >= seatsAtOnce || ctx.Err() != nil {
			return nil
		}
		if w.busy[c.TenantID] {
			continue
		}
		calls++
		if c.Freed > 0 && c.Cover { // one to give back, one to add (api.LowerSeats)
			calls++
		}
		if calls > seatsCalls {
			return nil
		}
		w.busy[c.TenantID] = true
		w.running.Go(func() {
			defer func() {
				w.mu.Lock()
				defer w.mu.Unlock()
				delete(w.busy, c.TenantID)
			}()
			if err := w.check(ctx, c); err != nil {
				failed(fmt.Errorf("seat check of tenant %d: %w", c.TenantID, err))
			}
		})
	}
	return nil
}

// check has one tenant's seats lowered, and settled in the tenant's turn (api.LowerSeats).
func (w *seatWorker) check(ctx context.Context, c store.SeatCheck) error {
	if w.lower == nil {
		return w.settle(ctx, c, nil)
	}
	callCtx, cancel := context.WithTimeout(ctx, seatsTimeout)
	defer cancel()
	err := w.lower(callCtx, c.TenantID, w.clock(), func(c store.SeatCheck, err error) error {
		if serr := w.settle(ctx, c, err); err != nil || serr != nil {
			return serr
		}
		// The open screens say what a seat costs the team by what it has now: Members, whether an
		// invitation buys one (MAI-430). The billing service's own report may be long in coming.
		w.hub.Publish(c.TenantID, 0, events.PlanChanged, nil)
		return nil
	})
	if err != nil { // its turn did not come, or the database failed
		return w.settle(ctx, c, err)
	}
	return nil
}

// settle deletes a check that was handled (err nil), or puts it off.
func (w *seatWorker) settle(ctx context.Context, c store.SeatCheck, err error) error {
	if err == nil {
		return w.store.SeatCheckDone(context.WithoutCancel(ctx), c)
	}
	if ctx.Err() != nil {
		return nil // stopping: it is handled again after the restart
	}
	var held api.SeatsHeld
	if errors.As(err, &held) {
		slog.InfoContext(ctx, "the subscription's seats cannot be changed as it stands; the team's are looked at again later",
			"tenant_id", c.TenantID, "until", held.Until.UTC(), "reason", err.Error())
		return w.store.SeatCheckRetry(ctx, c, held.Until.Unix())
	}
	slog.WarnContext(ctx, "the billing module did not change a team's seats; it is asked again later",
		"tenant_id", c.TenantID, "attempts", c.Attempts+1, "error", err.Error())
	return w.store.SeatCheckRetry(ctx, c, w.clock().Add(retryAfter(c.Attempts)).Unix())
}
