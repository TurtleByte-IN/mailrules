package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

var (
	// ErrTenantMismatch is a returning identity that arrived under a different organisation
	// than the one it signed up with.
	ErrTenantMismatch = errors.New("identity belongs to another tenant")
	// ErrStillLeaving is ErrTenantMismatch for someone who is leaving the team they are in,
	// while it is not known yet whether the sign-in service has let go of them. It is minutes
	// until it is, when the service answers.
	ErrStillLeaving = errors.New("the person's removal from their team is not finished")
	// ErrEmailInUse is an email another user already has.
	ErrEmailInUse = errors.New("email in use by another user")
	// ErrRemovedMember is a person removed from a team (RemoveMember) signing in under its
	// organisation again without a new invitation.
	ErrRemovedMember = errors.New("removed from the team: a new invitation is needed")
)

// Identity is a person as a sign-in service names them: Subject is the service's stable id
// for them and Tenant the id of the organisation they signed in under.
type Identity struct {
	Provider, Subject, Email, Tenant string
}

// SignInIdentity finds the user an identity belongs to, or makes one, in one transaction.
// The tenant is the one of (Provider, Tenant), made when there is none yet. A new identity
// gets a user in that tenant who cannot sign in with a password; a known one keeps its user,
// whose email becomes id.Email, and a known one that was forgotten (ForgetIdentity) has its
// removal called off. One whose person deleted their own account, or was removed from
// their team, is no longer known (DeleteOwnAccount, RemoveMember), so it gets a new user. It
// fails, changing nothing, with ErrTenantMismatch when a known identity's user is in another
// tenant (ErrStillLeaving while they are leaving that one), and with ErrEmailInUse when another user has the email. A new tenant gets its data
// key at once, wrapped by the store's key provider (when it has one): a provider that cannot
// answer fails the sign-in with crypto.ErrKeyUnavailable, and no tenant is made.
//
// The person who makes a tenant is its owner. A new identity joining a tenant that exists
// (the sign-in service let them into its organisation) gets the role of the invitation
// waiting for their email, which is then used up; without one they join as a member, and
// only while the tenant's plan has a seat free (seats; nil limits nothing), else the sign-in
// fails with a *SeatLimitError. An identity removed from the tenant (RemoveMember) joins it
// again only with an invitation, else the sign-in fails with ErrRemovedMember. Either join
// is recorded in the tenant's audit log.
//
// It runs before anyone is signed in, so on Postgres it finds the tenants through the
// definer functions (scope.go) and scopes its transaction once it knows the tenant.
func (s *Store) SignInIdentity(ctx context.Context, id Identity, now int64, seats SeatLimit) (User, error) {
	in, err := s.SignIn(ctx, id, now, seats)
	return in.User, err
}

// SignedIn is what SignIn did: the user, whether it made them, and whether it made their
// tenant too.
type SignedIn struct {
	User               User
	NewUser, NewTenant bool
}

// SignIn is SignInIdentity, saying also what it made.
func (s *Store) SignIn(ctx context.Context, id Identity, now int64, seats SeatLimit) (SignedIn, error) {
	for tried := 1; ; tried++ {
		in, err := s.signIn(ctx, id, now, seats)
		if !errors.Is(err, errMoved) || tried == 3 {
			return in, err
		}
	}
}

// errMoved is a sign-in whose tenant or user became another one while it looked for them.
var errMoved = errors.New("sign in identity: the team or the person changed meanwhile")

