package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// The roles a user has in their tenant (User.Role). Who may do what with each is the API's
// to enforce; the store only keeps them, and keeps a team from losing its last owner.
const (
	// RoleOwner: billing and the plan, members, everything an admin does.
	RoleOwner = "owner"
	// RoleAdmin: mailboxes, the shared rules and sender rules, members, settings, the audit log.
	RoleAdmin = "admin"
	// RoleMember: their own mailboxes, sorted by the shared rules.
	RoleMember = "member"
)

// Roles are the roles, from the most a user may do to the least.
var Roles = []string{RoleOwner, RoleAdmin, RoleMember}

// RoleRank orders the roles: an owner ranks above an admin, an admin above a member. An
// unknown role ranks below them all.
func RoleRank(role string) int {
	switch role {
	case RoleOwner:
		return 3
	case RoleAdmin:
		return 2
	case RoleMember:
		return 1
	}
	return 0
}

// RoleName is a role as people read it: "Owner".
func RoleName(role string) string {
	if role == "" {
		return ""
	}
	return strings.ToUpper(role[:1]) + role[1:]
}

var (
	// ErrLastOwner is a change that would leave a team with no owner.
	ErrLastOwner = errors.New("the team's last owner")
	// ErrBadRole is a role that is not one of Roles.
	ErrBadRole = errors.New("unknown role")
	// ErrAlreadyMember is an invitation for someone who is in the team already.
	ErrAlreadyMember = errors.New("already a member of the team")
	// ErrAlreadyInvited is an invitation for an address that has one waiting.
	ErrAlreadyInvited = errors.New("already invited")
	// ErrHasAccount is an invitation for an address that has a MailRules account of its own,
	// in any tenant: one person is one user in one tenant.
	ErrHasAccount = errors.New("the address has a MailRules account")
	// ErrSeatLimit is what a *SeatLimitError matches with errors.Is.
	ErrSeatLimit = errors.New("seat limit reached")
)

// InvitationDays is how long an invitation waits to be accepted before it expires; once the
// sign-in service says it was accepted, it waits as long again for the person's first
// sign-in.
const InvitationDays = 7

// SeatLimit is how many people a tenant on plan p may have: members, and invitations
// waiting, together. NoLimit is any number. A nil SeatLimit limits nothing.
type SeatLimit func(p PlanState) int

// SeatLimitError is a member or an invitation refused because every seat of the tenant's
// plan is taken.
type SeatLimitError struct {
	TenantID int64
	Limit    int  // the seats the plan has
	Used     int  // members and invitations waiting
	Most     int  // the most seats the plan sells, when no more can be bought; 0 while they can
	AskOwner bool // the reader cannot buy seats: an Owner can
}

func (e *SeatLimitError) Error() string {
	if e.Limit == 1 {
		return "Your plan has one seat, and it is yours. Choose the Team plan on Plan and billing to add people."
	}
	if e.Most > 0 {
		// Only a build that sells plans sets Most, so a self-hosted install, which sells none,
		// never sends anyone to this address.
		// A tenant can have more seats than are sold: support gave them.
		has := max(e.Limit, e.Most)
		seats := strconv.Itoa(has) + " seats"
		if has == e.Most {
			seats += ", the most it can have"
		}
		return fmt.Sprintf("Your plan has %s, and all of them are taken by members and invitations waiting. Revoke an invitation or remove a member first. Need more than %d seats? Write to support@mailrules.app.",
			seats, has)
	}
	add := "Add seats on Plan and billing"
	if e.AskOwner {
		add = "Ask an Owner of your team to add seats"
	}
	return fmt.Sprintf("Your plan has %d seats, and all of them are taken by members and invitations waiting. %s, or revoke an invitation or remove a member first.", e.Limit, add)
}

// Is makes errors.Is(err, ErrSeatLimit) hold.
func (e *SeatLimitError) Is(target error) bool { return target == ErrSeatLimit }

