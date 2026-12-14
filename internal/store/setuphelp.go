package store

import (
	"context"
	"fmt"
	"slices"
)

// SetupHelpDays is how many days after a tenant's creation each setup-help email is due:
// email 1 as the account is made, 2 on day 3, 3 on day 7.
var SetupHelpDays = [...]int64{0, 3, 7}

// SetupHelpLateDays is how late a setup-help email may still go. One whose day passed
// longer ago is never sent: a tenant that existed before these emails did, or one the
// daemon was down for, gets only those still ahead of it.
const SetupHelpLateDays = 2

// SetupHelp is one setup-help email a tenant is due.
type SetupHelp struct {
	TenantID int64
	Step     int // 1 to len(SetupHelpDays)
}

// setupHelpDue is the setup-help email a tenant made at created is due at now, having taken
// those up to taken: the one whose day has come no more than SetupHelpLateDays ago. 0 for
// none. The emails are further apart than SetupHelpLateDays, so at most one is due.
func setupHelpDue(created, now int64, taken int) int {
	for i, d := range SetupHelpDays {
		if due := created + d*day; i+1 > taken && due <= now && now < due+SetupHelpLateDays*day {
			return i + 1
		}
	}
	return 0
}

// SetupHelpDue lists, by tenant, the setup-help emails due at now for the tenants other
// than SelfHostTenant, which no daemon has taken yet (ClaimSetupHelp).
func (s *Store) SetupHelpDue(ctx context.Context, now int64) ([]SetupHelp, error) {
	last := SetupHelpDays[len(SetupHelpDays)-1] + SetupHelpLateDays
	var out []SetupHelp
	err := s.eachTenant(ctx, tenantsAll, func(ctx context.Context, _ int64) error {
		rows, err := s.db.QueryContext(ctx, `SELECT id, created_at, setup_help_step FROM tenants
			WHERE id != ? AND setup_help_step < ? AND created_at <= ? AND created_at + ? > ?
			ORDER BY id`, SelfHostTenant, len(SetupHelpDays), now, last*day, now)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var (
				id, created int64
				taken       int
			)
			if err := rows.Scan(&id, &created, &taken); err != nil {
				return err
			}
			if step := setupHelpDue(created, now, taken); step != 0 {
				out = append(out, SetupHelp{TenantID: id, Step: step})
			}
		}
		return rows.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("list setup-help emails due: %w", err)
	}
	slices.SortFunc(out, func(a, b SetupHelp) int { return int(a.TenantID - b.TenantID) })
	return out, nil
}

// ClaimSetupHelp takes a tenant's setup-help email step for the caller, and reports
// whether it did: false when a daemon took it, or a later one, before. The one that took
// it decides whether the email goes and sends it; nobody else will.
func (s *Store) ClaimSetupHelp(ctx context.Context, tenantID int64, step int) (bool, error) {
	ctx = WithTenant(ctx, tenantID)
	res, err := s.db.ExecContext(ctx, `UPDATE tenants SET setup_help_step = ? WHERE id = ? AND setup_help_step < ?`,
		step, tenantID, step)
	if err != nil {
		return false, fmt.Errorf("claim setup-help email: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("claim setup-help email: %w", err)
	}
	return n == 1, nil
}

// ReleaseSetupHelp gives back a step the caller took (ClaimSetupHelp) and could send to
// nobody because the mail server failed, so it is tried again while it is not too late.
func (s *Store) ReleaseSetupHelp(ctx context.Context, tenantID int64, step int) error {
	ctx = WithTenant(ctx, tenantID)
	if _, err := s.db.ExecContext(ctx, `UPDATE tenants SET setup_help_step = ? WHERE id = ? AND setup_help_step = ?`,
		step-1, tenantID, step); err != nil {
		return fmt.Errorf("release setup-help email: %w", err)
	}
	return nil
}

// SetupHelpOwners lists who a tenant's setup-help emails go to: the person who made the
// tenant, its first user, while they are an owner and not forgotten (ForgetIdentity). Nobody
// who joined it later is one, whatever role they have since: not the member an owner's
// leaving made owner in their place. A forgotten user's row stays ForgetDays, longer than
// these emails run, so the first user is the one who made the tenant.
func (s *Store) SetupHelpOwners(ctx context.Context, tenantID int64) ([]string, error) {
	ctx = WithTenant(ctx, tenantID)
	rows, err := s.db.QueryContext(ctx, `SELECT email FROM users
		WHERE tenant_id = ? AND role = ? AND email != '' AND id NOT IN (SELECT user_id FROM forgotten)
		  AND id = (SELECT MIN(id) FROM users WHERE tenant_id = ?)`,
		tenantID, RoleOwner, tenantID)
	if err != nil {
		return nil, fmt.Errorf("list setup-help owners: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var e string
		if err := rows.Scan(&e); err != nil {
			return nil, fmt.Errorf("list setup-help owners: %w", err)
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list setup-help owners: %w", err)
	}
	return out, nil
}
