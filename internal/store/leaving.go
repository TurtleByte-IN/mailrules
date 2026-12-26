package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/TurtleByte-IN/mailrules/internal/overdue"
)

// Someone leaves a team in two steps: the sign-in service lets go of them, then the store
// forgets them (RemoveMember, DeleteOwnAccount). Whether they may go is decided once, before
// the first step, and written down in the same transaction (StartRemoval, StartLeaving): a
// leaving mark. While it stands the person counts as gone in every such decision. They
// neither remove anyone nor change a role, and are not the owner a team is left with. So of
// two owners who remove each other at once one is refused before the sign-in service hears of
// it, and nothing decided earlier has to be undone.
//
// The mark goes when the person is forgotten (FinishLeaving), or when the service says that
// it still has them (StopLeaving). It never lapses by itself: after a call that failed, or a
// daemon that stopped between the steps, the service may have let go of the person all the
// same. The request leaves the mark with a time to ask the service from (AskLeavingAt), and a
// job then asks, again and again until the service can say (UnsettledLeavings).

// LeavingFor is how long the request that set a leaving mark has it to itself: nothing else
// asks the service about the person before. Its calls to the service must end well before.
const LeavingFor = 5 * time.Minute

// settingLeaving starts the key of the tenant's settings that hold the leaving marks:
// leaving.<user id>.<unix second it began>.<random>, whose value is three numbers with spaces
// between: the unix second from which the service is asked what became of it, the user id of who
// asked for it, and the unix second from which it is reported (again) that the service still has
// not said. A person has as many as there are requests under way that take them out of the team.
// They are the daemon's own: no route shows or changes them.
//
// Before MAI-439 the key did not say when it began, and the last number was 0 once it was
// reported. Such a mark is read as one to report now (parseLeaving), and gets its new key when it
// is next written.
const settingLeaving = "leaving."

// LeavingAlertAfter is how long after it began a removal whose outcome the sign-in service
// cannot say is reported as an error, and from then on every overdue.Every (Leaving.Item).
const LeavingAlertAfter = 2 * time.Hour

// Leaving is one leaving mark: By takes UserID out of the tenant's team.
type Leaving struct {
	TenantID, UserID int64
	By               int64 // 0 when it is not known
	since            int64
	askAt            int64
	alertAt          int64
	key              string
}

// Hangs is whether the service should have said by now what became of the person.
func (l Leaving) Hangs(now int64) bool { return l.since+int64(LeavingAlertAfter/time.Second) <= now }

// Item is the mark as the error about those that hang has it.
func (l Leaving) Item() overdue.Item {
	return overdue.Item{ID: l.UserID, Since: l.since, ReportAt: l.alertAt}
}

// Own is whether the person is deleting their own account.
func (l Leaving) Own() bool { return l.By == l.UserID }

// parseLeaving reads a leaving mark from its row of the settings.
func parseLeaving(tenantID int64, key, value string) (Leaving, error) {
	l := Leaving{TenantID: tenantID, key: key}
	user, rest, _ := strings.Cut(strings.TrimPrefix(key, settingLeaving), ".")
	var err error
	if l.UserID, err = strconv.ParseInt(user, 10, 64); err != nil {
		return Leaving{}, err
	}
	fields := strings.Fields(value)
	if len(fields) == 0 || len(fields) > 3 {
		return Leaving{}, fmt.Errorf("%d numbers", len(fields))
	}
	for i, to := range []*int64{&l.askAt, &l.By, &l.alertAt}[:len(fields)] {
		if *to, err = strconv.ParseInt(fields[i], 10, 64); err != nil {
			return Leaving{}, err
		}
	}
	if began, _, ok := strings.Cut(rest, "."); ok {
		l.since, err = strconv.ParseInt(began, 10, 64)
		return l, err
	}
	// One of an earlier version. The first said only when to ask; the next forgot when it began
	// once that was reported: at least LeavingAlertAfter ago.
	if l.alertAt == 0 {
		l.alertAt = l.askAt
	}
	l.since = l.alertAt - int64(LeavingAlertAfter/time.Second)
	return l, nil
}

