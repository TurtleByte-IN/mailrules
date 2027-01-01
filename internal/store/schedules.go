package store

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/TurtleByte-IN/mailrules/internal/mail"
)

// How often a cleanup schedule runs.
const (
	EveryHour = "hour"
	EveryDay  = "day"
)

// Schedule statuses, and why one paused by itself (Schedule.Reason; empty when the person
// paused it).
const (
	ScheduleOn     = "on"
	SchedulePaused = "paused"

	PausedLimit     = "limit"     // a run would have taken more than MaxMoves emails: it took none
	PausedRules     = "rules"     // a chosen rule is not as it was when the person checked the emails
	PausedDryRun    = "dry_run"   // dry-run was switched off since
	PausedMailboxes = "mailboxes" // none of its mailboxes is there any more
)

// Schedule is one cleanup that runs by itself (MAI-506). It is one person's, and reaches only
// the mailboxes they see.
type Schedule struct {
	ID       int64
	TenantID int64
	UserID   int64

	RuleIDs    []int64 // only these rules act
	AccountIDs []int64
	Folders    []string
	Every      string // EveryHour | EveryDay
	At         string // HH:MM in TimeZone, for EveryDay; "" for EveryHour
	TimeZone   string // IANA name
	MaxMoves   int    // a run that would take more takes nothing and pauses the schedule

	Status      string // ScheduleOn | SchedulePaused
	Reason      string // why it paused by itself
	Held        int    // for PausedLimit: how many emails the run would have taken
	Fingerprint string // the chosen rules as they were when the person checked the emails
	Senders     string // the "always keep" senders as the last run knew them
	DryRun      bool   // it was switched on, or has run, in dry-run
	NextAt      int64  // when it runs next, while on
	CreatedAt   int64
}

// Viewer is the schedule's owner as the one it sees mailboxes through.
func (c Schedule) Viewer() Viewer { return Viewer{UserID: c.UserID, TenantID: c.TenantID} }

// Run statuses, as stored in cleanup_schedule_runs.
const (
	RunRunning     = "running"
	RunDone        = "done"
	RunStopped     = "stopped"     // over the limit: nothing was taken
	RunFailed      = "failed"      // it, or one of its batches, stopped part-way
	RunInterrupted = "interrupted" // MailRules stopped during it
)

// ScheduleRun is one run of a schedule. What it did is in its batches (Batch.ScheduleRun).
type ScheduleRun struct {
	ID         int64
	ScheduleID int64
	StartedAt  int64
	Status     string
	DryRun     bool
	Matched    int     // emails that were due
	Undecided  int     // emails the AI model could not be asked about; the next run tries them
	Offline    []int64 // mailboxes that could not be reached; the next run tries them
}

// States of an email a schedule knows, as stored in cleanup_seen.
const (
	SeenWait  = "wait"  // no rule matches yet; one may from NextAt on
	SeenDue   = "due"   // a rule matches: the next run takes it
	SeenDry   = "dry"   // as due, and on record in dry-run already
	SeenKept  = "kept"  // an "always keep" sender
	SeenDone  = "done"  // no rule matches, and none will
	SeenNever = "never" // the person unticked it or undid what the schedule did
)

// Seen is what a schedule knows of one email.
type Seen struct {
	Ref       mail.MsgRef
	MessageID string // the Message-ID header without angle brackets; "" = it has none
	State     string
	NextAt    int64
	Asked     []int64 // the rules that are through with it: the model said no, or they acted
	Answer    string  // the model's yes, as JSON; "" = none
}

const scheduleCols = `id, tenant_id, user_id, rule_ids, account_ids, folders, every, at, time_zone, max_moves,
	status, reason, held, fingerprint, senders, dry_run, next_at, created_at`

