package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/TurtleByte-IN/mailrules/ext"
	"github.com/TurtleByte-IN/mailrules/internal/store"
)

// fakeBilling is the billing service a test's module talks to: it records what it was asked.
type fakeBilling struct {
	checkouts []ext.CheckoutRequest
	changes   []string         // "tenant record plan interval [seats] [sso]"; sso: the company sign-in add-on is kept
	seatsOnly []ext.SeatChange // of each change: which are of the seats alone
	addOns    []ext.CompanySignInChange
	closed    []ext.OpenCheckouts // whose unpaid checkouts were closed
	err       error
}

// termsGiving are the terms of a plan named name that give l and features.
func termsGiving(name string, l ext.Limits, features ...string) ext.PlanTerms {
	return ext.PlanTerms{Name: name, Prices: map[string]string{"month": "$1 a month", "year": "$10 a year"}, Includes: []string{name + " things"},
		Limits: l, Features: features}
}

// billingModule sells plans on fb with these terms. Its webhook route reports a plan as the
// billing service would (Host.SetPlan); its who route answers Host.Who.
func billingModule(fb *fakeBilling, plans map[string]ext.PlanTerms) ext.Module {
	return ext.Module{
		Name: "plans",
		Routes: func(h ext.Host) []ext.Route {
			return []ext.Route{
				{Method: http.MethodGet, Path: "/api/billing/checkout.js", Public: true, Handler: func(w http.ResponseWriter, _ *http.Request) {
					_, _ = w.Write([]byte("window.mailrulesCheckout = {open: (c, done) => done('closed')}"))
				}},
				{Method: http.MethodPost, Path: "/api/billing/webhook", Public: true, Webhook: true, Handler: func(w http.ResponseWriter, r *http.Request) {
					var in struct {
						Tenant                 int64
						Plan, Interval, Status string
						Record                 string
						PeriodEnd              int64
						Seats                  int
						CompanySignInAddOn     bool
					}
					if !h.ReadJSON(w, r, &in) {
						return
					}
					p := ext.Plan{Plan: in.Plan, Interval: in.Interval, Status: in.Status, Record: in.Record, Seats: in.Seats, CompanySignInAddOn: in.CompanySignInAddOn}
					if in.PeriodEnd != 0 {
						p.PeriodEnd = time.Unix(in.PeriodEnd, 0)
					}
					if err := h.SetPlan(r.Context(), in.Tenant, p); err != nil {
						h.WriteJSON(w, http.StatusOK, map[string]string{"failed": err.Error()})
						return
					}
					w.WriteHeader(http.StatusNoContent)
				}},
				{Method: http.MethodGet, Path: "/api/billing/who", Handler: func(w http.ResponseWriter, r *http.Request) {
					h.WriteJSON(w, http.StatusOK, h.Who(r))
				}},
			}
		},
		Billing: &ext.Billing{
			Plans: plans,
			Checkout: func(ctx context.Context, c ext.CheckoutRequest) (json.RawMessage, error) {
				if err := c.Keep(ctx, c.Opened+"+"+c.Plan); err != nil {
					return nil, err
				}
				c.Keep = nil // DeepEqual compares no functions
				fb.checkouts = append(fb.checkouts, c)
				return json.RawMessage(`{"price":"pri_` + c.Plan + `_` + c.Interval + `"}`), fb.err
			},
			ChangePlan: func(_ context.Context, c ext.PlanChange) (int, error) {
				change := []string{strconv.FormatInt(c.TenantID, 10), c.Record, c.Plan, c.Interval}
				if c.Seats > 0 {
					change = append(change, strconv.Itoa(c.Seats))
				}
				if c.CompanySignIn {
					change = append(change, "sso")
				}
				fb.changes = append(fb.changes, strings.Join(change, " "))
				fb.seatsOnly = append(fb.seatsOnly, c.SeatsOnly)
				return c.Seats, fb.err
			},
			Subscription: func(record string) string { // "sub_1@2" is another record of sub_1
				id, _, _ := strings.Cut(record, "@")
				return id
			},
			Portal: func(_ context.Context, _ int64, record string) (string, error) {
				return "https://billing.example/portal/" + record, fb.err
			},
			End: func(context.Context, ext.PlanEnd) (ext.PlanEndAnswer, error) { return ext.PlanEndAnswer{}, nil },
			CloseCheckouts: func(_ context.Context, c ext.OpenCheckouts) error {
				fb.closed = append(fb.closed, c)
				return fb.err
			},
			Script:  "/api/billing/checkout.js",
			Sources: ext.CheckoutSources{Scripts: []string{"https://cdn.billing.example"}, Frames: []string{"https://*.billing.example"}},
			Note:    "Billed by Example, taxes included at checkout.",
		},
	}
}