// signIn is SignIn, or errMoved, changing nothing: on Postgres the tenant is found before its lock
// is held, and its only member may delete their account in between. The tenant then has let go of its
// organisation, and nobody may join it any more (MAI-415). Or there was no tenant yet, and someone
// else has made it: only one person does, and is its owner (MAI-452). Or the person's own other
// sign-in, sent at the same moment, made their user between two looks (MAI-458): before it answers
// that the person or their email belongs elsewhere, it looks again.
func (s *Store) signIn(ctx context.Context, id Identity, now int64, seats SeatLimit) (SignedIn, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return SignedIn{}, fmt.Errorf("sign in identity: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	tenantID, err := s.findTenant(ctx, tx, ofExternal, id.Provider, id.Tenant)
	if err != nil {
		return SignedIn{}, fmt.Errorf("sign in identity: find tenant: %w", err)
	}
	userTenant, err := s.findTenant(ctx, tx, ofIdentity, id.Provider, id.Subject)
	if err != nil {
		return SignedIn{}, fmt.Errorf("sign in identity: find user: %w", err)
	}
	known := userTenant != 0
	if known && userTenant != tenantID {
		return SignedIn{}, s.mismatch(ctx, tx, id, tenantID, userTenant)
	}
	var (
		u         User
		newTenant bool
	)
	if known {
		if err := tx.scope(ctx, tenantID, true); err != nil {
			return SignedIn{}, fmt.Errorf("sign in identity: %w", err)
		}
		if err := s.unmoved(ctx, tx, id, tenantID, userTenant); err != nil {
			return SignedIn{}, err
		}
		if u, err = scanUser(tx.QueryRowContext(ctx, `SELECT u.id, u.email, u.password_hash, u.created_at, u.tenant_id, u.role
			FROM identities i JOIN users u ON u.id = i.user_id
			WHERE i.provider = ? AND i.subject = ?`, id.Provider, id.Subject)); err != nil {
			return SignedIn{}, fmt.Errorf("sign in identity: find user: %w", err)
		}
	}

	inUse, err := s.emailInUse(ctx, tx, id.Email, u.ID)
	if err != nil {
		return SignedIn{}, fmt.Errorf("sign in identity: check email: %w", err)
	}
	if inUse {
		if err := s.unmoved(ctx, tx, id, tenantID, userTenant); err != nil {
			return SignedIn{}, err // it may be their own
		}
		return SignedIn{}, ErrEmailInUse
	}

	if known {
		if u.Email != id.Email {
			if err := s.takeEmail(ctx, tx, id, tenantID, userTenant, u.ID); err != nil {
				return SignedIn{}, err
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE users SET email = ? WHERE id = ?`, id.Email, u.ID); err != nil {
			return SignedIn{}, fmt.Errorf("sign in identity: update email: %w", err)
		}
		if u.Email != id.Email {
			if err := newAddress(ctx, tx, tenantID, u.ID); err != nil {
				return SignedIn{}, fmt.Errorf("sign in identity: %w", err)
			}
		}
		u.Email = id.Email
		if err := warnAnew(ctx, tx, tenantID); err != nil {
			return SignedIn{}, fmt.Errorf("sign in identity: %w", err)
		}
		// A forgotten identity signing in again keeps its data: its removal is called off.
		if _, err := tx.ExecContext(ctx, `DELETE FROM forgotten WHERE user_id = ?`, u.ID); err != nil {
			return SignedIn{}, fmt.Errorf("sign in identity: cancel removal: %w", err)
		}
	} else {
		newTenant = tenantID == 0
		if newTenant {
			if tenantID, err = s.createTenant(ctx, tx, id.Provider, id.Tenant, now); err != nil {
				return SignedIn{}, fmt.Errorf("sign in identity: create tenant: %w", err)
			}
		}
		if err := tx.scope(ctx, tenantID, true); err != nil {
			return SignedIn{}, fmt.Errorf("sign in identity: %w", err)
		}
		if newTenant {
			// On Postgres createTenant returns the tenant another sign-in made meanwhile. This one
			// then joins it, starting over.
			var made bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM users WHERE tenant_id = ?)`, tenantID).Scan(&made); err != nil {
				return SignedIn{}, fmt.Errorf("sign in identity: find who made the tenant: %w", err)
			}
			if made {
				return SignedIn{}, errMoved
			}
		} else {
			if err := s.unmoved(ctx, tx, id, tenantID, userTenant); err != nil {
				return SignedIn{}, err
			}
		}
		if newTenant && s.keys != nil {
			if _, _, err := s.makeTenantKey(ctx, tx, tenantID); err != nil {
				return SignedIn{}, fmt.Errorf("sign in identity: %w", err)
			}
		}
		if err := s.takeEmail(ctx, tx, id, tenantID, userTenant, 0); err != nil {
			return SignedIn{}, err
		}
		role, how := RoleOwner, "made the team"
		if !newTenant {
			if role, how, err = s.joinRole(ctx, tx, tenantID, id, now, seats); err != nil {
				return SignedIn{}, fmt.Errorf("sign in identity: %w", err)
			}
			if err := warnAnew(ctx, tx, tenantID); err != nil {
				return SignedIn{}, fmt.Errorf("sign in identity: %w", err)
			}
		}
		var uid int64
		if err := tx.QueryRowContext(ctx, `INSERT INTO users (email, password_hash, created_at, tenant_id, role) VALUES (?, '', ?, ?, ?) RETURNING id`,
			id.Email, now, tenantID, role).Scan(&uid); err != nil {
			return SignedIn{}, fmt.Errorf("sign in identity: create user: %w", err)
		}
		res, err := tx.ExecContext(ctx, `INSERT INTO identities (provider, subject, user_id) VALUES (?, ?, ?) ON CONFLICT DO NOTHING`, id.Provider, id.Subject, uid)
		if err != nil {
			return SignedIn{}, fmt.Errorf("sign in identity: create identity: %w", err)
		}
		if n, err := res.RowsAffected(); err != nil {
			return SignedIn{}, fmt.Errorf("sign in identity: create identity: %w", err)
		} else if n == 0 { // they signed in under another organisation meanwhile, with another email
			return SignedIn{}, errMoved
		}
		if err := recordAs(ctx, tx, tenantID, now, Actor{UserID: uid, Name: id.Email}, AuditMemberJoined, id.Email, how); err != nil {
			return SignedIn{}, fmt.Errorf("sign in identity: %w", err)
		}
		u = User{ID: uid, Email: id.Email, CreatedAt: now, TenantID: tenantID, Role: role}
	}
	// The sign-in service may have deleted everyone in the team before: it had nobody to make its
	// next owner then.
	if !newTenant {
		owner, err := ownerless(ctx, tx, tenantID, now)
		if err != nil {
			return SignedIn{}, fmt.Errorf("sign in identity: %w", err)
		}
		if owner == u.ID {
			u.Role = RoleOwner
		}
		if err := keepPlan(ctx, tx, tenantID, now); err != nil {
			return SignedIn{}, fmt.Errorf("sign in identity: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return SignedIn{}, fmt.Errorf("sign in identity: %w", err)
	}
	return SignedIn{User: u, NewUser: !known, NewTenant: newTenant}, nil
}

// mismatch is why, in tx, id's person may not sign in to tenantID, the tenant of id's organisation (0
// for none), when their user is in userTenant: ErrStillLeaving, ErrTenantMismatch, or errMoved when
// either is another one by now.
func (s *Store) mismatch(ctx context.Context, tx *txn, id Identity, tenantID, userTenant int64) error {
	if err := s.unmoved(ctx, tx, id, tenantID, userTenant); err != nil {
		return err
	}
	if err := tx.scope(ctx, userTenant, false); err != nil {
		return fmt.Errorf("sign in identity: %w", err)
	}
	userID, _, err := identityUser(ctx, tx, id.Provider, id.Subject)
	if errors.Is(err, ErrNotFound) {
		return errMoved
	}
	if err != nil {
		return fmt.Errorf("sign in identity: find user: %w", err)
	}
	t, _, err := members(ctx, tx, userTenant)
	if err != nil {
		return fmt.Errorf("sign in identity: %w", err)
	}
	if m, _ := t.find(userID); m.leaving {
		return ErrStillLeaving
	}
	return ErrTenantMismatch
}

// unmoved is errMoved unless id's tenant and user are still those of tenantID and userTenant, read
// in tx. That stays so only while tx holds the tenant's lock.
func (s *Store) unmoved(ctx context.Context, tx *txn, id Identity, tenantID, userTenant int64) error {
	t, err := s.findTenant(ctx, tx, ofExternal, id.Provider, id.Tenant)
	if err != nil {
		return fmt.Errorf("sign in identity: find tenant again: %w", err)
	}
	u, err := s.findTenant(ctx, tx, ofIdentity, id.Provider, id.Subject)
	if err != nil {
		return fmt.Errorf("sign in identity: find user again: %w", err)
	}
	if t != tenantID || u != userTenant {
		return errMoved
	}
	return nil
}

// sqliteTenantOf is, for SQLite, what mailrules_tenant_of answers for the kinds a sign-in
// asks before it knows the tenant.
var sqliteTenantOf = map[string]string{
	ofExternal: `SELECT id FROM tenants WHERE provider = ? AND external_id = ?`,
	ofIdentity: `SELECT u.tenant_id FROM identities i JOIN users u ON u.id = i.user_id WHERE i.provider = ? AND i.subject = ?`,
}

// findTenant is, read in q, the tenant of the row of kind keyed by key and key2, 0 when
// there is none.
func (s *Store) findTenant(ctx context.Context, q querier, kind, key, key2 string) (int64, error) {
	query := `SELECT mailrules_tenant_of(CAST(? AS text), CAST(? AS text), CAST(? AS text))`
	args := []any{kind, key, key2}
	if s.db.d != dialectPostgres {
		query, args = sqliteTenantOf[kind], []any{key, key2}
	}
	var t sql.NullInt64
	if err := q.QueryRowContext(ctx, query, args...).Scan(&t); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	return t.Int64, nil
}

// emailInUse reports, read in q, whether a user other than except has email, compared
// ignoring case, in any tenant: the one deliberate disclosure across tenants (a sign-in
// answers ErrEmailInUse).
func (s *Store) emailInUse(ctx context.Context, q querier, email string, except int64) (bool, error) {
	query := `SELECT mailrules_email_in_use(CAST(? AS text), CAST(? AS BIGINT))`
	if s.db.d != dialectPostgres {
		query = `SELECT EXISTS (SELECT 1 FROM users WHERE lower(email) = lower(?) AND id != ?)`
	}
	var inUse bool
	err := q.QueryRowContext(ctx, query, email, except).Scan(&inUse)
	return inUse, err
}

// emailLocks is the first key of the locks that takeEmail takes; a tenant's lock (enter) has one key
// alone, and Postgres keeps the two kinds apart.
const emailLocks = 0x656d6169 // "emai"

// takeEmail makes id.Email, in tx, the user's (0: a new one) to store: ErrEmailInUse when another user
// has it, compared ignoring case, or errMoved when that is the person's own other sign-in. On Postgres
// others may be storing the same address at the same moment, for another tenant, and the unique index
// on it minds case (MAI-461) and gives no reason (MAI-462). So whoever stores an address holds its lock
// until they are done, and looks for it only then.
//
// The tenant's lock is taken before an address's, never after it, so that no two sign-ins wait for each
// other. Whoever waits for an address holds up all writes of their own tenant, so nothing outside the
// database is asked while one is held: a new tenant's key, which the key service wraps, is made before.
func (s *Store) takeEmail(ctx context.Context, tx *txn, id Identity, tenantID, userTenant, userID int64) error {
	if s.db.d == dialectPostgres {
		// Folded by the database, as mailrules_email_in_use compares. Two addresses with the same key
		// only wait for each other.
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(CAST(? AS integer), CAST(CAST('x' || substr(md5(lower(CAST(? AS text))), 1, 8) AS bit(32)) AS integer))`,
			emailLocks, id.Email); err != nil {
			return fmt.Errorf("sign in identity: lock the email: %w", err)
		}
	}
	inUse, err := s.emailInUse(ctx, tx, id.Email, userID)
	if err != nil {
		return fmt.Errorf("sign in identity: check email: %w", err)
	}
	if !inUse {
		return nil
	}
	if err := s.unmoved(ctx, tx, id, tenantID, userTenant); err != nil {
		return err
	}
	return ErrEmailInUse
}

// createTenant adds a tenant in q and returns its id; on Postgres through the definer
// function, since no tenant's policy admits a row that does not exist yet.
func (s *Store) createTenant(ctx context.Context, q querier, provider, externalID string, now int64) (int64, error) {
	query := `SELECT mailrules_create_tenant(CAST(? AS text), CAST(? AS text), CAST(? AS BIGINT))`
	if s.db.d != dialectPostgres {
		// SQLite gives the number of the last tenant again once it is removed. One with a plan to
		// end (plan_ends) must stay its own: a payment reported late is told by it.
		query = `INSERT INTO tenants (id, provider, external_id, created_at)
			SELECT MAX(id) + 1, ?, ?, ? FROM (SELECT id FROM tenants UNION ALL SELECT tenant_id FROM plan_ends) RETURNING id`
	}
	var id int64
	err := q.QueryRowContext(ctx, query, null(provider), null(externalID), now).Scan(&id)
	return id, err
}

// EndIdentitySessions deletes every session of the identity's user. An identity nobody
// has is not an error.
func (s *Store) EndIdentitySessions(ctx context.Context, provider, subject string) error {
	ctx = s.tenantFor(ctx, ofIdentity, provider, subject)
	if _, err := s.db.ExecContext(ctx,
		`DELETE FROM sessions WHERE user_id IN (SELECT user_id FROM identities WHERE provider = ? AND subject = ?)`,
		provider, subject); err != nil {
		return fmt.Errorf("end identity sessions: %w", err)
	}
	return nil
}

// EndIdentitySessionsBefore deletes the sessions of the identity's user that started at before
// or earlier, and leaves the later ones. An identity nobody has is not an error.
func (s *Store) EndIdentitySessionsBefore(ctx context.Context, provider, subject string, before int64) error {
	ctx = s.tenantFor(ctx, ofIdentity, provider, subject)
	if _, err := s.db.ExecContext(ctx,
		`DELETE FROM sessions WHERE created_at <= ? AND user_id IN (SELECT user_id FROM identities WHERE provider = ? AND subject = ?)`,
		before, provider, subject); err != nil {
		return fmt.Errorf("end earlier identity sessions: %w", err)
	}
	return nil
}

// UserIdentity is the identity a user was made from (SignInIdentity): its Provider and
// Subject, the rest left empty. A user with none, such as the self-host admin, is
// ErrNotFound.
func (s *Store) UserIdentity(ctx context.Context, userID int64) (Identity, error) {
	ctx = s.tenantFor(ctx, ofUser, userID)
	var id Identity
	err := s.db.QueryRowContext(ctx, `SELECT provider, subject FROM identities WHERE user_id = ? ORDER BY `+s.db.d.insertOrder()+` LIMIT 1`, userID).
		Scan(&id.Provider, &id.Subject)
	if errors.Is(err, sql.ErrNoRows) {
		return Identity{}, ErrNotFound
	}
	if err != nil {
		return Identity{}, fmt.Errorf("user identity: %w", err)
	}
	return id, nil
}
