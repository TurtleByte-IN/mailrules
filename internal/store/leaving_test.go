package store

import (
	"errors"
	"fmt"
	"maps"
	"slices"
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
// the mark is taken back: time alone does not end it.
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
	leaving("a year later", now+365*day, true)
}

// A mark is listed for the sign-in service to be asked about once its request must be over,
// or from when the request says, of every team.
func TestUnsettledLeavings(t *testing.T) {
	tm, second, admin, _ := leavingTeam(t)
	s, ctx := tm.s, t.Context()
	const now, over = 200, 200 + int64(LeavingFor/time.Second)
	due := func(at int64, want ...int64) []Leaving {
		t.Helper()
		ls, bad, err := s.UnsettledLeavings(ctx, at)
		if err != nil || len(bad) != 0 {
			t.Fatal(err, bad)
		}
		var got []int64
		for _, l := range ls {
			got = append(got, l.UserID)
		}
		if !slices.Equal(got, want) {
			t.Errorf("unsettled at %d = %v, want %v", at, got, want)
		}
		return ls
	}
	removal, err := s.StartRemoval(ctx, tm.tenant, tm.owner.ID, second.ID, now)
	if err != nil {
		t.Fatal(err)
	}
	own, err := s.StartLeaving(ctx, tm.tenant, admin.ID, now)
	if err != nil {
		t.Fatal(err)
	}
	due(over - 1)
	for _, l := range due(over, second.ID, admin.ID) {
		if l.Own() != (l.UserID == admin.ID) || l.TenantID != tm.tenant || !l.Own() && l.By != tm.owner.ID {
			t.Errorf("read back as %+v", l)
		}
	}
	if err := s.AskLeavingAt(ctx, removal, now+60); err != nil {
		t.Fatal(err)
	}
	due(now + 59)
	if err := s.StopLeaving(ctx, own); err != nil {
		t.Fatal(err)
	}
	due(over, due(now+60, second.ID)[0].UserID)
	// One of the first version, which did not say who asked, nor in its key when it began.
	if _, err := s.db.ExecContext(WithTenant(ctx, tm.tenant), `UPDATE settings SET key = ?, value = '205' WHERE tenant_id = ? AND key LIKE 'leaving.%'`, fmt.Sprintf("leaving.%d.X", second.ID), tm.tenant); err != nil {
		t.Fatal(err)
	}
	if l := due(205, second.ID)[0]; l.By != 0 || l.Own() || l.Item().ReportAt != 205 || !l.Hangs(205) {
		t.Errorf("read back as %+v", l)
	}
}

// When it began and when it is reported again are kept however often the service is asked, also
// for a mark of the version before, which forgot both once it was reported.
func TestHangingLeavings(t *testing.T) {
	const now, after = 1000, int64(LeavingAlertAfter / time.Second)
	for _, old := range []bool{false, true} {
		tm, second, _, _ := leavingTeam(t)
		s, ctx := tm.s, t.Context()
		l, err := s.StartRemoval(ctx, tm.tenant, tm.owner.ID, second.ID, now)
		if err != nil {
			t.Fatal(err)
		}
		if old {
			if _, err := s.db.ExecContext(WithTenant(ctx, tm.tenant), `UPDATE settings SET key = ?, value = ? WHERE key = ?`,
				fmt.Sprintf("leaving.%d.X", second.ID), Leaving{askAt: now + after, By: tm.owner.ID}.value(), l.key); err != nil {
				t.Fatal(err)
			}
		}
		one := func(at int64) Leaving {
			t.Helper()
			ls, err := s.HangingLeavings(ctx, at)
			if err != nil || len(ls) != 1 {
				t.Fatalf("old %v: hanging at %d = %+v, %v", old, at, ls, err)
			}
			return ls[0]
		}
		if ls, err := s.HangingLeavings(ctx, now+after-1); err != nil || len(ls) != 0 {
			t.Errorf("old %v: hanging too early: %+v, %v", old, ls, err)
		}
		if l = one(now + after); l.Item().ReportAt != now+after {
			t.Errorf("old %v: not to be reported: %+v", old, l)
		}
		if err := s.ReportLeavingAt(ctx, l, now+3*after); err != nil {
			t.Fatal(err)
		}
		if err := s.AskLeavingAt(ctx, one(now+after), now+5*after); err != nil {
			t.Fatal(err)
		}
		l = one(now + after)
		if l.Item().ReportAt != now+3*after || l.Item().Since != now || l.By != tm.owner.ID {
			t.Errorf("old %v: read back as %+v", old, l)
		}
		if err := s.StopLeaving(ctx, l); err != nil {
			t.Fatal(err)
		}
		if ls, err := s.HangingLeavings(ctx, now+9*after); err != nil || len(ls) != 0 {
			t.Errorf("old %v: still hanging: %+v, %v", old, ls, err)
		}
	}
}