// limitsModule sells plans that all give l, so a tenant on any of them is held to l.
func limitsModule(l ext.Limits) ext.Module {
	return billingModule(&fakeBilling{}, map[string]ext.PlanTerms{
		store.PlanTrial: termsGiving("Trial", l), store.PlanPersonal: termsGiving("Personal", l), store.PlanPro: termsGiving("Pro", l),
	})
}

// salePlans are Personal (3 mailboxes) and Pro (10, with Suggest and notifications).
func salePlans() map[string]ext.PlanTerms {
	personal := termsGiving("Personal", ext.Limits{Mailboxes: 3, AIEmails: 3000})
	return map[string]ext.PlanTerms{
		store.PlanTrial: personal, store.PlanPersonal: personal,
		store.PlanPro: termsGiving("Pro", ext.Limits{Mailboxes: 10, AIEmails: 10_000}, "suggest", "notifications"),
	}
}

// onPlan puts tenant 1 on plan, as the billing module would.
func (e *env) onPlan(plan string) {
	e.t.Helper()
	if _, _, err := e.st.SetPlan(e.t.Context(), 1, store.Plan{Plan: plan, Interval: store.IntervalMonth, Status: store.StatusActive, Record: "sub_1"}, e.ck.t.Unix()); err != nil {
		e.t.Fatal(err)
	}
}

// madeAgo makes tenant 1 as if it was made d ago.
func (e *env) madeAgo(d time.Duration) {
	e.t.Helper()
	if _, err := e.db.ExecContext(e.t.Context(), `UPDATE tenants SET created_at = ? WHERE id = 1`, e.ck.t.Add(-d).Unix()); err != nil {
		e.t.Fatal(err)
	}
}

// report is the billing service's webhook telling the module of tenant 1's plan.
func (e *env) report(plan, interval, status, record string, periodEnd int64) {
	e.t.Helper()
	body, _ := json.Marshal(map[string]any{"Tenant": 1, "Plan": plan, "Interval": interval, "Status": status, "Record": record, "PeriodEnd": periodEnd})
	if r := e.do(http.MethodPost, "/api/billing/webhook", string(body)); r.status != http.StatusNoContent {
		e.t.Fatalf("webhook = %d %s", r.status, r.raw)
	}
}

func TestCheckModulesBilling(t *testing.T) {
	good := func() ext.Module { return billingModule(&fakeBilling{}, salePlans()) }
	// Pro's features need their modules in the build.
	pro := []ext.Module{{Name: "suggest"}, {Name: "notify", Notifications: &ext.Notifications{Kinds: []string{ext.DestinationWebhook},
		Notify: func(context.Context, ext.Notice, ext.Deliveries) error { return nil }}}}
	tests := []struct {
		name  string
		edit  func(m *ext.Module)
		extra []ext.Module
		want  string // "" = accepted
	}{
		{"a sound module", func(*ext.Module) {}, pro, ""},
		{"a plan missing", func(m *ext.Module) { delete(m.Billing.Plans, store.PlanTrial) }, pro, "needs the trial plan"},
		{"a plan the daemon does not know", func(m *ext.Module) { m.Billing.Plans["enterprise"] = termsGiving("Enterprise", ext.Limits{}) }, pro, `"enterprise"`},
		{"a team plan sold by the seat", func(m *ext.Module) {
			t := termsGiving("Team", ext.Limits{})
			t.PerSeat = true
			m.Billing.Plans[store.PlanTeam] = t
		}, pro, ""},
		{"a team plan not sold by the seat", func(m *ext.Module) { m.Billing.Plans[store.PlanTeam] = termsGiving("Team", ext.Limits{}) }, pro, "sold by the seat"},
		{"a team plan selling fewer seats than its least", func(m *ext.Module) {
			t := termsGiving("Team", ext.Limits{})
			t.PerSeat, t.MinSeats, t.MaxSeats = true, 3, 2
			m.Billing.Plans[store.PlanTeam] = t
		}, pro, "MaxSeats is 2, and must be from MinSeats (3) to 1000"},
		{"a team plan selling too many seats", func(m *ext.Module) {
			t := termsGiving("Team", ext.Limits{})
			t.PerSeat, t.MaxSeats = true, 1001
			m.Billing.Plans[store.PlanTeam] = t
		}, pro, "MaxSeats is 1001"},
		{"another plan sold by the seat", func(m *ext.Module) {
			t := m.Billing.Plans[store.PlanPro]
			t.PerSeat = true
			m.Billing.Plans[store.PlanPro] = t
		}, pro, "sold by the seat"},
		{"a feature the build lacks", func(*ext.Module) {}, pro[1:], `feature "suggest"`},
		{"no checkout", func(m *ext.Module) { m.Billing.Checkout = nil }, pro, "needs Checkout"},
		{"no subscription", func(m *ext.Module) { m.Billing.Subscription = nil }, pro, "Subscription"},
		{"no end", func(m *ext.Module) { m.Billing.End = nil }, pro, "Subscription and End"},
		{"a script that is not a public route", func(m *ext.Module) { m.Billing.Script = "/api/billing/who" }, pro, "Script"},
		{"a source that is not https", func(m *ext.Module) { m.Billing.Sources.Scripts = []string{"http://cdn.billing.example"} }, pro, "not an https origin"},
		{"a source with a path", func(m *ext.Module) { m.Billing.Sources.Frames = []string{"https://x.example/a"} }, pro, "not an https origin"},
		{"two modules", func(*ext.Module) {}, append(slices.Clone(pro), func() ext.Module { m := good(); m.Name = "other"; return m }()), "more than one module sells plans"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := good()
			tt.edit(&m)
			err := CheckModules("selfhost", append([]ext.Module{m}, tt.extra...))
			if (tt.want == "") != (err == nil) || err != nil && !strings.Contains(err.Error(), tt.want) {
				t.Errorf("CheckModules = %v, want %q", err, tt.want)
			}
		})
	}
}

