package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// Plans, as a billing module reports them (SetPlan) and as TenantPlan sees them.
const (
	PlanTrial    = "trial" // no plan bought yet, within TrialDays of the tenant's creation
	PlanPersonal = "personal"
	PlanPro      = "pro"
	PlanTeam     = "team"  // sold by the seat (Plan.Seats)
	PlanEnded    = "ended" // the trial or the paid plan is over: nothing is sorted
)

// Billing intervals (Plan.Interval).
const (
	IntervalMonth = "month"
	IntervalYear  = "year"
)

// Plan statuses (Plan.Status).
const (
	StatusActive = "active"
	// StatusPastDue: a renewal is unpaid and the billing service retries it; the plan runs.
	StatusPastDue = "past_due"
	// StatusCancelsAtPeriodEnd: cancelled, running to PeriodEnd, when it ends.
	StatusCancelsAtPeriodEnd = "cancels_at_period_end"
	// StatusPaused, only with PlanEnded: the plan is over because the subscription is paused, and
	// it may resume with the seats it had (MAI-395).
	StatusPaused = "paused"
)

const (
	// TrialDays is how long a tenant's trial runs from its creation.
	TrialDays = 14
	// EndedSecretsDays is how many days after a plan ends the tenant's mailbox passwords and
	// tokens and its model keys are deleted.
	EndedSecretsDays = 30
	// EndedRemovalDays is how many days after a plan ends everything else of the tenant is
	// removed.
	EndedRemovalDays = 90
	// EndedNoticeDays is the least time in days between the email that announces either and the
	// deletion.
	EndedNoticeDays = 7
)

// ErrBadPlan is what SetPlan returns for a plan, interval, status or seat count it does not
// know.
var ErrBadPlan = errors.New("unknown plan, interval or status")

// Plan is a tenant's plan as a billing module reports it.
type Plan struct {
	Plan      string // PlanPersonal, PlanPro, PlanTeam or PlanEnded
	Interval  string // IntervalMonth, IntervalYear or empty
	Status    string // StatusActive, StatusPastDue, StatusCancelsAtPeriodEnd, StatusPaused or empty
	PeriodEnd int64  // the end of the paid period, unix seconds; 0 = not known
	Record    string // the module's own record of the tenant (its billing ids); never shown
	// Seats is how many seats the tenant bought of a plan sold by the seat (PlanTeam), at
	// least 1; 0 for any other plan.
	Seats int
	// CompanySignInAddOn is whether the company sign-in add-on is on the tenant's Team
	// subscription (MAI-246); false for any other plan.
	CompanySignInAddOn bool
	// AtMilli is, in a report (SetPlan), the moment it tells of, in milliseconds; 0 when not known,
	// and in what is read back.
	AtMilli int64
}

// PlanState is a tenant's plan as it stands at a moment (TenantPlan).
type PlanState struct {
	Plan
	// SeatsAgreed is how many seats the subscription has as far as is known: what the billing
	// service last agreed to (Store.SetSeatsAgreed), or Seats, when that was reported since.
	SeatsAgreed int
	Made        int64 // when the tenant was made
	// TrialEnd is when the tenant's trial ends (or ended): its creation plus TrialDays.
	TrialEnd int64
	// EndedAt is when the plan ended; 0 while one runs. A trial ends at TrialEnd, a plan
	// cancelled at its period's end at PeriodEnd.
	EndedAt int64
	// Warned is how many of the end-of-plan warning emails were sent; SecretsDeleted whether
	// the end-of-plan job deleted the tenant's passwords, tokens and model keys.
	Warned         int
	SecretsDeleted bool
	// CompanySignInEndsAt is when company sign-in stops for a tenant that lost it while it
	// held it (CheckCompanySignIn): fixed at the loss, however often the plan renews; 0
	// while it may use it, or never could.
	CompanySignInEndsAt int64
}

// Ended reports whether the tenant's plan is over: nothing is sorted and the app is read-only.
func (p PlanState) Ended() bool { return p.EndedAt != 0 }

