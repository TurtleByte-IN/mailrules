package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strconv"
)

// What a mailbox shows once the end-of-plan job deleted its secret (DeleteTenantSecrets). A
// mailbox a module connected (oauth or module) shows planEndedOAuthMessage and
// reconnect_needed instead of auth_failed.
const (
	planEndedMessage      = "Your MailRules plan ended, so this mailbox's password was deleted. Subscribe on Plan and billing, then enter a new app password to sort again."
	planEndedOAuthMessage = "Your MailRules plan ended, so this mailbox's sign-in was deleted. Subscribe on Plan and billing, then reconnect to sort again."
)

// ErrPlanNotEnded is what the end-of-plan steps return, changing nothing, for a tenant whose
// plan no longer ended when the caller saw it end: one bought again meanwhile, or one that
// ended again at another time.
var ErrPlanNotEnded = errors.New("the tenant's plan has not ended")

// ErrNobodyLeft is what the end-of-plan deletions return, changing nothing, for a tenant whose
// every member deleted their sign-in: what is left waits for RemoveForgotten, as they may sign
// in again until then.
var ErrNobodyLeft = errors.New("every member of the tenant deleted their sign-in")

// ErrNotWarned is what the end-of-plan deletions return, changing nothing, for a tenant whose
// members do not have their notice in full: the warning announcing the deletion was not sent, or
// less than EndedNoticeDays ago, or somebody came since who did not have it (unwarn).
var ErrNotWarned = errors.New("the tenant was not warned of the deletion in time")

// EndedPlan is a tenant's plan as the end-of-plan job sees it: TenantPlan's state, and
// when the latest warning email was sent. SecretsDeleted also holds when nothing is left to delete
// though the job deleted nothing: the secrets went with the sign-in of the last member (forget),
// before or after the plan ended.
type EndedPlan struct {
	PlanState
	// WarnedAt is when warning number Warned was sent (PlanWarned); 0 while none was.
	WarnedAt int64
}

// PlanEndTenants lists, by id, the tenants other than SelfHostTenant whose plan may have
// ended by now: those that never bought one and whose trial is over, those the billing
// module or the job recorded as ended, and those cancelled at a period's end that has
// passed. It is where the end-of-plan job looks; whether each one ended is TenantPlan's to
// say (EndedPlan).
func (s *Store) PlanEndTenants(ctx context.Context, now int64) ([]int64, error) {
	var out []int64
	err := s.eachTenant(ctx, tenantsAll, func(ctx context.Context, _ int64) error {
		rows, err := s.db.QueryContext(ctx, `SELECT t.id FROM tenants t LEFT JOIN plans p ON p.tenant_id = t.id
			WHERE t.id != ? AND ((p.tenant_id IS NULL AND t.created_at + ? <= ?) OR p.plan = ?
			  OR (p.status = ? AND p.period_end IS NOT NULL AND p.period_end <= ?))
			ORDER BY t.id`, SelfHostTenant, TrialDays*day, now, PlanEnded, StatusCancelsAtPeriodEnd, now)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				return err
			}
			out = append(out, id)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("list ended plans: %w", err)
	}
	slices.Sort(out)
	return out, nil
}

// EndedPlan returns the tenant's plan at now (TenantPlan) with when its latest warning
// was sent. ErrNotFound for a tenant that does not exist.
func (s *Store) EndedPlan(ctx context.Context, tenantID, now int64) (EndedPlan, error) {
	ctx = WithTenant(ctx, tenantID)
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return EndedPlan{}, fmt.Errorf("read the tenant's plan: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	st, err := s.tenantPlan(ctx, tx, tenantID, now)
	if err != nil {
		return EndedPlan{}, err
	}
	out := EndedPlan{PlanState: st}
	if st.Warned > 0 {
		var at sql.NullInt64
		err := tx.QueryRowContext(ctx, `SELECT warned_at FROM plans WHERE tenant_id = ?`, tenantID).Scan(&at)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return EndedPlan{}, fmt.Errorf("read the tenant's plan: %w", err)
		}
		out.WarnedAt = at.Int64
	}
	if st.Ended() && !out.SecretsDeleted {
		if out.SecretsDeleted, err = secretsGone(ctx, tx, tenantID); err != nil {
			return EndedPlan{}, fmt.Errorf("read the tenant's plan: %w", err)
		}
	}
	return out, nil
}

