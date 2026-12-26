package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/TurtleByte-IN/mailrules/ext"
	"github.com/TurtleByte-IN/mailrules/internal/events"
	"github.com/TurtleByte-IN/mailrules/internal/overdue"
	"github.com/TurtleByte-IN/mailrules/internal/store"
)

const (
	// letGoTimeout is how long the sign-in service has to let go of a person, and askTimeout
	// for each of the short calls after it (gone). Together they are less than
	// store.LeavingFor: the job below leaves a request alone that long.
	letGoTimeout = 2 * time.Minute
	askTimeout   = 30 * time.Second
	// settleAfter is how long after a call that failed the service is asked again: by then it
	// has done what it was asked, or will not. Only then is "still here" taken for an answer.
	settleAfter = time.Minute
	// askAgain is how long after an answer that said nothing the service is asked again.
	askAgain = 5 * time.Minute
	// leavingEvery is how often the job looks for people to ask about.
	leavingEvery = time.Minute
)

// errNotSaid is a removal whose outcome the sign-in service could not say: it may have
// happened, and LeavingJob goes on asking.
var errNotSaid = errors.New("the sign-in service could not say what became of it")

// letGo has the sign-in service let go of a person marked as leaving, with ask. A call that
// fails may have done it all the same (its answer was lost), so the service is then asked: nil
// means that the person is gone there and is to be forgotten here (finishLeaving). On an error
// they stay, marked, until the service says what became of it (LeavingJob); it is errNotSaid
// when the service could not say so yet. It goes on when the browser goes away.
func (s *server) letGo(ctx context.Context, l store.Leaving, ask func(ctx context.Context) error) error {
	ctx = context.WithoutCancel(ctx)
	asking, cancel := context.WithTimeout(ctx, letGoTimeout)
	defer cancel()
	err := ask(asking)
	if err == nil {
		return nil
	}
	gone, gerr := s.gone(ctx, l)
	if gone {
		slog.WarnContext(ctx, "the sign-in service let go of a person although its answer was an error; going on", "user_id", l.UserID, "error", err.Error())
		return nil
	}
	if gerr != nil {
		slog.WarnContext(ctx, "the sign-in service could not say whether it let go of a person; it is asked again", "user_id", l.UserID, "error", gerr.Error())
		err = fmt.Errorf("%w: %w", errNotSaid, err)
	}
	if serr := s.store.AskLeavingAt(ctx, l, s.now().Add(settleAfter).Unix()); serr != nil { // it is asked after store.LeavingFor
		slog.ErrorContext(ctx, "could not note when to ask about a person who is leaving", "error", serr.Error())
	}
	return err
}

// gone asks the sign-in service whether it has let go of the person: deleted them, for one who
// deletes their own account, else taken them out of the team's organisation. Only true means
// they may be forgotten; an error means that the service could not say.
func (s *server) gone(ctx context.Context, l store.Leaving) (bool, error) {
	parent := ctx
	ctx, cancel := context.WithTimeout(parent, askTimeout)
	defer cancel()
	id, err := s.store.UserIdentity(ctx, l.UserID)
	if err != nil {
		return false, err
	}
	_, org, err := s.store.TenantOrganisation(ctx, l.TenantID)
	if err != nil {
		return false, err
	}
	who := ext.Identity{Provider: id.Provider, Subject: id.Subject, Tenant: org}
	if l.Own() {
		m := s.signIn()
		if m == nil {
			return false, errors.New("no module signs people in")
		}
		if m.DeleteIdentity == nil {
			return false, nil // the service is never asked to
		}
		deleted, err := m.IdentityDeleted(ctx, who)
		if err != nil || !deleted {
			return false, err
		}
		// The deletion that failed may have stopped after the person, before the rest the
		// service has of them, such as their organisation.
		again, cancel := context.WithTimeout(parent, askTimeout)
		defer cancel()
		if err := m.DeleteIdentity(again, who); err != nil {
			slog.ErrorContext(ctx, "the sign-in service deleted a person, but perhaps not all it has of them", "user_id", l.UserID, "error", err.Error())
		}
		return true, nil
	}
	team := s.team()
	if team == nil || org == "" {
		return false, errors.New("no module, or no organisation, to ask about a member")
	}
	return team.MemberRemoved(ctx, l.TenantID, who)
}

// finishLeaving forgets a person the sign-in service let go of (store.FinishLeaving). One
// forgotten already is not an error.
func (s *server) finishLeaving(ctx context.Context, l store.Leaving) error {
	id, err := s.store.UserIdentity(ctx, l.UserID)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	return s.forgetIdentity(ctx, id.Provider, id.Subject, func(ctx context.Context, _, _ string, now int64) (store.Forget, error) {
		return s.store.FinishLeaving(ctx, l, id, now)
	})
}

// LeavingJob finishes the removals and account deletions whose outcome at the sign-in service
// is not known: the call failed, or the daemon stopped before it forgot the person. It asks
// the service. A person who is gone there is forgotten as the request would have done; one who
// is still there is a member in full again; while the service cannot say, nothing is deleted,
// the person counts as gone in what is decided about the team, and it is asked again. When it
// has not said for store.LeavingAlertAfter, an error is logged, and again every overdue.Every
// (report).
type LeavingJob struct {
	s          *server
	unreadable map[string]bool // the marks reported as unreadable since the start
}