// TenantPlan returns the tenant's plan at now: the one the billing module last reported, or
// the trial while no plan was bought and TrialDays have not passed since the tenant was
// made, else ended. One cancelled at its period's end is over from that moment, with no report:
// the plan is then the one that follows it (WithNextPlan), if any. ErrNotFound for a tenant that does not exist.
func (s *Store) TenantPlan(ctx context.Context, tenantID, now int64) (PlanState, error) {
	return s.tenantPlan(WithTenant(ctx, tenantID), s.db, tenantID, now)
}

// tenantPlan is TenantPlan on q, the database or a transaction.
func (s *Store) tenantPlan(ctx context.Context, q querier, tenantID, now int64) (PlanState, error) {
	st, _, err := s.planAt(ctx, q, tenantID, now)
	return st, err
}

// planAt is tenantPlan, and the plan as it was last stored: the same state, unless that plan
// ended by the clock and another followed it, which nothing has recorded yet.
func (s *Store) planAt(ctx context.Context, q querier, tenantID, now int64) (st, stored PlanState, err error) {
	var (
		created   int64
		plan      sql.NullString
		periodEnd sql.NullInt64
		endedAt   sql.NullInt64
		ssoEnds   sql.NullInt64
		agreed    sql.NullInt64
	)
	err = q.QueryRowContext(ctx,
		`SELECT t.created_at, p.plan, COALESCE(p.interval, ''), COALESCE(p.status, ''), p.period_end, COALESCE(p.record, ''),
		        p.ended_at, COALESCE(p.warned, 0), COALESCE(p.secrets_deleted, FALSE), COALESCE(p.seats, 0), COALESCE(p.company_sign_in, FALSE),
		        p.company_sign_in_ends_at, p.seats_agreed
		 FROM tenants t LEFT JOIN plans p ON p.tenant_id = t.id WHERE t.id = ?`, tenantID).
		Scan(&created, &plan, &st.Interval, &st.Status, &periodEnd, &st.Record, &endedAt, &st.Warned, &st.SecretsDeleted, &st.Seats, &st.CompanySignInAddOn, &ssoEnds, &agreed)
	if errors.Is(err, sql.ErrNoRows) {
		return PlanState{}, PlanState{}, ErrNotFound
	}
	if err != nil {
		return PlanState{}, PlanState{}, fmt.Errorf("read the tenant's plan: %w", err)
	}
	st.Made, st.TrialEnd = created, created+TrialDays*day
	st.PeriodEnd, st.CompanySignInEndsAt = periodEnd.Int64, ssoEnds.Int64
	st.SeatsAgreed = st.Seats
	if agreed.Valid {
		st.SeatsAgreed = int(agreed.Int64)
	}
	switch {
	case !plan.Valid: // never bought: the trial, then ended
		st.Plan.Plan = PlanTrial
		if now >= st.TrialEnd {
			st.Plan.Plan, st.EndedAt = PlanEnded, st.TrialEnd
		}
	case plan.String == PlanEnded:
		st.Plan.Plan, st.EndedAt = PlanEnded, endedAt.Int64
		if st.EndedAt == 0 {
			st.EndedAt = now
		}
	default:
		st.Plan.Plan = plan.String
		stored = st
		for st.over(now) {
			end := st.PeriodEnd
			if s.next != nil {
				if next, ok := s.next(st.Record, end); ok && next.Check() == nil && !next.over(end) {
					st.Plan, st.SeatsAgreed = next, next.Seats
					continue
				}
			}
			st.Plan.Plan, st.EndedAt = PlanEnded, end
			return st, st, nil
		}
		return st, stored, nil
	}
	return st, st, nil
}