// Finishing forgets the person as the request would have, under who asked, once; whoever has
// the identity by then, as another user, is left alone.
func TestFinishLeaving(t *testing.T) {
	tm, second, admin, member := leavingTeam(t)
	s, ctx := tm.s, t.Context()
	removal, err := s.StartRemoval(ctx, tm.tenant, second.ID, member.ID, 200)
	if err != nil {
		t.Fatal(err)
	}
	own, err := s.StartLeaving(ctx, tm.tenant, admin.ID, 200)
	if err != nil {
		t.Fatal(err)
	}
	id := map[int64]Identity{member.ID: identity("user_member", "", ""), admin.ID: identity("user_admin", "", "")}
	for _, l := range []Leaving{removal, own} {
		if f, err := s.FinishLeaving(ctx, l, id[l.UserID], 500); err != nil || f.UserID != l.UserID {
			t.Fatalf("FinishLeaving(%+v) = %+v, %v", l, f, err)
		}
	}
	gone := func(u User) string { return removedMember(u.ID) }
	got := audited(t, s, tm.tenant)
	want := []string{
		"member.removed " + gone(member) + ": removed from the team (user_second@team.test)",
		"member.removed " + gone(admin) + ": deleted their own account (" + gone(admin) + ")",
	}
	if !slices.Equal(got[len(got)-2:], want) {
		t.Errorf("audit log ends %q, want %q", got[len(got)-2:], want)
	}
	// Both sign up again: new users, with the same identities.
	for _, sub := range []string{"user_member", "user_admin"} {
		if _, err := s.SignInIdentity(ctx, identity(sub, sub+"@team.test", "org_"+sub), 510, nil); err != nil {
			t.Fatal(err)
		}
	}
	for _, l := range []Leaving{removal, own} {
		if f, err := s.FinishLeaving(ctx, l, id[l.UserID], 520); err != nil || f.UserID != 0 {
			t.Errorf("again: FinishLeaving = %+v, %v; want nobody forgotten", f, err)
		}
	}
	if u, err := s.IdentityMailboxes(ctx, "workos", "user_member"); err != nil || u != nil {
		t.Errorf("mailboxes = %v, %v", u, err)
	}
	if n, err := s.DueForRemoval(ctx, 1<<40); err != nil || len(n) != 2 {
		t.Errorf("people forgotten = %+v, %v; want the two", n, err)
	}

	// Who asked may be gone too, or not known.
	for _, c := range []struct {
		by   int64
		want string
	}{{member.ID, gone(member)}, {0, "MailRules"}} {
		if a, err := s.asked(ctx, Leaving{TenantID: tm.tenant, UserID: second.ID, By: c.by}); err != nil || a.Name != c.want {
			t.Errorf("asked by %d = %+v, %v; want %s", c.by, a, err, c.want)
		}
	}
}

