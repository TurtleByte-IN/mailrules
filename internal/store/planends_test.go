package store

import (
	"errors"
	"reflect"
	"slices"
	"testing"
)

// planEnds are the plans to end that are due at now.
func planEnds(t *testing.T, s *Store, now int64) []PlanEnd {
	t.Helper()
	es, err := s.WaitingPlanEnds(t.Context(), now, 10)
	if err != nil {
		t.Fatal(err)
	}
	return es
}

// subscribe gives the tenant a paid plan the billing module knows as record.
func subscribe(t *testing.T, s *Store, tenant int64, record string) {
	t.Helper()
	if _, _, err := s.SetPlan(t.Context(), tenant, Plan{Plan: PlanPersonal, Interval: IntervalMonth, Status: StatusActive, Record: record}, fNow-1); err != nil {
		t.Fatal(err)
	}
}

// Whose plan is to end when a person goes (MAI-412): a tenant's only while nobody is left in it, at
// once when they deleted their own account, with the paid period when only their sign-in was
// deleted, and never another tenant's.
func TestPlanEndsWithTheTeam(t *testing.T) {
	w := forgetWorld(t)
	ctx := t.Context()
	subscribe(t, w.s, w.solo.TenantID, "sub_solo")
	subscribe(t, w.s, w.mate.TenantID, "sub_team")
	subscribe(t, w.s, w.other.TenantID, "sub_other")

	// A member leaves a team that stays.
	if _, err := w.s.DeleteOwnAccount(ctx, "workos", "user_leaver", fNow); err != nil {
		t.Fatal(err)
	}
	if es := planEnds(t, w.s, fNow+1); len(es) != 0 {
		t.Fatalf("plans to end after one of two left = %+v", es)
	}
	// The last one goes: the one whose own removal still waits is not in the team any more.
	if _, err := w.s.ForgetIdentity(ctx, "workos", "user_mate", fNow+1); err != nil {
		t.Fatal(err)
	}
	if _, err := w.s.DeleteOwnAccount(ctx, "workos", "user_solo", fNow+2); err != nil {
		t.Fatal(err)
	}
	want := []PlanEnd{
		{TenantID: w.mate.TenantID, AtPeriodEnd: true, Since: fNow + 1, Records: []string{"sub_team"}},
		{TenantID: w.solo.TenantID, Since: fNow + 2, Records: []string{"sub_solo"}},
	}
	if es := planEnds(t, w.s, fNow+2); !reflect.DeepEqual(es, want) {
		t.Fatalf("plans to end = %+v, want %+v", es, want)
	}
	if left, err := w.s.EndReportedPlan(ctx, w.other.TenantID, "sub_new", fNow+3); err != nil || left {
		t.Fatalf("a tenant with somebody in it was left: %v, %v", left, err)
	}
	if es := planEnds(t, w.s, fNow+3); len(es) != 2 {
		t.Fatalf("plans to end = %+v, want the two", es)
	}
}

// The service's notice of the deletion may come before our own deletion is recorded: the plan then
// still ends at once.
func TestPlanEndsAtOnceThoughTheNoticeCameFirst(t *testing.T) {
	w := forgetWorld(t)
	ctx := t.Context()
	subscribe(t, w.s, w.solo.TenantID, "sub_solo")
	if _, err := w.s.ForgetIdentity(ctx, "workos", "user_solo", fNow); err != nil {
		t.Fatal(err)
	}
	if _, err := w.s.DeleteOwnAccount(ctx, "workos", "user_solo", fNow+1); err != nil {
		t.Fatal(err)
	}
	if es := planEnds(t, w.s, fNow+1); len(es) != 1 || es[0].AtPeriodEnd {
		t.Fatalf("plans to end = %+v, want one, at once", es)
	}
}

// The deletion and the wish are one transaction: when the wish cannot be written, nothing is
// deleted.
func TestPlanEndIsWrittenWithTheDeletion(t *testing.T) {
	w := forgetWorld(t)
	ctx := t.Context()
	subscribe(t, w.s, w.solo.TenantID, "sub_solo")
	if _, err := w.db.ExecContext(ctx, `ALTER TABLE plan_ends RENAME TO plan_ends_gone`); err != nil {
		t.Fatal(err)
	}
	if _, err := w.s.DeleteOwnAccount(ctx, "workos", "user_solo", fNow); err == nil {
		t.Fatal("the account was deleted without the wish to end its plan")
	}
	if _, err := w.s.UserIdentity(ctx, w.solo.ID); err != nil {
		t.Fatalf("after the failed deletion the person's identity = %v", err)
	}
}