// Check returns ErrBadPlan, saying what p is, for a plan that cannot be a tenant's (SetPlan).
func (p Plan) Check() error {
	if !slices.Contains([]string{PlanPersonal, PlanPro, PlanTeam, PlanEnded}, p.Plan) ||
		!slices.Contains([]string{"", IntervalMonth, IntervalYear}, p.Interval) ||
		!slices.Contains([]string{"", StatusActive, StatusPastDue, StatusCancelsAtPeriodEnd, StatusPaused}, p.Status) ||
		p.Status == StatusPaused && p.Plan != PlanEnded ||
		(p.Plan == PlanTeam) != (p.Seats > 0) || p.Seats < 0 || p.CompanySignInAddOn && p.Plan != PlanTeam {
		return fmt.Errorf("plan %q, interval %q, status %q, seats %d, company sign-in add-on %t: %w",
			p.Plan, p.Interval, p.Status, p.Seats, p.CompanySignInAddOn, ErrBadPlan)
	}
	return nil
}

// over reports whether p has ended at now with no report of it: cancelled, and its period over.
func (p Plan) over(now int64) bool {
	return p.Plan == PlanEnded || p.Status == StatusCancelsAtPeriodEnd && p.PeriodEnd != 0 && now >= p.PeriodEnd
}

// SetPlan stores the tenant's plan as the billing module reports it, at now, and returns the
// state before and after. A plan that runs (personal, pro or team) clears what the end of an
// earlier one left: when it ended, the warnings sent, the secrets deleted. One that ends, or
// a report that leaves it ended (a cancelled plan whose period is over, reported again),
// keeps the time it really ended (the trial's end, or the paid period's) when that is
// earlier than now, and the end-of-plan job's progress. What a report means for a freed seat
// still to be given back is reportedSeats'; SeatsAgreed becomes its seats, unless the report is of a
// moment before the billing service agreed to them (AtMilli), or repeats the seats reported before
// without saying of when it is; so it is with each plan asked for (PlanAsked). A change of plan, interval, status,
// seats or the company sign-in add-on is recorded in the audit log. ErrBadPlan for a plan,
// interval or status it does not know, a team plan with no seat or another plan with seats
// or the add-on; ErrNotFound for a tenant that does not exist.
func (s *Store) SetPlan(ctx context.Context, tenantID int64, p Plan, now int64) (before, after PlanState, err error) {
	return s.setPlan(ctx, tenantID, p, now, nil)
}

// FollowPlan stores, at now, the plan that followed the tenant's last stored one when that ended
// by the clock (WithNextPlan), and reports whether there was one to store. TenantPlan answers with
// it from the first moment; this puts it in the audit log and where queries look. A report of the
// module's meanwhile (SetPlan) wins.
func (s *Store) FollowPlan(ctx context.Context, tenantID, now int64) (bool, error) {
	st, stored, err := s.planAt(WithTenant(ctx, tenantID), s.db, tenantID, now)
	if err != nil || st == stored {
		return false, err
	}
	before, after, err := s.setPlan(ctx, tenantID, st.Plan, now, &stored.Record)
	return before != after, err
}

