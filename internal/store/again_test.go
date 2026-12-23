package store

import (
	"errors"
	"maps"
	"testing"

	"github.com/TurtleByte-IN/mailrules/internal/mail"
)

// DecideAgain takes the emails given up on because the model failed, and no other: not one
// an action was tried on, one the person answered, or one its mailbox cannot decide now, and
// none of a mailbox the person does not see.
func TestDecideAgain(t *testing.T) {
	w := twoTenants(t)
	s, ctx := w.s, t.Context()
	for _, a := range []Account{w.aPriv, w.aShared, w.bAcct} {
		if err := s.SetAccountStatus(ctx, a.ID, "live", "", 1); err != nil {
			t.Fatal(err)
		}
	}
	uid := uint32(0)
	add := func(a Account, state string, failed ...bool) int64 {
		t.Helper()
		uid++
		m, _, err := s.IngestMessage(ctx, mail.MsgRef{AccountID: a.ID, Folder: "INBOX", UIDValidity: 1, UID: uid}, 1000)
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range failed {
			if _, err := s.AddDecision(ctx, Decision{MessageID: m.ID, Stage: "none", CreatedAt: 1000, ModelFailed: f}, state); err != nil {
				t.Fatal(err)
			}
		}
		return m.ID
	}
	action := func(id int64, status string) {
		t.Helper()
		if _, err := s.InsertAction(ctx, Action{MessageID: id, AccountID: w.aPriv.ID, Kind: "move", Folder: "Food", Status: status, CreatedAt: 1000}); err != nil {
			t.Fatal(err)
		}
	}
	mine, shared, theirs := add(w.aPriv, StateReview, true), add(w.aShared, StateReview, true), add(w.bAcct, StateReview, true)
	dry := add(w.aPriv, StateReview, true)
	action(dry, ActionDryRun)
	var left []int64
	left = append(left, add(w.aPriv, StateReview, false)) // the model was unsure
	left = append(left, add(w.aPriv, StateReview, true, false))
	left = append(left, add(w.aPriv, StateActed, true))
	for _, status := range []string{ActionDone, ActionFailed, ActionUndone} {
		id := add(w.aPriv, StateReview, true)
		action(id, status)
		left = append(left, id)
	}
	answered := add(w.aPriv, StateReview, true)
	if _, err := s.AddCorrection(ctx, w.aTenant, w.aUser.ID, Correction{MessageID: answered, Example: "{}", CreatedAt: 1}, ""); err != nil {
		t.Fatal(err)
	}
	left = append(left, answered)

	count := func(v Viewer, want int) {
		t.Helper()
		if n, err := s.CountUndecided(ctx, v); n != want || err != nil {
			t.Errorf("CountUndecided(%+v) = %d, %v; want %d", v, n, err, want)
		}
	}
	take := func(v Viewer, want map[int64]int) {
		t.Helper()
		if got, err := s.DecideAgain(ctx, v, 2000); err != nil || !maps.Equal(got, want) {
			t.Errorf("DecideAgain(%+v) = %v, %v; want %v", v, got, err, want)
		}
	}
	count(w.aUser.Viewer(), 3)
	count(w.mate.Viewer(), 1)
	count(w.bUser.Viewer(), 1)

	// A mailbox that is not live keeps its emails in Needs review.
	if err := s.SetAccountStatus(ctx, w.aShared.ID, "paused", "", 1); err != nil {
		t.Fatal(err)
	}
	take(w.mate.Viewer(), map[int64]int{})
	if err := s.SetAccountStatus(ctx, w.aShared.ID, "live", "", 1); err != nil {
		t.Fatal(err)
	}
	take(w.mate.Viewer(), map[int64]int{w.aShared.ID: 1})
	take(w.aUser.Viewer(), map[int64]int{w.aPriv.ID: 2})
	take(w.aUser.Viewer(), map[int64]int{}) // asked twice

	for _, id := range []int64{mine, shared, dry} {
		if m, err := s.Message(ctx, id); err != nil || m.State != StateError || m.Attempts != 0 || m.NextAttemptAt != 2000 {
			t.Errorf("taken: %+v, %v", m, err)
		}
		if failed, err := s.ModelFailed(ctx, id); !failed || err != nil {
			t.Errorf("ModelFailed = %v, %v", failed, err)
		}
	}
	for _, id := range left {
		if m, err := s.Message(ctx, id); err != nil || m.State == StateError {
			t.Errorf("message %d was taken: %+v, %v", id, m, err)
		}
	}
	if m, err := s.Message(ctx, theirs); err != nil || m.State != StateReview {
		t.Errorf("another tenant's email: %+v, %v", m, err)
	}
	if due, err := s.DueMessage(ctx, w.aPriv.ID, 2000); err != nil || due.ID != mine {
		t.Errorf("due = %+v, %v", due, err)
	}
	if _, err := s.DueMessage(ctx, w.bAcct.ID, 2000); !errors.Is(err, ErrNotFound) {
		t.Errorf("due in another tenant: %v", err)
	}
}

// Migration 0037 finds the emails given up on before it by the reason the pipeline wrote.
func TestMigrateModelFailed(t *testing.T) {
	db := migratedTo(t, 36)
	ctx := t.Context()
	legacyUser(t, db)
	account := legacyAccount(t, db, 1)
	if _, err := db.ExecContext(ctx, `INSERT INTO messages (id, account_id, folder, uidvalidity, uid, created_at) VALUES (1, ?, 'INBOX', 1, 1, 100)`, account); err != nil {
		t.Fatal(err)
	}
	reasons := map[string]bool{
		"Gave up after 6 retries: decide: the decision model failed: primary decider clef: cloudflare: HTTP 401 Unauthorized": true,
		"Gave up after 1 retry: decide: the decision model failed: primary decider clef: cloudflare: HTTP 401 Unauthorized":   true,
		"Gave up after 6 retries: fetch: connection reset":                                                                    false,
		"Might be a newsletter": false,
	}
	for r := range reasons {
		if _, err := db.ExecContext(ctx, `INSERT INTO decisions (message_id, stage, reason, created_at) VALUES (1, 'none', ?, 100)`, r); err != nil {
			t.Fatal(err)
		}
	}
	if err := Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	ds, err := New(db).MessageDecisions(ctx, 1)
	if err != nil || len(ds) != len(reasons) {
		t.Fatalf("decisions = %+v, %v", ds, err)
	}
	for _, d := range ds {
		if d.ModelFailed != reasons[d.Reason] {
			t.Errorf("%q: model failed %v", d.Reason, d.ModelFailed)
		}
	}
}
