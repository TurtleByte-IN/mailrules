package store

import (
	"errors"
	"fmt"
	"testing"
	"time"
)

// Neither end-of-plan deletion touches a tenant whose every member is forgotten: it waits for
// RemoveForgotten, and one of them signing in again has it back.
func TestPlanEndDeletionsNeedAMember(t *testing.T) {
	w := forgetWorld(t)
	s, ctx, team := w.s, t.Context(), w.leaver.TenantID
	end := teamEnd(t, w)
	now := end + EndedRemovalDays*day
	if err := s.PlanWarned(ctx, team, end, 3, now-EndedNoticeDays*day); err != nil {
		t.Fatal(err)
	}
	for _, sub := range []string{"user_mate", "user_leaver"} {
		if _, err := s.ForgetIdentity(ctx, "workos", sub, now-day); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.DeleteTenantSecrets(ctx, team, end, now); !errors.Is(err, ErrNobodyLeft) {
		t.Errorf("DeleteTenantSecrets = %v, want ErrNobodyLeft", err)
	}
	if _, err := s.RemoveEndedTenant(ctx, team, end, now); !errors.Is(err, ErrNobodyLeft) {
		t.Errorf("RemoveEndedTenant = %v, want ErrNobodyLeft", err)
	}
	if st, err := s.TenantPlan(ctx, team, now); err != nil || st.SecretsDeleted {
		t.Fatalf("plan = %+v, %v; want the tenant there, nothing recorded", st, err)
	}
	if _, err := s.SignInIdentity(ctx, identity("user_mate", "mate@example.com", "org_team"), now, nil); err != nil {
		t.Fatal(err)
	}
	// Back at once, before the job ran with nobody there: the warnings they had count no more.
	if _, err := s.DeleteTenantSecrets(ctx, team, end, now); !errors.Is(err, ErrNotWarned) {
		t.Errorf("DeleteTenantSecrets with a member back = %v, want ErrNotWarned", err)
	}
	if _, err := s.RemoveEndedTenant(ctx, team, end, now); !errors.Is(err, ErrNotWarned) {
		t.Errorf("RemoveEndedTenant with a member back = %v, want ErrNotWarned", err)
	}
	if err := s.PlanWarned(ctx, team, end, 3, now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RemoveEndedTenant(ctx, team, end, now+EndedNoticeDays*day-1); !errors.Is(err, ErrNotWarned) {
		t.Errorf("RemoveEndedTenant within the notice = %v, want ErrNotWarned", err)
	}
	if _, err := s.RemoveEndedTenant(ctx, team, end, now+EndedNoticeDays*day); err != nil {
		t.Errorf("after the notice: %v", err)
	}
}

// The warnings are taken back for whoever comes to a team with nobody left, and for whoever comes to
// the others without having had the latest: they were away as it was sent, or are new (MAI-453).
// Someone who had it changes nothing, however often they leave and come back.
func TestSignInTakesWarningsBack(t *testing.T) {
	for _, c := range []struct {
		name   string
		left   []string
		after  int64 // seconds from the warning to their leaving
		sub    string
		warned int
	}{
		{"the last one comes back", []string{"user_leaver", "user_mate"}, day, "user_mate", 1},
		{"a new person joins with nobody left", []string{"user_leaver", "user_mate"}, day, "user_new", 1},
		{"one who had it comes back to the others", []string{"user_leaver"}, 1, "user_leaver", 3},
		{"one away as it was sent comes back to the others", []string{"user_leaver"}, -day, "user_leaver", 1},
		{"one who left at that moment comes back", []string{"user_leaver"}, 0, "user_leaver", 1},
		{"a member signs in while another is away", []string{"user_leaver"}, -day, "user_mate", 3},
		{"a member signs in", nil, 0, "user_mate", 3},
		{"a new person joins the others", nil, 0, "user_new", 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := forgetWorld(t)
			s, ctx, team := w.s, t.Context(), w.leaver.TenantID
			end := teamEnd(t, w)
			at := end + 85*day
			if err := s.PlanWarned(ctx, team, end, 3, at-day); err != nil {
				t.Fatal(err)
			}
			for _, sub := range c.left {
				if _, err := s.ForgetIdentity(ctx, "workos", sub, at-day+c.after); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := s.SignInIdentity(ctx, identity(c.sub, c.sub+"@example.com", "org_team"), at, nil); err != nil {
				t.Fatal(err)
			}
			if p, err := s.EndedPlan(ctx, team, at); err != nil || p.Warned != c.warned {
				t.Errorf("warned = %d, %v; want %d", p.Warned, err, c.warned)
			}
		})
	}
}

// The secrets count as deleted once none is left, whoever deleted them; a tenant that never had
// any lost none, and one whose plan runs is not asked about.
func TestEndedPlanSecretsGone(t *testing.T) {
	w := forgetWorld(t)
	s, ctx, team := w.s, t.Context(), w.leaver.TenantID
	end := teamEnd(t, w)
	gone := func(tenant, at int64) bool {
		t.Helper()
		p, err := s.EndedPlan(ctx, tenant, at)
		if err != nil {
			t.Fatal(err)
		}
		return p.SecretsDeleted
	}
	empty, err := s.SignInIdentity(ctx, identity("user_empty", "empty@example.com", "org_empty"), 100, nil)
	if err != nil {
		t.Fatal(err)
	}
	if gone(team, end) || gone(empty.TenantID, end+day) {
		t.Error("secrets there, or never there, count as deleted")
	}
	for _, sub := range []string{"user_mate", "user_leaver"} {
		if _, err := s.ForgetIdentity(ctx, "workos", sub, end-day); err != nil {
			t.Fatal(err)
		}
	}
	if gone(team, end-1) || !gone(team, end) {
		t.Error("want the secrets that went with the last sign-in to count as deleted once the plan ended")
	}
	for what, put := range map[string]string{
		"a mailbox's password":     fmt.Sprintf(`UPDATE accounts SET secret_enc = ? WHERE id = %d`, w.mateBox),
		"a notification's address": fmt.Sprintf(`UPDATE notify_destinations SET secret_enc = ? WHERE tenant_id = %d`, team),
	} {
		for _, secret := range [][]byte{[]byte("x"), {}} {
			if _, err := w.db.ExecContext(ctx, put, secret); err != nil {
				t.Fatal(err)
			}
			if gone(team, end) != (len(secret) == 0) {
				t.Errorf("%s of %d bytes: secrets deleted = %v", what, len(secret), len(secret) != 0)
			}
		}
	}
	if err := s.SetSetting(ctx, team, "key.anthropic_api_key", `{}`); err != nil {
		t.Fatal(err)
	}
	if gone(team, end) {
		t.Error("a model key is left, and the secrets count as deleted")
	}
}

// A tenant removed while it is being reported leaves nothing behind.
func TestReportUnreachableRemovedTenant(t *testing.T) {
	w := forgetWorld(t)
	s, ctx, team := w.s, t.Context(), w.leaver.TenantID
	end := teamEnd(t, w)
	now := end + EndedRemovalDays*day
	if err := s.PlanWarned(ctx, team, end, 3, now-EndedNoticeDays*day); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RemoveEndedTenant(ctx, team, end, now); err != nil {
		t.Fatal(err)
	}
	if err := s.ReportUnreachable(ctx, team, end, func() { t.Error("a removed tenant was reported") }); err != nil {
		t.Error(err)
	}
	if n := w.tenantRows(t, team)["settings"]; n != 0 {
		t.Errorf("%d settings rows of a removed tenant", n)
	}
}

// A removal that begins while the last member is being forgotten waits for that, and then
// leaves the tenant alone.
func TestRemovalWaitsForAForgetting(t *testing.T) {
	w := forgetWorld(t)
	s, ctx, team := w.s, t.Context(), w.leaver.TenantID
	end := teamEnd(t, w)
	now := end + EndedRemovalDays*day
	if _, err := s.ForgetIdentity(ctx, "workos", "user_leaver", now-day); err != nil {
		t.Fatal(err)
	}
	ctx = WithTenant(ctx, team)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `UPDATE users SET email = ? WHERE id = ?`, forgottenEmail(w.mate.ID), w.mate.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO forgotten (user_id, forgotten_at, remove_at) VALUES (?, ?, ?)`,
		w.mate.ID, now, now+ForgetDays*day); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { _, err := s.RemoveEndedTenant(ctx, team, end, now); done <- err }()
	select {
	case err := <-done:
		t.Fatalf("the removal did not wait: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; !errors.Is(err, ErrNobodyLeft) {
		t.Errorf("RemoveEndedTenant = %v, want ErrNobodyLeft", err)
	}
	if _, err := s.TenantPlan(t.Context(), team, now); err != nil {
		t.Errorf("the tenant: %v, want it kept", err)
	}
}

// An unreachable tenant is reported once for each end, again when the daemon stopped before
// the report was done, and again once an email had reached it.
func TestReportUnreachable(t *testing.T) {
	w := forgetWorld(t)
	s, ctx, team := w.s, t.Context(), w.leaver.TenantID
	end := teamEnd(t, w)
	reported := func(at int64) (n int) {
		t.Helper()
		if err := s.ReportUnreachable(ctx, team, at, func() { n++ }); err != nil {
			t.Fatal(err)
		}
		return n
	}
	func() {
		defer func() { _ = recover() }()
		_ = s.ReportUnreachable(ctx, team, end, func() { panic("the daemon stops") })
	}()
	for i, c := range []struct {
		before func() error
		end    int64
		want   int
	}{
		{nil, end, 1},
		{nil, end, 0},
		{func() error { return s.PlanWarned(ctx, team, end, 1, end) }, end, 1},
		{nil, end, 0},
		{func() error { return s.TrialReminded(ctx, team, end) }, end, 1},
		{nil, end + day, 1},
		{nil, end + day, 0},
	} {
		if c.before != nil {
			if err := c.before(); err != nil {
				t.Fatal(err)
			}
		}
		if got := reported(c.end); got != c.want {
			t.Errorf("step %d: reported %d times, want %d", i+1, got, c.want)
		}
	}
	if err := s.ReportUnreachable(ctx, w.other.TenantID, end, func() {}); err != nil {
		t.Error(fmt.Errorf("another tenant: %w", err))
	}
}
