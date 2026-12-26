package store

import (
	"context"
	"errors"
	"testing"
)

// warnAll records that warning n reached everyone in the tenant at at.
func warnAll(s *Store, tenant, end int64, n int, at int64) error {
	to, _, err := s.PlanReaders(context.Background(), tenant)
	for _, r := range to {
		err = errors.Join(err, s.PlanWarned(context.Background(), tenant, end, n, r.ID, at))
	}
	return err
}

// The rule at the moment of deletion: everyone in the team then was told of it EndedNoticeDays
// before, but for an address that takes no email, and one that refuses it past the time given for
// that (MAI-453).
func TestDeletionNeedsEveryMemberWarned(t *testing.T) {
	const due = EndedRemovalDays // days from the plan's end
	type world struct {
		fworld
		end int64
	}
	in := func(t *testing.T, sub string, w world, d int64) {
		t.Helper()
		if _, err := w.s.SignInIdentity(t.Context(), identity(sub, sub+"@example.com", "org_team"), w.end+d*day, nil); err != nil {
			t.Fatal(err)
		}
	}
	out := func(t *testing.T, sub string, w world, d int64) {
		t.Helper()
		if _, err := w.s.ForgetIdentity(t.Context(), "workos", sub, w.end+d*day); err != nil {
			t.Fatal(err)
		}
	}
	told := func(t *testing.T, w world, who User, n int, d int64) {
		t.Helper()
		if err := w.s.PlanWarned(t.Context(), who.TenantID, w.end, n, who.ID, w.end+d*day); err != nil {
			t.Fatal(err)
		}
	}
	refused := func(t *testing.T, w world, email string, lasting bool, d int64) {
		t.Helper()
		if err := w.s.PlanWarningRefused(t.Context(), w.leaver.TenantID, w.end, 3, w.leaver.ID, email, lasting, w.end+d*day); err != nil {
			t.Fatal(err)
		}
	}
	const leaver = "leaver@example.com"
	for _, c := range []struct {
		name string
		do   func(t *testing.T, w world)
		from int64 // the first day it may be deleted, in days from the end; 0 for never
	}{
		{"nobody told", func(*testing.T, world) {}, 0},
		{"both told", func(t *testing.T, w world) { told(t, w, w.mate, 3, 83); told(t, w, w.leaver, 3, 83) }, due},
		{"one told later", func(t *testing.T, w world) { told(t, w, w.mate, 3, 83); told(t, w, w.leaver, 3, 86) }, 93},
		{"told twice, the first counts", func(t *testing.T, w world) {
			told(t, w, w.mate, 3, 83)
			told(t, w, w.leaver, 3, 83)
			told(t, w, w.leaver, 3, 88)
		}, due},
		{"one not told", func(t *testing.T, w world) { told(t, w, w.mate, 3, 83) }, 0},
		{"one told only of the passwords", func(t *testing.T, w world) { told(t, w, w.mate, 3, 83); told(t, w, w.leaver, 2, 23) }, 0},
		{"the one not told is gone", func(t *testing.T, w world) { told(t, w, w.mate, 3, 83); out(t, "user_leaver", w, 84) }, due},
		{"and back", func(t *testing.T, w world) {
			told(t, w, w.mate, 3, 83)
			out(t, "user_leaver", w, 84)
			in(t, "user_leaver", w, 85)
		}, 0},
		{"one told leaves and is back", func(t *testing.T, w world) {
			told(t, w, w.mate, 3, 83)
			told(t, w, w.leaver, 3, 83)
			out(t, "user_leaver", w, 84)
			in(t, "user_leaver", w, 85)
		}, due},
		{"both told leave, and one is back", func(t *testing.T, w world) {
			told(t, w, w.mate, 3, 83)
			told(t, w, w.leaver, 3, 83)
			out(t, "user_leaver", w, 84)
			out(t, "user_mate", w, 84)
			in(t, "user_leaver", w, 85)
		}, 0},
		{"and both are", func(t *testing.T, w world) {
			told(t, w, w.mate, 3, 83)
			told(t, w, w.leaver, 3, 83)
			out(t, "user_leaver", w, 84)
			out(t, "user_mate", w, 84)
			in(t, "user_leaver", w, 85)
			told(t, w, w.leaver, 3, 85)
			in(t, "user_mate", w, 86)
		}, 0},
		{"a new person", func(t *testing.T, w world) {
			told(t, w, w.mate, 3, 83)
			told(t, w, w.leaver, 3, 83)
			in(t, "user_new", w, 85)
		}, 0},
		{"one address takes no email", func(t *testing.T, w world) { told(t, w, w.mate, 3, 83); refused(t, w, leaver, true, 83) }, due},
		{"they have another address since", func(t *testing.T, w world) {
			told(t, w, w.mate, 3, 83)
			refused(t, w, leaver, true, 83)
			in(t, "user_leaver", w, 84)
		}, 0},
		{"that refusal is of the address before", func(t *testing.T, w world) {
			told(t, w, w.mate, 3, 83)
			refused(t, w, "old@example.com", true, 83)
		}, 0},
		{"no address takes email", func(t *testing.T, w world) { refused(t, w, leaver, true, 83); out(t, "user_mate", w, 84) }, 0},
		{"one refuses it for the moment", func(t *testing.T, w world) {
			told(t, w, w.mate, 3, 83)
			for d := int64(83); d < 104; d++ {
				refused(t, w, leaver, false, d)
			}
		}, due + RefusedNoticeDays},
		{"the same, first tried late", func(t *testing.T, w world) { told(t, w, w.mate, 3, 83); refused(t, w, leaver, false, 88) }, 95 + RefusedNoticeDays},
		{"refused, then taken", func(t *testing.T, w world) {
			told(t, w, w.mate, 3, 83)
			refused(t, w, leaver, false, 83)
			told(t, w, w.leaver, 3, 100)
		}, 107},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := world{fworld: forgetWorld(t)}
			w.end = teamEnd(t, w.fworld)
			c.do(t, w)
			remove := func(at int64) error {
				_, err := w.s.RemoveEndedTenant(t.Context(), w.leaver.TenantID, w.end, at)
				return err
			}
			if c.from == 0 {
				if err := remove(w.end + 400*day); !errors.Is(err, ErrNotWarned) {
					t.Errorf("removed long after = %v, want ErrNotWarned", err)
				}
				return
			}
			if err := remove(w.end + c.from*day - 1); !errors.Is(err, ErrNotWarned) && !errors.Is(err, ErrPlanNotEnded) {
				t.Errorf("a second before day %d = %v, want it refused", c.from, err)
			}
			if err := remove(w.end + c.from*day); err != nil {
				t.Errorf("on day %d: %v", c.from, err)
			}
		})
	}
}