// The policy allows inline styles only where the build sells plans and its checkout asks for
// them (Paddle.js styles its overlay inline); scripts never run inline or through eval, and a
// build without billing keeps default-src 'self' alone.
func TestContentPolicy(t *testing.T) {
	paddle := ext.CheckoutSources{
		Scripts: []string{"https://cdn.paddle.com"}, Frames: []string{"https://buy.paddle.com"},
		Connect: []string{"https://*.paddle.com"}, Styles: []string{"https://cdn.paddle.com"}, Images: []string{"https://*.paddle.com"},
	}
	inline := paddle
	inline.InlineStyles = true
	for _, c := range []struct {
		name string
		b    *ext.Billing
		want string
	}{
		{"self-host", nil, "default-src 'self'"},
		{"billing, no sources", &ext.Billing{}, "default-src 'self'"},
		{"billing", &ext.Billing{Sources: paddle}, "default-src 'self'; script-src 'self' https://cdn.paddle.com; frame-src 'self' https://buy.paddle.com; " +
			"connect-src 'self' https://*.paddle.com; style-src 'self' https://cdn.paddle.com; img-src 'self' https://*.paddle.com"},
		{"billing, inline styles", &ext.Billing{Sources: inline}, "default-src 'self'; script-src 'self' https://cdn.paddle.com; frame-src 'self' https://buy.paddle.com; " +
			"connect-src 'self' https://*.paddle.com; style-src 'self' 'unsafe-inline' https://cdn.paddle.com; img-src 'self' https://*.paddle.com"},
		{"billing, inline styles only", &ext.Billing{Sources: ext.CheckoutSources{InlineStyles: true}}, "default-src 'self'; style-src 'self' 'unsafe-inline'"},
	} {
		got := contentPolicy(c.b)
		if got != c.want {
			t.Errorf("%s: CSP = %q, want %q", c.name, got, c.want)
		}
		if strings.Contains(got, "unsafe-eval") || strings.Contains(got, "script-src 'self' 'unsafe-inline'") {
			t.Errorf("%s: CSP %q lets scripts run inline or through eval", c.name, got)
		}
	}
}

// A build without billing (self-host) has no plan: no screen, no limits, nothing read-only.
func TestSelfHostHasNoPlan(t *testing.T) {
	e := newEnv(t)
	e.madeAgo(365 * 24 * time.Hour)
	e.signIn()
	e.refuse(http.MethodGet, "/api/plan", "", http.StatusNotFound, "not_available", "")
	if f := e.call(http.MethodGet, "/api/settings", "", http.StatusOK)["features"].(map[string]any); f["billing"] != false {
		t.Errorf("features.billing = %v", f["billing"])
	}
	e.call(http.MethodPatch, "/api/settings", `{"min_confidence":0.8}`, http.StatusOK) // never read-only
	if r := e.do(http.MethodGet, "/", ""); r.header.Get("Content-Security-Policy") != "default-src 'self'" {
		t.Errorf("CSP = %q", r.header.Get("Content-Security-Policy"))
	}
}

