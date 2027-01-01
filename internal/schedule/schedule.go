// Package schedule is the Cleanup that runs by itself: every hour, or every day at a time in
// the person's time zone, it takes the emails the chosen rules match in the chosen mailboxes
// and folders, such as login codes older than a day.
//
// What keeps it safe: a schedule is switched on only from a check whose emails the person saw;
// only the chosen rules act, and "always keep" senders come first; a run over the limit takes
// nothing and pauses; a chosen rule that changed pauses it until the next check; an email the
// person unticked, or put back with undo, is never taken. It moves no mail itself: a run is
// cleanup batches, sorted and undone as a manual Cleanup's are (worker.Manager.SortAll).
package schedule

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	_ "time/tzdata" // the zones a browser reports, also in the distroless image

	"github.com/TurtleByte-IN/mailrules/internal/composer"
	"github.com/TurtleByte-IN/mailrules/internal/events"
	"github.com/TurtleByte-IN/mailrules/internal/mail"
	"github.com/TurtleByte-IN/mailrules/internal/pipeline"
	"github.com/TurtleByte-IN/mailrules/internal/store"
	"github.com/TurtleByte-IN/mailrules/internal/worker"
)

// atOnce is how many schedules run at the same time: many are due on the hour.
const atOnce = 4

var (
	// ErrStale means the check is gone, replaced, or the rules changed since.
	ErrStale = errors.New("the check is no longer current")
	// ErrNotReady means the check is still running or failed.
	ErrNotReady = errors.New("the check is not ready")
	// ErrOverLimit means more emails are selected than the schedule may move in a run.
	ErrOverLimit = errors.New("over the schedule's limit")
	// ErrRunning means a run of the schedule, or a cleanup of one of its mailboxes, is going.
	ErrRunning = errors.New("a cleanup is already running")
)

// Service holds the schedules' checks and runs what is due.
type Service struct {
	Store *store.Store
	// Mailbox returns an account's open connection (worker.Manager.Mailbox).
	Mailbox func(accountID int64) (mail.Mailbox, error)
	// SortAll applies what a run decided (worker.Manager.SortAll).
	SortAll func(ctx context.Context, runs []worker.SortRun) ([]store.Batch, error)
	// Decider is the deciding step of a cleanup of an account's mail, its model calls booked
	// and counted as a cleanup's.
	Decider func(ctx context.Context, v store.Viewer, acct store.Account) (pipeline.Decider, error)
	// Ended, when set, says whether a tenant's plan has ended: nothing of it runs then.
	Ended         func(ctx context.Context, tenantID int64) (bool, error)
	Hub           *events.Hub
	BodyChars     int
	DryRunDefault bool
	Now           func() time.Time // nil = time.Now
	// Ctx is the daemon's life: checks end with it. nil = until they are through.
	Ctx context.Context //nolint:containedctx // a check outlives the request that began it

	mu     sync.Mutex
	checks map[int64]*Check // by user: one each, in memory, as a manual check is (MAI-44)
	nextID int64
	wg     sync.WaitGroup
	turns  chan struct{}
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Service) life(ctx context.Context) context.Context {
	if s.Ctx != nil {
		return s.Ctx
	}
	return context.WithoutCancel(ctx)
}

// Wait blocks until every check and run that was begun has ended.
func (s *Service) Wait() { s.wg.Wait() }

var clock = regexp.MustCompile(`^([01][0-9]|2[0-3]):[0-5][0-9]$`)

// Problem is what is wrong with how often a schedule runs: the field and a sentence, or "".
func Problem(c store.Schedule) (field, msg string) {
	switch {
	case c.Every != store.EveryHour && c.Every != store.EveryDay:
		return "every", "How often must be hour or day."
	case c.Every == store.EveryDay && !clock.MatchString(c.At):
		return "at", "Enter the time as HH:MM on a 24-hour clock, such as 15:00."
	case c.TimeZone == "" || c.TimeZone == "Local":
		return "time_zone", "Unknown time zone. Use an IANA name, such as Europe/Berlin."
	}
	if _, err := time.LoadLocation(c.TimeZone); err != nil {
		return "time_zone", "Unknown time zone. Use an IANA name, such as Europe/Berlin."
	}
	return "", ""
}