// What is known of a person goes with them, and is not written after: their id may be another's.
func TestPlanNoticeGoesWithThePerson(t *testing.T) {
	w := forgetWorld(t)
	s, ctx, team := w.s, t.Context(), w.leaver.TenantID
	end := teamEnd(t, w)
	if err := warnAll(s, team, end, 1, end); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ForgetIdentity(ctx, "workos", "user_leaver", end); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RemoveForgotten(ctx, w.leaver.ID, end+ForgetDays*day); err != nil {
		t.Fatal(err)
	}
	if err := s.PlanWarned(ctx, team, end, 1, w.leaver.ID, end+ForgetDays*day); err != nil {
		t.Fatal(err)
	}
	if got, err := s.PlanNotices(ctx, team, end); err != nil || len(got) != 1 || got[w.mate.ID].Warning != 1 {
		t.Errorf("notices = %v, %v; want the teammate's alone", got, err)
	}
}

// A warning about a plan that ended before says nothing of the one that ended since.
func TestPlanNoticeIsOfOneEnd(t *testing.T) {
	w := forgetWorld(t)
	s, ctx, team := w.s, t.Context(), w.leaver.TenantID
	end := teamEnd(t, w)
	if err := warnAll(s, team, end, 3, end+83*day); err != nil {
		t.Fatal(err)
	}
	again := end + 100*day
	for _, p := range []Plan{{Plan: PlanPersonal, Status: StatusActive}, {Plan: PlanEnded}} {
		if _, _, err := s.SetPlan(ctx, team, p, again); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.RemoveEndedTenant(ctx, team, again, again+EndedRemovalDays*day); !errors.Is(err, ErrNotWarned) {
		t.Errorf("removed after the second end = %v, want ErrNotWarned", err)
	}
	if err := warnAll(s, team, again, 3, again+83*day); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RemoveEndedTenant(ctx, team, again, again+EndedRemovalDays*day); err != nil {
		t.Errorf("once warned of it: %v", err)
	}
}

// The days named to the team are those of the deletions: never one for secrets that are gone, nor one
// that has passed (MAI-447).
func TestDeletionsAreOnTheirRealDays(t *testing.T) {
	type days struct {
		gone             bool
		secrets, removed int64 // in days from the end; 0: none known
	}
	warn := func(t *testing.T, w fworld, end int64, n int, d int64) {
		t.Helper()
		if err := warnAll(w.s, w.leaver.TenantID, end, n, end+d*day); err != nil {
			t.Fatal(err)
		}
	}
	told := func(t *testing.T, w fworld, end int64, n int, d int64) { // the teammate alone
		t.Helper()
		if err := w.s.PlanWarned(t.Context(), w.mate.TenantID, end, n, w.mate.ID, end+d*day); err != nil {
			t.Fatal(err)
		}
	}
	refused := func(t *testing.T, w fworld, end int64, n int, d int64) { // by the other's address, for the moment
		t.Helper()
		if err := w.s.PlanWarningRefused(t.Context(), w.leaver.TenantID, end, n, w.leaver.ID, w.leaver.Email, false, end+d*day); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		name string
		do   func(t *testing.T, w fworld, end int64)
		at   int64
		want days
	}{
		{"just ended", func(*testing.T, fworld, int64) {}, 0, days{false, 30, 90}},
		{"warned in time", func(t *testing.T, w fworld, end int64) { warn(t, w, end, 2, 23) }, 25, days{false, 30, 90}},
		{"not warned yet, days late", func(*testing.T, fworld, int64) {}, 28, days{false, 35, 90}},
		{"warned late", func(t *testing.T, w fworld, end int64) { warn(t, w, end, 2, 28) }, 31, days{false, 35, 90}},
		{"their day has come", func(t *testing.T, w fworld, end int64) { warn(t, w, end, 2, 23) }, 31, days{false, 31, 90}},
		{"the last warning late, the secrets still there", func(t *testing.T, w fworld, end int64) { warn(t, w, end, 3, 88) }, 89, days{false, 95, 95}},
		{"one address refuses it for the moment, just now", func(t *testing.T, w fworld, end int64) { told(t, w, end, 2, 23); refused(t, w, end, 2, 23) }, 23, days{false, 30, 90}},
		{"the same, a day later", func(t *testing.T, w fworld, end int64) {
			told(t, w, end, 2, 23)
			refused(t, w, end, 2, 23)
			refused(t, w, end, 2, 24)
		}, 24, days{false, 31, 90}},
		{"the same, near the end of the wait for it", func(t *testing.T, w fworld, end int64) {
			told(t, w, end, 2, 23)
			refused(t, w, end, 2, 23)
			refused(t, w, end, 2, 43)
		}, 43, days{false, 30 + RefusedNoticeDays, 90}},
		{"nobody could be warned", func(t *testing.T, w fworld, end int64) {
			for _, u := range []User{w.mate, w.leaver} {
				if err := w.s.PlanWarningRefused(t.Context(), u.TenantID, end, 2, u.ID, u.Email, true, end+23*day); err != nil {
					t.Fatal(err)
				}
			}
		}, 24, days{}},
		{"gone with the last sign-in", func(t *testing.T, w fworld, end int64) {
			for _, sub := range []string{"user_mate", "user_leaver"} {
				if _, err := w.s.ForgetIdentity(t.Context(), "workos", sub, end-day); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := w.db.ExecContext(t.Context(), `UPDATE accounts SET secret_enc = ? WHERE id = ?`, []byte{}, w.mateBox); err != nil {
				t.Fatal(err)
			}
			if _, err := w.s.SignInIdentity(t.Context(), identity("user_mate", "mate@example.com", "org_team"), end, nil); err != nil {
				t.Fatal(err)
			}
		}, 5, days{true, 0, 90}},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := forgetWorld(t)
			end := teamEnd(t, w)
			c.do(t, w, end)
			got, err := w.s.Deletions(t.Context(), w.leaver.TenantID, end+c.at*day)
			on := func(d int64) int64 {
				if d == 0 {
					return 0
				}
				return end + d*day
			}
			if want := (Deletions{SecretsDeleted: c.want.gone, SecretsAt: on(c.want.secrets), RemovedAt: on(c.want.removed)}); err != nil || got != want {
				t.Errorf("Deletions = %+v, %v; want %+v (the plan ended at %d)", got, err, want, end)
			}
		})
	}
	// One address refuses the warning for the moment and takes it days later, or never: on no day until
	// the deletion is a later one named than it is made on.
	for _, c := range []struct {
		name            string
		n               int
		first, takes    int64 // the day it is refused first, and taken; 0: never
		planned, really int64
	}{
		{"the passwords, taken a day later", 2, 23, 24, EndedSecretsDays, 31},
		{"the passwords, taken in the last days", 2, 23, 40, EndedSecretsDays, 47},
		{"the passwords, never taken", 2, 23, 0, EndedSecretsDays, EndedSecretsDays + RefusedNoticeDays},
		{"everything, taken a day later", 3, 83, 84, EndedRemovalDays, 91},
		{"everything, never taken", 3, 83, 0, EndedRemovalDays, EndedRemovalDays + RefusedNoticeDays},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := forgetWorld(t)
			end := teamEnd(t, w)
			team := w.leaver.TenantID
			if c.n == 3 {
				warn(t, w, end, 2, 23)
				if _, err := w.s.DeleteTenantSecrets(t.Context(), team, end, end+EndedSecretsDays*day); err != nil {
					t.Fatal(err)
				}
			}
			told(t, w, end, c.n, c.first)
			for d := c.first; d <= c.really; d++ {
				if d == c.takes {
					warn(t, w, end, c.n, d)
				} else if c.takes == 0 || d < c.takes {
					refused(t, w, end, c.n, d)
				}
				got, err := w.s.Deletions(t.Context(), team, end+d*day)
				named := got.SecretsAt
				if c.n == 3 {
					named = got.RemovedAt
				}
				if err != nil || named < end+max(c.planned, d)*day || named > end+c.really*day {
					t.Errorf("on day %d day %d is named, %v; want %d to %d", d, (named-end)/day, err, max(c.planned, d), c.really)
				}
				if c.n == 2 {
					_, err = w.s.DeleteTenantSecrets(t.Context(), team, end, end+d*day)
				} else {
					_, err = w.s.RemoveEndedTenant(t.Context(), team, end, end+d*day)
				}
				if made := err == nil; made != (d == c.really) {
					t.Fatalf("on day %d the deletion = %v; want it made on day %d", d, err, c.really)
				}
			}
		})
	}
	w := forgetWorld(t)
	if got, err := w.s.Deletions(t.Context(), w.leaver.TenantID, 100); err != nil || got != (Deletions{}) {
		t.Errorf("while the trial runs = %+v, %v; want nothing", got, err)
	}
}
