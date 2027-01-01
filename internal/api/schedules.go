package api

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/TurtleByte-IN/mailrules/internal/events"
	"github.com/TurtleByte-IN/mailrules/internal/rules"
	"github.com/TurtleByte-IN/mailrules/internal/schedule"
	"github.com/TurtleByte-IN/mailrules/internal/store"
)

const (
	// maxSchedules is how many schedules one person may have.
	maxSchedules = 50
	// maxMovesAllowed is the highest limit a schedule may have on what one run takes.
	maxMovesAllowed = 10000
	// runsShown is how many of a schedule's latest runs are listed with it.
	runsShown = 5
	// runEmails is how many emails of a batch are listed.
	runEmails = 1000
)

// NewSchedules is the Cleanup that runs by itself for a build's options, those its handler has:
// the daemon runs it (schedule.Service.Run) and hands it to the handler (Options.Schedules), which
// share its checks.
func NewSchedules(o Options) *schedule.Service {
	s := &server{Options: o, store: o.Store, now: o.Now}
	if s.now == nil {
		s.now = time.Now
	}
	if s.Hub == nil {
		s.Hub = events.NewHub()
	}
	svc := &schedule.Service{Store: o.Store, SortAll: o.SortAll, Decider: s.cleanupDecider, Hub: s.Hub, Now: s.now}
	if o.Exec != nil {
		svc.Mailbox, svc.DryRunDefault = o.Exec.Accounts.Mailbox, o.Exec.DryRunDefault
	}
	if o.Settings != nil {
		svc.BodyChars = o.Settings.Env.BodyChars
	}
	if s.billing() != nil {
		svc.Ended = func(ctx context.Context, tenantID int64) (bool, error) {
			if tenantID == store.SelfHostTenant {
				return false, nil
			}
			p, err := s.store.TenantPlan(ctx, tenantID, s.now().Unix())
			return p.Ended(), err
		}
	}
	return svc
}

// scheduleConfig is what a schedule does and when: the contract's CleanupScheduleConfig.
type scheduleConfig struct {
	RuleIDs    []int64  `json:"rule_ids"`
	AccountIDs []int64  `json:"account_ids"`
	Folders    []string `json:"folders"`
	Every      string   `json:"every"`
	At         string   `json:"at"` // "" for every hour
	TimeZone   string   `json:"time_zone"`
	Limit      int      `json:"limit"`
}

func configJSON(c store.Schedule) scheduleConfig {
	return scheduleConfig{RuleIDs: c.RuleIDs, AccountIDs: c.AccountIDs, Folders: c.Folders, Every: c.Every, At: c.At, TimeZone: c.TimeZone, Limit: c.MaxMoves}
}

type scheduleRunJSON struct {
	ID        int64       `json:"id"`
	StartedAt int64       `json:"started_at"`
	Status    string      `json:"status"`
	DryRun    bool        `json:"dry_run"`
	Matched   int         `json:"matched"`
	Undecided int         `json:"undecided"`
	Offline   []int64     `json:"offline"`
	Batches   []batchJSON `json:"batches"`
}

type scheduleJSON struct {
	scheduleConfig
	ID        int64             `json:"id"`
	Status    string            `json:"status"`
	Reason    string            `json:"reason"`
	Held      int               `json:"held"`
	NextAt    *int64            `json:"next_at"` // null while paused
	CreatedAt int64             `json:"created_at"`
	Runs      []scheduleRunJSON `json:"runs"`
}

func (s *server) scheduleJSON(ctx context.Context, v store.Viewer, c store.Schedule) (scheduleJSON, error) {
	out := scheduleJSON{scheduleConfig: configJSON(c), ID: c.ID, Status: c.Status, Reason: c.Reason, Held: c.Held, CreatedAt: c.CreatedAt, Runs: []scheduleRunJSON{}}
	if c.Status == store.ScheduleOn {
		out.NextAt = ts(c.NextAt)
	}
	runs, err := s.store.ScheduleRuns(ctx, c, runsShown)
	if err != nil {
		return out, err
	}
	for _, r := range runs {
		rj := scheduleRunJSON{ID: r.ID, StartedAt: r.StartedAt, Status: r.Status, DryRun: r.DryRun, Matched: r.Matched, Undecided: r.Undecided,
			Offline: append([]int64{}, r.Offline...), Batches: []batchJSON{}}
		bs, err := s.store.RunBatches(ctx, v, r.ID)
		if err != nil {
			return out, err
		}
		for _, b := range bs {
			bj, err := s.batchJSON(ctx, v, b)
			if err != nil {
				return out, err
			}
			rj.Batches = append(rj.Batches, bj)
		}
		out.Runs = append(out.Runs, rj)
	}
	return out, nil
}