// A tenant's trial, buying a plan through checkout, the billing service reporting it, moving
// between plans with the downgrade refused while over, and the portal.
func TestPlanTrialCheckoutAndChange(t *testing.T) {
	fb := &fakeBilling{}
	var started, stopped []int64
	e := newEnvWith(t, func(o *Options) {
		start, stop := o.StartAccount, o.StopAccount
		o.StartAccount = func(a store.Account) { started = append(started, a.ID); start(a) }
		o.StopAccount = func(id int64) { stopped = append(stopped, id); stop(id) }
	}, billingModule(fb, salePlans()), ext.Module{Name: "suggest"})
	e.madeAgo(2*24*time.Hour + time.Hour) // 2 days and an hour into the trial
	e.signIn()

	plan := func() map[string]any {
		t.Helper()
		p := e.call(http.MethodGet, "/api/plan", "", http.StatusOK)
		conform(t, e.doc, "PlanInfo", p)
		return p
	}
	p := plan()
	if p["plan"] != "trial" || p["trial_days_left"] != float64(12) || p["subscribed"] != false || p["read_only"] != false ||
		p["note"] != "Billed by Example, taxes included at checkout." || len(p["plans"].([]any)) != 2 {
		t.Fatalf("trial plan = %v", p)
	}
	if who := e.call(http.MethodGet, "/api/billing/who", "", http.StatusOK); who["TenantID"] != float64(1) || who["Email"] != "me@icloud.com" {
		t.Errorf("Who = %v", who)
	}
	if r := e.do(http.MethodGet, "/", ""); !strings.Contains(r.header.Get("Content-Security-Policy"), "script-src 'self' https://cdn.billing.example; frame-src 'self' https://*.billing.example") {
		t.Errorf("CSP = %q", r.header.Get("Content-Security-Policy"))
	}

	// Checkout for Pro, yearly; changing needs a subscription first.
	e.refuse(http.MethodPost, "/api/plan/change", `{"plan":"pro","interval":"year"}`, http.StatusConflict, "not_subscribed", "")
	e.refuse(http.MethodPost, "/api/plan/checkout", `{"plan":"team","interval":"year"}`, http.StatusBadRequest, "invalid_input", "plan")
	co := e.call(http.MethodPost, "/api/plan/checkout", `{"plan":"pro","interval":"year"}`, http.StatusOK)
	if co["script"] != "/api/billing/checkout.js" || co["checkout"].(map[string]any)["price"] != "pri_pro_year" ||
		len(fb.checkouts) != 1 || !reflect.DeepEqual(fb.checkouts[0], ext.CheckoutRequest{TenantID: 1, Email: "me@icloud.com", Plan: "pro", Interval: "year", OwnerEmails: []string{"me@icloud.com"}, Made: made(t, e.st, 1)}) {
		t.Fatalf("checkout = %v, asked %+v", co, fb.checkouts)
	}

	// The service reports the subscription: the plan runs, features follow.
	for i := range 4 {
		if _, err := e.st.CreateAccount(t.Context(), store.Account{UserID: 1, Label: "box" + string(rune('a'+i)), Preset: "generic",
			Host: "h", Port: 993, TLSMode: "implicit", Username: "m" + string(rune('a'+i))}, "pw"); err != nil {
			t.Fatal(err)
		}
	}
	e.report("pro", "year", "active", "sub_9", e.ck.t.AddDate(1, 0, 0).Unix())
	if p := plan(); p["plan"] != "pro" || p["interval"] != "year" || p["subscribed"] != true || p["trial_days_left"] != nil {
		t.Errorf("after the report = %v", p)
	}
	if f := e.call(http.MethodGet, "/api/settings", "", http.StatusOK)["features"].(map[string]any); f["suggest"] != true || f["billing"] != true {
		t.Errorf("features on Pro = %v", f)
	}
	e.refuse(http.MethodPost, "/api/plan/checkout", `{"plan":"personal","interval":"month"}`, http.StatusConflict, "subscribed", "")
	fb.err = ext.ErrSamePlan
	e.refuse(http.MethodPost, "/api/plan/change", `{"plan":"pro","interval":"year"}`, http.StatusConflict, "same_plan", "")
	fb.err, fb.changes = nil, nil

	// Four mailboxes do not fit Personal's three: the screen says which to remove.
	r := e.do(http.MethodPost, "/api/plan/change", `{"plan":"personal","interval":"year"}`)
	if r.status != http.StatusConflict || r.body.Error.Code != "downgrade_refused" ||
		r.body.Error.Message != "Personal allows 3 mailboxes, and 4 are connected: boxa, boxb, boxc, boxd. Remove one of them on Mailboxes first." {
		t.Errorf("downgrade = %d %s %q", r.status, r.body.Error.Code, r.body.Error.Message)
	}
	if _, err := e.st.DeleteAccount(t.Context(), 4, e.ck.t.Unix()); err != nil {
		t.Fatal(err)
	}
	e.call(http.MethodPost, "/api/plan/change", `{"plan":"personal","interval":"month"}`, http.StatusAccepted)
	if !slices.Equal(fb.changes, []string{"1 sub_9 personal month"}) || fb.seatsOnly[0] != "" {
		t.Errorf("changes asked = %v, of the seats alone %q; want the plan the Owner chose", fb.changes, fb.seatsOnly)
	}
	if u := e.call(http.MethodGet, "/api/plan/portal", "", http.StatusOK)["url"]; u != "https://billing.example/portal/sub_9" {
		t.Errorf("portal = %v", u)
	}
	if len(started) != 0 || len(stopped) != 0 {
		t.Errorf("a plan that kept running started %v and stopped %v", started, stopped)
	}
}