// Member is a person of a tenant, as the Members screen lists them. Those forgotten
// (ForgetIdentity), whose removal waits, are not members.
type Member struct {
	UserID   int64
	Email    string
	Role     string
	JoinedAt int64
}

// activeUsers is the condition that a users row is a member: not forgotten.
const activeUsers = `id NOT IN (SELECT user_id FROM forgotten)`

// Members lists the tenant's members, the longest-standing first.
func (s *Store) Members(ctx context.Context, tenantID int64) ([]Member, error) {
	ctx = WithTenant(ctx, tenantID)
	rows, err := s.db.QueryContext(ctx, `SELECT id, email, role, created_at FROM users
		WHERE tenant_id = ? AND `+activeUsers+` ORDER BY created_at, id`, tenantID)
	if err != nil {
		return nil, fmt.Errorf("list members: %w", err)
	}
	defer rows.Close()
	var out []Member
	for rows.Next() {
		var m Member
		if err := rows.Scan(&m.UserID, &m.Email, &m.Role, &m.JoinedAt); err != nil {
			return nil, fmt.Errorf("list members: %w", err)
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list members: %w", err)
	}
	return out, nil
}

// SetRole gives one of the tenant's members role, for the member by. It fails, changing
// nothing, with ErrNotFound for a user who is not a member, ErrBadRole, a *RoleError when by
// is not an admin or owner of the team any more, is leaving it (StartRemoval), or is not an
// owner and userID is one or would become one, and ErrLastOwner when it would leave the
// tenant with no owner.
func (s *Store) SetRole(ctx context.Context, tenantID, by, userID int64, role string, now int64) error {
	if RoleRank(role) == 0 {
		return ErrBadRole
	}
	return s.change(ctx, tenantID, "set role", func(ctx context.Context, tx *txn) error {
		var email, was string
		err := tx.QueryRowContext(ctx, `SELECT email, role FROM users WHERE id = ? AND tenant_id = ? AND `+activeUsers,
			userID, tenantID).Scan(&email, &was)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("set role: %w", err)
		}
		t, err := readTeam(ctx, tx, tenantID)
		if err != nil {
			return err
		}
		need := RoleAdmin
		if was == RoleOwner || role == RoleOwner {
			need = RoleOwner
		}
		if err := t.may(by, need); err != nil {
			return err
		}
		if was == role {
			return nil
		}
		if _, owner := t.without(userID); was == RoleOwner && !owner {
			return ErrLastOwner
		}
		if _, err := tx.ExecContext(ctx, `UPDATE users SET role = ? WHERE id = ?`, role, userID); err != nil {
			return fmt.Errorf("set role: %w", err)
		}
		return record(ctx, tx, tenantID, now, AuditMemberRoleChanged, email, RoleName(was)+" to "+RoleName(role))
	})
}

// promoteHeir makes, in tx, the longest-standing remaining member an owner when userID, who
// is leaving, is the tenant's last owner and anyone else remains (nextOwner).
func promoteHeir(ctx context.Context, tx *txn, tenantID, userID, now int64) error {
	var role string
	if err := tx.QueryRowContext(ctx, `SELECT role FROM users WHERE id = ?`, userID).Scan(&role); err != nil {
		return fmt.Errorf("read role: %w", err)
	}
	if role != RoleOwner {
		return nil
	}
	_, err := nextOwner(ctx, tx, tenantID, userID, now)
	return err
}

