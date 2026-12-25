package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"
)

// A tenant's mailboxes are held to the smallest plan it may be on (MAI-407). The plan last reported
// can be behind: an Owner's move to a smaller one is reported only after the billing service made it,
// and a freed seat is given back later. A mailbox started meanwhile would run on past the new plan's
// limit for good. So a move is written down before the mailboxes are counted for it (AskPlan), and
// every transaction that starts a mailbox reads it (MailboxPlan): either the count finds the mailbox,
// or the mailbox finds the move.

// PlanAsked is a plan an Owner asked to move to that is not reported yet, or that was reported with
// nothing newer since. Or it is the plan as it is with a freed seat given back (Freed).
type PlanAsked struct {
	Plan  string `json:"plan"`
	Seats int    `json:"seats,omitempty"` // of a plan sold by the seat; 0 for any other
	// At is when it was asked for or, once the billing service agreed to it, when that was, in
	// milliseconds.
	At     int64 `json:"at"`
	Agreed bool  `json:"agreed,omitempty"`
	// Freed is whether the seat worker asked for it, not an Owner: for fewer seats of the plan the
	// tenant is on, and nothing else. So any later answer about its seats settles it (SetSeatsAgreed).
	Freed bool `json:"freed,omitempty"`
}

// AskedFor is how long a move counts whose answer was lost and that no report settles: it was not
// made then. The billing service tells of one it made within seconds, and tries again when we do not
// answer.
const AskedFor = time.Hour

func parseAsked(column string) ([]PlanAsked, error) {
	if column == "" {
		return nil, nil
	}
	var out []PlanAsked
	if err := json.Unmarshal([]byte(column), &out); err != nil {
		return nil, fmt.Errorf("the plans asked for: %w", err)
	}
	return out, nil
}

func askedColumn(asked []PlanAsked) (string, error) {
	if len(asked) == 0 {
		return "", nil
	}
	b, err := json.Marshal(asked)
	if err != nil {
		return "", fmt.Errorf("the plans asked for: %w", err)
	}
	return string(b), nil
}

// standing leaves out of asked what was not agreed to within AskedFor before now, in milliseconds.
func standing(asked []PlanAsked, now int64) []PlanAsked {
	return slices.DeleteFunc(asked, func(a PlanAsked) bool { return !a.Agreed && a.At+AskedFor.Milliseconds() <= now })
}

// changeAsked has change make the plans asked for by the tenant what it returns.
func (s *Store) changeAsked(ctx context.Context, tenantID int64, change func([]PlanAsked) []PlanAsked) error {
	ctx = WithTenant(ctx, tenantID)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("the plans asked for: %w", err)
	}
	defer func() { _ = tx.Rollback() }() // a no-op after Commit
	var column string
	err = tx.QueryRowContext(ctx, `SELECT asked FROM plans WHERE tenant_id = ?`, tenantID).Scan(&column)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("the plans asked for: %w", err)
	}
	asked, err := parseAsked(column)
	if err != nil {
		return err
	}
	if column, err = askedColumn(change(asked)); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE plans SET asked = ? WHERE tenant_id = ?`, column, tenantID); err != nil {
		return fmt.Errorf("the plans asked for: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("the plans asked for: %w", err)
	}
	return nil
}

// AskPlan writes down that the billing service is about to be asked for a: for an Owner, before the
// tenant's mailboxes are counted for it. It then counts (MailboxPlan) until the service agrees
// (SetPlanAgreed, or SetSeatsAgreed for a freed seat), clearly refuses (PlanRefused), a report tells
// of a later moment (SetPlan), or AskedFor is over.
func (s *Store) AskPlan(ctx context.Context, tenantID int64, a PlanAsked) error {
	return s.changeAsked(ctx, tenantID, func(asked []PlanAsked) []PlanAsked { return append(standing(asked, a.At), a) })
}

// PlanRefused takes back an AskPlan: a was not made. What was asked for before it stands.
func (s *Store) PlanRefused(ctx context.Context, tenantID int64, a PlanAsked) error {
	return s.changeAsked(ctx, tenantID, func(asked []PlanAsked) []PlanAsked {
		if i := slices.Index(asked, a); i >= 0 {
			return slices.Delete(asked, i, i+1)
		}
		return asked
	})
}

// SetPlanAgreed stores the billing service's answer to an Owner's change: the subscription that about
// recognises by the plan's record was on plan with seats seats at the moment at. It reports whether
// the tenant's plan is from that subscription still; if not, nothing is stored.
func (s *Store) SetPlanAgreed(ctx context.Context, tenantID int64, about func(record string) bool, plan string, seats int, at time.Time) (bool, error) {
	return s.setAgreed(ctx, tenantID, about, seats, at, func([]PlanAsked) []PlanAsked {
		return []PlanAsked{{Plan: plan, Seats: seats, At: at.UnixMilli(), Agreed: true}}
	})
}

// SetSeatsAgreed stores that the tenant's subscription had seats seats at the moment at: the
// billing service's answer to a change, reported only later (PlanState.SeatsAgreed). about recognises
// the subscription the answer is about by the plan's record. The plan may be another one's by now,
// of which the answer says nothing (MAI-413): then nothing is stored and it returns false. The record
// itself changes with every report, so that it is another says nothing. The answer also tells what
// became of the freed seats asked to be given back before it (PlanAsked.Freed): they count no longer.
func (s *Store) SetSeatsAgreed(ctx context.Context, tenantID int64, about func(record string) bool, seats int, at time.Time) (bool, error) {
	return s.setAgreed(ctx, tenantID, about, seats, at, func(asked []PlanAsked) []PlanAsked {
		return slices.DeleteFunc(asked, func(a PlanAsked) bool { return a.Freed })
	})
}

// setAgreed stores the seats agreed to, and has change make the plans asked for what it returns.
func (s *Store) setAgreed(ctx context.Context, tenantID int64, about func(record string) bool, seats int, at time.Time, change func([]PlanAsked) []PlanAsked) (bool, error) {
	ctx = WithTenant(ctx, tenantID)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("store the seats agreed to: %w", err)
	}
	defer func() { _ = tx.Rollback() }() // a no-op after Commit
	now, stored, err := s.planAt(ctx, tx, tenantID, at.Unix())
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !about(now.Record) {
		return false, nil
	}
	if now != stored {
		return true, nil // it followed the stored one by the clock, and is stored with its own seats soon (FollowPlan)
	}
	var column string
	if err := tx.QueryRowContext(ctx, `SELECT asked FROM plans WHERE tenant_id = ?`, tenantID).Scan(&column); err != nil {
		return false, fmt.Errorf("store the seats agreed to: %w", err)
	}
	asked, err := parseAsked(column)
	if err != nil {
		return false, err
	}
	if column, err = askedColumn(change(asked)); err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE plans SET seats_agreed = ?, seats_agreed_at = ?, asked = ? WHERE tenant_id = ?`,
		seats, at.UnixMilli(), column, tenantID); err != nil {
		return false, fmt.Errorf("store the seats agreed to: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("store the seats agreed to: %w", err)
	}
	return true, nil
}

