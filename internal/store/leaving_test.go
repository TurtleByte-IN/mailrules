package store

import (
	"errors"
	"maps"
	"testing"
	"time"
)

// leavingTeam is a team of an owner, a second owner, an admin and a member.
func leavingTeam(t *testing.T) (tm team, second, admin, member User) {
	t.Helper()
	tm = newTeam(t)
	join := func(sub, role string) User {
		t.Helper()
		u, err := tm.s.SignInIdentity(t.Context(), identity(sub, sub+"@team.test", "org_team"), 110, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := tm.s.SetRole(t.Context(), tm.tenant, tm.owner.ID, u.ID, role, 120); err != nil {
			t.Fatal(err)
		}
		return u
	}
	return tm, join("user_second", RoleOwner), join("user_admin", RoleAdmin), join("user_member", RoleMember)
}

// needs reports whether err is a *RoleError that needs role.
func needs(err error, role string) bool {
	var e *RoleError
	return errors.As(err, &e) && e.Need == role
}

// Who may remove whom is read when the removal is decided, not when the request began.
func TestStartRemovalReadsTheRoleNow(t *testing.T) {
	tm, second, admin, member := leavingTeam(t)
	s, ctx := tm.s, t.Context()
	for _, c := range []struct {
		name     string
		by, user int64
		need     string // "" = allowed
	}{
		{"a member", member.ID, admin.ID, RoleAdmin},
		{"an admin removes an owner", admin.ID, second.ID, RoleOwner},
		{"nobody of the team", 999, member.ID, RoleAdmin},
		{"an admin removes a member", admin.ID, member.ID, ""},
		{"an owner removes an owner", second.ID, tm.owner.ID, ""},
	} {
		l, err := s.StartRemoval(ctx, tm.tenant, c.by, c.user, 200)
		if c.need == "" && err != nil || c.need != "" && !needs(err, c.need) {
			t.Errorf("%s: %v, want need %q", c.name, err, c.need)
		}
		if err == nil {
			if err := s.StopLeaving(ctx, l); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := s.StartRemoval(ctx, tm.tenant, tm.owner.ID, 999, 200); !errors.Is(err, ErrNotFound) {
		t.Errorf("removing nobody = %v", err)
	}
	// The role goes, then the person.
	if err := s.SetRole(ctx, tm.tenant, tm.owner.ID, second.ID, RoleAdmin, 201); err != nil {
		t.Fatal(err)
	}
	if _, err := s.StartRemoval(ctx, tm.tenant, second.ID, tm.owner.ID, 202); !needs(err, RoleOwner) {
		t.Errorf("a former owner removes an owner: %v", err)
	}
	if err := s.SetRole(ctx, tm.tenant, second.ID, member.ID, RoleOwner, 202); !needs(err, RoleOwner) {
		t.Errorf("a former owner makes an owner: %v", err)
	}
	if _, err := s.RemoveMember(ctx, "workos", "user_admin", 203); err != nil {
		t.Fatal(err)
	}
	if _, err := s.StartRemoval(ctx, tm.tenant, admin.ID, member.ID, 204); !needs(err, RoleAdmin) {
		t.Errorf("a removed admin removes a member: %v", err)
	}
	if err := s.SetRole(ctx, tm.tenant, admin.ID, member.ID, RoleAdmin, 204); !needs(err, RoleAdmin) {
		t.Errorf("a removed admin changes a role: %v", err)
	}
}

// Someone leaving decides nothing about the team and is not the owner it is left with, until
// the mark is taken back or lapses.
func TestLeavingCountsAsGone(t *testing.T) {
	tm, second, _, member := leavingTeam(t)
	s, ctx := tm.s, t.Context()
	const now = 200
	l, err := s.StartRemoval(ctx, tm.tenant, tm.owner.ID, second.ID, now)
	if err != nil {
		t.Fatal(err)
	}
	leaving := func(when string, at int64, want bool) {
		t.Helper()
		if _, err := s.StartRemoval(ctx, tm.tenant, second.ID, tm.owner.ID, at); needs(err, RoleOwner) != want {
			t.Errorf("%s: removing the other owner = %v", when, err)
		} else if err == nil { // it was allowed: take it back
			if _, err := s.db.ExecContext(WithTenant(ctx, tm.tenant), `DELETE FROM settings WHERE key LIKE 'leaving.%'`); err != nil {
				t.Fatal(err)
			}
		}
	}
	leaving("marked", now, true)
	if err := s.SetRole(ctx, tm.tenant, second.ID, member.ID, RoleAdmin, now); !needs(err, RoleAdmin) {
		t.Errorf("someone leaving changes a role: %v", err)
	}
	if err := s.SetRole(ctx, tm.tenant, tm.owner.ID, tm.owner.ID, RoleAdmin, now); !errors.Is(err, ErrLastOwner) {
		t.Errorf("the owner who stays steps down: %v", err)
	}
	if _, err := s.StartLeaving(ctx, tm.tenant, tm.owner.ID, now); !errors.Is(err, ErrLastOwner) {
		t.Errorf("the owner who stays deletes their account: %v", err)
	}
	// Two requests that remove the same person: one that fails does not free them.
	again, err := s.StartRemoval(ctx, tm.tenant, tm.owner.ID, second.ID, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.StopLeaving(ctx, again); err != nil {
		t.Fatal(err)
	}
	leaving("one of two taken back", now, true)
	if err := s.StopLeaving(ctx, l); err != nil {
		t.Fatal(err)
	}
	leaving("taken back", now, false)

	// Nobody took it back: the daemon stopped.
	if _, err := s.StartRemoval(ctx, tm.tenant, tm.owner.ID, second.ID, now); err != nil {
		t.Fatal(err)
	}
	const lapse = now + int64(LeavingFor/time.Second)
	leaving("a second before it lapses", lapse-1, true)
	leaving("lapsed", lapse, false)
}

// An owner who deletes their account needs another who stays, while anyone else does; the
// role is the one they have now. Two who are all of a team may both go.
func TestStartLeavingKeepsAnOwner(t *testing.T) {
	tm, second, admin, member := leavingTeam(t)
	s, ctx := tm.s, t.Context()
	if _, err := s.StartLeaving(ctx, tm.tenant, 999, 200); !errors.Is(err, ErrNotFound) {
		t.Errorf("nobody leaves: %v", err)
	}
	if _, err := s.StartLeaving(ctx, tm.tenant, second.ID, 200); err != nil {
		t.Fatalf("one of two owners: %v", err)
	}
	if _, err := s.StartLeaving(ctx, tm.tenant, tm.owner.ID, 200); !errors.Is(err, ErrLastOwner) {
		t.Errorf("the other one: %v", err)
	}
	for _, u := range []User{admin, member} {
		if _, err := s.StartLeaving(ctx, tm.tenant, u.ID, 200); err != nil {
			t.Errorf("user %d: %v", u.ID, err)
		}
	}
	if _, err := s.StartLeaving(ctx, tm.tenant, tm.owner.ID, 200); err != nil {
		t.Errorf("the owner once everyone else is going too: %v", err)
	}
	// Forgotten, a person leaves no mark behind.
	for _, sub := range []string{"user_second", "user_admin", "user_member", "user_owner"} {
		if _, err := s.DeleteOwnAccount(ctx, "workos", sub, 201); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := s.Settings(ctx, tm.tenant)
	if err != nil || len(rows) != 0 {
		t.Errorf("settings left = %v, %v", rows, err)
	}
}

// roles is the role of each of the team's members, by user id.
func (tm team) roles(t *testing.T) map[int64]string {
	t.Helper()
	ms, err := tm.s.Members(t.Context(), tm.tenant)
	if err != nil {
		t.Fatal(err)
	}
	out := map[int64]string{}
	for _, m := range ms {
		out[m.UserID] = m.Role
	}
	return out
}

// An invitation accepted late gives its role to someone who joined already. It takes the
// owner's role from nobody while the only other owner is leaving.
func TestAcceptInvitationWhileAnOwnerLeaves(t *testing.T) {
	tm, second, _, _ := leavingTeam(t)
	s, ctx := tm.s, t.Context()
	// Written by hand: CreateInvitation refuses an address that is a member already.
	if _, err := s.db.ExecContext(WithTenant(ctx, tm.tenant), `INSERT INTO invitations (tenant_id, email, role, created_at, expires_at) VALUES (?, ?, ?, ?, ?)`,
		tm.tenant, tm.owner.Email, RoleMember, 100, 100+InvitationDays*day); err != nil {
		t.Fatal(err)
	}
	l, err := s.StartRemoval(ctx, tm.tenant, tm.owner.ID, second.ID, 200)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.AcceptInvitation(ctx, tm.tenant, tm.owner.Email, 200); !errors.Is(err, ErrLastOwner) {
		t.Errorf("while the other owner is leaving: %v, want ErrLastOwner", err)
	}
	if got := tm.roles(t)[tm.owner.ID]; got != RoleOwner {
		t.Errorf("the owner who stays is %q", got)
	}
	// The other owner stays after all.
	if err := s.StopLeaving(ctx, l); err != nil {
		t.Fatal(err)
	}
	if err := s.AcceptInvitation(ctx, tm.tenant, tm.owner.Email, 201); err != nil {
		t.Errorf("once the other owner stays: %v", err)
	}
	if got := tm.roles(t); got[tm.owner.ID] != RoleMember || got[second.ID] != RoleOwner {
		t.Errorf("roles = %v", got)
	}
}

// The sign-in service deletes an owner while the only other one is leaving: that one may yet
// stay, so nobody else is made an owner until they have gone.
func TestNextOwnerWaitsForTheOneLeaving(t *testing.T) {
	tm, second, admin, member := leavingTeam(t)
	s, ctx := tm.s, t.Context()
	if _, err := s.StartRemoval(ctx, tm.tenant, tm.owner.ID, second.ID, 200); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ForgetIdentity(ctx, "workos", "user_owner", 201); err != nil {
		t.Fatal(err)
	}
	if got, want := tm.roles(t), (map[int64]string{second.ID: RoleOwner, admin.ID: RoleAdmin, member.ID: RoleMember}); !maps.Equal(got, want) {
		t.Errorf("while the other owner is leaving: roles = %v, want %v", got, want)
	}
	if _, err := s.RemoveMember(ctx, "workos", "user_second", 202); err != nil {
		t.Fatal(err)
	}
	if got, want := tm.roles(t), (map[int64]string{admin.ID: RoleOwner, member.ID: RoleMember}); !maps.Equal(got, want) {
		t.Errorf("once they have gone: roles = %v, want %v", got, want)
	}
}
