package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/TurtleByte-IN/mailrules/internal/overdue"
)

// PlanEndAlertAfter is how long the billing module fails before a person is told (HangingPlanEnds):
// the billing service is down then, or refuses for a reason that does not pass by itself.
const PlanEndAlertAfter = time.Hour

// Plans to end (MAI-412). When the last person of a tenant goes, what the tenant pays for has to
// end at the billing service as well, or it goes on being charged with nobody there. The
// transaction that lets the person go queues it, so that a restart loses none, and the row keeps
// the billing module's records of the plan and of the checkouts opened, which go with the tenant's
// data. The worker asks the module until it says that nothing can be charged any more, for as long
// as that takes.
//
// The row then stays, without the records, as the mark that the tenant was left: a payment under
// way at that moment may be reported as a subscription later (EndReportedPlan). A tenant that
// never opened a checkout has nothing to come and gets no row.
//
// Somebody whose sign-in was deleted may come back. The row then has the module undo what it
// stopped, and goes when that is done.
//
// One daemon at a time works on a row (ClaimPlanEnd): what the module notes in its state, such as
// that a cancellation is ours to take back, is lost when another writes what it knew before.

// PlanEnd is a tenant nobody is left in, whose plan is to end at the billing service.
type PlanEnd struct {
	TenantID int64
	Made     int64 // when the tenant was made: a number may be given again after an old backup is restored
	// Wish is another one each time the end is queued: an answer to an earlier one settles nothing.
	Wish  string
	Since int64 // when the tenant was left, in milliseconds
	// Gone is since when nobody can come back, in milliseconds: everything ends at once. 0 while
	// somebody may (ForgetIdentity): the plan only stops renewing.
	Gone int64
	// CameBack is that somebody did: what was stopped is to go on.
	CameBack bool
	Records  []string // the billing module's records of its plan (Plan.Record) and checkouts, each once
	State    string   // the module's own, as it last gave it
	Attempts int      // the module's failures in a row
	// FailingSince is the unix second of the first of them; 0 = none. Unlike Attempts it stays when
	// the same end is queued again.
	FailingSince int64
	// ReportAt is the unix second from which an error is to say (again) that it hangs.
	ReportAt int64
	// Claim is the claim it was read under (ClaimPlanEnd), empty for none: only under the row's own
	// is an answer recorded.
	Claim string
}

// Item is e as a thing that hangs.
func (e PlanEnd) Item() overdue.Item {
	return overdue.Item{ID: e.TenantID, Since: e.FailingSince, ReportAt: e.ReportAt}
}

const planEndCols = `tenant_id, made, wish, since, COALESCE(gone_at, 0), came_back, records, state, attempts, COALESCE(failing_since, 0), report_at`

func scanPlanEnd(row interface{ Scan(...any) error }, more ...any) (PlanEnd, error) {
	var e PlanEnd
	var records string
	if err := row.Scan(append([]any{&e.TenantID, &e.Made, &e.Wish, &e.Since, &e.Gone, &e.CameBack, &records, &e.State, &e.Attempts, &e.FailingSince, &e.ReportAt}, more...)...); err != nil {
		return PlanEnd{}, err
	}
	if err := json.Unmarshal([]byte(records), &e.Records); err != nil {
		return PlanEnd{}, fmt.Errorf("records of the plan to end of tenant %d: %w", e.TenantID, err)
	}
	return e, nil
}

// planEnd is the tenant's row, read in q; ErrNotFound when it has none.
func planEnd(ctx context.Context, q querier, tenantID int64) (PlanEnd, error) {
	e, err := scanPlanEnd(q.QueryRowContext(ctx, `SELECT `+planEndCols+` FROM plan_ends WHERE tenant_id = ?`, tenantID))
	if errors.Is(err, sql.ErrNoRows) {
		return PlanEnd{}, ErrNotFound
	}
	return e, err
}

// moment is now, a unix second, in milliseconds. A payment is told from the deletion by it, so
// within that second it is the clock's; later, or for a second given by hand, it is the second's
// end: a payment of the same second then counts as one from before.
func moment(now int64) int64 {
	if at := time.Now(); at.Unix() == now {
		return at.UnixMilli()
	}
	return now*1000 + 999
}