// ownerless makes, in tx, the next owner of a tenant that has members and none of them an owner,
// and returns who that is, or 0.
func ownerless(ctx context.Context, tx *txn, tenantID, now int64) (int64, error) {
	var owners int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM users WHERE tenant_id = ? AND role = ? AND `+activeUsers,
		tenantID, RoleOwner).Scan(&owners); err != nil {
		return 0, fmt.Errorf("count owners: %w", err)
	}
	if owners > 0 {
		return 0, nil
	}
	return nextOwner(ctx, tx, tenantID, 0, now)
}

// nextOwner makes, in tx, the longest-standing member of the tenant but userID its owner, unless it
// has one: an admin if there is one, else a member. It returns who it made one, or 0. The change is
// recorded under MailRules.
//
// An owner who is leaving does not count as one, though they may turn out to stay: until that is
// settled they decide nothing about its people, and the sign-in service may not say for long (MAI-429). The
// team then has two. For the same reason someone leaving is made one only when nobody else remains,
// and not while an owner is among them, who goes on being one if they stay. A mark that cannot be
// read keeps nobody from being forgotten: whoever it is of counts as staying.
func nextOwner(ctx context.Context, tx *txn, tenantID, userID, now int64) (int64, error) {
	t, _, err := members(ctx, tx, tenantID)
	if err != nil {
		return 0, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT id, email, role FROM users WHERE tenant_id = ? AND id != ? AND `+activeUsers+`
		ORDER BY CASE role WHEN 'admin' THEN 0 ELSE 1 END, created_at, id`, tenantID, userID)
	if err != nil {
		return 0, fmt.Errorf("find the next owner: %w", err)
	}
	defer rows.Close()
	type candidate struct {
		id         int64
		email, was string
	}
	var staying, leaving candidate // the first of each
	ownerLeaving := false
	for rows.Next() {
		var c candidate
		if err := rows.Scan(&c.id, &c.email, &c.was); err != nil {
			return 0, fmt.Errorf("find the next owner: %w", err)
		}
		m, _ := t.find(c.id)
		switch {
		case c.was == RoleOwner && !m.leaving:
			return 0, nil
		case c.was == RoleOwner:
			ownerLeaving = true
		case !m.leaving && staying.id == 0:
			staying = c
		case m.leaving && leaving.id == 0:
			leaving = c
		}
	}
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("find the next owner: %w", err)
	}
	heir := staying
	if heir.id == 0 && !ownerLeaving {
		heir = leaving
	}
	if heir.id == 0 {
		return 0, nil // nobody stays, or an owner may
	}
	if _, err := tx.ExecContext(ctx, `UPDATE users SET role = ? WHERE id = ?`, RoleOwner, heir.id); err != nil {
		return 0, fmt.Errorf("make the next owner: %w", err)
	}
	return heir.id, recordAs(ctx, tx, tenantID, now, Actor{Name: "MailRules"}, AuditMemberRoleChanged, heir.email,
		RoleName(heir.was)+" to Owner: the team's last owner left")
}

// SeatsUsed counts the seats the tenant has taken at now: its members (a removed or
// forgotten person, whose removal waits, is not one) and the invitations waiting. It is the
// one count of seats: the Members screen, Plan and billing, the downgrade check and the
// checks that refuse a person over the seats (takeSeat) all use it.
func (s *Store) SeatsUsed(ctx context.Context, tenantID, now int64) (int, error) {
	return seatsUsed(WithTenant(ctx, tenantID), s.db, tenantID, now)
}

// seatsUsed is SeatsUsed, read with q.
func seatsUsed(ctx context.Context, q querier, tenantID, now int64) (int, error) {
	var members, invited int
	if err := q.QueryRowContext(ctx, `SELECT
		  (SELECT COUNT(*) FROM users WHERE tenant_id = ?1 AND `+activeUsers+`),
		  (SELECT COUNT(*) FROM invitations WHERE tenant_id = ?1 AND expires_at > ?2)`,
		tenantID, now).Scan(&members, &invited); err != nil {
		return 0, fmt.Errorf("count seats: %w", err)
	}
	return members + invited, nil
}

// takeSeat answers a *SeatLimitError, read in tx, when the tenant has no seat left for one
// more person.
func (s *Store) takeSeat(ctx context.Context, tx *txn, tenantID, now int64, seats SeatLimit) error {
	if seats == nil {
		return nil
	}
	p, err := s.tenantPlan(ctx, tx, tenantID, now)
	if err != nil {
		return err
	}
	limit := seats(p)
	if limit < 0 {
		return nil
	}
	used, err := seatsUsed(ctx, tx, tenantID, now)
	if err != nil {
		return err
	}
	if used >= limit {
		return &SeatLimitError{TenantID: tenantID, Limit: limit, Used: used}
	}
	return nil
}

