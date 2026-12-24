package store

import (
	"context"
	"crypto/rand"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Someone leaves a team in two steps: the sign-in service lets go of them, then the store
// forgets them (RemoveMember, DeleteOwnAccount). Whether they may go is decided once, before
// the first step, and written down in the same transaction (StartRemoval, StartLeaving): a
// leaving mark. While it stands the person counts as gone in every such decision. They
// neither remove anyone nor change a role, and are not the owner a team is left with. So of
// two owners who remove each other at once one is refused before the sign-in service hears of
// it, and nothing decided earlier has to be undone.
//
// The mark goes when the person is forgotten, or when the service refuses (StopLeaving). One
// left behind by a daemon that stopped between the steps lapses after LeavingFor: the person
// is then a member with their old role again, whether or not the service let go of them, and
// removing them again finishes it.

// LeavingFor is how long a leaving mark stands. The call to the sign-in service must end well
// before it.
const LeavingFor = 5 * time.Minute

// settingLeaving starts the key of the tenant's settings that hold the leaving marks:
// leaving.<user id>.<random>, with the unix second each lapses. A person has as many as there
// are requests under way that take them out of the team. They are the daemon's own: no route
// shows or changes them.
const settingLeaving = "leaving."

// Leaving is one leaving mark.
type Leaving struct {
	tenantID int64
	key      string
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

// readTeam reads, in tx, the tenant's members and who of them is leaving at now.
func readTeam(ctx context.Context, tx *txn, tenantID, now int64) (roster, error) {
	leaving, err := leavingUsers(ctx, tx, tenantID, now)
	if err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT id, role FROM users WHERE tenant_id = ? AND `+activeUsers, tenantID)
	if err != nil {
		return nil, fmt.Errorf("read the team: %w", err)
	}
	defer rows.Close()
	var out roster
	for rows.Next() {
		var m teammate
		if err := rows.Scan(&m.id, &m.role); err != nil {
			return nil, fmt.Errorf("read the team: %w", err)
		}
		m.leaving = leaving[m.id]
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read the team: %w", err)
	}
	return out, nil
}

// leavingUsers reads, in tx, the users of the tenant with a leaving mark that stands at now.
func leavingUsers(ctx context.Context, tx *txn, tenantID, now int64) (map[int64]bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT key, value FROM settings WHERE tenant_id = ? AND substr(key, 1, 8) = ?`, tenantID, settingLeaving)
	if err != nil {
		return nil, fmt.Errorf("read who is leaving: %w", err)
	}
	defer rows.Close()
	out := map[int64]bool{}
	for rows.Next() {
		var key, value string
		if err := rows.Scan(&key, &value); err != nil {
			return nil, fmt.Errorf("read who is leaving: %w", err)
		}
		user, _, _ := strings.Cut(strings.TrimPrefix(key, settingLeaving), ".")
		id, err := strconv.ParseInt(user, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("read who is leaving: %w", err)
		}
		until, err := strconv.ParseInt(value, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("read who is leaving: %w", err)
		}
		if until > now {
			out[id] = true
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read who is leaving: %w", err)
	}
	return out, nil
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
// is followed by RemoveMember, or by StopLeaving when it refuses. It fails, changing nothing,
// with a *RoleError when by is not an admin or owner of the team any more, is leaving it
// themselves, or is not an owner and userID is one; and with ErrNotFound when userID is not a
// member. by stays, so the team keeps someone who may do this.
func (s *Store) StartRemoval(ctx context.Context, tenantID, by, userID, now int64) (Leaving, error) {
	return s.startLeaving(ctx, tenantID, userID, now, func(t roster, m teammate) error {
		need := RoleAdmin
		if m.role == RoleOwner {
			need = RoleOwner
		}
		return t.may(by, need)
	})
}

// StartLeaving is StartRemoval for a member who deletes their own account (DeleteOwnAccount).
// It fails with ErrLastOwner when they are an owner and people would stay with none.
func (s *Store) StartLeaving(ctx context.Context, tenantID, userID, now int64) (Leaving, error) {
	return s.startLeaving(ctx, tenantID, userID, now, func(t roster, m teammate) error {
		if anyone, owner := t.without(m.id); m.role == RoleOwner && anyone && !owner {
			return ErrLastOwner
		}
		return nil
	})
}

// startLeaving marks the member as leaving when may, asked in the same transaction, allows it.
func (s *Store) startLeaving(ctx context.Context, tenantID, userID, now int64, may func(roster, teammate) error) (Leaving, error) {
	l := Leaving{tenantID: tenantID, key: settingLeaving + strconv.FormatInt(userID, 10) + "." + rand.Text()}
	err := s.change(ctx, tenantID, "start leaving", func(ctx context.Context, tx *txn) error {
		t, err := readTeam(ctx, tx, tenantID, now)
		if err != nil {
			return err
		}
		m, ok := t.find(userID)
		if !ok {
			return ErrNotFound
		}
		if err := may(t, m); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO settings (tenant_id, key, value) VALUES (?, ?, ?)`,
			tenantID, l.key, strconv.FormatInt(now+int64(LeavingFor/time.Second), 10)); err != nil {
			return fmt.Errorf("start leaving: %w", err)
		}
		return nil
	})
	if err != nil {
		return Leaving{}, err
	}
	return l, nil
}

// StopLeaving takes a leaving mark back: the sign-in service did not let go of the person.
func (s *Store) StopLeaving(ctx context.Context, l Leaving) error {
	if _, err := s.db.ExecContext(WithTenant(ctx, l.tenantID), `DELETE FROM settings WHERE tenant_id = ? AND key = ?`, l.tenantID, l.key); err != nil {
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
// who is leaving at now is none.
func keepAnOwner(ctx context.Context, tx *txn, tenantID, userID, now int64) error {
	t, err := readTeam(ctx, tx, tenantID, now)
	if err != nil {
		return err
	}
	if _, owner := t.without(userID); !owner {
		return ErrLastOwner
	}
	return nil
}