// Next is when a schedule next runs after now: on the hour, or at its time of day, as the
// clock in its time zone shows it.
func Next(c store.Schedule, now time.Time) (time.Time, error) {
	if _, msg := Problem(c); msg != "" {
		return time.Time{}, errors.New(msg)
	}
	loc, err := time.LoadLocation(c.TimeZone)
	if err != nil {
		return time.Time{}, err
	}
	n := now.In(loc)
	if c.Every == store.EveryHour {
		_, offset := n.Zone() // some zones are not a whole number of hours from UTC
		const hour = 3600
		return time.Unix((now.Unix()+int64(offset))/hour*hour+hour-int64(offset), 0), nil
	}
	hh, _ := strconv.Atoi(c.At[:2])
	mm, _ := strconv.Atoi(c.At[3:])
	at := time.Date(n.Year(), n.Month(), n.Day(), hh, mm, 0, 0, loc)
	if !at.After(now) {
		at = time.Date(n.Year(), n.Month(), n.Day()+1, hh, mm, 0, 0, loc)
	}
	return at, nil
}

// Check is a schedule's emails as they stand: what its next run would take. It is held in
// memory until the person switches the schedule on with it, or starts another.
type Check struct {
	ID     string
	Config store.Schedule // as asked; ID 0 = a new schedule

	cancel context.CancelFunc
	set    ruleset
	fresh  bool // the schedule is new or its rules changed: what it knew is dropped

	mu     sync.Mutex
	status string // worker.CheckRunning | CheckReady | CheckFailed
	msg    string
	done   int
	total  int
	found  scan
}

// State is a check read back.
type State struct {
	ID          string
	Config      store.Schedule
	Status      string
	Error       string
	Done, Total int
	DryRun      bool
	Items       []Item // newest first, once it is ready
	Kept        Kept
	Offline     []int64
	Listed      int // emails in the folders
	Left        int // of those, the ones later runs look at
}

// State returns the check as it stands.
func (c *Check) State() State {
	c.mu.Lock()
	defer c.mu.Unlock()
	return State{ID: c.ID, Config: c.Config, Status: c.status, Error: c.msg, Done: c.done, Total: c.total, DryRun: c.set.dry,
		Items: c.found.items, Kept: c.found.kept, Offline: c.found.offline, Listed: c.found.listed, Left: c.found.left}
}

// Current returns the person's current check, or nil.
func (s *Service) Current(v store.Viewer) *Check {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.checks[v.UserID]
}

// Discard drops the person's current check.
func (s *Service) Discard(v store.Viewer) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c := s.checks[v.UserID]; c != nil {
		c.cancel()
		delete(s.checks, v.UserID)
	}
}