// Who may invite and revoke is read as the invitation is written: not someone whose role is
// gone, who is being removed, or who was.
func TestInvitationsReadTheRoleNow(t *testing.T) {
	tm, second, admin, member := leavingTeam(t)
	s, ctx := tm.s, t.Context()
	const now = 200
	invite := func(by User, email, role string) (Invitation, error) {
		return s.CreateInvitation(ctx, tm.tenant, Invitation{Email: email, Role: role, InvitedBy: by.ID}, nil, now)
	}
	waiting, err := invite(admin, "waiting@team.test", RoleMember)
	if err != nil {
		t.Fatalf("an admin invites a member: %v", err)
	}
	refused := func(what string, by User) {
		t.Helper()
		if _, err := invite(by, "x@team.test", RoleMember); !needs(err, RoleAdmin) {
			t.Errorf("%s invites: %v", what, err)
		}
		if _, err := s.RevokeInvitation(ctx, tm.tenant, by.ID, waiting.ID, now); !needs(err, RoleAdmin) {
			t.Errorf("%s revokes: %v", what, err)
		}
	}
	refused("a member", member)
	if _, err := invite(admin, "x@team.test", RoleOwner); !needs(err, RoleOwner) {
		t.Errorf("an admin invites an owner: %v", err)
	}
	l, err := s.StartRemoval(ctx, tm.tenant, tm.owner.ID, second.ID, now)
	if err != nil {
		t.Fatal(err)
	}
	refused("an owner being removed", second)
	if err := s.StopLeaving(ctx, l); err != nil {
		t.Fatal(err)
	}
	if _, err := invite(second, "boss@team.test", RoleOwner); err != nil {
		t.Errorf("an owner who stays invites an owner: %v", err)
	}
	if _, err := s.RemoveMember(ctx, "workos", "user_admin", now); err != nil {
		t.Fatal(err)
	}
	refused("a removed admin", admin)
	// The daemon takes one back whoever is left.
	if _, err := s.WithdrawInvitation(ctx, tm.tenant, waiting.ID, "it could not be sent", now); err != nil {
		t.Error(err)
	}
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

// The sign-in service deletes an owner while the only other one is leaving. That one decides
// nothing about its people until it is settled, so the team gets another at once (MAI-429).
func TestNextOwnerWhileTheOtherIsLeaving(t *testing.T) {
	// deleted is a team whose second owner is leaving, and who else, when the first is deleted.
	deleted := func(t *testing.T, alsoLeaving func(admin, member User) []User) (tm team, second, admin, member User, l Leaving) {
		t.Helper()
		tm, second, admin, member = leavingTeam(t)
		l, err := tm.s.StartRemoval(t.Context(), tm.tenant, tm.owner.ID, second.ID, 200)
		if err != nil {
			t.Fatal(err)
		}
		for _, u := range alsoLeaving(admin, member) {
			if _, err := tm.s.StartRemoval(t.Context(), tm.tenant, tm.owner.ID, u.ID, 200); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := tm.s.ForgetIdentity(t.Context(), "workos", "user_owner", 201); err != nil {
			t.Fatal(err)
		}
		return tm, second, admin, member, l
	}
	check := func(t *testing.T, tm team, when string, want map[int64]string) {
		t.Helper()
		if got := tm.roles(t); !maps.Equal(got, want) {
			t.Errorf("%s: roles = %v, want %v", when, got, want)
		}
	}
	nobody := func(_, _ User) []User { return nil }
	t.Run("they go", func(t *testing.T) {
		tm, second, admin, member, _ := deleted(t, nobody)
		check(t, tm, "while the other owner is leaving", map[int64]string{second.ID: RoleOwner, admin.ID: RoleOwner, member.ID: RoleMember})
		if err := tm.s.SetRole(t.Context(), tm.tenant, admin.ID, member.ID, RoleAdmin, 202); err != nil {
			t.Errorf("the next owner manages the team: %v", err)
		}
		if _, err := tm.s.RemoveMember(t.Context(), "workos", "user_second", 203); err != nil {
			t.Fatal(err)
		}
		check(t, tm, "once they have gone", map[int64]string{admin.ID: RoleOwner, member.ID: RoleAdmin})
	})
	t.Run("they stay", func(t *testing.T) {
		tm, second, admin, member, l := deleted(t, nobody)
		if err := tm.s.StopLeaving(t.Context(), l); err != nil {
			t.Fatal(err)
		}
		check(t, tm, "they stay", map[int64]string{second.ID: RoleOwner, admin.ID: RoleOwner, member.ID: RoleMember})
		if err := tm.s.SetRole(t.Context(), tm.tenant, second.ID, admin.ID, RoleAdmin, 202); err != nil {
			t.Errorf("the owner who stays gives the other their role back: %v", err)
		}
	})
	t.Run("the admin is leaving too", func(t *testing.T) {
		tm, second, admin, member, _ := deleted(t, func(admin, _ User) []User { return []User{admin} })
		check(t, tm, "a member stays", map[int64]string{second.ID: RoleOwner, admin.ID: RoleAdmin, member.ID: RoleOwner})
	})
	t.Run("everyone is leaving", func(t *testing.T) {
		tm, second, admin, member, _ := deleted(t, func(admin, member User) []User { return []User{admin, member} })
		check(t, tm, "an owner is among them", map[int64]string{second.ID: RoleOwner, admin.ID: RoleAdmin, member.ID: RoleMember})
		if _, err := tm.s.RemoveMember(t.Context(), "workos", "user_second", 202); err != nil {
			t.Fatal(err)
		}
		check(t, tm, "the owner has gone", map[int64]string{admin.ID: RoleOwner, member.ID: RoleMember})
	})
}

// While a team has a mark that cannot be read, someone is leaving and it is not known who, so
// nothing that depends on who stays is decided. Another team is not held up.
func TestUnreadableMarkRefusesTheTeamsChanges(t *testing.T) {
	tm, second, admin, member := leavingTeam(t)
	s, ctx := tm.s, t.Context()
	const now = 200
	invite := func(email string) (Invitation, error) {
		return s.CreateInvitation(ctx, tm.tenant, Invitation{Email: email, Role: RoleMember, InvitedBy: tm.owner.ID}, nil, now)
	}
	waiting, err := invite("waiting@team.test")
	if err != nil {
		t.Fatal(err)
	}
	other, err := s.SignInIdentity(ctx, identity("user_other", "other@else.test", "org_else"), now, nil)
	if err != nil {
		t.Fatal(err)
	}
	before := tm.roles(t)
	set := func(query string, args ...any) {
		t.Helper()
		if _, err := s.db.ExecContext(WithTenant(ctx, tm.tenant), query, args...); err != nil {
			t.Fatal(err)
		}
	}
	const key = settingLeaving + "who.X"
	set(`INSERT INTO settings (tenant_id, key, value) VALUES (?, ?, ?)`, tm.tenant, key, "1 1 1")

	changes := map[string]func() error{
		"remove a member":       func() error { _, err := s.StartRemoval(ctx, tm.tenant, tm.owner.ID, member.ID, now); return err },
		"delete an own account": func() error { _, err := s.StartLeaving(ctx, tm.tenant, second.ID, now); return err },
		"change a role":         func() error { return s.SetRole(ctx, tm.tenant, tm.owner.ID, admin.ID, RoleMember, now) },
		"invite":                func() error { _, err := invite("new@team.test"); return err },
		"revoke an invitation": func() error {
			_, err := s.RevokeInvitation(ctx, tm.tenant, tm.owner.ID, waiting.ID, now)
			return err
		},
	}
	for what, change := range changes {
		var unreadable UnreadableLeaving
		if err := change(); !errors.As(err, &unreadable) || unreadable.Key != key || unreadable.TenantID != tm.tenant {
			t.Errorf("%s = %v; want it refused for the unreadable mark", what, err)
		}
	}
	if got := tm.roles(t); !maps.Equal(got, before) {
		t.Errorf("roles = %v, want %v", got, before)
	}
	if _, err := s.StartLeaving(ctx, other.TenantID, other.ID, now); err != nil {
		t.Errorf("someone of another team: %v", err)
	}

	set(`DELETE FROM settings WHERE tenant_id = ? AND key = ?`, tm.tenant, key)
	if err := changes["change a role"](); err != nil {
		t.Errorf("once the mark is gone: %v", err)
	}
	if err := changes["revoke an invitation"](); err != nil {
		t.Errorf("once the mark is gone, the invitation still waits: %v", err)
	}
}

// The sign-in module asks before it deletes an organisation, or puts someone back into it.
func TestPeopleLeaving(t *testing.T) {
	tm, second, admin, member := leavingTeam(t)
	s, ctx := tm.s, t.Context()
	subject := func(u User) string {
		t.Helper()
		id, err := s.UserIdentity(ctx, u.ID)
		if err != nil {
			t.Fatal(err)
		}
		return id.Subject
	}
	provider, org, err := s.TenantOrganisation(ctx, tm.tenant)
	if err != nil {
		t.Fatal(err)
	}
	other, err := s.SignInIdentity(ctx, Identity{Provider: provider, Subject: "other", Email: "other@example.com", Tenant: "org_other"}, 100, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.StartLeaving(ctx, other.TenantID, other.ID, 200); err != nil {
		t.Fatal(err)
	}
	want := func(when, provider, org string, want ...string) {
		t.Helper()
		got, err := s.PeopleLeaving(ctx, provider, org)
		slices.Sort(got)
		slices.Sort(want)
		if err != nil || !slices.Equal(got, want) {
			t.Errorf("%s: %q, %v; want %q", when, got, err, want)
		}
	}
	want("nobody leaves", provider, org)
	removal, err := s.StartRemoval(ctx, tm.tenant, tm.owner.ID, second.ID, 200)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.StartLeaving(ctx, tm.tenant, admin.ID, 200); err != nil {
		t.Fatal(err)
	}
	both := []string{subject(second), subject(admin)}
	want("under way", provider, org, both...)
	if err := s.AskLeavingAt(ctx, removal, 1<<40); err != nil {
		t.Fatal(err)
	}
	want("not settled", provider, org, both...)
	want("an organisation nobody has", provider, "org_none")
	want("another service's", "elsewhere", org)
	// Someone whose identity is another service's is not this one's to know.
	rename := func(from, to string) {
		t.Helper()
		if _, err := s.db.ExecContext(WithTenant(ctx, tm.tenant), `UPDATE identities SET provider = ? WHERE provider = ? AND user_id = ?`, to, from, admin.ID); err != nil {
			t.Fatal(err)
		}
	}
	rename(provider, "elsewhere")
	want("one is another service's", provider, org, subject(second))
	rename("elsewhere", provider)
	if err := s.StopLeaving(ctx, removal); err != nil {
		t.Fatal(err)
	}
	want("one stays", provider, org, subject(admin))
	if _, err := s.ForgetIdentity(ctx, provider, subject(admin), 300); err != nil {
		t.Fatal(err)
	}
	want("the other is forgotten", provider, org)

	if _, err := s.StartRemoval(ctx, tm.tenant, tm.owner.ID, member.ID, 300); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(WithTenant(ctx, tm.tenant), `UPDATE settings SET value = 'odd' WHERE tenant_id = ? AND key LIKE 'leaving.%'`, tm.tenant); err != nil {
		t.Fatal(err)
	}
	if got, err := s.PeopleLeaving(ctx, provider, org); err == nil {
		t.Errorf("a mark that cannot be read: %q, want an error", got)
	}
	want("the other team still answers", provider, "org_other", "other")
}