// The module says a payment is made or in progress: the person is told not to pay again, and it
// is no failure of the billing service. Once the payment is no longer in the way, buying works.
func TestPlanCheckoutWhilePaymentPending(t *testing.T) {
	fb := &fakeBilling{err: fmt.Errorf("billing: %w", ext.ErrPaymentPending)}
	e := newEnvWith(t, nil, billingModule(fb, salePlans()), ext.Module{Name: "suggest"})
	e.signIn()
	r := e.do(http.MethodPost, "/api/plan/checkout", `{"plan":"pro","interval":"year"}`)
	if r.status != http.StatusConflict || r.body.Error.Code != "payment_pending" ||
		r.body.Error.Message != "A payment for this workspace is already going through. Your plan changes here once it is confirmed, so please don't pay again." {
		t.Fatalf("checkout = %d %s %q", r.status, r.body.Error.Code, r.body.Error.Message)
	}
	fb.err = nil
	e.call(http.MethodPost, "/api/plan/checkout", `{"plan":"pro","interval":"year"}`, http.StatusOK)
	// What the module kept of the first is given to the next.
	if got := fb.checkouts[len(fb.checkouts)-1].Opened; !strings.HasSuffix(got, "+pro") {
		t.Errorf("the checkout opened before = %q", got)
	}
}

// made is when the tenant was made.
func made(t *testing.T, st *store.Store, tenant int64) time.Time {
	t.Helper()
	p, err := st.TenantPlan(t.Context(), tenant, 0)
	if err != nil {
		t.Fatal(err)
	}
	return time.Unix(p.Made, 0)
}

// The module gets what it needs to find a checkout another owner opened: every owner's address,
// nobody else's, and the record of the subscription that ended.
func TestPlanCheckoutNamesEveryOwner(t *testing.T) {
	w := newTeamWorld(t)
	e := w.owner
	if err := e.st.SetRole(t.Context(), w.tenant, w.ids["owner"], w.ids["admin"], store.RoleOwner, e.ck.t.Unix()); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.st.SetPlan(t.Context(), w.tenant, store.Plan{Plan: store.PlanEnded, Record: "sub_t"}, e.ck.t.Unix()); err != nil {
		t.Fatal(err)
	}
	e.call(http.MethodPost, "/api/plan/checkout", `{"plan":"team","interval":"month","seats":3}`, http.StatusOK)
	want := []string{"owner@team.test", "admin@team.test"}
	if got := w.fb.checkouts; len(got) != 1 || got[0].Record != "sub_t" || !slices.Equal(got[0].OwnerEmails, want) {
		t.Fatalf("checkouts = %+v, want the record sub_t and the owners %v", got, want)
	}
}