// Invitation is an invitation to join a tenant, waiting.
type Invitation struct {
	ID, TenantID int64
	Email        string
	Role         string
	// InvitedBy is the user who sent it, and InvitedByEmail their address; 0 and empty once
	// they left.
	InvitedBy      int64
	InvitedByEmail string
	// Record is the module's own reference to it at the service that sent it.
	Record     string
	CreatedAt  int64
	ExpiresAt  int64
	AcceptedAt int64 // 0 until the sign-in service says it was accepted
}

const invitationCols = `i.id, i.tenant_id, i.email, i.role, COALESCE(i.invited_by, 0), COALESCE(u.email, ''), i.record,
	i.created_at, i.expires_at, COALESCE(i.accepted_at, 0)`

func scanInvitation(row interface{ Scan(...any) error }) (Invitation, error) {
	var v Invitation
	err := row.Scan(&v.ID, &v.TenantID, &v.Email, &v.Role, &v.InvitedBy, &v.InvitedByEmail, &v.Record, &v.CreatedAt, &v.ExpiresAt, &v.AcceptedAt)
	return v, err
}

// CreateInvitation stores an invitation of the tenant for inv.Email with inv.Role, sent by
// inv.InvitedBy, expiring InvitationDays from now, and returns it. One that expired for the
// same address is replaced. It fails, storing nothing, with ErrBadRole, a *RoleError when
// inv.InvitedBy is not an admin or owner of the team any more, is leaving it (StartRemoval),
// or is not an owner and invites one, ErrAlreadyMember
// when a member has the address, ErrHasAccount when a user of any other tenant has it (the
// person must delete that account first), ErrAlreadyInvited when an invitation for it waits,
// and a *SeatLimitError when the tenant's plan has no seat left (the count and the insert are
// one write transaction, so two invitations sent at once cannot both take the last seat).
func (s *Store) CreateInvitation(ctx context.Context, tenantID int64, inv Invitation, seats SeatLimit, now int64) (Invitation, error) {
	if RoleRank(inv.Role) == 0 {
		return Invitation{}, ErrBadRole
	}
	need := RoleAdmin
	if inv.Role == RoleOwner {
		need = RoleOwner
	}
	err := s.change(ctx, tenantID, "invite", func(ctx context.Context, tx *txn) error {
		if t, err := readTeam(ctx, tx, tenantID); err != nil {
			return err
		} else if err := t.may(inv.InvitedBy, need); err != nil {
			return err
		}
		var member bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM users WHERE tenant_id = ? AND lower(email) = lower(?) AND `+activeUsers+`)`,
			tenantID, inv.Email).Scan(&member); err != nil {
			return fmt.Errorf("invite: %w", err)
		}
		if member {
			return ErrAlreadyMember
		}
		// Across tenants, on Postgres through the definer function: a forgotten person's
		// address is free already (forgottenEmail).
		inUse, err := s.emailInUse(ctx, tx, inv.Email, 0)
		if err != nil {
			return fmt.Errorf("invite: %w", err)
		}
		if inUse {
			return ErrHasAccount
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM invitations WHERE tenant_id = ? AND lower(email) = lower(?) AND expires_at <= ?`,
			tenantID, inv.Email, now); err != nil {
			return fmt.Errorf("invite: %w", err)
		}
		var waiting bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM invitations WHERE tenant_id = ? AND lower(email) = lower(?))`,
			tenantID, inv.Email).Scan(&waiting); err != nil {
			return fmt.Errorf("invite: %w", err)
		}
		if waiting {
			return ErrAlreadyInvited
		}
		if err := s.takeSeat(ctx, tx, tenantID, now, seats); err != nil {
			return err
		}
		inv.TenantID, inv.CreatedAt, inv.ExpiresAt = tenantID, now, now+InvitationDays*day
		if err := tx.QueryRowContext(ctx, `INSERT INTO invitations (tenant_id, email, role, invited_by, created_at, expires_at)
			VALUES (?, ?, ?, ?, ?, ?) RETURNING id`, tenantID, inv.Email, inv.Role, null(inv.InvitedBy), inv.CreatedAt, inv.ExpiresAt).Scan(&inv.ID); err != nil {
			return fmt.Errorf("invite: %w", err)
		}
		return record(ctx, tx, tenantID, now, AuditInvitationCreated, inv.Email, "as "+RoleName(inv.Role))
	})
	if err != nil {
		return Invitation{}, err
	}
	return inv, nil
}

// SetInvitationRecord keeps the module's reference to one of the tenant's invitations.
// ErrNotFound for one it does not have.
func (s *Store) SetInvitationRecord(ctx context.Context, tenantID, id int64, rec string) error {
	ctx = WithTenant(ctx, tenantID)
	res, err := s.db.ExecContext(ctx, `UPDATE invitations SET record = ? WHERE id = ? AND tenant_id = ?`, rec, id, tenantID)
	if err != nil {
		return fmt.Errorf("keep the invitation's record: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// Invitations lists the tenant's invitations that have not expired at now, oldest first.
func (s *Store) Invitations(ctx context.Context, tenantID, now int64) ([]Invitation, error) {
	ctx = WithTenant(ctx, tenantID)
	rows, err := s.db.QueryContext(ctx, `SELECT `+invitationCols+` FROM invitations i LEFT JOIN users u ON u.id = i.invited_by
		WHERE i.tenant_id = ? AND i.expires_at > ? ORDER BY i.created_at, i.id`, tenantID, now)
	if err != nil {
		return nil, fmt.Errorf("list invitations: %w", err)
	}
	defer rows.Close()
	var out []Invitation
	for rows.Next() {
		v, err := scanInvitation(rows)
		if err != nil {
			return nil, fmt.Errorf("list invitations: %w", err)
		}
		out = append(out, v)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list invitations: %w", err)
	}
	return out, nil
}

// RevokeInvitation deletes one of the tenant's invitations for the member by and returns it,
// recorded as revoked. The seat it held is checked for (queueSeatCheck). It fails, changing
// nothing, with a *RoleError when by is not an admin or owner of the team any more or is
// leaving it (StartRemoval), and with ErrNotFound for an invitation the tenant does not have.
func (s *Store) RevokeInvitation(ctx context.Context, tenantID, by, id, now int64) (Invitation, error) {
	return s.takeInvitation(ctx, tenantID, id, now, "", func(ctx context.Context, tx *txn) error {
		t, err := readTeam(ctx, tx, tenantID)
		if err != nil {
			return err
		}
		return t.may(by, RoleAdmin)
	})
}

// WithdrawInvitation is RevokeInvitation by the daemon itself, whoever is still in the team:
// recorded as withdrawn, with why.
func (s *Store) WithdrawInvitation(ctx context.Context, tenantID, id int64, why string, now int64) (Invitation, error) {
	return s.takeInvitation(ctx, tenantID, id, now, why, func(context.Context, *txn) error { return nil })
}

// takeInvitation deletes the invitation when may, asked in the same transaction, allows it:
// revoked, or withdrawn with why.
func (s *Store) takeInvitation(ctx context.Context, tenantID, id, now int64, why string, may func(context.Context, *txn) error) (Invitation, error) {
	var v Invitation
	err := s.change(ctx, tenantID, "revoke invitation", func(ctx context.Context, tx *txn) error {
		err := may(ctx, tx)
		if err != nil {
			return err
		}
		v, err = scanInvitation(tx.QueryRowContext(ctx, `SELECT `+invitationCols+` FROM invitations i LEFT JOIN users u ON u.id = i.invited_by
			WHERE i.id = ? AND i.tenant_id = ?`, id, tenantID))
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("revoke invitation: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM invitations WHERE id = ?`, id); err != nil {
			return fmt.Errorf("revoke invitation: %w", err)
		}
		if err := queueSeatCheck(ctx, tx, tenantID, now); err != nil {
			return err
		}
		if why != "" {
			return record(ctx, tx, tenantID, now, AuditInvitationWithdrawn, v.Email, why)
		}
		return record(ctx, tx, tenantID, now, AuditInvitationRevoked, v.Email, "")
	})
	return v, err
}

