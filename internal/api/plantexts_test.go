package api

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/TurtleByte-IN/mailrules/ext"
	"github.com/TurtleByte-IN/mailrules/internal/events"
	"github.com/TurtleByte-IN/mailrules/internal/store"
)

// Each role reads what it can do about the plan: only an Owner can buy, so everyone else is told
// whom to ask (MAI-403).

// onSeats puts the team on seats of the Team plan, with status.
func (w teamWorld) onSeats(t *testing.T, seats int, status string) {
	t.Helper()
	if _, _, err := w.owner.st.SetPlan(t.Context(), w.tenant, store.Plan{Plan: store.PlanTeam, Interval: store.IntervalMonth,
		Status: status, Record: "sub_t", Seats: seats}, w.owner.ck.t.Unix()); err != nil {
		t.Fatal(err)
	}
}

// mailboxes connects the Owner's mailboxes from the one numbered from to the one numbered to.
func (w teamWorld) mailboxes(t *testing.T, from, to int) {
	t.Helper()
	for i := from; i <= to; i++ {
		if _, err := w.owner.st.CreateAccount(t.Context(), store.Account{UserID: w.ids["owner"], Label: "x", Preset: "generic", Host: "h", Port: 993,
			TLSMode: "implicit", Username: fmt.Sprintf("m%d@example.test", i)}, "pw"); err != nil {
			t.Fatal(err)
		}
	}
}

// refusedMailbox checks what e reads when every place is taken, on the wizard's two calls and in
// GET /api/limits, and what a seat is said to give.
func refusedMailbox(t *testing.T, e *env, want string, gives any) {
	t.Helper()
	for _, path := range []string{"/api/accounts/test", "/api/accounts"} {
		if r := e.do(http.MethodPost, path, accountBody); r.status != http.StatusConflict || r.body.Error.Code != "mailbox_limit" || r.body.Error.Message != want {
			t.Errorf("POST %s = %d %s, want %q", path, r.status, r.raw, want)
		}
	}
	got := e.call(http.MethodGet, "/api/limits", "", http.StatusOK)
	conform(t, e.doc, "Limits", got)
	if mb := got["mailboxes"].(map[string]any); mb["refusal"] != want || mb["seat_gives"] != gives {
		t.Errorf("GET /api/limits mailboxes = %v, want %q and a seat to give %v", mb, want, gives)
	}
}

func TestMailboxLimitByRole(t *testing.T) {
	w := newTeamWorldOf(t, sixSeatModules) // 2 mailboxes a seat
	w.onSeats(t, 3, store.StatusActive)
	w.mailboxes(t, 1, 6)
	const full = "Your plan allows 6 mailboxes, and 6 are connected already. "
	const ask = "Ask an Owner of your team for more room, or remove a mailbox of your own first."
	refusedMailbox(t, w.owner, full+"Add a seat on Plan and billing for 2 more, or remove a mailbox first.", float64(2))
	refusedMailbox(t, w.admin, full+ask, nil)
	refusedMailbox(t, w.member, full+ask, nil)

	// No seat can be bought while a payment is due, and none is offered that makes no room.
	w.onSeats(t, 3, store.StatusPastDue)
	refusedMailbox(t, w.owner, full+"Remove one to connect another.", nil)
	w.onSeats(t, 3, store.StatusActive)
	w.mailboxes(t, 7, 8)
	refusedMailbox(t, w.owner, "Your plan allows 6 mailboxes, and 8 are connected already. Remove one to connect another.", nil)

	// The most seats the plan sells.
	w.onSeats(t, 6, store.StatusActive)
	w.mailboxes(t, 9, 12)
	const most = "Your plan allows 12 mailboxes, and 12 are connected already. "
	refusedMailbox(t, w.owner, most+"Remove one first, or write to support@mailrules.app for more.", nil)
	refusedMailbox(t, w.admin, most+ask, nil)
}