// secretsGone reports, in tx, whether what DeleteTenantSecrets deletes was deleted already. A
// tenant that never had a mailbox or a notification destination lost nothing: false.
func secretsGone(ctx context.Context, tx *txn, tenantID int64) (gone bool, err error) {
	err = tx.QueryRowContext(ctx, `SELECT
		(EXISTS (SELECT 1 FROM accounts WHERE tenant_id = ?1) OR EXISTS (SELECT 1 FROM notify_destinations WHERE tenant_id = ?1))
		AND NOT EXISTS (SELECT 1 FROM accounts WHERE tenant_id = ?1 AND length(secret_enc) > 0)
		AND NOT EXISTS (SELECT 1 FROM notify_destinations WHERE tenant_id = ?1 AND length(secret_enc) > 0)
		AND NOT EXISTS (SELECT 1 FROM settings WHERE tenant_id = ?1 AND `+providerKeys+`)`, tenantID).Scan(&gone)
	return gone, err
}

// EndTrial records, at now, the end of a trial over with no plan bought: a plans row with
// plan ended at the trial's end and no warning sent yet, so the end-of-plan job has where
// to keep its steps. It reports whether it wrote one; a tenant with a row already, whose
// trial runs, or the self-host tenant (which has no plan) is left as it is.
func (s *Store) EndTrial(ctx context.Context, tenantID, now int64) (bool, error) {
	if tenantID == SelfHostTenant {
		return false, nil
	}
	ctx = WithTenant(ctx, tenantID)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("end trial: %w", err)
	}
	defer func() { _ = tx.Rollback() }() // a no-op after Commit
	st, err := s.tenantPlan(ctx, tx, tenantID, now)
	if err != nil {
		return false, err
	}
	if !st.Ended() || st.EndedAt != st.TrialEnd {
		return false, nil
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO plans (tenant_id, plan, ended_at, updated_at) VALUES (?, ?, ?, ?)
		ON CONFLICT (tenant_id) DO NOTHING`, tenantID, PlanEnded, st.EndedAt, now)
	if err != nil {
		return false, fmt.Errorf("end trial: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("end trial: %w", err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// PlanWarned records that warning n (1 to 3) about the plan that ended at endedAt was sent
// at now. A lower or equal number than the one recorded changes nothing. ErrPlanNotEnded,
// changing nothing, when the plan no longer ended at endedAt. Never the self-host tenant.
func (s *Store) PlanWarned(ctx context.Context, tenantID, endedAt int64, n int, now int64) error {
	if n < 1 || n > 3 {
		return fmt.Errorf("record plan warning %d: there are 3", n)
	}
	return s.endedStep(WithTenant(ctx, tenantID), tenantID, endedAt, now, 0, "record plan warning", func(tx *txn) error {
		// No row yet is a trial that ended: the row EndTrial would write, with the warning.
		_, err := tx.ExecContext(ctx, `INSERT INTO plans (tenant_id, plan, ended_at, warned, warned_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?)
			ON CONFLICT (tenant_id) DO UPDATE SET warned = excluded.warned, warned_at = excluded.warned_at,
			  updated_at = excluded.updated_at
			WHERE plans.warned < excluded.warned`, tenantID, PlanEnded, endedAt, n, now, now)
		if err != nil {
			return err
		}
		return reachable(ctx, tx, tenantID)
	})
}

// DeleteTenantSecrets deletes, in one transaction, the secrets of a tenant whose plan ended
// at endedAt, once EndedSecretsDays have passed since by now: every mailbox's password or
// token (as ForgetIdentity deletes an only member's: each one a module connected is queued
// for it first, and they show auth_failed, or reconnect_needed, saying the plan ended), the
// tenant's stored model API keys, and its notification destinations' addresses and signing
// secrets; the plan records it (PlanState.SecretsDeleted). It returns the tenant's
// mailboxes, whose supervisors the caller stops before and after. Everything else stays,
// readable. ErrPlanNotEnded, changing nothing, when the plan no longer ended at endedAt or
// not long enough ago; ErrNobodyLeft when every member is forgotten, whose secrets went then;
// ErrNotWarned when warning 2 or 3 was not sent EndedNoticeDays ago.
// Never the self-host tenant.
func (s *Store) DeleteTenantSecrets(ctx context.Context, tenantID, endedAt, now int64) ([]int64, error) {
	var ids []int64
	ctx = WithTenant(ctx, tenantID)
	err := s.endedStep(ctx, tenantID, endedAt, now, EndedSecretsDays, "delete the tenant's secrets", func(tx *txn) error {
		err := mayDelete(ctx, tx, tenantID, 2, now)
		if err != nil {
			return err
		}
		if ids, err = tenantAccountIDs(ctx, tx, tenantID); err != nil {
			return err
		}
		if err := s.deleteSecrets(ctx, tx, tenantID, ids, true, planEndedMessage, planEndedOAuthMessage, now); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO plans (tenant_id, plan, ended_at, secrets_deleted, updated_at)
			VALUES (?, ?, ?, TRUE, ?)
			ON CONFLICT (tenant_id) DO UPDATE SET secrets_deleted = TRUE, updated_at = excluded.updated_at`,
			tenantID, PlanEnded, endedAt, now)
		return err
	})
	if err != nil {
		return nil, err
	}
	return ids, nil
}