// AcceptInvitation records that the person invited to the tenant at email accepted, as the
// sign-in service reports it. When they already joined (they signed in under the team's
// organisation before the report came), they get the invitation's role now and it is used
// up; otherwise it waits InvitationDays more for their first sign-in, which joins them with
// its role. ErrNotFound when the tenant has no invitation for the address that has not
// expired.
func (s *Store) AcceptInvitation(ctx context.Context, tenantID int64, email string, now int64) error {
	return s.acceptInvitation(ctx, tenantID, email, "", now)
}

// AcceptInvitationSent is AcceptInvitation for the invitation with the module's record alone
// (SetInvitationRecord): ErrNotFound when the one waiting for the address is another. One
// accepted already is left as it is, how long it waits included.
func (s *Store) AcceptInvitationSent(ctx context.Context, tenantID int64, email, record string, now int64) error {
	if record == "" { // an invitation has none until the service has sent it
		return ErrNotFound
	}
	return s.acceptInvitation(ctx, tenantID, email, record, now)
}

// acceptInvitation is AcceptInvitation, or with a record AcceptInvitationSent.
func (s *Store) acceptInvitation(ctx context.Context, tenantID int64, email, rec string, now int64) error {
	return s.change(ctx, tenantID, "accept invitation", func(ctx context.Context, tx *txn) error {
		var id int64
		var role, sent string
		var accepted sql.NullInt64
		err := tx.QueryRowContext(ctx, `SELECT id, role, record, accepted_at FROM invitations WHERE tenant_id = ? AND lower(email) = lower(?) AND expires_at > ?`,
			tenantID, email, now).Scan(&id, &role, &sent, &accepted)
		if errors.Is(err, sql.ErrNoRows) || err == nil && rec != "" && sent != rec {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("accept invitation: %w", err)
		}
		var userID int64
		var was string
		err = tx.QueryRowContext(ctx, `SELECT id, role FROM users WHERE tenant_id = ? AND lower(email) = lower(?) AND `+activeUsers,
			tenantID, email).Scan(&userID, &was)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			if rec != "" && accepted.Valid {
				return nil
			}
			if _, err := tx.ExecContext(ctx, `UPDATE invitations SET accepted_at = ?, expires_at = ? WHERE id = ?`,
				now, now+InvitationDays*day, id); err != nil {
				return fmt.Errorf("accept invitation: %w", err)
			}
			return record(ctx, tx, tenantID, now, AuditInvitationAccepted, email, "joins as "+RoleName(role)+" at their first sign-in")
		case err != nil:
			return fmt.Errorf("accept invitation: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM invitations WHERE id = ?`, id); err != nil {
			return fmt.Errorf("accept invitation: %w", err)
		}
		if was != role {
			if was == RoleOwner {
				if err := keepAnOwner(ctx, tx, tenantID, userID); err != nil {
					return err
				}
			}
			if _, err := tx.ExecContext(ctx, `UPDATE users SET role = ? WHERE id = ?`, role, userID); err != nil {
				return fmt.Errorf("accept invitation: %w", err)
			}
		}
		return record(ctx, tx, tenantID, now, AuditInvitationAccepted, email, "joined as "+RoleName(role))
	})
}