// What the end needs outlives the tenant's data, however long the billing service takes, and the
// mark stays after it: a subscription reported later is ended too.
func TestPlanEndOutlivesTheTenant(t *testing.T) {
	w := forgetWorld(t)
	ctx := t.Context()
	subscribe(t, w.s, w.solo.TenantID, "sub_solo")
	if _, err := w.s.DeleteOwnAccount(ctx, "workos", "user_solo", fNow); err != nil {
		t.Fatal(err)
	}
	e := planEnds(t, w.s, fNow)[0]
	if err := w.s.PlanEndRetry(ctx, e, "tried", fNow+60); err != nil {
		t.Fatal(err)
	}
	if es := planEnds(t, w.s, fNow+59); len(es) != 0 {
		t.Fatalf("due before the pause is over: %+v", es)
	}
	if _, err := w.s.RemoveForgotten(ctx, w.solo.ID, fDue); err != nil {
		t.Fatal(err)
	}
	if _, err := w.s.TenantPlan(ctx, w.solo.TenantID, fDue); !errors.Is(err, ErrNotFound) {
		t.Fatalf("the tenant's plan after its removal = %v", err)
	}
	es := planEnds(t, w.s, fDue+400*day)
	want := PlanEnd{TenantID: w.solo.TenantID, Since: fNow, Records: []string{"sub_solo"}, State: "tried"}
	if len(es) == 1 {
		want.Version = es[0].Version
	}
	if len(es) != 1 || !reflect.DeepEqual(es[0], want) {
		t.Fatalf("plans to end long after the removal = %+v, want %+v", es, want)
	}
	if err := w.s.PlanEnded(ctx, es[0], "done", 0); err != nil {
		t.Fatal(err)
	}
	if es := planEnds(t, w.s, fDue+500*day); len(es) != 0 {
		t.Fatalf("plans to end after it ended = %+v", es)
	}
	var records string
	if err := w.db.QueryRowContext(ctx, `SELECT records FROM plan_ends WHERE tenant_id = ?`, w.solo.TenantID).Scan(&records); err != nil || records != "[]" {
		t.Fatalf("records kept after the end = %q, %v", records, err)
	}

	if left, err := w.s.EndReportedPlan(ctx, w.solo.TenantID, "", fDue); err != nil || !left {
		t.Fatalf("the removed tenant was left: %v, %v", left, err)
	}
	if es := planEnds(t, w.s, fDue); len(es) != 0 {
		t.Fatalf("only asking queued %+v", es)
	}
	for range 2 { // the service repeats itself
		if left, err := w.s.EndReportedPlan(ctx, w.solo.TenantID, "sub_late", fDue); err != nil || !left {
			t.Fatalf("the removed tenant was left: %v, %v", left, err)
		}
	}
	if es := planEnds(t, w.s, fDue); len(es) != 1 || !slices.Equal(es[0].Records, []string{"sub_late"}) || es[0].State != "done" || es[0].Since != fNow {
		t.Fatalf("plans to end after a late report = %+v", es)
	}
}

// Somebody whose sign-in was deleted may come back: a plan not stopped yet then goes on, and one
// not taken up ends at once as the data goes.
func TestPlanEndOfADeletedSignIn(t *testing.T) {
	w := forgetWorld(t)
	ctx := t.Context()
	subscribe(t, w.s, w.solo.TenantID, "sub_solo")
	forget := func(now int64) {
		t.Helper()
		if _, err := w.s.ForgetIdentity(ctx, "workos", "user_solo", now); err != nil {
			t.Fatal(err)
		}
	}
	forget(fNow)
	if _, err := w.s.SignInIdentity(ctx, identity("user_solo", "solo@example.com", "org_solo"), fNow+5, nil); err != nil {
		t.Fatal(err)
	}
	if es := planEnds(t, w.s, fNow+5); len(es) != 0 {
		t.Fatalf("plans to end after the person came back = %+v", es)
	}

	forget(fNow + 10)
	e := planEnds(t, w.s, fNow+10)
	if len(e) != 1 || !e[0].AtPeriodEnd {
		t.Fatalf("plans to end = %+v, want one with its period", e)
	}
	if err := w.s.PlanEnded(ctx, e[0], "stopped", 0); err != nil {
		t.Fatal(err)
	}
	forget(fNow + 20) // a repeated notice
	if es := planEnds(t, w.s, fNow+20); len(es) != 0 {
		t.Fatalf("a repeated notice queued %+v", es)
	}
	due := int64(fNow + 10 + ForgetDays*day)
	if _, err := w.s.RemoveForgotten(ctx, w.solo.ID, due); err != nil {
		t.Fatal(err)
	}
	if es := planEnds(t, w.s, due); len(es) != 1 || es[0].AtPeriodEnd || es[0].Since != due || es[0].State != "stopped" || !slices.Equal(es[0].Records, []string{"sub_solo"}) {
		t.Fatalf("plans to end as the data went = %+v, want one at once", es)
	}
}