// RemoveEndedTenant removes, in one transaction, a tenant whose plan ended at endedAt, once
// EndedRemovalDays have passed since by now: everything RemoveForgotten removes with a
// tenant's only member, for every member, the plan too. A mailbox a module connected that
// still has its secret is queued for that module first. It returns what went; the caller
// stops the mailboxes before. ErrPlanNotEnded, changing nothing, when the plan no longer
// ended at endedAt or not long enough ago; ErrNobodyLeft when every member is forgotten, until
// RemoveForgotten; ErrNotWarned when warning 3 was not sent EndedNoticeDays ago. Never the self-host tenant.
func (s *Store) RemoveEndedTenant(ctx context.Context, tenantID, endedAt, now int64) (Removal, error) {
	out := Removal{TenantID: tenantID, Tenant: true}
	ctx = WithTenant(ctx, tenantID)
	err := s.endedStep(ctx, tenantID, endedAt, now, EndedRemovalDays, "remove the tenant", func(tx *txn) error {
		err := mayDelete(ctx, tx, tenantID, 3, now)
		if err != nil {
			return err
		}
		if out.Accounts, err = tenantAccountIDs(ctx, tx, tenantID); err != nil {
			return err
		}
		// Their secrets went after EndedSecretsDays, so normally none is queued here.
		if err := s.queueRemovedMailboxes(ctx, tx, out.Accounts, now); err != nil {
			return err
		}
		return removeTenant(ctx, tx, tenantID)
	})
	if err != nil {
		return Removal{}, err
	}
	return out, nil
}

// endedStep runs step in a transaction when the tenant's plan, read in it, ended at endedAt
// and at least days ago by now; else it answers ErrPlanNotEnded and changes nothing. A plan
// bought again between the job's look and its step so keeps everything. The self-host
// tenant has no plan, so no step is ever taken for it.
func (s *Store) endedStep(ctx context.Context, tenantID, endedAt, now int64, days int64, what string, step func(*txn) error) error {
	if tenantID == SelfHostTenant {
		return fmt.Errorf("%s %d: the self-host tenant has no plan", what, tenantID)
	}
	ctx = WithTenant(ctx, tenantID)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	defer func() { _ = tx.Rollback() }() // a no-op after Commit
	st, err := s.tenantPlan(ctx, tx, tenantID, now)
	if err != nil {
		return err
	}
	if !st.Ended() || st.EndedAt != endedAt || now < endedAt+days*day {
		return fmt.Errorf("%s %d: %w", what, tenantID, ErrPlanNotEnded)
	}
	if err := step(tx); err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	return nil
}