// joinRole is, in tx, the role a new user of an existing tenant gets at now: the role of
// the invitation waiting for their email, which is then used up, else member, for which a
// seat must be free. An identity the tenant removed (removed_identities) needs the
// invitation, else ErrRemovedMember; joining with one, it is no longer a removed one. how is
// the audit log's detail of the join: the inviter is named by their user id, never their
// address (no audit detail holds one).
func (s *Store) joinRole(ctx context.Context, tx *txn, tenantID int64, id Identity, now int64, seats SeatLimit) (role, how string, err error) {
	var removed bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM removed_identities WHERE tenant_id = ? AND provider = ? AND subject = ?)`,
		tenantID, id.Provider, id.Subject).Scan(&removed); err != nil {
		return "", "", fmt.Errorf("find a removal: %w", err)
	}
	var inv int64
	var invitedBy sql.NullInt64
	err = tx.QueryRowContext(ctx, `SELECT id, role, invited_by FROM invitations
		WHERE tenant_id = ? AND lower(email) = lower(?) AND expires_at > ?`, tenantID, id.Email, now).Scan(&inv, &role, &invitedBy)
	if errors.Is(err, sql.ErrNoRows) {
		if removed {
			return "", "", ErrRemovedMember
		}
		if err := s.takeSeat(ctx, tx, tenantID, now, seats); err != nil {
			return "", "", err
		}
		return RoleMember, "as " + RoleName(RoleMember) + ", without an invitation", nil
	}
	if err != nil {
		return "", "", fmt.Errorf("find invitation: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM invitations WHERE id = ?`, inv); err != nil {
		return "", "", fmt.Errorf("use invitation: %w", err)
	}
	if removed {
		if _, err := tx.ExecContext(ctx, `DELETE FROM removed_identities WHERE tenant_id = ? AND provider = ? AND subject = ?`,
			tenantID, id.Provider, id.Subject); err != nil {
			return "", "", fmt.Errorf("forget the removal: %w", err)
		}
	}
	how = "as " + RoleName(role) + ", invited"
	if invitedBy.Valid {
		how += " by member #" + strconv.FormatInt(invitedBy.Int64, 10)
	}
	return role, how, nil
}

