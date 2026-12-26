package store

import (
	"database/sql"
	"errors"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/pressly/goose/v3"

	"github.com/TurtleByte-IN/mailrules/internal/store/migrations"
	"github.com/TurtleByte-IN/mailrules/internal/store/pgtest"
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

// ms is a second given by hand as the queue keeps it (moment).
func ms(sec int64) int64 { return sec*1000 + 999 }

// wishless is es without what differs with every run.
func wishless(es []PlanEnd) []PlanEnd {
	es = slices.Clone(es)
	for i := range es {
		es[i].Wish = ""
	}
	return es
}

// count is a query's single number.
func count(t *testing.T, db *sql.DB, query string) int {
	t.Helper()
	var n int
	if err := db.QueryRowContext(t.Context(), query).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// madeAt is when the tenant was made.
func madeAt(t *testing.T, s *Store, tenant int64) int64 {
	t.Helper()
	p, err := s.TenantPlan(t.Context(), tenant, fNow)
	if err != nil {
		t.Fatal(err)
	}
	return p.Made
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
		{TenantID: w.mate.TenantID, Made: madeAt(t, w.s, w.mate.TenantID), Since: ms(fNow + 1), Records: []string{"sub_team"}},
		{TenantID: w.solo.TenantID, Made: madeAt(t, w.s, w.solo.TenantID), Since: ms(fNow + 2), Gone: ms(fNow + 2), Records: []string{"sub_solo"}},
	}
	if es := wishless(planEnds(t, w.s, fNow+2)); !reflect.DeepEqual(es, want) {
		t.Fatalf("plans to end = %+v, want %+v", es, want)
	}
	if _, left, err := w.s.EndReportedPlan(ctx, w.other.TenantID, "sub_new", fNow+3); err != nil || left {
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
	if es := planEnds(t, w.s, fNow+1); len(es) != 1 || es[0].Gone != ms(fNow+1) || es[0].Since != ms(fNow) {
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
	if err := w.s.PlanEndRetry(ctx, e, "tried", fNow, fNow+60); err != nil {
		t.Fatal(err)
	}
	if es := planEnds(t, w.s, fNow+59); len(es) != 0 {
		t.Fatalf("due before the pause is over: %+v", es)
	}
	made := madeAt(t, w.s, w.solo.TenantID)
	if _, err := w.s.RemoveForgotten(ctx, w.solo.ID, fDue); err != nil {
		t.Fatal(err)
	}
	if _, err := w.s.TenantPlan(ctx, w.solo.TenantID, fDue); !errors.Is(err, ErrNotFound) {
		t.Fatalf("the tenant's plan after its removal = %v", err)
	}
	es := planEnds(t, w.s, fDue+400*day)
	want := []PlanEnd{{TenantID: w.solo.TenantID, Made: made, Since: ms(fNow), Gone: ms(fNow), Records: []string{"sub_solo"}, State: "tried", FailingSince: fNow}}
	if !reflect.DeepEqual(wishless(es), want) {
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

	if is, left, err := w.s.EndReportedPlan(ctx, w.solo.TenantID, "", fDue); err != nil || !left || is != made {
		t.Fatalf("the removed tenant was left: %v, %v", left, err)
	}
	if es := planEnds(t, w.s, fDue); len(es) != 0 {
		t.Fatalf("only asking queued %+v", es)
	}
	for range 2 { // the service repeats itself
		if _, left, err := w.s.EndReportedPlan(ctx, w.solo.TenantID, "sub_late", fDue); err != nil || !left {
			t.Fatalf("the removed tenant was left: %v, %v", left, err)
		}
	}
	if es := planEnds(t, w.s, fDue); len(es) != 1 || !slices.Equal(es[0].Records, []string{"sub_late"}) || es[0].State != "done" || es[0].Since != ms(fNow) {
		t.Fatalf("plans to end after a late report = %+v", es)
	}
}

// Somebody whose sign-in was deleted may come back: the module then undoes what it stopped, and the
// row goes. One who does not has the plan ended at once as the data goes; what is billed counts from
// the day they left all the same.
func TestPlanEndOfADeletedSignIn(t *testing.T) {
	w := forgetWorld(t)
	ctx := t.Context()
	subscribe(t, w.s, w.solo.TenantID, "sub_solo")
	forget := func(now int64) PlanEnd {
		t.Helper()
		if _, err := w.s.ForgetIdentity(ctx, "workos", "user_solo", now); err != nil {
			t.Fatal(err)
		}
		es := planEnds(t, w.s, now)
		if len(es) != 1 || es[0].Gone != 0 || es[0].CameBack || es[0].Since != ms(now) {
			t.Fatalf("plans to end = %+v, want one with its period", es)
		}
		return es[0]
	}
	comeBack := func(now int64) PlanEnd {
		t.Helper()
		if _, err := w.s.SignInIdentity(ctx, identity("user_solo", "solo@example.com", "org_solo"), now, nil); err != nil {
			t.Fatal(err)
		}
		es := planEnds(t, w.s, now)
		if len(es) != 1 || !es[0].CameBack {
			t.Fatalf("after the person came back = %+v, want what was stopped undone", es)
		}
		if _, left, err := w.s.EndReportedPlan(ctx, w.solo.TenantID, "sub_new", now); err != nil || left {
			t.Fatalf("a tenant somebody came back to was left: %v, %v", left, err)
		}
		return es[0]
	}

	// They come back while the module is asked: it may change nothing more, what it did is known,
	// and its answer does not settle that it is to be undone.
	asked := forget(fNow)
	if err := w.s.KeepPlanEndState(ctx, asked, "stopping"); err != nil {
		t.Fatal(err)
	}
	back := comeBack(fNow + 5)
	if err := w.s.KeepPlanEndState(ctx, asked, "stopping more"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("going on after the person came back = %v", err)
	}
	if err := w.s.PlanEnded(ctx, asked, "stopped", 0); err != nil {
		t.Fatal(err)
	}
	if es := planEnds(t, w.s, fNow+5); len(es) != 1 || !es[0].CameBack || es[0].State != "stopped" {
		t.Fatalf("after the late answer = %+v, want it undone", es)
	}
	// They sign in again and again: one wish.
	if _, err := w.s.SignInIdentity(ctx, identity("user_solo", "solo@example.com", "org_solo"), fNow+6, nil); err != nil {
		t.Fatal(err)
	}
	if err := w.s.PlanEnded(ctx, back, "", 0); err != nil {
		t.Fatal(err)
	}
	if n := count(t, w.db, `SELECT COUNT(*) FROM plan_ends`); n != 0 {
		t.Fatalf("%d rows left once it was undone", n)
	}

	// An answer to the wish before settles nothing of the new one, though the row was gone between.
	e := forget(fNow + 10)
	for _, old := range []PlanEnd{asked, back} {
		if err := w.s.PlanEnded(ctx, old, "", 0); err != nil {
			t.Fatal(err)
		}
	}
	if es := planEnds(t, w.s, fNow+10); !reflect.DeepEqual(es, []PlanEnd{e}) {
		t.Fatalf("after an answer to an earlier wish = %+v, want %+v", es, e)
	}
	// They come back and leave again before it is undone.
	comeBack(fNow + 11)
	e = forget(fNow + 12)
	if err := w.s.PlanEnded(ctx, e, "stopped", 0); err != nil {
		t.Fatal(err)
	}
	if _, err := w.s.ForgetIdentity(ctx, "workos", "user_solo", fNow+20); err != nil { // a repeated notice
		t.Fatal(err)
	}
	if es := planEnds(t, w.s, fNow+20); len(es) != 0 {
		t.Fatalf("a repeated notice queued %+v", es)
	}
	due := int64(fNow + 12 + ForgetDays*day)
	if _, err := w.s.RemoveForgotten(ctx, w.solo.ID, due); err != nil {
		t.Fatal(err)
	}
	if es := planEnds(t, w.s, due); len(es) != 1 || es[0].Gone != ms(due) || es[0].Since != ms(fNow+12) || es[0].State != "stopped" || !slices.Equal(es[0].Records, []string{"sub_solo"}) {
		t.Fatalf("plans to end as the data went = %+v, want one at once", es)
	}
}

// Only a wish that somebody may come back is called off by a sign-in: what ends at once does.
func TestPlanEndAtOnceIsNotCalledOff(t *testing.T) {
	w := forgetWorld(t)
	subscribe(t, w.s, w.solo.TenantID, "sub_solo")
	if _, err := w.s.DeleteOwnAccount(t.Context(), "workos", "user_solo", fNow); err != nil {
		t.Fatal(err)
	}
	want := planEnds(t, w.s, fNow)
	inTenant(t, w.s, w.solo.TenantID, func(tx *txn) error { return keepPlan(t.Context(), tx, w.solo.TenantID, fNow+1) })
	if es := planEnds(t, w.s, fNow+1); len(es) != 1 || !reflect.DeepEqual(es, want) {
		t.Fatalf("plans to end = %+v, want %+v", es, want)
	}
}

// The self-host tenant has no plan at any billing service, whatever its rows say.
func TestPlanEndNeverOfSelfHost(t *testing.T) {
	s, db := open(t)
	inTenant(t, s, SelfHostTenant, func(tx *txn) error {
		if _, err := tx.ExecContext(t.Context(), `UPDATE tenants SET checkout = 'opened' WHERE id = ?`, SelfHostTenant); err != nil {
			return err
		}
		return queuePlanEnd(t.Context(), tx, SelfHostTenant, fNow, false)
	})
	if n := count(t, db, `SELECT COUNT(*) FROM plan_ends`); n != 0 {
		t.Fatalf("%d plans to end of the self-host tenant", n)
	}
}

// inTenant runs do in a transaction of the tenant's.
func inTenant(t *testing.T, s *Store, tenant int64, do func(tx *txn) error) {
	t.Helper()
	tx, err := s.db.BeginTx(WithTenant(t.Context(), tenant), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := do(tx); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

// Somebody who never bought may have a checkout open as they leave: the module is asked to close it.
// Nothing can be opened once they are gone, and a tenant that never opened one leaves no number.
func TestPlanEndOfAnOpenCheckout(t *testing.T) {
	w := forgetWorld(t)
	ctx := t.Context()
	for _, c := range []string{"customer", "customer and transaction"} {
		if err := w.s.KeepCheckout(ctx, w.solo.TenantID, c); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := w.s.Checkout(ctx, w.solo.TenantID); err != nil || got != "customer and transaction" {
		t.Fatalf("the checkout kept = %q, %v", got, err)
	}
	for _, who := range []string{"user_solo", "user_other"} {
		if _, err := w.s.DeleteOwnAccount(ctx, "workos", who, fNow); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.s.KeepCheckout(ctx, w.solo.TenantID, "another"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a checkout opened after everyone left = %v", err)
	}
	if es := planEnds(t, w.s, fNow); len(es) != 1 || es[0].TenantID != w.solo.TenantID || !slices.Equal(es[0].Records, []string{"customer and transaction"}) {
		t.Fatalf("plans to end = %+v, want the open checkout", es)
	}
	if n := count(t, w.db, `SELECT COUNT(*) FROM plan_ends`); n != 1 {
		t.Fatalf("%d numbers kept, want only that of the tenant with a checkout", n)
	}
}

// The clock tells a payment from the deletion within its second; a second given by hand counts as
// its end.
func TestPlanEndMoment(t *testing.T) {
	before := time.Now()
	got := moment(before.Unix())
	if after := time.Now(); after.Unix() == before.Unix() && (got < before.UnixMilli() || got > after.UnixMilli()) {
		t.Errorf("the moment is %d, want from %d to %d", got, before.UnixMilli(), after.UnixMilli())
	}
	if got := moment(1000); got != 1000999 {
		t.Errorf("a second long past = %d, want its end", got)
	}
}

// Migration 0042: teams left before it get their row from the day they were left, one with its
// period while somebody may come back; others and the self-host tenant get none. On Postgres it runs
// as the owner, whom row-level security applies to.
func TestMigrationPlanEnds(t *testing.T) {
	ctx := t.Context()
	dialect, fsys := goose.DialectSQLite3, migrations.SQLite()
	var s *Store
	var db, owner *sql.DB
	if pgtest.DSN() == "" {
		s, db = open(t)
		owner = db
	} else {
		pg := pgtest.Open(t)
		s, db, dialect, fsys = keyed(pg.App), pg.Admin, goose.DialectPostgres, migrations.Postgres()
		var err error
		if owner, err = OpenPostgres(ctx, pg.URL(pgtest.AsOwner)); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = owner.Close() })
	}
	w := forgetWorldIn(t, s, db)
	subscribe(t, w.s, w.solo.TenantID, `sub "solo"`)
	subscribe(t, w.s, w.mate.TenantID, "sub_team")
	unsold, err := w.s.SignInIdentity(ctx, identity("user_trial", "trial@example.com", "org_trial"), 50, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i, leave := range []func() (Forget, error){
		func() (Forget, error) { return w.s.DeleteOwnAccount(ctx, "workos", "user_solo", fNow) },
		func() (Forget, error) { return w.s.ForgetIdentity(ctx, "workos", "user_leaver", fNow+1) },
		func() (Forget, error) { return w.s.ForgetIdentity(ctx, "workos", "user_mate", fNow+2) },
		func() (Forget, error) { return w.s.DeleteOwnAccount(ctx, "workos", "user_trial", fNow+3) },
	} {
		if _, err := leave(); err != nil {
			t.Fatal(i, err)
		}
	}
	soloMade, teamMade := madeAt(t, w.s, w.solo.TenantID), madeAt(t, w.s, w.mate.TenantID)
	p, err := goose.NewProvider(dialect, owner, fsys)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.DownTo(ctx, 41); err != nil {
		t.Fatal(err)
	}
	if err := Migrate(ctx, owner); err != nil {
		t.Fatal(err)
	}
	want := []PlanEnd{
		{TenantID: w.solo.TenantID, Made: soloMade, Since: ms(fNow), Gone: ms(fNow), Records: []string{`sub "solo"`}},
		{TenantID: w.mate.TenantID, Made: teamMade, Since: ms(fNow + 2), Records: []string{"sub_team"}},
	}
	if es := wishless(planEnds(t, w.s, fNow+3)); !reflect.DeepEqual(es, want) {
		t.Fatalf("plans to end = %+v, want %+v", es, want)
	}
	for tenant, want := range map[int64]bool{unsold.TenantID: true, w.other.TenantID: false, SelfHostTenant: false} {
		if _, left, err := w.s.EndReportedPlan(ctx, tenant, "", fNow+3); err != nil || left != want {
			t.Errorf("tenant %d was left = %v, %v; want %v", tenant, left, err, want)
		}
	}
	// A tenant older than this may have opened a checkout nobody wrote down: it is marked as it goes.
	if _, err := w.s.DeleteOwnAccount(ctx, "workos", "user_other", fNow+4); err != nil {
		t.Fatal(err)
	}
	if _, left, err := w.s.EndReportedPlan(ctx, w.other.TenantID, "", fNow+4); err != nil || !left {
		t.Errorf("the tenant older than the migration was left = %v, %v", left, err)
	}
	if n := count(t, w.db, `SELECT COUNT(*) FROM tenants WHERE id = 1 AND checkout IS NULL`); n != 1 {
		t.Error("the self-host tenant was changed")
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
	if _, _, err := w.s.EndReportedPlan(ctx, w.solo.TenantID, "sub_second", fNow+1); err != nil {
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

// One removed long after its plan ended has it
// ended at the service too: a paused subscription is an ended plan for us and can resume.
func TestPlanEndOfAPlanThatIsOver(t *testing.T) {
	w := forgetWorld(t)
	ctx := t.Context()
	if _, _, err := w.s.SetPlan(ctx, w.solo.TenantID, Plan{Plan: PlanEnded, Status: StatusPaused, Record: "sub_paused"}, fNow); err != nil {
		t.Fatal(err)
	}
	st, err := w.s.TenantPlan(ctx, w.solo.TenantID, fNow)
	if err != nil {
		t.Fatal(err)
	}
	gone := st.EndedAt + EndedRemovalDays*day
	if err := warnAll(w.s, w.solo.TenantID, st.EndedAt, 3, gone-EndedNoticeDays*day); err != nil {
		t.Fatal(err)
	}
	if _, err := w.s.RemoveEndedTenant(ctx, w.solo.TenantID, st.EndedAt, gone); err != nil {
		t.Fatal(err)
	}
	if es := planEnds(t, w.s, gone); len(es) != 1 || es[0].Gone == 0 || !slices.Equal(es[0].Records, []string{"sub_paused"}) {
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
	if err := w.s.KeepCheckout(ctx, last.TenantID, "opened"); err != nil {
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
	if _, left, err := w.s.EndReportedPlan(ctx, next.TenantID, "sub_next", fDue); err != nil || left {
		t.Fatalf("the new tenant was left: %v, %v", left, err)
	}
}