func scanSchedule(row interface{ Scan(...any) error }) (Schedule, error) {
	var c Schedule
	var rules, accounts, folders string
	if err := row.Scan(&c.ID, &c.TenantID, &c.UserID, &rules, &accounts, &folders, &c.Every, &c.At, &c.TimeZone, &c.MaxMoves,
		&c.Status, &c.Reason, &c.Held, &c.Fingerprint, &c.Senders, &c.DryRun, &c.NextAt, &c.CreatedAt); err != nil {
		return Schedule{}, err
	}
	if err := errors.Join(json.Unmarshal([]byte(rules), &c.RuleIDs), json.Unmarshal([]byte(accounts), &c.AccountIDs),
		json.Unmarshal([]byte(folders), &c.Folders)); err != nil {
		return Schedule{}, fmt.Errorf("decode schedule %d: %w", c.ID, err)
	}
	return c, nil
}

// jsonList encodes a list column; nil is stored as an empty list.
func jsonList[T any](v []T) string {
	if v == nil {
		v = []T{}
	}
	b, _ := json.Marshal(v) // ids and names always encode
	return string(b)
}

func listSchedules(ctx context.Context, q querier, query string, args ...any) ([]Schedule, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list schedules: %w", err)
	}
	defer rows.Close()
	var out []Schedule
	for rows.Next() {
		c, err := scanSchedule(rows)
		if err != nil {
			return nil, fmt.Errorf("list schedules: %w", err)
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list schedules: %w", err)
	}
	return out, nil
}

// Schedules lists the viewer's own schedules, oldest first.
func (s *Store) Schedules(ctx context.Context, v Viewer) ([]Schedule, error) {
	return listSchedules(WithTenant(ctx, v.TenantID), s.db,
		`SELECT `+scheduleCols+` FROM cleanup_schedules WHERE tenant_id = ? AND user_id = ? ORDER BY id`, v.TenantID, v.UserID)
}

// Schedule returns one of the viewer's own schedules, or ErrNotFound.
func (s *Store) Schedule(ctx context.Context, v Viewer, id int64) (Schedule, error) {
	c, err := scanSchedule(s.db.QueryRowContext(WithTenant(ctx, v.TenantID),
		`SELECT `+scheduleCols+` FROM cleanup_schedules WHERE id = ? AND tenant_id = ? AND user_id = ?`, id, v.TenantID, v.UserID))
	if errors.Is(err, sql.ErrNoRows) {
		return Schedule{}, ErrNotFound
	}
	if err != nil {
		return Schedule{}, fmt.Errorf("get schedule: %w", err)
	}
	return c, nil
}

// DueSchedules lists the schedules of every tenant that are on and due by now, most overdue
// first. One with a run still going is not: it follows once that has ended. Nor is one of a
// person who was forgotten and waits for their removal.
func (s *Store) DueSchedules(ctx context.Context, now int64) ([]Schedule, error) {
	var out []Schedule
	err := s.eachTenant(ctx, tenantsSchedules, func(ctx context.Context, _ int64) error {
		cs, err := listSchedules(ctx, s.db, `SELECT `+scheduleCols+` FROM cleanup_schedules c WHERE c.status = 'on' AND c.next_at <= ?
			AND NOT EXISTS (SELECT 1 FROM cleanup_schedule_runs r WHERE r.schedule_id = c.id AND r.status = 'running')
			AND c.user_id NOT IN (SELECT user_id FROM forgotten) ORDER BY c.next_at, c.id`, now)
		out = append(out, cs...)
		return err
	})
	slices.SortStableFunc(out, func(a, b Schedule) int { return cmp.Compare(a.NextAt, b.NextAt) })
	return out, err
}