// dated is the mark's key, with when it began also for one of an earlier version.
func (l Leaving) dated() string {
	start := settingLeaving + strconv.FormatInt(l.UserID, 10) + "."
	if rest := strings.TrimPrefix(l.key, start); !strings.Contains(rest, ".") {
		return start + strconv.FormatInt(l.since, 10) + "." + rest
	}
	return l.key
}

// value is what the mark's row of the settings holds.
func (l Leaving) value() string {
	return fmt.Sprintf("%d %d %d", l.askAt, l.By, l.alertAt)
}

// RoleError is a change refused because the person asking for it does not have the role it
// needs, or no longer has: read when the change is written, not when their request began.
type RoleError struct {
	Need string // the least role that may
}

func (e *RoleError) Error() string { return "needs the role " + e.Need }

// teammate is a member of a team as the decisions about its people see them.
type teammate struct {
	id      int64
	role    string
	leaving bool // a leaving mark stands
}

// roster is a tenant's members, read in one transaction.
type roster []teammate

// readTeam reads, in tx, the tenant's members and who of them is leaving.
func readTeam(ctx context.Context, tx *txn, tenantID int64) (roster, error) {
	t, unreadable, err := members(ctx, tx, tenantID)
	if err != nil {
		return nil, err
	}
	if len(unreadable) > 0 { // someone is leaving, and it is not known who
		return nil, fmt.Errorf("read who is leaving: %w", unreadable[0])
	}
	return t, nil
}

// members is readTeam, with the marks it cannot read apart: whoever they are of is not told as
// leaving. Nothing is decided about the team's people by it while there are any.
func members(ctx context.Context, tx *txn, tenantID int64) (roster, []UnreadableLeaving, error) {
	marks, unreadable, err := leavings(ctx, tx, tenantID)
	if err != nil {
		return nil, nil, err
	}
	leaving := map[int64]bool{}
	for _, l := range marks {
		leaving[l.UserID] = true
	}
	rows, err := tx.QueryContext(ctx, `SELECT id, role FROM users WHERE tenant_id = ? AND `+activeUsers, tenantID)
	if err != nil {
		return nil, nil, fmt.Errorf("read the team: %w", err)
	}
	defer rows.Close()
	var out roster
	for rows.Next() {
		var m teammate
		if err := rows.Scan(&m.id, &m.role); err != nil {
			return nil, nil, fmt.Errorf("read the team: %w", err)
		}
		m.leaving = leaving[m.id]
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("read the team: %w", err)
	}
	return out, unreadable, nil
}

// UnreadableLeaving is a leaving mark that is not one the daemon writes.
type UnreadableLeaving struct {
	TenantID int64
	Key      string
	err      error
}

func (e UnreadableLeaving) Error() string {
	return fmt.Sprintf("setting %s of tenant %d: %v", e.Key, e.TenantID, e.err)
}

// leavings reads, with q, the tenant's leaving marks, those it cannot read apart; tenant 0 is
// every tenant q sees.
func leavings(ctx context.Context, q querier, tenantID int64) ([]Leaving, []UnreadableLeaving, error) {
	rows, err := q.QueryContext(ctx, `SELECT tenant_id, key, value FROM settings
		WHERE (tenant_id = ? OR CAST(? AS BIGINT) = 0) AND substr(key, 1, 8) = ? ORDER BY tenant_id, key`, tenantID, tenantID, settingLeaving)
	if err != nil {
		return nil, nil, fmt.Errorf("read who is leaving: %w", err)
	}
	defer rows.Close()
	var out []Leaving
	var unreadable []UnreadableLeaving
	for rows.Next() {
		var tenant int64
		var key, value string
		if err := rows.Scan(&tenant, &key, &value); err != nil {
			return nil, nil, fmt.Errorf("read who is leaving: %w", err)
		}
		l, err := parseLeaving(tenant, key, value)
		if err != nil {
			unreadable = append(unreadable, UnreadableLeaving{tenant, key, err})
			continue
		}
		out = append(out, l)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("read who is leaving: %w", err)
	}
	return out, unreadable, nil
}

