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
	if _, err := s.RemoveEndedTenant(ctx, team, end, now); err != nil {
		t.Errorf("with a member back: %v", err)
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