// StartCheck looks up, in the background, which emails a schedule set as cfg would take now. It
// moves nothing, but really asks the model. cfg.ID names the schedule being changed or looked
// at, 0 a new one. It replaces the person's current check.
func (s *Service) StartCheck(ctx context.Context, cfg store.Schedule) (*Check, error) {
	if cfg.ID != 0 {
		old, err := s.Store.Schedule(ctx, cfg.Viewer(), cfg.ID)
		if err != nil {
			return nil, err
		}
		cfg.Fingerprint, cfg.Senders, cfg.CreatedAt = old.Fingerprint, old.Senders, old.CreatedAt
	}
	set, err := s.load(ctx, cfg)
	if err != nil {
		return nil, err
	}
	run, cancel := context.WithCancel(store.WithTenant(s.life(ctx), cfg.TenantID))
	c := &Check{Config: cfg, cancel: cancel, set: set, fresh: cfg.ID == 0 || cfg.Fingerprint != set.print, status: worker.CheckRunning}
	s.mu.Lock()
	s.nextID++
	c.ID = strconv.FormatInt(s.nextID, 10)
	if s.checks == nil {
		s.checks = map[int64]*Check{}
	}
	if old := s.checks[cfg.UserID]; old != nil {
		old.cancel()
	}
	s.checks[cfg.UserID] = c
	s.mu.Unlock()
	s.wg.Go(func() {
		defer cancel()
		var found scan
		err := worker.Guard(run, "the check of a cleanup schedule panicked", 0, func() (err error) {
			found, err = s.scan(run, cfg, set, true, c.fresh, func(done, total int) {
				c.mu.Lock()
				c.done, c.total = done, total
				c.mu.Unlock()
			})
			return err
		})
		if run.Err() != nil {
			return // replaced, discarded or the daemon is stopping
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		switch {
		case err != nil || found.undecided > 0:
			if err != nil {
				slog.ErrorContext(run, "the check of a cleanup schedule failed", "schedule", cfg.ID, "error", err.Error())
			}
			c.status, c.msg = worker.CheckFailed, "The check stopped: the mail server or the AI model failed. Try again."
		case len(found.offline) > 0 && found.listed == 0:
			c.status, c.msg = worker.CheckFailed, "The chosen mailboxes are offline right now. Try again in a few minutes."
		default:
			c.status, c.found = worker.CheckReady, found
		}
	})
	return c, nil
}

// SwitchOn switches a schedule on as its ready check says, creating it when it is new. exclude are
// the positions in State.Items of the emails the person unticked, which it never takes. once
// allows one run above the limit: it starts at once, with the emails that are left.
func (s *Service) SwitchOn(ctx context.Context, v store.Viewer, checkID string, exclude []int, once bool) (store.Schedule, error) {
	chk := s.Current(v)
	if chk == nil || chk.ID != checkID {
		return store.Schedule{}, ErrStale
	}
	st := chk.State()
	if st.Status != worker.CheckReady {
		return store.Schedule{}, ErrNotReady
	}
	c := st.Config
	set, err := s.load(ctx, c)
	if err != nil {
		return c, err
	}
	if set.print != chk.set.print || set.dry != chk.set.dry {
		return c, ErrStale
	}
	now := s.now()
	seen := slices.Clone(chk.found.seen)
	at := make(map[mail.MsgRef]int, len(seen))
	for i, e := range seen {
		at[e.Ref] = i
	}
	var items []Item
	for i, it := range st.Items {
		if slices.Contains(exclude, i) {
			seen[at[it.Ref]].State = store.SeenNever
		} else {
			items = append(items, it)
		}
	}
	if len(items) > c.MaxMoves && !once && !set.dry {
		return c, ErrOverLimit
	}
	next, err := Next(c, now)
	if err != nil {
		return c, err
	}
	c.Status, c.Reason, c.Held = store.ScheduleOn, "", 0
	c.Fingerprint, c.Senders, c.DryRun, c.NextAt = set.print, set.senders, set.dry, next.Unix()
	if c.ID == 0 {
		c.CreatedAt = now.Unix()
	}
	if c.ID, err = s.Store.SaveSchedule(ctx, c, seen, chk.fresh); err != nil {
		return c, err
	}
	s.mu.Lock()
	if s.checks[v.UserID] == chk { // used
		delete(s.checks, v.UserID)
	}
	s.mu.Unlock()
	s.changed(c)
	if once && len(items) > 0 {
		run, ok, err := s.Store.OpenScheduleRun(ctx, c, now.Unix())
		if err != nil {
			return c, err
		}
		if !ok {
			return c, ErrRunning
		}
		run.DryRun, run.Matched, run.Offline = set.dry, len(items), st.Offline
		if err := s.take(store.WithTenant(s.life(ctx), c.TenantID), c, run, items); err != nil {
			return c, err
		}
	}
	return c, nil
}

// List returns the person's schedules, after pausing any that may not run as it is.
func (s *Service) List(ctx context.Context, v store.Viewer) ([]store.Schedule, error) {
	cs, err := s.Store.Schedules(ctx, v)
	if err != nil {
		return nil, err
	}
	for i := range cs {
		if cs[i], _, err = s.hold(ctx, cs[i]); err != nil {
			return nil, err
		}
	}
	return cs, nil
}

// hold pauses a schedule that is on but may not run as it is, until the person has checked its
// emails again: a chosen rule changed, dry-run was switched off, or its mailboxes are gone.
func (s *Service) hold(ctx context.Context, c store.Schedule) (store.Schedule, ruleset, error) {
	set, err := s.load(ctx, c)
	if err != nil || c.Status != store.ScheduleOn {
		return c, set, err
	}
	why := ""
	switch {
	case set.print != c.Fingerprint:
		why = store.PausedRules
	case c.DryRun && !set.dry:
		why = store.PausedDryRun
	default:
		why = store.PausedMailboxes
		for _, id := range c.AccountIDs {
			ok, err := s.Store.CanSee(ctx, c.Viewer(), id)
			if err != nil {
				return c, set, err
			}
			if ok {
				why = ""
				break
			}
		}
	}
	if why == "" {
		return c, set, nil
	}
	return s.pause(ctx, c, why, 0), set, nil
}

// pause pauses c and returns it as it then is. A failure to store it is logged: the schedule
// does not run now either way.
func (s *Service) pause(ctx context.Context, c store.Schedule, why string, held int) store.Schedule {
	if err := s.Store.PauseSchedule(ctx, c, why, held); err != nil {
		slog.ErrorContext(ctx, "could not pause a cleanup schedule", "schedule", c.ID, "error", err.Error())
	}
	c.Status, c.Reason, c.Held = store.SchedulePaused, why, held
	slog.InfoContext(ctx, "cleanup schedule paused", "schedule", c.ID, "reason", why, "held", held)
	s.changed(c)
	return c
}

func (s *Service) changed(c store.Schedule) {
	s.Hub.Publish(c.TenantID, 0, events.SchedulesChanged, nil)
}

// Run runs what is due, every minute, until ctx is done, and then waits for what it began. The
// first look is a minute after the start: the mailboxes are connected by then.
func (s *Service) Run(ctx context.Context) {
	defer s.Wait()
	if err := s.Store.RecoverScheduleRuns(ctx, s.now().Unix()); err != nil && ctx.Err() == nil {
		slog.ErrorContext(ctx, "could not recover interrupted cleanup runs", "error", err.Error())
	}
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if err := s.Tick(ctx); err != nil && ctx.Err() == nil {
			slog.ErrorContext(ctx, "the cleanup schedules could not be read", "error", err.Error())
		}
	}
}