// What can be bought is said to every role, for the screens' words; the way to buy it only to an Owner.
func TestLimitsSayWhatAnOwnerCanBuy(t *testing.T) {
	w := newTeamWorldOf(t, func(ft *fakeTeam, fb *fakeBilling) []ext.Module {
		ms := sixSeatModules(ft, fb)
		ms[1].Billing.Plans[store.PlanPersonal] = termsGiving("Personal", ext.Limits{Mailboxes: 1, AIEmails: 50, Seats: 1})
		return ms
	})
	check := func(what string, more, upgrade any, due bool) {
		t.Helper()
		for _, e := range []*env{w.owner, w.admin, w.member} {
			got := e.call(http.MethodGet, "/api/limits", "", http.StatusOK)
			conform(t, e.doc, "Limits", got)
			want := upgrade
			if e != w.owner {
				want = nil
			}
			if got["more"] != more || got["upgrade_url"] != want || got["payment_due"] != due {
				t.Errorf("%s: more %v, upgrade_url %v, payment_due %v; want %v, %v and %v", what, got["more"], got["upgrade_url"], got["payment_due"], more, want, due)
			}
		}
	}
	w.onSeats(t, 3, store.StatusActive)
	check("a Team that can add seats", "seats", nil, false)
	w.onSeats(t, 3, store.StatusPastDue) // nothing can be bought until it is paid (MAI-464)
	check("one whose payment is due", nil, nil, true)
	w.onSeats(t, 6, store.StatusActive)
	check("one with the most seats", nil, nil, false)
	w.onSeats(t, 6, store.StatusPastDue)
	check("one with the most seats whose payment is due", nil, nil, false)
	for status, due := range map[string]bool{store.StatusActive: false, store.StatusPastDue: true} {
		if _, _, err := w.owner.st.SetPlan(t.Context(), w.tenant, store.Plan{Plan: store.PlanPersonal, Interval: store.IntervalMonth,
			Status: status, Record: "sub_t"}, w.owner.ck.t.Unix()); err != nil {
			t.Fatal(err)
		}
		if due {
			check("Personal whose payment is due", nil, nil, true)
		} else {
			check("Personal", "plan", "#/plan", false)
		}
	}
}

func TestPlanEndedByRole(t *testing.T) {
	w := newTeamWorldOf(t, func(ft *fakeTeam, fb *fakeBilling) []ext.Module {
		return append(teamModules(ft, fb), oneClickModule())
	})
	if _, _, err := w.owner.st.SetPlan(t.Context(), w.tenant, store.Plan{Plan: store.PlanEnded, Record: "sub_t"}, w.owner.ck.t.Unix()); err != nil {
		t.Fatal(err)
	}
	const ask = "Your plan has ended, so MailRules sorts nothing and nothing can be changed. Ask an Owner of your team to subscribe."
	for _, c := range []struct {
		who  string
		e    *env
		want string
	}{{"owner", w.owner, ext.ErrPlanEnded.Error()}, {"admin", w.admin, ask}, {"member", w.member, ask}} {
		if r := c.e.do(http.MethodPost, "/api/accounts", accountBody); r.status != http.StatusForbidden || r.body.Error.Code != "plan_ended" || r.body.Error.Message != c.want {
			t.Errorf("%s = %d %s, want %q", c.who, r.status, r.raw, c.want)
		}
		if r := c.e.do(http.MethodGet, "/api/oneclick/connect?provider=outlook&address=jo@outlook.test&secret=s", ""); !strings.Contains(string(r.raw), c.want) {
			t.Errorf("one-click as %s = %d %s, want %q", c.who, r.status, r.raw, c.want)
		}
	}
	if err := (endedAskOwner{}); !errors.Is(err, ext.ErrPlanEnded) {
		t.Error("a module cannot tell the text for an Admin or Member from other errors")
	}
}