// SaveSchedule creates c, or with an ID replaces what it says, and in the same transaction
// makes it remember seen. forget drops first what it knew of emails (the rules are others), but
// for the ones it must never take. What it had recorded in dry-run is due again. It returns the
// schedule's id. ErrNotFound when c.ID is not one of its owner's.
func (s *Store) SaveSchedule(ctx context.Context, c Schedule, seen []Seen, forget bool) (int64, error) {
	ctx = WithTenant(ctx, c.TenantID)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("save schedule: %w", err)
	}
	defer func() { _ = tx.Rollback() }() // a no-op after Commit
	rules, accounts, folders := jsonList(c.RuleIDs), jsonList(c.AccountIDs), jsonList(c.Folders)
	if c.ID == 0 {
		err = tx.QueryRowContext(ctx, `INSERT INTO cleanup_schedules (tenant_id, user_id, rule_ids, account_ids, folders, every, at, time_zone,
				max_moves, status, reason, held, fingerprint, senders, dry_run, next_at, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) RETURNING id`,
			c.TenantID, c.UserID, rules, accounts, folders, c.Every, c.At, c.TimeZone, c.MaxMoves, c.Status, c.Reason, c.Held,
			c.Fingerprint, c.Senders, c.DryRun, c.NextAt, c.CreatedAt).Scan(&c.ID)
	} else {
		err = tx.QueryRowContext(ctx, `UPDATE cleanup_schedules SET rule_ids = ?, account_ids = ?, folders = ?, every = ?, at = ?, time_zone = ?,
				max_moves = ?, status = ?, reason = ?, held = ?, fingerprint = ?, senders = ?, dry_run = ?, next_at = ?
			WHERE id = ? AND tenant_id = ? AND user_id = ? RETURNING id`,
			rules, accounts, folders, c.Every, c.At, c.TimeZone, c.MaxMoves, c.Status, c.Reason, c.Held,
			c.Fingerprint, c.Senders, c.DryRun, c.NextAt, c.ID, c.TenantID, c.UserID).Scan(&c.ID)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrNotFound
	}
	if err != nil {
		return 0, fmt.Errorf("save schedule: %w", err)
	}
	if forget {
		_, err = tx.ExecContext(ctx, `DELETE FROM cleanup_seen WHERE schedule_id = ? AND state <> 'never'`, c.ID)
	} else {
		_, err = tx.ExecContext(ctx, `UPDATE cleanup_seen SET state = 'due' WHERE schedule_id = ? AND state = 'dry'`, c.ID)
	}
	if err != nil {
		return 0, fmt.Errorf("save schedule: %w", err)
	}
	if err := saveSeen(ctx, tx, c, seen); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("save schedule: %w", err)
	}
	return c.ID, nil
}

// PauseSchedule pauses a schedule: why is one of the Paused reasons, or empty when the person
// did it, which leaves a reason it already paused for, so that what has to be looked at first
// is not lost. held is how many emails a run over the limit would have taken.
func (s *Store) PauseSchedule(ctx context.Context, c Schedule, why string, held int) error {
	q := `UPDATE cleanup_schedules SET status = 'paused', reason = ?, held = ? WHERE id = ?`
	args := []any{why, held, c.ID}
	if why == "" {
		q, args = `UPDATE cleanup_schedules SET status = 'paused' WHERE id = ?`, []any{c.ID}
	}
	if _, err := s.db.ExecContext(WithTenant(ctx, c.TenantID), q, args...); err != nil {
		return fmt.Errorf("pause schedule: %w", err)
	}
	return nil
}

// NoteSchedule records what a run learned about the schedule itself: the "always keep" senders
// it went by, and that it ran in dry-run.
func (s *Store) NoteSchedule(ctx context.Context, c Schedule) error {
	if _, err := s.db.ExecContext(WithTenant(ctx, c.TenantID), `UPDATE cleanup_schedules SET senders = ?, dry_run = ? WHERE id = ?`,
		c.Senders, c.DryRun, c.ID); err != nil {
		return fmt.Errorf("note schedule: %w", err)
	}
	return nil
}