// Everyone on a team sees the plan's status, so a member learns why changes are refused once
// it ends; only an Owner sees the plans on sale and buys, changes or manages one.
func TestPlanStatusForEveryRole(t *testing.T) {
	w := newTeamWorld(t)
	for _, b := range []*env{w.admin, w.member} {
		p := b.call(http.MethodGet, "/api/plan", "", http.StatusOK)
		conform(t, b.doc, "PlanInfo", p)
		if p["plan"] != "team" || p["subscribed"] != true || p["seats"] != float64(3) || p["note"] != nil || len(p["plans"].([]any)) != 0 {
			t.Errorf("plan a non-owner sees = %v", p)
		}
		b.refuse(http.MethodPost, "/api/plan/checkout", `{"plan":"team","interval":"month","seats":3}`, http.StatusForbidden, "role_required", "")
		b.refuse(http.MethodPost, "/api/plan/change", `{"plan":"team","interval":"month","seats":4}`, http.StatusForbidden, "role_required", "")
		b.refuse(http.MethodGet, "/api/plan/portal", "", http.StatusForbidden, "role_required", "")
	}
	if p := w.owner.call(http.MethodGet, "/api/plan", "", http.StatusOK); p["note"] == nil || len(p["plans"].([]any)) == 0 {
		t.Errorf("plan the owner sees = %v", p)
	}

	// The plan ends: the member sees it ended, and when the rest is deleted.
	e := w.owner
	if _, _, err := e.st.SetPlan(t.Context(), w.tenant, store.Plan{Plan: store.PlanEnded, Record: "sub_t"}, e.ck.t.Unix()); err != nil {
		t.Fatal(err)
	}
	p := w.member.call(http.MethodGet, "/api/plan", "", http.StatusOK)
	conform(t, w.member.doc, "PlanInfo", p)
	if p["plan"] != "ended" || p["read_only"] != true || p["subscribed"] != false || p["removed_at"] == nil || len(p["plans"].([]any)) != 0 {
		t.Errorf("ended plan a member sees = %v", p)
	}
	w.member.refuse(http.MethodPost, "/api/accounts", accountBody, http.StatusForbidden, "plan_ended", "")
}

// Once the trial ends with no plan bought, the app is read-only and nothing new connects;
// buying a plan lifts it and starts the mailboxes again; a plan that ends stops them.
func TestPlanEndedIsReadOnly(t *testing.T) {
	var started, stopped []int64
	e := newEnvWith(t, func(o *Options) {
		start, stop := o.StartAccount, o.StopAccount
		o.StartAccount = func(a store.Account) { started = append(started, a.ID); start(a) }
		o.StopAccount = func(id int64) { stopped = append(stopped, id); stop(id) }
	}, billingModule(&fakeBilling{}, salePlans()), oneClickModule())
	e.madeAgo(14 * 24 * time.Hour)
	e.signIn() // public: signing in still works
	if _, err := e.st.CreateAccount(t.Context(), store.Account{UserID: 1, Label: "box", Preset: "generic",
		Host: "h", Port: 993, TLSMode: "implicit", Username: "me"}, "pw"); err != nil {
		t.Fatal(err)
	}
	p := e.call(http.MethodGet, "/api/plan", "", http.StatusOK)
	conform(t, e.doc, "PlanInfo", p)
	ended := e.ck.t.Unix()
	if p["plan"] != "ended" || p["read_only"] != true || p["ended_at"] != float64(ended) || p["secrets_deleted"] != false ||
		p["secrets_deleted_at"] != float64(ended+30*24*3600) || p["removed_at"] != float64(ended+90*24*3600) {
		t.Fatalf("ended plan = %v", p)
	}
	// The mailbox's password gone, no day is named for it (MAI-447).
	var secret []byte
	if err := e.db.QueryRowContext(t.Context(), `SELECT secret_enc FROM accounts WHERE id = 1`).Scan(&secret); err != nil {
		t.Fatal(err)
	}
	password := func(sealed []byte) {
		if _, err := e.db.ExecContext(t.Context(), `UPDATE accounts SET secret_enc = ? WHERE id = 1`, sealed); err != nil {
			t.Fatal(err)
		}
	}
	password([]byte{})
	p = e.call(http.MethodGet, "/api/plan", "", http.StatusOK)
	conform(t, e.doc, "PlanInfo", p)
	if p["secrets_deleted"] != true || p["secrets_deleted_at"] != nil || p["removed_at"] != float64(ended+90*24*3600) {
		t.Errorf("without a password = %v", p)
	}
	password(secret)
	for _, c := range []struct{ method, path, body string }{
		{http.MethodPatch, "/api/settings", `{"min_confidence":0.8}`},
		{http.MethodPost, "/api/rules/batch", `{"rules":[{"name":"x","conditions":{"field":"subject","op":"contains","value":"x"},"actions":[{"type":"keep"}]}]}`},
		{http.MethodPost, "/api/accounts", accountBody},
		{http.MethodPatch, "/api/accounts/1", `{"label":"x"}`},
	} {
		r := e.do(c.method, c.path, c.body)
		if r.status != http.StatusForbidden || r.body.Error.Code != "plan_ended" || r.body.Error.Message != ext.ErrPlanEnded.Error() {
			t.Errorf("%s %s = %d %s", c.method, c.path, r.status, r.body.Error.Code)
		}
	}
	e.call(http.MethodGet, "/api/rules", "", http.StatusOK) // reading stays open
	if r := e.do(http.MethodGet, "/api/oneclick/connect?provider=outlook&address=jo@outlook.test&secret=s", ""); !strings.Contains(string(r.raw), ext.ErrPlanEnded.Error()) {
		t.Errorf("one-click while ended = %d %s", r.status, r.raw)
	}
	e.call(http.MethodPost, "/api/plan/checkout", `{"plan":"personal","interval":"month"}`, http.StatusOK) // buying is not a change refused

	e.report("personal", "month", "active", "sub_2", 0)
	if p := e.call(http.MethodGet, "/api/plan", "", http.StatusOK); p["plan"] != "personal" || p["read_only"] != false {
		t.Errorf("bought again = %v", p)
	}
	e.call(http.MethodPatch, "/api/settings", `{"min_confidence":0.8}`, http.StatusOK)
	e.report("ended", "", "", "sub_2", 0)
	if !slices.Equal(started, []int64{1}) || !slices.Equal(stopped, []int64{1}) {
		t.Errorf("started %v, stopped %v; want mailbox 1 started when bought, stopped when it ended", started, stopped)
	}
	e.refuse(http.MethodPatch, "/api/settings", `{"min_confidence":0.7}`, http.StatusForbidden, "plan_ended", "")
}