// MailboxPlan is what a tenant's mailbox limit follows from: the plan last reported, and what it
// may be on already. Someone joining without an invitation is held to the seats of Asked too.
type MailboxPlan struct {
	PlanState
	Asked []PlanAsked // plans asked for that may be in force
	// SeatFreed is whether a seat is still to be given back (SeatCheck.Freed): the plan is then about to
	// have no more seats than SeatsUsed, or the plan's least.
	SeatFreed bool
	SeatsUsed int
}

// MailboxLimit is how many mailboxes a tenant on p may have. NoLimit is any number. A nil
// MailboxLimit limits nothing.
type MailboxLimit func(p MailboxPlan) int

// MailboxPlan returns what the tenant's mailbox limit follows from at now.
func (s *Store) MailboxPlan(ctx context.Context, tenantID, now int64) (MailboxPlan, error) {
	return s.mailboxPlan(WithTenant(ctx, tenantID), s.db, tenantID, now)
}

// mailboxPlan is MailboxPlan on q, the database or a transaction.
func (s *Store) mailboxPlan(ctx context.Context, q querier, tenantID, now int64) (MailboxPlan, error) {
	st, stored, err := s.planAt(ctx, q, tenantID, now)
	if err != nil {
		return MailboxPlan{}, err
	}
	p := MailboxPlan{PlanState: st}
	if st != stored { // what was asked for was about the subscription before
		return p, nil
	}
	var asked string
	var freed int
	err = q.QueryRowContext(ctx, `SELECT p.asked, COALESCE(c.freed, 0) FROM plans p LEFT JOIN seat_checks c ON c.tenant_id = p.tenant_id WHERE p.tenant_id = ?`, tenantID).
		Scan(&asked, &freed)
	if errors.Is(err, sql.ErrNoRows) {
		return p, nil
	}
	if err != nil {
		return MailboxPlan{}, fmt.Errorf("read the plans asked for: %w", err)
	}
	if p.Asked, err = parseAsked(asked); err != nil {
		return MailboxPlan{}, err
	}
	p.Asked, p.SeatFreed = standing(p.Asked, now*1000), freed > 0
	if p.SeatFreed {
		p.SeatsUsed, err = seatsUsed(ctx, q, tenantID, now)
	}
	return p, err
}

// mailboxLimit is limit for the tenant at now, read with q.
func (s *Store) mailboxLimit(ctx context.Context, q querier, tenantID, now int64, limit MailboxLimit) (int, error) {
	if limit == nil {
		return NoLimit, nil
	}
	p, err := s.mailboxPlan(ctx, q, tenantID, now)
	if err != nil {
		return 0, err
	}
	return limit(p), nil
}
