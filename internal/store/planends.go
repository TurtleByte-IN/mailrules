package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
)

// Plans to end (MAI-412). When the last person of a tenant goes, what the tenant pays for has to
// end at the billing service as well, or it goes on being charged with nobody there. The
// transaction that lets the person go queues it, so that a restart loses none, and the row keeps
// the billing module's record of the plan, which goes with the tenant's data. The worker asks the
// module until it says that nothing can be charged any more, for as long as that takes.
//
// The row then stays, without the records, as the mark that the tenant was left: a payment under
// way at that moment may be reported as a subscription later (EndReportedPlan). Tenant numbers are
// never given twice, so it can never be about another tenant.

// PlanEnd is a tenant nobody is left in, whose plan is to end at the billing service.
type PlanEnd struct {
	TenantID int64
	// AtPeriodEnd is whether somebody may still come back (ForgetIdentity): the plan only stops
	// renewing. Else it ends at once.
	AtPeriodEnd bool
	Since       int64    // when the tenant was left
	Records     []string // the billing module's records of its plan (Plan.Record), each once
	State       string   // the module's own, as it last returned it
	Version     int64    // goes up each time it is queued again
	Attempts    int      // the module's failures in a row
}

const planEndCols = `tenant_id, at_period_end, since, records, state, version, attempts`

func scanPlanEnd(row interface{ Scan(...any) error }, more ...any) (PlanEnd, error) {
	var e PlanEnd
	var records string
	if err := row.Scan(append([]any{&e.TenantID, &e.AtPeriodEnd, &e.Since, &records, &e.State, &e.Version, &e.Attempts}, more...)...); err != nil {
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

// queuePlanEnd queues, in tx, the end of the tenant's plan at the billing service, due at now: at
// once, or atPeriodEnd. A tenant that never bought anything only gets its mark: there is nothing
// to ask about. One queued already keeps its records and is asked about again; what is to end at
// once stays so. The self-host tenant has no plan and is never marked.
func queuePlanEnd(ctx context.Context, tx *txn, tenantID, now int64, atPeriodEnd bool) error {
	if tenantID == SelfHostTenant {
		return nil
	}
	var record string
	if err := tx.QueryRowContext(ctx, `SELECT record FROM plans WHERE tenant_id = ?`, tenantID).Scan(&record); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("queue the end of a plan: %w", err)
	}
	e, err := planEnd(ctx, tx, tenantID)
	switch {
	case errors.Is(err, ErrNotFound):
		e = PlanEnd{TenantID: tenantID, AtPeriodEnd: atPeriodEnd, Since: now}
	case err != nil:
		return fmt.Errorf("queue the end of a plan: %w", err)
	case e.AtPeriodEnd && !atPeriodEnd:
		e.AtPeriodEnd, e.Since = false, now
	}
	return writePlanEnd(ctx, tx, e, record, now)
}

// writePlanEnd stores, in tx, e with record added, due at now when there is anything to ask about.
func writePlanEnd(ctx context.Context, tx *txn, e PlanEnd, record string, now int64) error {
	if record != "" && !slices.Contains(e.Records, record) {
		e.Records = append(e.Records, record)
	}
	var next any
	if len(e.Records) > 0 {
		next = now
	}
	records, err := json.Marshal(append([]string{}, e.Records...))
	if err != nil {
		return fmt.Errorf("queue the end of a plan: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO plan_ends (tenant_id, at_period_end, since, records, state, next_at) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (tenant_id) DO UPDATE SET at_period_end = excluded.at_period_end, since = excluded.since, records = excluded.records,
		  version = plan_ends.version + 1, attempts = 0, next_at = excluded.next_at`,
		e.TenantID, e.AtPeriodEnd, e.Since, string(records), e.State, next); err != nil {
		return fmt.Errorf("queue the end of a plan: %w", err)
	}
	return nil
}

// keepPlan calls off, in tx, the end of the plan of a tenant somebody signed in to: one that was
// only to stop renewing because everyone's sign-in was deleted. What the billing service was asked
// already stays: the plan ends with its period, which Plan and billing shows.
func keepPlan(ctx context.Context, tx *txn, tenantID int64) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM plan_ends WHERE tenant_id = ? AND at_period_end = TRUE`, tenantID); err != nil {
		return fmt.Errorf("keep the plan: %w", err)
	}
	return nil
}

// EndReportedPlan is for a subscription the billing service reports: when nobody is left in the
// tenant it queues the end of the plan with record as well, due at now, and answers true, also once
// the tenant's data is removed. An empty record only asks. A tenant with somebody in it, or one
// there never was, is false, and nothing changes.
func (s *Store) EndReportedPlan(ctx context.Context, tenantID int64, record string, now int64) (bool, error) {
	ctx = WithTenant(ctx, tenantID)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("end a reported plan: %w", err)
	}
	defer func() { _ = tx.Rollback() }() // a no-op after Commit
	e, err := planEnd(ctx, tx, tenantID)
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("end a reported plan: %w", err)
	}
	if record == "" {
		return true, nil
	}
	if err := writePlanEnd(ctx, tx, e, record, now); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("end a reported plan: %w", err)
	}
	return true, nil
}

// WaitingPlanEnds lists at most limit plans to end that are due by now, the longest due first.
func (s *Store) WaitingPlanEnds(ctx context.Context, now int64, limit int) ([]PlanEnd, error) {
	var waiting []outboxRow[PlanEnd]
	err := s.eachTenant(ctx, tenantsPlanEnds, func(ctx context.Context, _ int64) error {
		rows, err := s.db.QueryContext(ctx, `SELECT `+planEndCols+`, next_at FROM plan_ends
			WHERE next_at <= ? ORDER BY next_at, tenant_id LIMIT ?`, now, limit)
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

// PlanEnded records that the billing module ended e, with the state it returned. It is asked once
// more at again; at 0 there is nothing left to ask, and the records go. One queued again since e
// was listed stays due, with the state.
func (s *Store) PlanEnded(ctx context.Context, e PlanEnd, state string, again int64) error {
	ctx = WithTenant(ctx, e.TenantID)
	var next any
	records := `records`
	if again > 0 {
		next = again
	} else {
		records = `'[]'`
	}
	return s.planEndAsked(ctx, e, state, `attempts = 0, next_at = CAST(? AS BIGINT), records = `+records, next)
}

// PlanEndRetry records that the billing module could not end e yet, with the state it returned; it
// is asked again at next, unless e was queued again since it was listed: that one is due.
func (s *Store) PlanEndRetry(ctx context.Context, e PlanEnd, state string, next int64) error {
	return s.planEndAsked(WithTenant(ctx, e.TenantID), e, state, `attempts = attempts + 1, next_at = CAST(? AS BIGINT)`, next)
}

// planEndAsked stores the state of the module, and set with next while e is as it was listed.
func (s *Store) planEndAsked(ctx context.Context, e PlanEnd, state, set string, next any) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("record the end of a plan: %w", err)
	}
	defer func() { _ = tx.Rollback() }() // a no-op after Commit
	if _, err := tx.ExecContext(ctx, `UPDATE plan_ends SET state = ? WHERE tenant_id = ?`, state, e.TenantID); err != nil {
		return fmt.Errorf("record the end of a plan: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE plan_ends SET `+set+` WHERE tenant_id = ? AND version = ?`, next, e.TenantID, e.Version); err != nil {
		return fmt.Errorf("record the end of a plan: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("record the end of a plan: %w", err)
	}
	return nil
}