// NewLeavingJob is the job for a build's options, those its handler has.
func NewLeavingJob(o Options) LeavingJob {
	s := &server{Options: o, store: o.Store, now: o.Now}
	if s.now == nil {
		s.now = time.Now
	}
	if s.Hub == nil {
		s.Hub = events.NewHub()
	}
	return LeavingJob{s: s, unreadable: map[string]bool{}}
}

// Run runs the job now and then every minute, until ctx is done.
func (j LeavingJob) Run(ctx context.Context) {
	tick := time.NewTicker(leavingEvery)
	defer tick.Stop()
	for {
		if err := j.Once(ctx); err != nil && ctx.Err() == nil {
			slog.ErrorContext(ctx, "finishing interrupted removals failed", "error", err.Error())
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// Once asks about everyone there is to ask about now. One that fails does not keep the others
// from their turn; the failures are returned joined.
func (j LeavingJob) Once(ctx context.Context) error {
	due, unreadable, err := j.s.store.UnsettledLeavings(ctx, j.s.now().Unix())
	if err != nil {
		return err
	}
	for _, u := range unreadable { // each once, not every minute
		if at := fmt.Sprint(u.TenantID, " ", u.Key); !j.unreadable[at] {
			j.unreadable[at] = true
			slog.ErrorContext(ctx, "a removal under way cannot be read; it is not finished, and the team's members cannot be changed", "tenant_id", u.TenantID, "setting", u.Key)
		}
	}
	var errs []error
	var unsaid []overdue.Item
	answered := map[int64]bool{}
	for _, l := range due {
		if ctx.Err() != nil {
			break
		}
		said, err := j.settle(ctx, l)
		if err != nil {
			errs = append(errs, fmt.Errorf("user %d: %w", l.UserID, err))
		}
		answered[l.UserID] = said
		if !said {
			unsaid = append(unsaid, l.Item())
		}
	}
	if overdue.Due(unsaid, j.s.now().Unix()) && ctx.Err() == nil {
		errs = append(errs, j.report(ctx, answered))
	}
	return errors.Join(errs...)
}

// report logs one error for everyone the service should have told us about by now, but those it has
// just answered for: the service is what they share. It comes when one more begins to hang, and
// otherwise every overdue.Every. Its text says who hangs and for how long, so that each is new to
// whoever is told of errors (package overdue). It logs nothing when those it would have come for were
// settled in the same run: someone may have two marks, of which only the first got no answer.
func (j LeavingJob) report(ctx context.Context, answered map[int64]bool) error {
	now := j.s.now()
	hanging, err := j.s.store.HangingLeavings(ctx, now.Unix())
	if err != nil {
		return err
	}
	hanging = slices.DeleteFunc(hanging, func(l store.Leaving) bool { return answered[l.UserID] })
	var items []overdue.Item
	var ids []int64
	for _, l := range hanging {
		if i := slices.Index(ids, l.UserID); i >= 0 { // someone may have more than one mark
			items[i].Since = min(items[i].Since, l.Item().Since)
			items[i].ReportAt = min(items[i].ReportAt, l.Item().ReportAt)
			continue
		}
		items, ids = append(items, l.Item()), append(ids, l.UserID)
	}
	if !overdue.Due(items, now.Unix()) {
		return nil
	}
	slog.ErrorContext(ctx, overdue.Text("removal", "user", items, now.Unix())+": the sign-in service has not said whether it let go of them; nothing of theirs is deleted, and it is asked again", "people", len(ids), "user_ids", ids)
	var errs []error
	for _, l := range hanging {
		if err := j.s.store.ReportLeavingAt(ctx, l, now.Add(overdue.Every).Unix()); err != nil {
			errs = append(errs, fmt.Errorf("user %d: %w", l.UserID, err))
		}
	}
	return errors.Join(errs...)
}

// askAgain has the service asked about the person again in a while.
func (j LeavingJob) askAgain(ctx context.Context, l store.Leaving) error {
	return j.s.store.AskLeavingAt(ctx, l, j.s.now().Add(askAgain).Unix())
}

// settle asks about one person and does what the answer says; said is false when there was
// none.
func (j LeavingJob) settle(ctx context.Context, l store.Leaving) (said bool, err error) {
	gone, err := j.s.gone(ctx, l)
	switch {
	case errors.Is(err, store.ErrNotFound): // forgotten and removed meanwhile
		return true, j.s.store.StopLeaving(ctx, l)
	case err != nil:
		if ctx.Err() != nil {
			return true, nil // stopping: it is asked after the restart
		}
		slog.WarnContext(ctx, "the sign-in service could not say whether it let go of a person; it is asked again later", "user_id", l.UserID, "error", err.Error())
		return false, j.askAgain(ctx, l)
	case !gone:
		slog.InfoContext(ctx, "a removal did not happen at the sign-in service; the person stays", "user_id", l.UserID)
		return true, j.s.store.StopLeaving(ctx, l)
	}
	slog.InfoContext(ctx, "finishing a removal that was interrupted", "user_id", l.UserID, "own_account", l.Own())
	return true, j.s.finishLeaving(context.WithoutCancel(ctx), l)
}