// A feature a plan includes is a tenant's only on that plan: reported, served and, for
// notifications, written.
func TestPlanGatesFeatures(t *testing.T) {
	suggest := ext.Module{Name: "suggest", Routes: func(h ext.Host) []ext.Route {
		return []ext.Route{{Method: http.MethodPost, Path: "/api/rules/suggest", Handler: func(w http.ResponseWriter, _ *http.Request) {
			h.WriteJSON(w, http.StatusOK, map[string]string{"ok": "yes"})
		}}}
	}}
	notify := ext.Module{Name: "notify", Notifications: &ext.Notifications{Kinds: []string{ext.DestinationWebhook},
		Notify: func(context.Context, ext.Notice, ext.Deliveries) error { return nil }}}
	modules := []ext.Module{billingModule(&fakeBilling{}, salePlans()), suggest, notify}
	e := newEnv(t, modules...)
	e.onPlan(store.PlanPersonal)
	e.signIn()
	features := func() map[string]any {
		return e.call(http.MethodGet, "/api/settings", "", http.StatusOK)["features"].(map[string]any)
	}
	notices := PlanFeature(e.st, modules, "notifications")
	if f := features(); f["suggest"] != false || f["notifications"] != false || notices(t.Context(), 1) {
		t.Errorf("Personal: features %v, notices %v", f, notices(t.Context(), 1))
	}
	r := e.do(http.MethodPost, "/api/rules/suggest", `{}`)
	if r.status != http.StatusForbidden || r.body.Error.Code != "plan_required" ||
		r.body.Error.Message != "Suggest from my mail is part of Pro. Choose it on Plan and billing to use it." {
		t.Errorf("suggest on Personal = %d %s %q", r.status, r.body.Error.Code, r.body.Error.Message)
	}
	e.refuse(http.MethodGet, "/api/notifications", "", http.StatusForbidden, "plan_required", "")

	e.onPlan(store.PlanPro)
	if f := features(); f["suggest"] != true || f["notifications"] != true || !notices(t.Context(), 1) {
		t.Errorf("Pro: features %v", f)
	}
	e.call(http.MethodPost, "/api/rules/suggest", `{}`, http.StatusOK)
	e.call(http.MethodGet, "/api/notifications", "", http.StatusOK)
	if PlanFeature(e.st, nil, "notifications")(t.Context(), 1) != true {
		t.Error("a build that sells no plans gates nothing")
	}
}