// find is the member with the id; ok is false when there is none.
func (t roster) find(id int64) (m teammate, ok bool) {
	for _, m := range t {
		if m.id == id {
			return m, true
		}
	}
	return teammate{}, false
}

// without reports whether anyone, and any owner, stays once the member with the id is gone.
// Those leaving do not stay.
func (t roster) without(id int64) (anyone, owner bool) {
	for _, m := range t {
		if m.id != id && !m.leaving {
			anyone = true
			owner = owner || m.role == RoleOwner
		}
	}
	return anyone, owner
}

// may answers a *RoleError unless the member by is staying and has at least the role need.
func (t roster) may(by int64, need string) error {
	if m, ok := t.find(by); !ok || m.leaving || RoleRank(m.role) < RoleRank(need) {
		return &RoleError{Need: need}
	}
	return nil
}

// StartRemoval decides whether the member by may remove the member userID from the tenant,
// and marks userID as leaving when so. It is asked before the sign-in service is, which then
// is followed by FinishLeaving, or by AskLeavingAt when it fails. It fails, changing nothing,
// with a *RoleError when by is not an admin or owner of the team any more, is leaving it
// themselves, or is not an owner and userID is one; and with ErrNotFound when userID is not a
// member. by stays, so the team keeps someone who may do this.
func (s *Store) StartRemoval(ctx context.Context, tenantID, by, userID, now int64) (Leaving, error) {
	return s.startLeaving(ctx, Leaving{TenantID: tenantID, UserID: userID, By: by}, now, func(t roster, m teammate) error {
		need := RoleAdmin
		if m.role == RoleOwner {
			need = RoleOwner
		}
		return t.may(by, need)
	})
}

// StartLeaving is StartRemoval for a member who deletes their own account. It fails with
// ErrLastOwner when they are an owner and people would stay with none.
func (s *Store) StartLeaving(ctx context.Context, tenantID, userID, now int64) (Leaving, error) {
	return s.startLeaving(ctx, Leaving{TenantID: tenantID, UserID: userID, By: userID}, now, func(t roster, m teammate) error {
		if anyone, owner := t.without(m.id); m.role == RoleOwner && anyone && !owner {
			return ErrLastOwner
		}
		return nil
	})
}

// PlanLeavingError is the plan and billing refused to an owner who is leaving their team, while it
// has another owner who is not.
type PlanLeavingError struct {
	Own bool // they are deleting their own account; else someone removes them
}

func (e *PlanLeavingError) Error() string { return "an owner who is leaving manages no plan" }