func TestPlanRequiredByRole(t *testing.T) {
	w := newTeamWorldOf(t, func(ft *fakeTeam, fb *fakeBilling) []ext.Module {
		ms := teamModules(ft, fb)
		for _, p := range []string{store.PlanPro, store.PlanTeam} {
			terms := ms[1].Billing.Plans[p]
			terms.Features = append(terms.Features, "draft_replies", "suggest")
			ms[1].Billing.Plans[p] = terms
		}
		suggest := ext.Module{Name: "suggest", Routes: func(ext.Host) []ext.Route {
			return []ext.Route{{Method: http.MethodPost, Path: "/api/rules/suggest", Handler: func(http.ResponseWriter, *http.Request) {}}}
		}}
		return append(ms, drafter(), suggest)
	})
	w.owner.call(http.MethodPost, "/api/rules/import", rulesYAML, http.StatusOK)
	rule := fmt.Sprintf("/api/rules/%d", id(w.owner.call(http.MethodGet, "/api/rules", "", http.StatusOK)["items"].([]any)[0].(map[string]any)["id"]))
	onPersonal := func(status string) {
		t.Helper()
		if _, _, err := w.owner.st.SetPlan(t.Context(), w.tenant, store.Plan{Plan: store.PlanPersonal, Interval: store.IntervalMonth,
			Status: status, Record: "sub_t"}, w.owner.ck.t.Unix()); err != nil {
			t.Fatal(err)
		}
	}
	const drafts, choose = "Draft replies is part of Pro and Team. ", "Choose it on Plan and billing to use it."
	const suggest, ask = "Suggest from my mail is part of Pro and Team. ", "Ask an Owner of your team to choose it on Plan and billing."
	const payFirst = "Your last payment failed, so your plan can't be changed yet. Update the payment method on Plan and billing, then choose it there to use it."
	const askFirst = "The last payment for your team's plan failed, so the plan can't be changed yet. Ask an Owner of your team to update the payment method, then to choose it on Plan and billing."
	for _, c := range []struct {
		who                string
		e                  *env
		method, path, body string
		want, due          string // and while a payment is due (MAI-464)
	}{
		{"owner", w.owner, http.MethodPatch, rule, draftOn, drafts + choose, drafts + payFirst},
		{"admin", w.admin, http.MethodPatch, rule, draftOn, drafts + ask, drafts + askFirst},
		{"owner", w.owner, http.MethodPost, "/api/rules/suggest", `{}`, suggest + choose, suggest + payFirst},
		{"admin", w.admin, http.MethodPost, "/api/rules/suggest", `{}`, suggest + ask, suggest + askFirst},
		{"member", w.member, http.MethodPost, "/api/rules/suggest", `{}`, suggest + ask, suggest + askFirst}, // a Member cannot change shared rules
	} {
		onPersonal(store.StatusPastDue)
		if r := c.e.do(c.method, c.path, c.body); r.status != http.StatusForbidden || r.body.Error.Code != "plan_required" || r.body.Error.Message != c.due {
			t.Errorf("%s, a payment due = %d %s, want %q", c.who, r.status, r.raw, c.due)
		}
		onPersonal(store.StatusActive)
		if r := c.e.do(c.method, c.path, c.body); r.status != http.StatusForbidden || r.body.Error.Code != "plan_required" || r.body.Error.Message != c.want {
			t.Errorf("%s = %d %s, want %q", c.who, r.status, r.raw, c.want)
		}
	}
}

// On a plan that sells no seats, an invitation past them is refused; only an Owner can add some.
func TestSeatLimitByRole(t *testing.T) {
	w := newTeamWorldOf(t, func(ft *fakeTeam, fb *fakeBilling) []ext.Module {
		ms := teamModules(ft, fb)
		pro := termsGiving("Pro", ext.Limits{Mailboxes: 3, AIEmails: 100, Seats: 3}, "team")
		ms[1].Billing.Plans[store.PlanPro] = pro
		return ms
	})
	if _, _, err := w.owner.st.SetPlan(t.Context(), w.tenant, store.Plan{Plan: store.PlanPro, Interval: store.IntervalMonth,
		Status: store.StatusActive, Record: "sub_t"}, w.owner.ck.t.Unix()); err != nil {
		t.Fatal(err)
	}
	const full = "Your plan has 3 seats, and all of them are taken by members and invitations waiting. "
	for e, want := range map[*env]string{
		w.owner: full + "Add seats on Plan and billing, or revoke an invitation or remove a member first.",
		w.admin: full + "Ask an Owner of your team to add seats, or revoke an invitation or remove a member first.",
	} {
		if r := e.do(http.MethodPost, "/api/invitations", `{"email":"next@team.test","role":"member"}`); r.status != http.StatusConflict || r.body.Error.Code != "seat_limit" || r.body.Error.Message != want {
			t.Errorf("invitation = %d %s, want %q", r.status, r.raw, want)
		}
	}
}

// What the billing service refuses clearly is told with what helps, to each role (MAI-414).
func TestBillingRefusalsByRole(t *testing.T) {
	w := newSeatWorld(t)
	const often = "Your team's plan was changed too many times in a short while, so no seat could be added and nobody was invited. Try again in an hour. If that doesn't work, try again tomorrow."
	const unsold = "Your team's plan has no free seat, and more can't be added automatically, so nobody was invited. Write to support@mailrules.app to add seats."
	for _, c := range []struct {
		err          error
		code         string
		owner, admin string
		change       string // to an Owner who changes the seats
	}{
		{ext.ErrChargeLimit, "charge_limit", often, often,
			"Your plan was changed too many times in a short while, so this change was not made. Try again in an hour. If that doesn't work, try again tomorrow."},
		{ext.ErrNoPaymentMethod, "no_payment_method",
			"Your plan has no payment method, so no seat could be added and nobody was invited. Add one in Manage billing, then try again.",
			"Your team's plan has no payment method, so no seat could be added and nobody was invited. Ask an Owner to add one in Manage billing, then try again.",
			"Your plan has no payment method, so this change was not made. Add one in Manage billing, then try again."},
		{ext.ErrSeatsNotSold, "seats_not_sold", unsold, unsold, ""},
	} {
		w.svc.set(func(s *seatService) { s.err = fmt.Errorf("billing: %w", c.err) })
		for e, want := range map[*env]string{w.owner: c.owner, w.admin: c.admin} {
			if r := e.do(http.MethodPost, "/api/invitations", `{"email":"next@team.test","role":"member"}`); r.status != http.StatusConflict || r.body.Error.Code != c.code || r.body.Error.Message != want {
				t.Errorf("%v: invitation = %d %s, want %s %q", c.err, r.status, r.raw, c.code, want)
			}
		}
		if n := w.people(t); n != 3 {
			t.Errorf("%v: %d people after the refusals, want 3", c.err, n)
		}
		if c.change == "" {
			continue
		}
		if r := w.switchTo(`{"plan":"team","interval":"month","seats":5}`); r.status != http.StatusConflict || r.body.Error.Code != c.code || r.body.Error.Message != c.change {
			t.Errorf("%v: change = %d %s, want %s %q", c.err, r.status, r.raw, c.code, c.change)
		}
	}
}