// Tick begins a run of every schedule that is due, each in the background (Wait).
func (s *Service) Tick(ctx context.Context) error {
	due, err := s.Store.DueSchedules(ctx, s.now().Unix())
	if err != nil {
		return err
	}
	s.mu.Lock()
	if s.turns == nil {
		s.turns = make(chan struct{}, atOnce)
	}
	s.mu.Unlock()
	for _, c := range due {
		s.wg.Go(func() {
			select {
			case s.turns <- struct{}{}:
				defer func() { <-s.turns }()
			case <-ctx.Done():
				return
			}
			if err := s.runDue(store.WithTenant(ctx, c.TenantID), c); err != nil && ctx.Err() == nil {
				slog.ErrorContext(ctx, "a scheduled cleanup failed", "schedule", c.ID, "tenant_id", c.TenantID, "error", err.Error())
			}
		})
	}
	return nil
}

// runDue is one run of a schedule that is due.
func (s *Service) runDue(ctx context.Context, c store.Schedule) (err error) {
	if s.Ended != nil {
		if over, err := s.Ended(ctx, c.TenantID); err != nil || over {
			return err // it stays due, and runs once there is a plan again
		}
	}
	c, set, err := s.hold(ctx, c)
	if err != nil || c.Status != store.ScheduleOn {
		return err
	}
	now := s.now()
	next, err := Next(c, now)
	if err != nil {
		return err
	}
	run, ok, err := s.Store.ClaimSchedule(ctx, c, next.Unix(), now.Unix())
	if err != nil || !ok {
		return err
	}
	// What a run came to must be on record even while the daemon stops, except that it was cut
	// off: the next start finds that out (store.RecoverScheduleRuns).
	rec := context.WithoutCancel(ctx)
	defer func() {
		if err != nil && ctx.Err() == nil {
			run.Status = store.RunFailed
			err = errors.Join(err, s.Store.SaveScheduleRun(rec, c, run))
			s.changed(c)
		}
	}()
	var found scan
	err = worker.Guard(ctx, "a scheduled cleanup panicked", 0, func() (err error) {
		found, err = s.scan(ctx, c, set, false, false, nil)
		return err
	})
	if err != nil {
		return err
	}
	if err := s.Store.SaveSeen(rec, c, found.seen); err != nil {
		return err
	}
	if len(found.offline) == 0 {
		c.Senders = set.senders // a mailbox that was not read has still to hear of a sender
	}
	c.DryRun = set.dry
	if err := s.Store.NoteSchedule(rec, c); err != nil {
		return err
	}
	run.DryRun, run.Matched, run.Undecided, run.Offline = set.dry, len(found.items), found.undecided, found.offline
	if len(found.items) > c.MaxMoves && !set.dry {
		run.Status = store.RunStopped
		if err := s.Store.SaveScheduleRun(rec, c, run); err != nil {
			return err
		}
		s.pause(rec, c, store.PausedLimit, len(found.items))
		return nil
	}
	return s.take(ctx, c, run, found.items)
}