// DeleteSchedule deletes one of the viewer's own schedules, its runs and what it knows; the
// batches it made stay, and can still be undone.
func (s *Store) DeleteSchedule(ctx context.Context, v Viewer, id int64) error {
	res, err := s.db.ExecContext(WithTenant(ctx, v.TenantID),
		`DELETE FROM cleanup_schedules WHERE id = ? AND tenant_id = ? AND user_id = ?`, id, v.TenantID, v.UserID)
	if err != nil {
		return fmt.Errorf("delete schedule: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// ClaimSchedule starts a run of a schedule that is due, c as it was read: it moves the schedule
// on to next and opens the run, in one transaction, so of two callers only one gets it and a
// run cut off is on record. ok is false when somebody else did, or the schedule changed.
func (s *Store) ClaimSchedule(ctx context.Context, c Schedule, next, now int64) (run ScheduleRun, ok bool, err error) {
	ctx = WithTenant(ctx, c.TenantID)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return run, false, fmt.Errorf("claim schedule: %w", err)
	}
	defer func() { _ = tx.Rollback() }() // a no-op after Commit
	res, err := tx.ExecContext(ctx, `UPDATE cleanup_schedules SET next_at = ? WHERE id = ? AND status = 'on' AND next_at = ?
		AND NOT EXISTS (SELECT 1 FROM cleanup_schedule_runs r WHERE r.schedule_id = cleanup_schedules.id AND r.status = 'running')`,
		next, c.ID, c.NextAt)
	if err != nil {
		return run, false, fmt.Errorf("claim schedule: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return run, false, nil
	}
	if run, err = openRun(ctx, tx, c, now); err != nil {
		return run, false, err
	}
	if err := tx.Commit(); err != nil {
		return run, false, fmt.Errorf("claim schedule: %w", err)
	}
	return run, true, nil
}

// OpenScheduleRun opens a run of a schedule now, out of turn: the one a person allowed above
// the limit. ok is false while another is going.
func (s *Store) OpenScheduleRun(ctx context.Context, c Schedule, now int64) (run ScheduleRun, ok bool, err error) {
	ctx = WithTenant(ctx, c.TenantID)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return run, false, fmt.Errorf("open schedule run: %w", err)
	}
	defer func() { _ = tx.Rollback() }() // a no-op after Commit
	var going bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM cleanup_schedule_runs WHERE schedule_id = ? AND status = 'running')`, c.ID).Scan(&going); err != nil {
		return run, false, fmt.Errorf("open schedule run: %w", err)
	}
	if going {
		return run, false, nil
	}
	if run, err = openRun(ctx, tx, c, now); err != nil {
		return run, false, err
	}
	if err := tx.Commit(); err != nil {
		return run, false, fmt.Errorf("open schedule run: %w", err)
	}
	return run, true, nil
}

func openRun(ctx context.Context, tx *txn, c Schedule, now int64) (ScheduleRun, error) {
	run := ScheduleRun{ScheduleID: c.ID, StartedAt: now, Status: RunRunning}
	if err := tx.QueryRowContext(ctx, `INSERT INTO cleanup_schedule_runs (tenant_id, schedule_id, started_at, status) VALUES (?, ?, ?, ?) RETURNING id`,
		c.TenantID, c.ID, now, RunRunning).Scan(&run.ID); err != nil {
		return run, fmt.Errorf("open schedule run: %w", err)
	}
	return run, nil
}

// SaveScheduleRun records how a run stands.
func (s *Store) SaveScheduleRun(ctx context.Context, c Schedule, r ScheduleRun) error {
	if _, err := s.db.ExecContext(WithTenant(ctx, c.TenantID),
		`UPDATE cleanup_schedule_runs SET status = ?, dry_run = ?, matched = ?, undecided = ?, offline = ? WHERE id = ?`,
		r.Status, r.DryRun, r.Matched, r.Undecided, jsonList(r.Offline), r.ID); err != nil {
		return fmt.Errorf("save schedule run: %w", err)
	}
	return nil
}

// PostponeSchedule takes back a run that could not begin, the mailbox being sorted by someone
// else: its row goes, and the schedule is due as it was.
func (s *Store) PostponeSchedule(ctx context.Context, c Schedule, runID int64) error {
	ctx = WithTenant(ctx, c.TenantID)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("postpone schedule: %w", err)
	}
	defer func() { _ = tx.Rollback() }() // a no-op after Commit
	_, err = tx.ExecContext(ctx, `DELETE FROM cleanup_schedule_runs WHERE id = ?`, runID)
	if err == nil {
		_, err = tx.ExecContext(ctx, `UPDATE cleanup_schedules SET next_at = ? WHERE id = ?`, c.NextAt, c.ID)
	}
	if err == nil {
		err = tx.Commit()
	}
	if err != nil {
		return fmt.Errorf("postpone schedule: %w", err)
	}
	return nil
}

// RecoverScheduleRuns is called as the daemon starts: a run that was going when it stopped will
// never end. It is marked interrupted and its schedule is due at once, so what it had not come
// to is done now rather than a day later. What it did is on record and moved out of the folder,
// so nothing is done twice.
func (s *Store) RecoverScheduleRuns(ctx context.Context, now int64) error {
	return s.eachTenant(ctx, tenantsAll, func(ctx context.Context, _ int64) error {
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("recover schedule runs: %w", err)
		}
		defer func() { _ = tx.Rollback() }() // a no-op after Commit
		_, err = tx.ExecContext(ctx, `UPDATE cleanup_schedules SET next_at = ? WHERE status = 'on' AND next_at > ?
			AND id IN (SELECT schedule_id FROM cleanup_schedule_runs WHERE status = 'running')`, now, now)
		if err == nil {
			_, err = tx.ExecContext(ctx, `UPDATE cleanup_schedule_runs SET status = 'interrupted' WHERE status = 'running'`)
		}
		if err == nil {
			err = tx.Commit()
		}
		if err != nil {
			return fmt.Errorf("recover schedule runs: %w", err)
		}
		return nil
	})
}

const runCols = `id, schedule_id, started_at, status, dry_run, matched, undecided, offline`

func scanRun(row interface{ Scan(...any) error }) (ScheduleRun, error) {
	var r ScheduleRun
	var offline string
	if err := row.Scan(&r.ID, &r.ScheduleID, &r.StartedAt, &r.Status, &r.DryRun, &r.Matched, &r.Undecided, &offline); err != nil {
		return r, err
	}
	return r, json.Unmarshal([]byte(offline), &r.Offline)
}

// ScheduleRuns lists a schedule's latest runs, newest first.
func (s *Store) ScheduleRuns(ctx context.Context, c Schedule, limit int) ([]ScheduleRun, error) {
	rows, err := s.db.QueryContext(WithTenant(ctx, c.TenantID),
		`SELECT `+runCols+` FROM cleanup_schedule_runs WHERE schedule_id = ? ORDER BY id DESC LIMIT ?`, c.ID, limit)
	if err != nil {
		return nil, fmt.Errorf("list schedule runs: %w", err)
	}
	defer rows.Close()
	var out []ScheduleRun
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			return nil, fmt.Errorf("list schedule runs: %w", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list schedule runs: %w", err)
	}
	return out, nil
}

// RunBatches lists the batches of a schedule's run on the mailboxes the viewer sees.
func (s *Store) RunBatches(ctx context.Context, v Viewer, runID int64) ([]Batch, error) {
	rows, err := s.db.QueryContext(WithTenant(ctx, v.TenantID),
		`SELECT `+batchCols+` FROM batches WHERE schedule_run_id = ? AND `+visibleBatch()+` ORDER BY id`, runID, v.tenantArg(), v.userArg())
	if err != nil {
		return nil, fmt.Errorf("list run batches: %w", err)
	}
	defer rows.Close()
	var out []Batch
	for rows.Next() {
		b, err := scanBatch(rows)
		if err != nil {
			return nil, fmt.Errorf("list run batches: %w", err)
		}
		out = append(out, b)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list run batches: %w", err)
	}
	return out, nil
}

// BatchEmail is one email of a cleanup batch, as its first action found it.
type BatchEmail struct {
	MessageID  int64 // the Activity id
	AccountID  int64
	From       string
	Subject    string
	ReceivedAt int64
	RuleName   string
	Action     Action
}

// BatchEmails lists the emails of a cleanup batch the viewer sees, oldest first, limit at most.
func (s *Store) BatchEmails(ctx context.Context, v Viewer, batchID int64, limit int) ([]BatchEmail, error) {
	rows, err := s.db.QueryContext(WithTenant(ctx, v.TenantID),
		`SELECT m.id, m.account_id, COALESCE(m.from_addr, ''), COALESCE(m.subject, ''), COALESCE(m.received_at, 0), COALESCE(d.rule_name, r.name, ''),
		        a.kind, COALESCE(a.params, ''), a.before, a.status, a.created_at
		 FROM actions a JOIN messages m ON m.id = a.message_id LEFT JOIN decisions d ON d.id = a.decision_id LEFT JOIN rules r ON r.id = d.rule_id
		 WHERE a.batch_id = ?1 AND a.id IN (SELECT MIN(id) FROM actions WHERE batch_id = ?1 GROUP BY message_id)
		   AND `+inVisible("a.account_id")+` ORDER BY m.received_at, a.id LIMIT ?2`, batchID, limit, v.tenantArg(), v.userArg())
	if err != nil {
		return nil, fmt.Errorf("list batch emails: %w", err)
	}
	defer rows.Close()
	var out []BatchEmail
	for rows.Next() {
		var e BatchEmail
		var params, before string
		if err := rows.Scan(&e.MessageID, &e.AccountID, &e.From, &e.Subject, &e.ReceivedAt, &e.RuleName,
			&e.Action.Kind, &params, &before, &e.Action.Status, &e.Action.CreatedAt); err != nil {
			return nil, fmt.Errorf("list batch emails: %w", err)
		}
		if params != "" {
			var p actionParams
			if err := json.Unmarshal([]byte(params), &p); err != nil {
				return nil, fmt.Errorf("list batch emails: %w", err)
			}
			e.Action.Folder = p.Folder
		}
		if err := json.Unmarshal([]byte(before), &e.Action.Before); err != nil {
			return nil, fmt.Errorf("list batch emails: %w", err)
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list batch emails: %w", err)
	}
	return out, nil
}

// SeenIn is what a schedule knows of the emails of one folder, by UID.
func (s *Store) SeenIn(ctx context.Context, c Schedule, accountID int64, folder string, uidValidity uint32) (map[uint32]Seen, error) {
	rows, err := s.db.QueryContext(WithTenant(ctx, c.TenantID),
		`SELECT uid, message_id, state, next_at, asked, answer FROM cleanup_seen
		 WHERE schedule_id = ? AND account_id = ? AND folder = ? AND uidvalidity = ?`, c.ID, accountID, folder, uidValidity)
	if err != nil {
		return nil, fmt.Errorf("read what the schedule knows: %w", err)
	}
	defer rows.Close()
	out := map[uint32]Seen{}
	for rows.Next() {
		e := Seen{Ref: mail.MsgRef{AccountID: accountID, Folder: folder, UIDValidity: uidValidity}}
		var asked string
		if err := rows.Scan(&e.Ref.UID, &e.MessageID, &e.State, &e.NextAt, &asked, &e.Answer); err != nil {
			return nil, fmt.Errorf("read what the schedule knows: %w", err)
		}
		if err := json.Unmarshal([]byte(asked), &e.Asked); err != nil {
			return nil, fmt.Errorf("read what the schedule knows: %w", err)
		}
		out[e.Ref.UID] = e
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read what the schedule knows: %w", err)
	}
	return out, nil
}

// SaveSeen records what a schedule learned of emails.
func (s *Store) SaveSeen(ctx context.Context, c Schedule, seen []Seen) error {
	if len(seen) == 0 {
		return nil
	}
	ctx = WithTenant(ctx, c.TenantID)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("save what the schedule knows: %w", err)
	}
	defer func() { _ = tx.Rollback() }() // a no-op after Commit
	if err := saveSeen(ctx, tx, c, seen); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("save what the schedule knows: %w", err)
	}
	return nil
}

func saveSeen(ctx context.Context, tx *txn, c Schedule, seen []Seen) error {
	for _, e := range seen {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO cleanup_seen (tenant_id, schedule_id, account_id, folder, uidvalidity, uid, message_id, state, next_at, asked, answer)
			 SELECT CAST(? AS BIGINT), c.id, a.id, CAST(? AS TEXT), CAST(? AS BIGINT), CAST(? AS BIGINT), CAST(? AS TEXT), CAST(? AS TEXT),
			        CAST(? AS BIGINT), CAST(? AS TEXT), CAST(? AS TEXT)
			 FROM cleanup_schedules c, accounts a WHERE c.id = ? AND a.id = ? -- either may be gone by now
			 ON CONFLICT (schedule_id, account_id, folder, uidvalidity, uid) DO UPDATE SET
			   message_id = excluded.message_id, state = excluded.state, next_at = excluded.next_at, asked = excluded.asked, answer = excluded.answer`,
			c.TenantID, e.Ref.Folder, e.Ref.UIDValidity, e.Ref.UID, e.MessageID, e.State, e.NextAt, jsonList(e.Asked), e.Answer,
			c.ID, e.Ref.AccountID); err != nil {
			return fmt.Errorf("save what the schedule knows: %w", err)
		}
	}
	return nil
}