// queuePlanEnd queues, in tx, the end of the tenant's plan at the billing service, due at now: at
// once, or, while somebody may come back, with its period. A tenant that never opened a checkout
// has nothing to end and gets no row. One queued already keeps its records and is asked about
// again; what is to end at once stays so. The self-host tenant has no plan and is never marked.
func queuePlanEnd(ctx context.Context, tx *txn, tenantID, now int64, mayComeBack bool) error {
	if tenantID == SelfHostTenant {
		return nil
	}
	var made int64
	var record string
	var checkout sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT t.created_at, t.checkout, COALESCE(p.record, '') FROM tenants t LEFT JOIN plans p ON p.tenant_id = t.id WHERE t.id = ?`,
		tenantID).Scan(&made, &checkout, &record); err != nil {
		return fmt.Errorf("queue the end of a plan: %w", err)
	}
	e, err := planEnd(ctx, tx, tenantID)
	switch {
	case errors.Is(err, ErrNotFound) && record == "" && !checkout.Valid:
		return nil
	case err != nil && !errors.Is(err, ErrNotFound):
		return fmt.Errorf("queue the end of a plan: %w", err)
	case err != nil:
		e = PlanEnd{TenantID: tenantID, Made: made, Since: moment(now)}
	case e.CameBack: // and leaves again
		e.CameBack, e.Since = false, moment(now)
	}
	if !mayComeBack && e.Gone == 0 {
		e.Gone = moment(now)
	}
	return writePlanEnd(ctx, tx, e, now, record, checkout.String)
}

// writePlanEnd stores, in tx, e with records added, due at now when there is anything to ask about.
// One that hangs goes on hanging, unless somebody had come back: then something else is wanted.
func writePlanEnd(ctx context.Context, tx *txn, e PlanEnd, now int64, records ...string) error {
	for _, r := range records {
		if r != "" && !slices.Contains(e.Records, r) {
			e.Records = append(e.Records, r)
		}
	}
	var next, gone any
	if len(e.Records) > 0 {
		next = now
	}
	if e.Gone != 0 {
		gone = e.Gone
	}
	raw, err := json.Marshal(append([]string{}, e.Records...))
	if err != nil {
		return fmt.Errorf("queue the end of a plan: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO plan_ends (tenant_id, made, wish, since, gone_at, records, state, next_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (tenant_id) DO UPDATE SET wish = excluded.wish, since = excluded.since, gone_at = excluded.gone_at, came_back = FALSE,
		  records = excluded.records, attempts = 0, next_at = excluded.next_at,
		  failing_since = CASE WHEN plan_ends.came_back THEN NULL ELSE plan_ends.failing_since END,
		  report_at = CASE WHEN plan_ends.came_back THEN 0 ELSE plan_ends.report_at END`,
		e.TenantID, e.Made, rand.Text(), e.Since, gone, string(raw), e.State, next); err != nil {
		return fmt.Errorf("queue the end of a plan: %w", err)
	}
	return nil
}

// keepPlan calls off, in tx, the end of the plan of a tenant somebody signed in to: one that was
// only to stop renewing because everyone's sign-in was deleted. The module may have stopped it
// already, or be doing so at this moment, so it is asked to undo that, due at now.
func keepPlan(ctx context.Context, tx *txn, tenantID, now int64) error {
	if _, err := tx.ExecContext(ctx, `UPDATE plan_ends SET came_back = TRUE, wish = ?, attempts = 0, next_at = ?, failing_since = NULL, report_at = 0
		WHERE tenant_id = ? AND gone_at IS NULL AND came_back = FALSE`, rand.Text(), now, tenantID); err != nil {
		return fmt.Errorf("keep the plan: %w", err)
	}
	return nil
}

// KeepCheckout keeps the billing module's record of the checkouts the tenant opened, in place of
// the one kept before. ErrNotFound when nobody is left in the tenant: what is opened now would not
// be ended with the rest.
func (s *Store) KeepCheckout(ctx context.Context, tenantID int64, checkout string) error {
	ctx = WithTenant(ctx, tenantID)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("keep a checkout: %w", err)
	}
	defer func() { _ = tx.Rollback() }() // a no-op after Commit
	res, err := tx.ExecContext(ctx, `UPDATE tenants SET checkout = ? WHERE id = ? AND EXISTS (SELECT 1 FROM users WHERE tenant_id = ? AND `+activeUsers+`)`,
		checkout, tenantID, tenantID)
	if err != nil {
		return fmt.Errorf("keep a checkout: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return fmt.Errorf("keep a checkout: %w", err)
	} else if n == 0 {
		return ErrNotFound
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("keep a checkout: %w", err)
	}
	return nil
}