// A billing failure says what did not happen (MAI-299), and a change the billing service
// refuses while the subscription stands as it does gives the reason (MAI-375). None is a 502
// or 504: Cloudflare, in front of the hosted build, replaces the body of those.
func TestBillingFailureSaysWhy(t *testing.T) {
	fb := &fakeBilling{}
	e := newEnv(t, billingModule(fb, salePlans()), ext.Module{Name: "suggest"})
	e.signIn()
	const pro, personal = `{"plan":"pro","interval":"month"}`, `{"plan":"personal","interval":"month"}`
	check := func(method, path, body string, err error, status int, code, message string) {
		t.Helper()
		fb.err = err
		r := e.do(method, path, body)
		if r.status != status || r.body.Error.Code != code || r.body.Error.Message != message {
			t.Errorf("%s %s with %v = %d %s %q, want %d %s %q", method, path, err, r.status, r.body.Error.Code, r.body.Error.Message, status, code, message)
		}
	}
	down := errors.New("paddle: forbidden")
	check(http.MethodPost, "/api/plan/checkout", pro, down, http.StatusServiceUnavailable, "billing_error",
		"Checkout could not start. Try again later, or write to support@mailrules.app if it keeps failing.")
	check(http.MethodPost, "/api/plan/checkout", pro, fmt.Errorf("billing: %w", ext.ErrEmailRefused), http.StatusConflict, "email_refused",
		"Checkout could not start, because our payment service doesn't accept your email address. Write to support@mailrules.app and we'll help you.")
	e.onPlan(store.PlanPro)
	check(http.MethodPost, "/api/plan/change", personal, down, http.StatusServiceUnavailable, "billing_error",
		"The billing service did not confirm this change. Try again in a few minutes, or write to support@mailrules.app if it keeps failing.")
	check(http.MethodPost, "/api/plan/change", personal, fmt.Errorf("billing: %w", ext.ErrPauseScheduled), http.StatusServiceUnavailable, "billing_error",
		"The billing service did not confirm this change. Try again in a few minutes, or write to support@mailrules.app if it keeps failing.")
	check(http.MethodGet, "/api/plan/portal", "", down, http.StatusServiceUnavailable, "billing_error",
		"Manage billing could not be opened. Try again in a few minutes, or write to support@mailrules.app if it keeps failing.")
	check(http.MethodPost, "/api/plan/change", personal, fmt.Errorf("billing: %w", ext.ErrCancellationScheduled), http.StatusConflict, "cancellation_scheduled",
		"You cancelled this plan, so it can't move to a cheaper plan or fewer seats before it ends. Choose the smaller plan once it has ended, or write to support@mailrules.app to undo the cancellation first.")
	check(http.MethodPost, "/api/plan/change", personal, fmt.Errorf("billing: %w", ext.ErrPaymentDue), http.StatusConflict, "payment_due",
		"Your last payment failed, so your plan can't be changed yet. Update the payment method in Manage billing, then try again.")
}

// Each kind of billing failure is an error with a text of its own, the same for every customer, and
// the cause beside it: GlitchTip emails once for each text (MAI-443).
func TestEachBillingFailureIsAnErrorOfItsOwn(t *testing.T) {
	fb := &fakeBilling{}
	e := newEnv(t, billingModule(fb, salePlans()))
	e.signIn()
	var log bytes.Buffer
	was := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&log, &slog.HandlerOptions{Level: slog.LevelError})))
	defer slog.SetDefault(was)
	fails := func(method, path, body, want string) {
		t.Helper()
		for _, cause := range []string{"paddle: not authorized for ctm_1", "paddle: no answer"} {
			log.Reset()
			fb.err = errors.New(cause)
			e.do(method, path, body)
			var got struct{ Msg, Error string }
			if err := json.Unmarshal(log.Bytes(), &got); err != nil || got.Msg != want || got.Error != cause {
				t.Errorf("%s %s logged %q, want one error %q with %q", method, path, log.String(), want, cause)
			}
		}
	}
	fails(http.MethodPost, "/api/plan/checkout", `{"plan":"pro","interval":"month"}`, "billing failed: checkout")
	e.onPlan(store.PlanPro)
	fails(http.MethodPost, "/api/plan/change", `{"plan":"personal","interval":"month"}`, "billing failed: plan change")
	fails(http.MethodGet, "/api/plan/portal", "", "billing failed: Manage billing")
}

// A plan that cannot be used, as what follows one that ended, is reported once, however often the
// store asks; another tenant's is reported too.
func TestNextPlanReportsABadOneOnce(t *testing.T) {
	var log bytes.Buffer
	was := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	defer slog.SetDefault(was)
	next := NextPlan([]ext.Module{{Name: "plans", Billing: &ext.Billing{Next: func(record string, _ time.Time) (ext.Plan, bool) {
		if record == "good" {
			return ext.Plan{Plan: ext.PlanPro, Record: "second"}, true
		}
		return ext.Plan{Plan: "gold"}, true
	}}}})
	if p, ok := next("good", 100); !ok || p.Record != "second" {
		t.Errorf("a good plan = %+v, %t", p, ok)
	}
	for _, record := range []string{"a", "a", "b", "a"} {
		if p, ok := next(record, 100); ok {
			t.Errorf("a bad plan is used: %+v", p)
		}
	}
	if n := strings.Count(log.String(), "level=ERROR"); n != 2 {
		t.Errorf("%d reports, want one for each record:\n%s", n, log.String())
	}
}