// take has a run's emails sorted, one batch per mailbox, and records how that ended once it has.
// A mailbox that went offline meanwhile waits for the next run; when one of them is being
// sorted by someone else, the whole run is taken back and due again in a minute.
func (s *Service) take(ctx context.Context, c store.Schedule, run store.ScheduleRun, items []Item) error {
	rec := context.WithoutCancel(ctx)
	byAccount := map[int64][]composer.CheckRow{}
	for _, it := range items {
		byAccount[it.Ref.AccountID] = append(byAccount[it.Ref.AccountID], it.CheckRow)
	}
	var (
		mu     sync.Mutex
		failed bool
		left   int
	)
	finish := func() { // mu is held
		run.Status = store.RunDone
		if failed {
			run.Status = store.RunFailed
		}
		if run.DryRun && !failed { // on record once is enough
			seen := make([]store.Seen, len(items))
			for i, it := range items {
				seen[i] = it.seen
				seen[i].State = store.SeenDry
			}
			if err := s.Store.SaveSeen(rec, c, seen); err != nil {
				slog.ErrorContext(rec, "could not note a dry run", "schedule", c.ID, "error", err.Error())
			}
		}
		if err := s.Store.SaveScheduleRun(rec, c, run); err != nil {
			slog.ErrorContext(rec, "could not record a scheduled cleanup", "schedule", c.ID, "error", err.Error())
		}
		slog.InfoContext(rec, "scheduled cleanup finished", "schedule", c.ID, "run", run.ID, "status", run.Status,
			"emails", run.Matched, "offline", len(run.Offline), "dry_run", run.DryRun)
		s.changed(c)
	}
	var sorts []worker.SortRun
	for _, id := range c.AccountIDs {
		rows := byAccount[id]
		if len(rows) == 0 {
			continue
		}
		sorts = append(sorts, worker.SortRun{AccountID: id, Folder: strings.Join(foldersOf(rows), ", "), Rows: rows, ScheduleRun: run.ID,
			Done: func(status string) {
				defer s.wg.Done()
				if s.Ctx != nil && s.Ctx.Err() != nil {
					return // the daemon is stopping: the run is recovered at the next start
				}
				mu.Lock()
				defer mu.Unlock()
				failed = failed || status != store.BatchDone
				if left--; left == 0 {
					finish()
				}
			}})
	}
	// start hands sorts over; the lock keeps the first to end from taking the run for finished.
	start := func(rs []worker.SortRun) error {
		mu.Lock()
		defer mu.Unlock()
		left += len(rs)
		s.wg.Add(len(rs))
		_, err := s.SortAll(ctx, rs)
		if err != nil { // none was started
			left -= len(rs)
			s.wg.Add(-len(rs))
		}
		return err
	}
	err := error(nil)
	if len(sorts) > 0 {
		err = start(sorts)
	}
	switch {
	case errors.Is(err, worker.ErrCleanupRunning):
		c.NextAt = s.now().Unix()
		if err := s.Store.PostponeSchedule(rec, c, run.ID); err != nil {
			return err
		}
		slog.InfoContext(ctx, "a mailbox is being sorted; the scheduled cleanup waits", "schedule", c.ID)
		return nil
	case errors.Is(err, worker.ErrNotConnected): // one went offline since it was read: the others go on
		mu.Lock()
		left++ // until every mailbox was tried
		mu.Unlock()
		for _, r := range sorts {
			if err := start([]worker.SortRun{r}); err != nil {
				slog.WarnContext(ctx, "a scheduled cleanup could not sort a mailbox", "schedule", c.ID, "account", r.AccountID, "error", err.Error())
				mu.Lock()
				run.Offline = append(slices.Clone(run.Offline), r.AccountID)
				run.Matched -= len(r.Rows)
				mu.Unlock()
			}
		}
		mu.Lock()
		defer mu.Unlock()
		if left--; left == 0 {
			finish()
		}
		return nil
	case err != nil:
		return fmt.Errorf("sort: %w", err)
	case len(sorts) == 0:
		mu.Lock()
		defer mu.Unlock()
		finish()
	}
	return nil
}

func foldersOf(rows []composer.CheckRow) []string {
	var out []string
	for _, r := range rows {
		if !slices.Contains(out, r.Ref.Folder) {
			out = append(out, r.Ref.Folder)
		}
	}
	return out
}