// Checkout is what KeepCheckout last kept for the tenant; empty for none.
func (s *Store) Checkout(ctx context.Context, tenantID int64) (string, error) {
	var checkout sql.NullString
	err := s.db.QueryRowContext(WithTenant(ctx, tenantID), `SELECT checkout FROM tenants WHERE id = ?`, tenantID).Scan(&checkout)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("read the checkouts kept: %w", err)
	}
	return checkout.String, nil
}

// EndReportedPlan is for a subscription the billing service reports: when nobody is left in the
// tenant it queues the end of the plan with record as well, due at now, and answers true with when
// the tenant was made, also once the tenant's data is removed. An empty record only asks. A tenant
// with somebody in it, or one that has no mark, is false, and nothing changes.
func (s *Store) EndReportedPlan(ctx context.Context, tenantID int64, record string, now int64) (made int64, left bool, err error) {
	ctx = WithTenant(ctx, tenantID)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, false, fmt.Errorf("end a reported plan: %w", err)
	}
	defer func() { _ = tx.Rollback() }() // a no-op after Commit
	e, err := planEnd(ctx, tx, tenantID)
	if errors.Is(err, ErrNotFound) || err == nil && e.CameBack {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("end a reported plan: %w", err)
	}
	if record == "" {
		return e.Made, true, nil
	}
	if err := writePlanEnd(ctx, tx, e, now, record); err != nil {
		return 0, false, err
	}
	if err := tx.Commit(); err != nil {
		return 0, false, fmt.Errorf("end a reported plan: %w", err)
	}
	return e.Made, true, nil
}