// ForgetSeen drops what a schedule knows of emails that are no longer where it saw them: every
// one of the folder's rows that gone names, and those of an earlier UIDVALIDITY. The ones it
// must never take stay, to be known again by their Message-ID.
func (s *Store) ForgetSeen(ctx context.Context, c Schedule, accountID int64, folder string, uidValidity uint32, gone []uint32) error {
	ctx = WithTenant(ctx, c.TenantID)
	if _, err := s.db.ExecContext(ctx, `DELETE FROM cleanup_seen WHERE schedule_id = ? AND account_id = ? AND folder = ? AND state <> 'never'
		AND (uidvalidity <> ? OR uid IN (`+s.db.d.jsonValues("?", "BIGINT")+`))`, c.ID, accountID, folder, uidValidity, jsonList(gone)); err != nil {
		return fmt.Errorf("forget emails that are gone: %w", err)
	}
	return nil
}

// ScheduleTook says what a schedule already did with an email now at ref: left is true when the
// person took it out of the schedule's hands (unticked it, or undid what the schedule did to it),
// so the schedule never takes it; acted lists the rules whose actions stand although it is, or
// is again, in the folder it was in then, which are not to act on it a second time.
func (s *Store) ScheduleTook(ctx context.Context, c Schedule, ref mail.MsgRef, messageID string) (left bool, acted []int64, err error) {
	ctx = WithTenant(ctx, c.TenantID)
	if messageID != "" {
		if err := s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM cleanup_seen WHERE schedule_id = ? AND account_id = ? AND message_id = ? AND state = 'never')`,
			c.ID, ref.AccountID, messageID).Scan(&left); err != nil {
			return false, nil, fmt.Errorf("look up what the schedule did: %w", err)
		}
		if left {
			return true, nil, nil
		}
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT a.status, a.before, COALESCE(d.rule_id, 0) FROM messages m JOIN actions a ON a.message_id = m.id JOIN batches b ON b.id = a.batch_id
		   JOIN cleanup_schedule_runs r ON r.id = b.schedule_run_id LEFT JOIN decisions d ON d.id = a.decision_id
		 WHERE r.schedule_id = ?1 AND m.account_id = ?2 AND a.status IN ('done', 'undone')
		   AND ((?3 <> '' AND m.message_id = ?3) OR (m.cur_folder = ?4 AND m.cur_uidvalidity = ?5 AND m.cur_uid = ?6))`,
		c.ID, ref.AccountID, messageID, ref.Folder, ref.UIDValidity, ref.UID)
	if err != nil {
		return false, nil, fmt.Errorf("look up what the schedule did: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var status, before string
		var rule int64
		if err := rows.Scan(&status, &before, &rule); err != nil {
			return false, nil, fmt.Errorf("look up what the schedule did: %w", err)
		}
		var was Snapshot
		if err := json.Unmarshal([]byte(before), &was); err != nil {
			return false, nil, fmt.Errorf("look up what the schedule did: %w", err)
		}
		switch {
		case status == ActionUndone:
			left = true
		case was.Folder == ref.Folder && !slices.Contains(acted, rule):
			acted = append(acted, rule)
		}
	}
	if err := rows.Err(); err != nil {
		return false, nil, fmt.Errorf("look up what the schedule did: %w", err)
	}
	return left, acted, nil
}

// retainScheduleRuns deletes the tenant's runs of schedules older than KeepMessagesDays: until
// then the messages they acted on may be on record.
func (s *Store) retainScheduleRuns(ctx context.Context, tenantID, now int64) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM cleanup_schedule_runs WHERE tenant_id = ? AND started_at < ?`, tenantID, now-KeepMessagesDays*day); err != nil {
		return fmt.Errorf("delete old schedule runs: %w", err)
	}
	return nil
}