// handleSchedules lists the signed-in person's own schedules with their latest runs.
func (s *server) handleSchedules(w http.ResponseWriter, r *http.Request) {
	cs, err := s.Schedules.List(r.Context(), viewer(r))
	if err != nil {
		internalError(w, r, err)
		return
	}
	items := make([]scheduleJSON, len(cs))
	for i, c := range cs {
		if items[i], err = s.scheduleJSON(r.Context(), viewer(r), c); err != nil {
			internalError(w, r, err)
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

// handleScheduleCheck looks up which emails a schedule would take now, before it is switched on:
// a new one, or with schedule_id one being changed, resumed or looked at. It answers at once;
// the emails come through GET.
func (s *server) handleScheduleCheck(w http.ResponseWriter, r *http.Request) {
	var in struct {
		scheduleConfig
		ScheduleID int64 `json:"schedule_id"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	ctx, v := r.Context(), viewer(r)
	all, err := s.store.Rules(ctx, v.TenantID)
	if err != nil {
		internalError(w, r, err)
		return
	}
	if len(in.RuleIDs) == 0 {
		invalid(w, "rule_ids", "Pick at least one rule.")
		return
	}
	ids, ok := pickedRules(w, all, in.RuleIDs)
	if !ok {
		return
	}
	if len(in.AccountIDs) == 0 {
		invalid(w, "account_ids", "Pick at least one mailbox.")
		return
	}
	accounts, ok := s.cleanupMailboxes(w, r, cleanupStart{AccountIDs: in.AccountIDs})
	if !ok {
		return
	}
	var folders []string
	for _, f := range in.Folders {
		if f = strings.TrimSpace(f); f != "" && !slices.Contains(folders, f) {
			folders = append(folders, f)
		}
	}
	cfg := store.Schedule{ID: in.ScheduleID, TenantID: v.TenantID, UserID: v.UserID, RuleIDs: ids, AccountIDs: accounts, Folders: folders,
		Every: in.Every, At: in.At, TimeZone: in.TimeZone, MaxMoves: in.Limit}
	if cfg.Every == store.EveryHour {
		cfg.At = ""
	}
	field, msg := schedule.Problem(cfg)
	switch {
	case len(folders) == 0 || len(folders) > 50:
		invalid(w, "folders", "Pick at least one folder, and at most 50.")
		return
	case msg != "":
		invalid(w, field, msg)
		return
	case in.Limit < 1 || in.Limit > maxMovesAllowed:
		invalid(w, "limit", "The limit must be between 1 and 10000 emails.")
		return
	}
	if in.ScheduleID == 0 {
		have, err := s.store.Schedules(ctx, v)
		if err != nil {
			internalError(w, r, err)
			return
		}
		if len(have) >= maxSchedules {
			invalid(w, "schedule_id", "You have 50 schedules, which is the most there can be. Delete one first.")
			return
		}
	}
	chk, err := s.Schedules.StartCheck(ctx, cfg)
	if err != nil {
		fail(w, r, err, "schedule")
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"check": s.scheduleCheckJSON(chk.State())})
}

type scheduleCheckRow struct {
	Index      int            `json:"index"`
	AccountID  int64          `json:"account_id"`
	Folder     string         `json:"folder"`
	From       string         `json:"from"`
	Subject    string         `json:"subject"`
	ReceivedAt *int64         `json:"received_at"`
	RuleID     int64          `json:"rule_id"`
	RuleName   string         `json:"rule_name"`
	Actions    []rules.Action `json:"actions"`
	Reason     string         `json:"reason"`
}

type scheduleKept struct {
	Count     int    `json:"count"`
	From      string `json:"from"`
	Subject   string `json:"subject"`
	AccountID int64  `json:"account_id"`
	Folder    string `json:"folder"`
}

type scheduleCheckJSON struct {
	scheduleConfig
	ID         string             `json:"id"`
	ScheduleID *int64             `json:"schedule_id"`
	Status     string             `json:"status"`
	Error      string             `json:"error"`
	Done       int                `json:"done"`
	Total      int                `json:"total"`
	DryRun     bool               `json:"dry_run"`
	NextAt     *int64             `json:"next_at"` // when the schedule would run first
	Listed     int                `json:"listed"`
	Left       int                `json:"left"`
	Offline    []int64            `json:"offline"`
	Kept       *scheduleKept      `json:"kept"`
	Rows       []scheduleCheckRow `json:"rows"`
}

func (s *server) scheduleCheckJSON(st schedule.State) scheduleCheckJSON {
	out := scheduleCheckJSON{scheduleConfig: configJSON(st.Config), ID: st.ID, ScheduleID: ts(st.Config.ID), Status: st.Status, Error: st.Error,
		Done: st.Done, Total: st.Total, DryRun: st.DryRun, Listed: st.Listed, Left: st.Left, Offline: append([]int64{}, st.Offline...), Rows: []scheduleCheckRow{}}
	if next, err := schedule.Next(st.Config, s.now()); err == nil {
		out.NextAt = ts(next.Unix())
	}
	if k := st.Kept; k.Count > 0 {
		out.Kept = &scheduleKept{Count: k.Count, From: k.From, Subject: k.Subject, AccountID: k.AccountID, Folder: k.Folder}
	}
	for i, it := range st.Items {
		out.Rows = append(out.Rows, scheduleCheckRow{Index: i, AccountID: it.Ref.AccountID, Folder: it.Ref.Folder, From: it.From, Subject: it.Subject,
			ReceivedAt: ts(it.ReceivedAt), RuleID: it.Outcome.RuleID, RuleName: it.Outcome.RuleName,
			Actions: append([]rules.Action{}, it.Outcome.Actions...), Reason: it.Outcome.Reason})
	}
	return out
}

// handleScheduleCheckGet returns the person's current check of a schedule, or null.
func (s *server) handleScheduleCheckGet(w http.ResponseWriter, r *http.Request) {
	chk := s.Schedules.Current(viewer(r))
	if chk == nil {
		writeJSON(w, http.StatusOK, map[string]any{"check": nil})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"check": s.scheduleCheckJSON(chk.State())})
}

// handleScheduleCheckDelete drops it: the person pressed Cancel.
func (s *server) handleScheduleCheckDelete(w http.ResponseWriter, r *http.Request) {
	s.Schedules.Discard(viewer(r))
	w.WriteHeader(http.StatusNoContent)
}

// handleScheduleSave switches a schedule on as its check says, creating it when it is new.
func (s *server) handleScheduleSave(w http.ResponseWriter, r *http.Request) {
	var in struct {
		CheckID string `json:"check_id"`
		Exclude []int  `json:"exclude"`
		Once    bool   `json:"allow_once"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	if in.CheckID == "" {
		invalid(w, "check_id", "Check the emails first.")
		return
	}
	c, err := s.Schedules.SwitchOn(r.Context(), viewer(r), in.CheckID, in.Exclude, in.Once)
	switch {
	case errors.Is(err, schedule.ErrStale):
		writeError(w, http.StatusConflict, "preview_stale", "The rules or settings changed since this check. Check the emails again.", "")
		return
	case errors.Is(err, schedule.ErrNotReady):
		writeError(w, http.StatusConflict, "check_not_ready", "This check is not ready yet.", "")
		return
	case errors.Is(err, schedule.ErrOverLimit):
		invalid(w, "limit", "More emails are selected than the limit. Select fewer emails or change the limit.")
		return
	case errors.Is(err, schedule.ErrRunning):
		writeError(w, http.StatusConflict, "cleanup_running", "This schedule is running right now. Wait for it to finish.", "")
		return
	case err != nil:
		fail(w, r, err, "schedule")
		return
	}
	s.writeSchedule(w, r, c)
}

func (s *server) writeSchedule(w http.ResponseWriter, r *http.Request, c store.Schedule) {
	j, err := s.scheduleJSON(r.Context(), viewer(r), c)
	if err != nil {
		internalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"schedule": j})
}

// handleSchedulePause pauses a schedule. It is switched on again with a check.
func (s *server) handleSchedulePause(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r, "id", "schedule")
	if !ok {
		return
	}
	c, err := s.store.Schedule(r.Context(), viewer(r), id)
	if err == nil {
		err = s.store.PauseSchedule(r.Context(), c, "", 0)
	}
	if err == nil {
		c, err = s.store.Schedule(r.Context(), viewer(r), id)
	}
	if err != nil {
		fail(w, r, err, "schedule")
		return
	}
	s.publish(r, 0, events.SchedulesChanged, nil)
	s.writeSchedule(w, r, c)
}

// handleScheduleDelete deletes a schedule. No mail moves, and its batches can still be undone.
func (s *server) handleScheduleDelete(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r, "id", "schedule")
	if !ok {
		return
	}
	if err := s.store.DeleteSchedule(r.Context(), viewer(r), id); err != nil {
		fail(w, r, err, "schedule")
		return
	}
	s.publish(r, 0, events.SchedulesChanged, nil)
	w.WriteHeader(http.StatusNoContent)
}

type batchEmailJSON struct {
	MessageID  int64  `json:"message_id"`
	AccountID  int64  `json:"account_id"`
	Folder     string `json:"folder"` // where the batch found it
	From       string `json:"from"`
	Subject    string `json:"subject"`
	ReceivedAt *int64 `json:"received_at"`
	RuleName   string `json:"rule_name"`
	Action     string `json:"action"`
	To         string `json:"to"` // the destination of a move, or of a trash to MailRules' own folder
	Status     string `json:"status"`
	ActedAt    int64  `json:"acted_at"`
}

// handleBatchEmails lists the emails of a cleanup batch: "See emails" of a run.
func (s *server) handleBatchEmails(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r, "id", "batch")
	if !ok {
		return
	}
	b, err := s.store.VisibleBatch(r.Context(), viewer(r), id)
	if err != nil {
		fail(w, r, err, "batch")
		return
	}
	if b.Kind != store.BatchCleanup {
		notFound(w, "batch")
		return
	}
	es, err := s.store.BatchEmails(r.Context(), viewer(r), id, runEmails)
	if err != nil {
		internalError(w, r, err)
		return
	}
	items := make([]batchEmailJSON, len(es))
	for i, e := range es {
		items[i] = batchEmailJSON{MessageID: e.MessageID, AccountID: e.AccountID, Folder: e.Action.Before.Folder, From: e.From, Subject: e.Subject,
			ReceivedAt: ts(e.ReceivedAt), RuleName: e.RuleName, Action: e.Action.Kind, To: e.Action.Folder, Status: e.Action.Status, ActedAt: e.Action.CreatedAt}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}