// MayManagePlan is nil when userID may manage the tenant's plan and billing at this moment, else a
// *RoleError when they are not its owner (any more), or a *PlanLeavingError. The only owner who stays
// may always, or nobody could cancel the plan; so while a leaving mark cannot be read, which may be
// the other owner's, everyone who is an owner may.
func (s *Store) MayManagePlan(ctx context.Context, tenantID, userID int64) error {
	tx, err := s.db.BeginTx(WithTenant(ctx, tenantID), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return fmt.Errorf("may manage the plan: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	t, unreadable, err := members(ctx, tx, tenantID)
	if err != nil {
		return fmt.Errorf("may manage the plan: %w", err)
	}
	m, _ := t.find(userID)
	if m.role != RoleOwner {
		return &RoleError{Need: RoleOwner}
	}
	if _, another := t.without(userID); !m.leaving || !another || len(unreadable) > 0 {
		return nil
	}
	marks, _, err := leavings(ctx, tx, tenantID)
	if err != nil {
		return fmt.Errorf("may manage the plan: %w", err)
	}
	return &PlanLeavingError{Own: !slices.ContainsFunc(marks, func(l Leaving) bool { return l.UserID == userID && !l.Own() })}
}

// startLeaving sets the leaving mark l when may, asked in the same transaction, allows it.
func (s *Store) startLeaving(ctx context.Context, l Leaving, now int64, may func(roster, teammate) error) (Leaving, error) {
	l.since = now
	l.key = settingLeaving + strconv.FormatInt(l.UserID, 10) + "." + strconv.FormatInt(now, 10) + "." + rand.Text()
	l.askAt = now + int64(LeavingFor/time.Second)
	l.alertAt = now + int64(LeavingAlertAfter/time.Second)
	err := s.change(ctx, l.TenantID, "start leaving", func(ctx context.Context, tx *txn) error {
		t, err := readTeam(ctx, tx, l.TenantID)
		if err != nil {
			return err
		}
		m, ok := t.find(l.UserID)
		if !ok {
			return ErrNotFound
		}
		if err := may(t, m); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO settings (tenant_id, key, value) VALUES (?, ?, ?)`, l.TenantID, l.key, l.value()); err != nil {
			return fmt.Errorf("start leaving: %w", err)
		}
		return nil
	})
	if err != nil {
		return Leaving{}, err
	}
	return l, nil
}

// FinishLeaving forgets a person the sign-in service let go of, whose identity there is or was
// id: DeleteOwnAccount when they asked for it themselves, else RemoveMember. It is recorded
// under ctx's actor, or without one under who asked. Someone forgotten meanwhile is not an
// error, and whoever signed in with the same identity since then, as a new user, is left
// alone.
func (s *Store) FinishLeaving(ctx context.Context, l Leaving, id Identity, now int64) (Forget, error) {
	if _, ok := ActorOf(ctx); !ok {
		a, err := s.asked(ctx, l)
		if err != nil {
			return Forget{}, err
		}
		ctx = WithActor(ctx, a)
	}
	how := forgetRemoved
	if l.Own() {
		how = forgetOwn
	}
	return s.forget(ctx, id.Provider, id.Subject, now, how, l.UserID)
}

// asked is who asked for l, as the audit log names them: MailRules when they are not known or
// gone for good.
func (s *Store) asked(ctx context.Context, l Leaving) (Actor, error) {
	a := Actor{UserID: l.By}
	var forgotten bool
	err := s.db.QueryRowContext(WithTenant(ctx, l.TenantID), `SELECT email, id IN (SELECT user_id FROM forgotten) FROM users WHERE id = ? AND tenant_id = ?`,
		l.By, l.TenantID).Scan(&a.Name, &forgotten)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return Actor{Name: "MailRules"}, nil
	case err != nil:
		return Actor{}, fmt.Errorf("find who asked for a removal: %w", err)
	case forgotten:
		a.Name = removedMember(l.By)
	}
	return a, nil
}

// UnsettledLeavings lists the leaving marks about which the sign-in service is to be asked by
// now: the request that set each is over, and what became of it is not known. The marks it
// cannot read are listed apart, and keep no other from its turn.
func (s *Store) UnsettledLeavings(ctx context.Context, now int64) (due []Leaving, unreadable []UnreadableLeaving, err error) {
	err = s.eachTenant(ctx, tenantsAll, func(ctx context.Context, tenantID int64) error {
		marks, bad, err := leavings(ctx, s.db, tenantID)
		unreadable = append(unreadable, bad...)
		for _, l := range marks {
			if l.askAt <= now {
				due = append(due, l)
			}
		}
		return err
	})
	if err != nil {
		return nil, nil, fmt.Errorf("list unsettled removals: %w", err)
	}
	return due, unreadable, nil
}

// HangingLeavings lists the leaving marks of every team about which the sign-in service should
// have said something by now (Leaving.Hangs), whenever it is asked next.
func (s *Store) HangingLeavings(ctx context.Context, now int64) ([]Leaving, error) {
	all, _, err := s.UnsettledLeavings(ctx, math.MaxInt64)
	return slices.DeleteFunc(all, func(l Leaving) bool { return !l.Hangs(now) }), err
}

// PeopleLeaving lists the subjects of the identities marked as leaving in the tenant of the
// provider's organisation, whether they are being removed or delete their own account: nobody
// when no tenant has it. A mark that cannot be read is an error, as anyone may be meant.
func (s *Store) PeopleLeaving(ctx context.Context, provider, organisation string) ([]string, error) {
	tenantID, err := s.findTenant(ctx, s.db, ofExternal, provider, organisation)
	if err != nil {
		return nil, fmt.Errorf("list people leaving: find tenant: %w", err)
	}
	if tenantID == 0 {
		return nil, nil
	}
	ctx = WithTenant(ctx, tenantID)
	marks, unreadable, err := leavings(ctx, s.db, tenantID)
	if err != nil {
		return nil, fmt.Errorf("list people leaving: %w", err)
	}
	if len(unreadable) > 0 {
		return nil, fmt.Errorf("list people leaving: %w", unreadable[0])
	}
	var subjects []string
	for _, l := range marks {
		id, err := s.UserIdentity(ctx, l.UserID)
		if errors.Is(err, ErrNotFound) {
			continue // forgotten meanwhile
		}
		if err != nil {
			return nil, fmt.Errorf("list people leaving: %w", err)
		}
		if id.Provider == provider {
			subjects = append(subjects, id.Subject)
		}
	}
	return subjects, nil
}

// AskLeavingAt keeps the mark, for the sign-in service to be asked about from at.
func (s *Store) AskLeavingAt(ctx context.Context, l Leaving, at int64) error {
	l.askAt = at
	return s.keepLeaving(ctx, l)
}

// ReportLeavingAt keeps the mark, for it to be reported from at that the service has not said.
func (s *Store) ReportLeavingAt(ctx context.Context, l Leaving, at int64) error {
	l.alertAt = at
	return s.keepLeaving(ctx, l)
}

// keepLeaving writes the mark as l has it. One that is gone meanwhile stays gone.
func (s *Store) keepLeaving(ctx context.Context, l Leaving) error {
	if _, err := s.db.ExecContext(WithTenant(ctx, l.TenantID), `UPDATE settings SET key = ?, value = ? WHERE tenant_id = ? AND key = ?`, l.dated(), l.value(), l.TenantID, l.key); err != nil {
		return fmt.Errorf("keep a removal for later: %w", err)
	}
	return nil
}

// StopLeaving takes a leaving mark back: the sign-in service still has the person.
func (s *Store) StopLeaving(ctx context.Context, l Leaving) error {
	if _, err := s.db.ExecContext(WithTenant(ctx, l.TenantID), `DELETE FROM settings WHERE tenant_id = ? AND key = ?`, l.TenantID, l.key); err != nil {
		return fmt.Errorf("stop leaving: %w", err)
	}
	return nil
}

// left takes away, in tx, every leaving mark of a person who is forgotten now.
func left(ctx context.Context, tx *txn, tenantID, userID int64) error {
	prefix := settingLeaving + strconv.FormatInt(userID, 10) + "."
	if _, err := tx.ExecContext(ctx, `DELETE FROM settings WHERE tenant_id = ? AND substr(key, 1, ?) = ?`, tenantID, len(prefix), prefix); err != nil {
		return fmt.Errorf("end leaving: %w", err)
	}
	return nil
}

// keepAnOwner answers ErrLastOwner, read in tx, when the tenant has no owner but userID. One
// who is leaving is none.
func keepAnOwner(ctx context.Context, tx *txn, tenantID, userID int64) error {
	t, err := readTeam(ctx, tx, tenantID)
	if err != nil {
		return err
	}
	if _, owner := t.without(userID); !owner {
		return ErrLastOwner
	}
	return nil
}