// A mailbox whose secret went after the plan ended says so to each reader by the role they have now:
// also one that stopped before this was told by role, whose stored text is an Owner's (MAI-403).
func TestDeletedSecretStatusByRole(t *testing.T) {
	w := newTeamWorld(t)
	st, ctx := w.owner.st, t.Context()
	w.mailboxes(t, 1, 2)
	accounts, err := st.TenantAccounts(ctx, w.tenant)
	if err != nil || len(accounts) != 2 {
		t.Fatalf("accounts = %v, %v", accounts, err)
	}
	const password, signIn = "Your MailRules plan ended, so this mailbox's password was deleted. ", "Your MailRules plan ended, so this mailbox's sign-in was deleted. "
	stored := []string{password + "Subscribe on Plan and billing, then enter a new app password to sort again.",
		signIn + "Subscribe on Plan and billing, then reconnect to sort again."}
	asks := []string{password + "Ask an Owner of your team to subscribe, then enter a new app password to sort again.",
		signIn + "Ask an Owner of your team to subscribe, then reconnect to sort again."}
	for i, a := range accounts {
		if err := errors.Join(st.SetAccountShared(ctx, a.ID, true), st.SetAccountStatus(ctx, a.ID, "auth_failed", stored[i], w.owner.ck.t.Unix())); err != nil {
			t.Fatal(err)
		}
	}
	reads := func(who string, e *env, want []string) {
		t.Helper()
		for _, path := range []string{"/api/accounts", "/api/stats/summary"} {
			got := e.call(http.MethodGet, path, "", http.StatusOK)
			list, _ := got["items"].([]any)
			if list == nil {
				list = got["accounts"].([]any)
			}
			if len(list) != 2 {
				t.Fatalf("%s: GET %s has %d mailboxes, want 2", who, path, len(list))
			}
			for i, a := range list {
				if said := a.(map[string]any)["last_error"]; said != want[i] {
					t.Errorf("%s: GET %s = %q, want %q", who, path, said, want[i])
				}
				if ended := a.(map[string]any)["plan_ended"]; path == "/api/accounts" && ended != strings.HasPrefix(want[i], "Your MailRules plan ended") {
					t.Errorf("%s: plan_ended = %v beside %q", who, ended, want[i])
				}
			}
		}
	}
	reads("the owner", w.owner, stored)
	reads("the admin", w.admin, asks)
	reads("the member", w.member, asks)

	// An event sent on a stream that was open before the role changed.
	s := &server{store: st}
	event := func(who string) string {
		return s.eventData(ctx, store.Viewer{UserID: w.ids[who], TenantID: w.tenant}, events.Event{Data: store.Account{ID: accounts[0].ID, LastError: stored[0]}}).(accountJSON).LastError
	}
	if got := event("admin"); got != asks[0] {
		t.Errorf("event to the admin = %q", got)
	}
	if err := st.SetRole(ctx, w.tenant, w.ids["owner"], w.ids["admin"], store.RoleOwner, w.owner.ck.t.Unix()); err != nil {
		t.Fatal(err)
	}
	reads("the admin made an owner", w.admin, stored)
	if got := event("admin"); got != stored[0] {
		t.Errorf("event to the admin made an owner = %q", got)
	}
	if err := st.SetRole(ctx, w.tenant, w.ids["admin"], w.ids["owner"], store.RoleMember, w.owner.ck.t.Unix()); err != nil {
		t.Fatal(err)
	}
	reads("the owner made a member", w.owner, asks)

	// Any other error reads the same to all.
	if err := st.SetAccountStatus(ctx, accounts[0].ID, "auth_failed", "login refused", w.owner.ck.t.Unix()); err != nil {
		t.Fatal(err)
	}
	reads("the member, another error", w.member, []string{"login refused", asks[1]})
}