// setPlan is SetPlan, which changes nothing when onlyAfter is given and is not the record of the
// plan stored.
func (s *Store) setPlan(ctx context.Context, tenantID int64, p Plan, now int64, onlyAfter *string) (before, after PlanState, err error) {
	if err := p.Check(); err != nil {
		return PlanState{}, PlanState{}, fmt.Errorf("set plan: %w", err)
	}
	ctx = WithTenant(ctx, tenantID)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return PlanState{}, PlanState{}, fmt.Errorf("set plan: %w", err)
	}
	defer func() { _ = tx.Rollback() }() // a no-op after Commit
	if _, before, err = s.planAt(ctx, tx, tenantID, now); err != nil {
		return PlanState{}, PlanState{}, err
	}
	stillEnded := p.over(now)
	keep := stillEnded && before.Ended() // the end-of-plan job's progress stays
	var endedAt any                      // NULL: the plan runs, or ends at its period's end
	if p.Plan == PlanEnded {
		endedAt = now
		if before.Ended() {
			endedAt = before.EndedAt
		}
	}
	warned, deleted := 0, false
	if keep {
		warned, deleted = before.Warned, before.SecretsDeleted
	}
	// What the billing service agreed to stays while the report is of an earlier moment, or only
	// repeats the seats it reported before. A plan that followed another starts with its own. So does
	// each plan asked for.
	var agreedAt sql.NullInt64
	var asked string
	if err := tx.QueryRowContext(ctx, `SELECT seats_agreed_at, asked FROM plans WHERE tenant_id = ?`, tenantID).Scan(&agreedAt, &asked); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return PlanState{}, PlanState{}, fmt.Errorf("set plan: %w", err)
	}
	keepAgreed := onlyAfter == nil && p.Seats == before.Seats
	if p.AtMilli != 0 {
		keepAgreed = p.AtMilli <= agreedAt.Int64
	}
	plans, err := parseAsked(asked)
	if err != nil {
		return PlanState{}, PlanState{}, fmt.Errorf("set plan: %w", err)
	}
	if asked, err = askedColumn(slices.DeleteFunc(plans, func(a PlanAsked) bool {
		if p.AtMilli != 0 {
			return p.AtMilli > a.At
		}
		return onlyAfter != nil || p.Plan != before.Plan.Plan || p.Seats != before.Seats
	})); err != nil {
		return PlanState{}, PlanState{}, fmt.Errorf("set plan: %w", err)
	}
	var expected string
	if onlyAfter != nil {
		expected = *onlyAfter
	}
	res, err := tx.ExecContext(ctx,
		`INSERT INTO plans (tenant_id, plan, interval, status, period_end, record, ended_at, warned, secrets_deleted, updated_at, seats, company_sign_in)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT (tenant_id) DO UPDATE SET plan = excluded.plan, interval = excluded.interval, status = excluded.status,
		   period_end = excluded.period_end, record = excluded.record, ended_at = excluded.ended_at, warned = excluded.warned,
		   warned_at = CASE WHEN ? THEN plans.warned_at ELSE NULL END,
		   secrets_deleted = excluded.secrets_deleted, updated_at = excluded.updated_at, seats = excluded.seats,
		   company_sign_in = excluded.company_sign_in,
		   seats_agreed = CASE WHEN ? THEN plans.seats_agreed ELSE NULL END,
		   seats_agreed_at = CASE WHEN ? THEN plans.seats_agreed_at ELSE NULL END,
		   asked = ?
		 WHERE ? OR plans.record = ?`,
		tenantID, p.Plan, p.Interval, p.Status, null(p.PeriodEnd), p.Record, endedAt, warned, deleted, now, p.Seats, p.CompanySignInAddOn, keep, keepAgreed, keepAgreed, asked,
		onlyAfter == nil, expected)
	if err != nil {
		return PlanState{}, PlanState{}, fmt.Errorf("set plan: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return before, before, err
	}
	if err := reportedSeats(ctx, tx, tenantID, now, p); err != nil {
		return PlanState{}, PlanState{}, err
	}
	if after, err = s.tenantPlan(ctx, tx, tenantID, now); err != nil {
		return PlanState{}, PlanState{}, err
	}
	if planLine(before) != planLine(after) {
		if err := record(ctx, tx, tenantID, now, AuditPlanChanged, after.Plan.Plan, planLine(before)+" to "+planLine(after)); err != nil {
			return PlanState{}, PlanState{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return PlanState{}, PlanState{}, fmt.Errorf("set plan: %w", err)
	}
	return before, after, nil
}

// planLine is a plan as an audit row tells it: "team, month, active, 5 seats, company
// sign-in add-on".
func planLine(p PlanState) string {
	parts := []string{p.Plan.Plan}
	if !p.Ended() && p.Plan.Plan != PlanTrial {
		for _, s := range []string{p.Interval, p.Status} {
			if s != "" {
				parts = append(parts, s)
			}
		}
		if p.Seats > 0 {
			parts = append(parts, fmt.Sprintf("%d seats", p.Seats))
		}
		if p.CompanySignInAddOn {
			parts = append(parts, "company sign-in add-on")
		}
	}
	return strings.Join(parts, ", ")
}