// WaitingPlanEnds lists at most limit plans to end that are due by now and that nobody works on,
// the longest due first.
func (s *Store) WaitingPlanEnds(ctx context.Context, now int64, limit int) ([]PlanEnd, error) {
	var waiting []outboxRow[PlanEnd]
	err := s.eachTenant(ctx, tenantsPlanEnds, func(ctx context.Context, _ int64) error {
		rows, err := s.db.QueryContext(ctx, `SELECT `+planEndCols+`, next_at FROM plan_ends
			WHERE next_at <= ? AND claimed_until <= ? ORDER BY next_at, tenant_id LIMIT ?`, now, now, limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var next int64
			e, err := scanPlanEnd(rows, &next)
			if err != nil {
				return err
			}
			waiting = append(waiting, outboxRow[PlanEnd]{row: e, next: next, id: e.TenantID})
		}
		return rows.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("list plans to end: %w", err)
	}
	return firstDue(waiting, limit), nil
}

// ClaimPlanEnd is the tenant's plan to end as it is now, for the caller alone until it is recorded
// what came of it (PlanEnded, PlanEndRetry), or until the unix second until: a daemon that died
// records nothing. It is ErrNotFound when it is not due by now, as the list it was on may be minutes
// old, or when another has it. One queued again meanwhile stays claimed: somebody who comes back
// waits for what is being done, and for what the module notes of it.
func (s *Store) ClaimPlanEnd(ctx context.Context, tenantID, now, until int64) (PlanEnd, error) {
	claim := rand.Text()
	e, err := scanPlanEnd(s.db.QueryRowContext(WithTenant(ctx, tenantID), `UPDATE plan_ends SET claim = ?, claimed_until = ?
		WHERE tenant_id = ? AND next_at <= ? AND claimed_until <= ? RETURNING `+planEndCols, claim, until, tenantID, now, now))
	if errors.Is(err, sql.ErrNoRows) {
		return PlanEnd{}, ErrNotFound
	}
	if err != nil {
		return PlanEnd{}, fmt.Errorf("claim a plan to end: %w", err)
	}
	e.Claim = claim
	return e, nil
}

// KeepPlanEndState stores the billing module's state while it works on e; ErrNotFound, storing
// nothing, when e is no longer what is wanted, as somebody came back or it was queued again, or when
// e's claim lapsed and another has it.
func (s *Store) KeepPlanEndState(ctx context.Context, e PlanEnd, state string) error {
	res, err := s.db.ExecContext(WithTenant(ctx, e.TenantID), `UPDATE plan_ends SET state = ? WHERE tenant_id = ? AND wish = ? AND claim = ?`, state, e.TenantID, e.Wish, e.Claim)
	if err != nil {
		return fmt.Errorf("keep the state of a plan to end: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return fmt.Errorf("keep the state of a plan to end: %w", err)
	} else if n == 0 {
		return ErrNotFound
	}
	return nil
}

// PlanEnded records that the billing module did what e asks, with the state it returned. It is
// asked once more at again; at 0 there is nothing left to ask: the records go, and the row too when
// somebody came back. One queued again since e was read stays due, with the state.
func (s *Store) PlanEnded(ctx context.Context, e PlanEnd, state string, again int64) error {
	switch {
	case e.CameBack:
		return s.planEndAsked(ctx, e, state, `DELETE FROM plan_ends`)
	case again > 0:
		return s.planEndAsked(ctx, e, state, `UPDATE plan_ends SET attempts = 0, failing_since = NULL, report_at = 0, next_at = ?`, again)
	}
	return s.planEndAsked(ctx, e, state, `UPDATE plan_ends SET attempts = 0, failing_since = NULL, report_at = 0, next_at = NULL, records = '[]'`)
}

// PlanEndRetry records that the billing module could not do what e asks yet, with the state it
// returned; it is asked again at next, unless e was queued again since it was read: that one is due.
// failed is when it failed; 0 = it did not, the daemon stopped meanwhile.
func (s *Store) PlanEndRetry(ctx context.Context, e PlanEnd, state string, failed, next int64) error {
	if failed == 0 {
		return s.planEndAsked(ctx, e, state, `UPDATE plan_ends SET next_at = ?`, next)
	}
	return s.planEndAsked(ctx, e, state, `UPDATE plan_ends SET attempts = attempts + 1, failing_since = COALESCE(failing_since, ?), next_at = ?`, failed, next)
}

// HangingPlanEnds lists the plans to end, or to have renew again, at which the billing module has
// failed for PlanEndAlertAfter by now, whenever each is asked about next.
func (s *Store) HangingPlanEnds(ctx context.Context, now int64) ([]PlanEnd, error) {
	var hanging []PlanEnd
	err := s.eachTenant(ctx, tenantsPlanEnds, func(ctx context.Context, _ int64) error {
		rows, err := s.db.QueryContext(ctx, `SELECT `+planEndCols+` FROM plan_ends WHERE next_at IS NOT NULL AND failing_since <= ? ORDER BY tenant_id`,
			now-int64(PlanEndAlertAfter/time.Second))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			e, err := scanPlanEnd(rows)
			if err != nil {
				return err
			}
			hanging = append(hanging, e)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("list plans that cannot be ended: %w", err)
	}
	return hanging, nil
}

// ReportPlanEndAt has an error say again from at on that e hangs, if it still does. One queued again
// since e was read is left as it is.
func (s *Store) ReportPlanEndAt(ctx context.Context, e PlanEnd, at int64) error {
	if _, err := s.db.ExecContext(WithTenant(ctx, e.TenantID), `UPDATE plan_ends SET report_at = ? WHERE tenant_id = ? AND wish = ?`, at, e.TenantID, e.Wish); err != nil {
		return fmt.Errorf("record that a plan's end was reported: %w", err)
	}
	return nil
}

// planEndAsked stores the state of the module and gives up e's claim, and runs change on the row
// while its wish is e's. It does nothing when the claim lapsed and another has the row: that one
// began later and knows more.
func (s *Store) planEndAsked(ctx context.Context, e PlanEnd, state, change string, args ...any) error {
	ctx = WithTenant(ctx, e.TenantID)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("record the end of a plan: %w", err)
	}
	defer func() { _ = tx.Rollback() }() // a no-op after Commit
	res, err := tx.ExecContext(ctx, `UPDATE plan_ends SET state = ?, claim = '', claimed_until = 0 WHERE tenant_id = ? AND claim = ?`, state, e.TenantID, e.Claim)
	if err != nil {
		return fmt.Errorf("record the end of a plan: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return fmt.Errorf("record the end of a plan: %w", err)
	} else if n == 0 {
		return nil
	}
	if _, err := tx.ExecContext(ctx, change+` WHERE tenant_id = ? AND wish = ?`, append(args, e.TenantID, e.Wish)...); err != nil {
		return fmt.Errorf("record the end of a plan: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("record the end of a plan: %w", err)
	}
	return nil
}