// RemovedMember reports whether the tenant of id's organisation removed that very identity, which
// has not joined it again since, and no invitation of it waits for id.Email: SignIn then refuses
// id there, with ErrRemovedMember, or ErrTenantMismatch once they have a user in another tenant.
// It changes nothing.
func (s *Store) RemovedMember(ctx context.Context, id Identity, now int64) (bool, error) {
	tenantID, err := s.findTenant(ctx, s.db, ofExternal, id.Provider, id.Tenant)
	if err != nil {
		return false, fmt.Errorf("find a removal: find tenant: %w", err)
	}
	if tenantID == 0 {
		return false, nil
	}
	var removed bool
	if err := s.db.QueryRowContext(WithTenant(ctx, tenantID), `SELECT
		EXISTS (SELECT 1 FROM removed_identities WHERE tenant_id = ? AND provider = ? AND subject = ?)
		AND NOT EXISTS (SELECT 1 FROM invitations WHERE tenant_id = ? AND lower(email) = lower(?) AND expires_at > ?)`,
		tenantID, id.Provider, id.Subject, tenantID, id.Email, now).Scan(&removed); err != nil {
		return false, fmt.Errorf("find a removal: %w", err)
	}
	return removed, nil
}

// ExpireInvitations deletes the tenant's invitations that expired; the seats they held are
// checked for (queueSeatCheck). Retain does it every hour, and an Owner's change of plan first of
// all, so that seats kept in it are not lowered for an invitation that expired before (MAI-420).
func (s *Store) ExpireInvitations(ctx context.Context, tenantID, now int64) error {
	return s.change(ctx, tenantID, "delete expired invitations", func(ctx context.Context, tx *txn) error {
		res, err := tx.ExecContext(ctx, `DELETE FROM invitations WHERE tenant_id = ? AND expires_at <= ?`, tenantID, now)
		if err != nil {
			return fmt.Errorf("delete expired invitations: %w", err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return nil
		}
		return queueSeatCheck(ctx, tx, tenantID, now)
	})
}
