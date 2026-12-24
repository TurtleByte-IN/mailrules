package store

import (
	"errors"
	"slices"
	"testing"
)

// A service's notice may come late or again (MAI-397): it ends only the sessions that had
// started when what it tells of happened, and reaches nobody else's.
func TestEndIdentitySessionsBeforeKeepsLaterOnes(t *testing.T) {
	tm := newTeam(t)
	s, ctx := tm.s, t.Context()
	mate, err := s.SignInIdentity(ctx, identity("user_mate", "mate@team.test", "org_team"), 100, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		token string
		user  int64
		at    int64
	}{{"earlier", mate.ID, 199}, {"same second", mate.ID, 200}, {"later", mate.ID, 201}, {"another's", tm.owner.ID, 150}} {
		if err := s.CreateSession(ctx, c.token, c.user, c.at, 10_000); err != nil {
			t.Fatal(err)
		}
	}
	// Used since: that moves when it ends, not when it started.
	if err := s.ExtendSession(ctx, "earlier", 20_000); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := s.EndIdentitySessionsBefore(ctx, "workos", "user_mate", 200); err != nil {
			t.Fatal(err)
		}
		var live []string
		for _, token := range []string{"earlier", "same second", "later", "another's"} {
			if _, _, err := s.SessionUser(ctx, token, 300); err == nil {
				live = append(live, token)
			} else if !errors.Is(err, ErrNotFound) {
				t.Fatal(err)
			}
		}
		if !slices.Equal(live, []string{"later", "another's"}) {
			t.Fatalf("sessions left = %q", live)
		}
	}
	if err := s.EndIdentitySessionsBefore(ctx, "workos", "user_nobody", 200); err != nil {
		t.Errorf("an identity nobody has: %v", err)
	}
}

// The notice of an acceptance is for the invitation it names: again it changes nothing, and it
// never accepts a newer one for the same address.
func TestAcceptInvitationSentIsForThatInvitationAlone(t *testing.T) {
	tm := newTeam(t)
	s := tm.s
	owner, service := as(t.Context(), tm.owner), WithActor(t.Context(), Actor{Name: "Sign-in service"})
	const email = "bo@team.test"
	invite := func(role, rec string, at int64) Invitation {
		t.Helper()
		inv, err := s.CreateInvitation(owner, tm.tenant, Invitation{Email: email, Role: role, InvitedBy: tm.owner.ID}, nil, at)
		if err != nil {
			t.Fatal(err)
		}
		if rec != "" {
			if err := s.SetInvitationRecord(owner, tm.tenant, inv.ID, rec); err != nil {
				t.Fatal(err)
			}
		}
		return inv
	}
	state := func() (accepted, expires int64, rows int) {
		t.Helper()
		list, err := s.Invitations(owner, tm.tenant, 100)
		if err != nil || len(list) != 1 {
			t.Fatalf("invitations = %+v, %v", list, err)
		}
		return list[0].AcceptedAt, list[0].ExpiresAt, len(audited(t, s, tm.tenant))
	}
	untouched := func(what, rec string, now int64) {
		t.Helper()
		a, x, n := state()
		if err := s.AcceptInvitationSent(service, tm.tenant, email, rec, now); !errors.Is(err, ErrNotFound) {
			t.Errorf("%s = %v, want ErrNotFound", what, err)
		}
		if a2, x2, n2 := state(); a2 != a || x2 != x || n2 != n {
			t.Errorf("%s changed the invitation: accepted %d, expires %d, %d audit rows; was %d, %d, %d", what, a2, x2, n2, a, x, n)
		}
	}

	inv := invite(RoleAdmin, "", 100)
	untouched("no record, before it was sent", "", 110)
	untouched("a record, before it was sent", "invitation_1", 110)
	if err := s.SetInvitationRecord(owner, tm.tenant, inv.ID, "invitation_1"); err != nil {
		t.Fatal(err)
	}
	if err := s.AcceptInvitationSent(service, tm.tenant, "BO@team.test", "invitation_1", 200); err != nil {
		t.Fatal(err)
	}
	accepted, expires, rows := state()
	if accepted != 200 || expires != 200+InvitationDays*day {
		t.Errorf("accepted at %d, waits until %d", accepted, expires)
	}
	// Again, a day later: it does not wait longer, and nothing is recorded.
	if err := s.AcceptInvitationSent(service, tm.tenant, email, "invitation_1", 200+day); err != nil {
		t.Errorf("again = %v", err)
	}
	if a, x, n := state(); a != accepted || x != expires || n != rows {
		t.Errorf("again: accepted %d, expires %d, %d audit rows; want %d, %d, %d", a, x, n, accepted, expires, rows)
	}

	// Revoked, and invited anew with less: the old notice is not for the new invitation.
	if _, err := s.RevokeInvitation(owner, tm.tenant, inv.ID, "", 300); err != nil {
		t.Fatal(err)
	}
	invite(RoleMember, "invitation_2", 310)
	untouched("the older invitation's notice", "invitation_1", 320)

	// Joined: the invitation is used up, and its notice after that finds none.
	u, err := s.SignInIdentity(t.Context(), identity("user_bo", email, "org_team"), 400, nil)
	if err != nil || u.Role != RoleMember {
		t.Fatalf("join = %+v, %v", u, err)
	}
	if err := s.AcceptInvitationSent(service, tm.tenant, email, "invitation_2", 410); !errors.Is(err, ErrNotFound) {
		t.Errorf("after joining = %v, want ErrNotFound", err)
	}
}