// tenantAccountIDs lists, in tx, the tenant's mailboxes.
func tenantAccountIDs(ctx context.Context, tx *txn, tenantID int64) ([]int64, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id FROM accounts WHERE tenant_id = ? ORDER BY id`, tenantID)
	if err != nil {
		return nil, fmt.Errorf("list mailboxes: %w", err)
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("list mailboxes: %w", err)
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// PlanReader is a person an email about a tenant's plan goes to.
type PlanReader struct {
	Email string
	Owner bool // may buy a plan
}

// PlanReaders lists who an email about the tenant's plan goes to, oldest first: its members, but
// those forgotten (ForgetIdentity) whose removal waits. owners are the addresses such an email
// may name as the people who can buy a plan, oldest first: the owners among them, but none who
// is leaving (StartRemoval, StartLeaving), and nobody while it cannot be read who is.
func (s *Store) PlanReaders(ctx context.Context, tenantID int64) (to []PlanReader, owners []string, err error) {
	ctx = WithTenant(ctx, tenantID)
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, nil, fmt.Errorf("list plan readers: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	team, unreadable, err := members(ctx, tx, tenantID)
	if err != nil {
		return nil, nil, fmt.Errorf("list plan readers: %w", err)
	}
	rows, err := tx.QueryContext(ctx, `SELECT id, email FROM users WHERE tenant_id = ? AND email != '' ORDER BY id`, tenantID)
	if err != nil {
		return nil, nil, fmt.Errorf("list plan readers: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var email string
		if err := rows.Scan(&id, &email); err != nil {
			return nil, nil, fmt.Errorf("list plan readers: %w", err)
		}
		m, ok := team.find(id)
		if !ok {
			continue // forgotten
		}
		to = append(to, PlanReader{Email: email, Owner: m.role == RoleOwner})
		if m.role == RoleOwner && !m.leaving && len(unreadable) == 0 {
			owners = append(owners, email)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("list plan readers: %w", err)
	}
	return to, owners, nil
}

// settingPlanUnreachable is the tenant's setting that holds the end, unix seconds, of the
// trial or plan about which it was reported that no address can take an email
// (ReportUnreachable). It is the daemon's own: no route shows or changes it.
const settingPlanUnreachable = "plan_unreachable"

// ReportUnreachable calls report when it was not yet reported that none of the tenant's
// addresses can take the emails about the trial or plan that ends, or ended, at end, and
// records that it was: not again after a restart, nor by another daemon. The report is made
// before the record is kept, so a daemon that stops between the two makes it again rather than
// never. An email that reaches the tenant clears the record (PlanWarned, TrialReminded). For a
// tenant removed meanwhile it does nothing: SQLite would keep the row, whose tenant nothing checks.
func (s *Store) ReportUnreachable(ctx context.Context, tenantID, end int64, report func()) error {
	const what = "record an unreachable tenant"
	ctx = WithTenant(ctx, tenantID)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	defer func() { _ = tx.Rollback() }() // a no-op after Commit
	res, err := tx.ExecContext(ctx, `INSERT INTO settings (tenant_id, key, value) SELECT id, CAST(? AS TEXT), CAST(? AS TEXT) FROM tenants WHERE id = ?
		ON CONFLICT (tenant_id, key) DO UPDATE SET value = excluded.value WHERE settings.value != excluded.value`,
		settingPlanUnreachable, strconv.FormatInt(end, 10), tenantID)
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	if n == 0 {
		return nil
	}
	report()
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	return nil
}

// reachable clears, in tx, what ReportUnreachable recorded, as an email reached the tenant:
// should its addresses fail again, that is reported again.
func reachable(ctx context.Context, tx *txn, tenantID int64) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM settings WHERE tenant_id = ? AND key = ?`, tenantID, settingPlanUnreachable)
	return err
}

// unwarn takes back, in tx, the warnings after the first as somebody signs in who did not have the
// latest: userID, whom forget took out before it was sent (or at that moment), or 0 for a new
// member. All of the team are then sent the latest one due, and have its notice in full. It does so
// too for whoever comes to a team with no member left, whatever they had. Someone who had it and
// leaves and comes back while others stay changes nothing, so that no one person can put the
// deletions off for ever that way. Called while the user is still forgotten, or not made yet.
func unwarn(ctx context.Context, tx *txn, tenantID, userID int64) error {
	_, err := tx.ExecContext(ctx, `UPDATE plans SET warned = 1 WHERE tenant_id = ?1 AND warned > 1 AND (CAST(?2 AS BIGINT) = 0
		OR EXISTS (SELECT 1 FROM forgotten WHERE forgotten.user_id = ?2 AND forgotten.forgotten_at <= plans.warned_at)
		OR NOT EXISTS (SELECT 1 FROM users WHERE users.tenant_id = plans.tenant_id AND `+activeUsers+`))`, tenantID, userID)
	if err != nil {
		return fmt.Errorf("take back plan warnings: %w", err)
	}
	return nil
}

// mayDelete answers, in tx, whether the end-of-plan deletion that warning n announces may be made
// at now: ErrNobodyLeft without a member (memberLeft), ErrNotWarned when that warning or a later
// one was not sent EndedNoticeDays ago. Whoever signs in again writes for the tenant too, so the
// warnings they never had (unwarn) cannot be taken back between this look and the deletion.
func mayDelete(ctx context.Context, tx *txn, tenantID int64, n int, now int64) error {
	if err := memberLeft(ctx, tx, tenantID); err != nil {
		return err
	}
	var warned bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM plans WHERE tenant_id = ? AND warned >= ? AND warned_at <= ?)`,
		tenantID, n, now-EndedNoticeDays*day).Scan(&warned); err != nil {
		return fmt.Errorf("look for the warning: %w", err)
	}
	if !warned {
		return ErrNotWarned
	}
	return nil
}

// memberLeft answers ErrNobodyLeft, in tx, for a tenant whose every member is forgotten. tx
// writes for the tenant, as forgetting a member (forget) does, and a tenant's writers run one at
// a time (enter), so none can go between this look and the transaction's end.
func memberLeft(ctx context.Context, tx *txn, tenantID int64) error {
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM users WHERE tenant_id = ? AND `+activeUsers, tenantID).Scan(&n); err != nil {
		return fmt.Errorf("count the members: %w", err)
	}
	if n == 0 {
		return ErrNobodyLeft
	}
	return nil
}