// A wish queued again while the module was asked is not lost with its answer.
func TestPlanEndQueuedMeanwhile(t *testing.T) {
	w := forgetWorld(t)
	ctx := t.Context()
	subscribe(t, w.s, w.solo.TenantID, "sub_solo")
	if _, err := w.s.DeleteOwnAccount(ctx, "workos", "user_solo", fNow); err != nil {
		t.Fatal(err)
	}
	asked := planEnds(t, w.s, fNow)[0]
	if _, err := w.s.EndReportedPlan(ctx, w.solo.TenantID, "sub_second", fNow+1); err != nil {
		t.Fatal(err)
	}
	if err := w.s.PlanEnded(ctx, asked, "first", 0); err != nil {
		t.Fatal(err)
	}
	if es := planEnds(t, w.s, fNow+1); len(es) != 1 || !slices.Equal(es[0].Records, []string{"sub_solo", "sub_second"}) || es[0].State != "first" {
		t.Fatalf("plans to end = %+v, want both records and the state", es)
	}
	if err := w.s.PlanEnded(ctx, planEnds(t, w.s, fNow+1)[0], "second", fNow+100); err != nil {
		t.Fatal(err)
	}
	if es := planEnds(t, w.s, fNow+100); len(es) != 1 || len(es[0].Records) != 2 {
		t.Fatalf("plans to look at once more = %+v", es)
	}
}

// A tenant that never bought anything is only marked. One removed long after its plan ended has it
// ended at the service too: a paused subscription is an ended plan for us and can resume.
func TestPlanEndOfAPlanThatIsOver(t *testing.T) {
	w := forgetWorld(t)
	ctx := t.Context()
	if _, err := w.s.DeleteOwnAccount(ctx, "workos", "user_other", fNow); err != nil {
		t.Fatal(err)
	}
	if es := planEnds(t, w.s, fNow); len(es) != 0 {
		t.Fatalf("plans to end of a tenant that bought nothing = %+v", es)
	}
	if left, err := w.s.EndReportedPlan(ctx, w.other.TenantID, "", fNow); err != nil || !left {
		t.Fatalf("the tenant was left: %v, %v", left, err)
	}

	if _, _, err := w.s.SetPlan(ctx, w.solo.TenantID, Plan{Plan: PlanEnded, Status: StatusPaused, Record: "sub_paused"}, fNow); err != nil {
		t.Fatal(err)
	}
	st, err := w.s.TenantPlan(ctx, w.solo.TenantID, fNow)
	if err != nil {
		t.Fatal(err)
	}
	gone := st.EndedAt + EndedRemovalDays*day
	if _, err := w.s.RemoveEndedTenant(ctx, w.solo.TenantID, st.EndedAt, gone); err != nil {
		t.Fatal(err)
	}
	if es := planEnds(t, w.s, gone); len(es) != 1 || es[0].AtPeriodEnd || !slices.Equal(es[0].Records, []string{"sub_paused"}) {
		t.Fatalf("plans to end after the removal = %+v", es)
	}
}

// A new tenant never gets the number of one whose plan was to end: its own would be ended with it.
func TestTenantNumbersAreNotGivenTwice(t *testing.T) {
	w := forgetWorld(t)
	ctx := t.Context()
	last, err := w.s.SignInIdentity(ctx, identity("user_last", "last@example.com", "org_last"), 50, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.s.DeleteOwnAccount(ctx, "workos", "user_last", fNow); err != nil {
		t.Fatal(err)
	}
	if _, err := w.s.RemoveForgotten(ctx, last.ID, fDue); err != nil {
		t.Fatal(err)
	}
	next, err := w.s.SignInIdentity(ctx, identity("user_next", "next@example.com", "org_next"), fDue, nil)
	if err != nil {
		t.Fatal(err)
	}
	if next.TenantID <= last.TenantID {
		t.Fatalf("the new tenant is number %d, the removed one was %d", next.TenantID, last.TenantID)
	}
	if left, err := w.s.EndReportedPlan(ctx, next.TenantID, "sub_next", fDue); err != nil || left {
		t.Fatalf("the new tenant was left: %v, %v", left, err)
	}
}
