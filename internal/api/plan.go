package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/TurtleByte-IN/mailrules/ext"
	"github.com/TurtleByte-IN/mailrules/internal/events"
	"github.com/TurtleByte-IN/mailrules/internal/store"
	"github.com/TurtleByte-IN/mailrules/internal/worker"
)

// billingOf is the build's ext.Module.Billing, or nil when the build sells no plans.
func billingOf(modules []ext.Module) *ext.Billing {
	for _, m := range modules {
		if m.Billing != nil {
			return m.Billing
		}
	}
	return nil
}

// soldPlans are the plans on sale, cheapest first: Personal and Pro, and Team when the
// build's Billing has its terms.
func soldPlans(b *ext.Billing) []string {
	out := []string{store.PlanPersonal, store.PlanPro}
	if b != nil {
		if _, ok := b.Plans[store.PlanTeam]; ok {
			out = append(out, store.PlanTeam)
		}
	}
	return out
}

// termsOf are the terms a tenant in st is held to: its plan's, and the trial's in the trial
// and once the plan has ended (nothing is sorted then; they only fill the meters).
func termsOf(b *ext.Billing, st store.PlanState) ext.PlanTerms {
	if t, ok := b.Plans[st.Plan.Plan]; ok && !st.Ended() {
		return t
	}
	return b.Plans[store.PlanTrial]
}

// limitsOf are the limits of a tenant in st: its terms' limits, those of a plan sold by the
// seat times its seats (NoLimit stays NoLimit), with its seats; any other plan has at least
// one seat.
func limitsOf(b *ext.Billing, st store.PlanState) ext.Limits {
	t := termsOf(b, st)
	l := t.Limits
	if !t.PerSeat || st.Ended() {
		l.Seats = max(l.Seats, 1)
		if t.Limits.Seats < 0 {
			l.Seats = ext.NoLimit
		}
		return l
	}
	n := max(st.Seats, 1)
	times := func(v int) int {
		if v < 0 {
			return v
		}
		return v * n
	}
	l.Mailboxes, l.AIEmails, l.FirstCleanupEmails, l.Seats = times(l.Mailboxes), times(l.AIEmails), times(l.FirstCleanupEmails), n
	return l
}

// tenantLimits are what the tenant may use at now: its plan's limits in a build that sells
// plans, else none.
func tenantLimits(ctx context.Context, st *store.Store, b *ext.Billing, tenantID int64, now time.Time) (ext.Limits, error) {
	if b == nil {
		return noLimits, nil
	}
	p, err := st.TenantPlan(ctx, tenantID, now.Unix())
	if err != nil {
		return ext.Limits{}, fmt.Errorf("the tenant's plan: %w", err)
	}
	return limitsOf(b, p), nil
}

// gatedFeatures are the features some plan includes: each is a tenant's only while its plan
// lists it.
func gatedFeatures(b *ext.Billing) []string {
	var out []string
	if b == nil {
		return nil
	}
	for _, t := range b.Plans {
		for _, f := range t.Features {
			if !slices.Contains(out, f) {
				out = append(out, f)
			}
		}
	}
	return out
}

// hasFeature reports whether the tenant may use feature: always, unless a plan of the build
// gates it and the tenant's plan, running, does not list it.
func hasFeature(ctx context.Context, st *store.Store, b *ext.Billing, tenantID int64, feature string, now time.Time) (bool, error) {
	if !slices.Contains(gatedFeatures(b), feature) {
		return true, nil
	}
	p, err := st.TenantPlan(ctx, tenantID, now.Unix())
	if err != nil {
		return false, fmt.Errorf("the tenant's plan: %w", err)
	}
	return !p.Ended() && slices.Contains(b.Plans[p.Plan.Plan].Features, feature), nil
}

// PlanFeature is, for actions.Exec.Notices, whether a tenant may use feature: every tenant's
// in a build that sells no plans. A failure to read the plan is logged and refuses.
func PlanFeature(st *store.Store, modules []ext.Module, feature string) func(ctx context.Context, tenantID int64) bool {
	b := billingOf(modules)
	return func(ctx context.Context, tenantID int64) bool {
		ok, err := hasFeature(ctx, st, b, tenantID, feature, time.Now())
		if err != nil {
			slog.ErrorContext(ctx, "could not read the tenant's plan", "tenant", tenantID, "feature", feature, "error", err.Error())
		}
		return ok
	}
}

// featureNames are how plan_required names a feature.
var featureNames = map[string]string{"suggest": "Suggest from my mail", "notifications": "Notifications and webhooks", "draft_replies": "Draft replies",
	"team": "Members and invitations"}

// planRequired answers 403 plan_required for a feature the tenant's plan does not include: an Owner
// is told to choose a plan that does, anyone else to ask one. While a payment is due, which stops every
// change of the plan, both are told what has to come first.
func (s *server) planRequired(w http.ResponseWriter, r *http.Request, feature string) {
	name, ok := featureNames[feature]
	if !ok {
		name = "This feature"
	}
	var on []string
	for _, id := range soldPlans(s.billing()) {
		if slices.Contains(s.billing().Plans[id].Features, feature) {
			on = append(on, s.billing().Plans[id].Name)
		}
	}
	msg := name + " is not part of your plan."
	if len(on) > 0 {
		p, err := s.store.TenantPlan(r.Context(), viewer(r).TenantID, s.now().Unix())
		if err != nil {
			internalError(w, r, err)
			return
		}
		owner, due := allowed(r, store.RoleOwner), p.Status == store.StatusPastDue
		msg = name + " is part of " + strings.Join(on, " and ") + ". "
		switch {
		case owner && due:
			msg += "Your last payment failed, so your plan can't be changed yet. Update the payment method on Plan and billing, then choose it there to use it."
		case owner:
			msg += "Choose it on Plan and billing to use it."
		case due:
			msg += "The last payment for your team's plan failed, so the plan can't be changed yet. Ask an Owner of your team to update the payment method, then to choose it on Plan and billing."
		default:
			msg += "Ask an Owner of your team to choose it on Plan and billing."
		}
	}
	writeError(w, http.StatusForbidden, "plan_required", msg, "")
}

// planFeatureOnly refuses a request with 403 plan_required while the tenant's plan does not
// include feature.
func (s *server) planFeatureOnly(feature string, h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ok, err := hasFeature(r.Context(), s.store, s.billing(), viewer(r).TenantID, feature, s.now())
		switch {
		case err != nil:
			internalError(w, r, err)
		case !ok:
			s.planRequired(w, r, feature)
		default:
			h(w, r)
		}
	}
}

// tenantFeatures are the features GET /api/settings reports to the tenant: the build's, but
// a feature a plan gates only while the tenant's plan includes it, and company sign-in only
// while the tenant may use it (companySignInAllowed).
func (s *server) tenantFeatures(ctx context.Context, tenantID int64) (map[string]bool, error) {
	out := s.features()
	for _, f := range gatedFeatures(s.billing()) {
		if !out[f] {
			continue
		}
		ok, err := hasFeature(ctx, s.store, s.billing(), tenantID, f, s.now())
		if err != nil {
			return nil, err
		}
		out[f] = ok
	}
	ok, err := s.companySignIn(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	out[companySignInFeature] = ok
	return out, nil
}

// billing is the build's Billing, or nil.
func (s *server) billing() *ext.Billing { return billingOf(s.Modules) }

// readOnly refuses a change, anything but GET and HEAD, with 403 plan_ended while the
// signed-in user's tenant's plan has ended. Buying a plan is not a change it refuses, nor,
// from an Owner, one that makes the team fit a smaller plan (shrinks, route.makesRoom): a
// checkout the team is too big for is refused (downgradeRefused) until they made it.
func (s *server) readOnly(shrinks bool, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet || r.Method == http.MethodHead || s.billing() == nil {
			next.ServeHTTP(w, r)
			return
		}
		p, err := s.store.TenantPlan(r.Context(), viewer(r).TenantID, s.now().Unix())
		switch {
		case err != nil:
			internalError(w, r, err)
		case p.Ended() && (!shrinks || !allowed(r, store.RoleOwner)):
			writeError(w, http.StatusForbidden, "plan_ended", planEndedFor(user(r)).Error(), "")
		default:
			next.ServeHTTP(w, r)
		}
	})
}

// readOnlyExempt are the signed-in routes a tenant whose plan has ended may still change
// through: buying a plan.
func readOnlyExempt(path string) bool { return strings.HasPrefix(path, "/api/plan") }

// unix is t as unix seconds, or nil for zero.
func unix(t int64) *int64 {
	if t == 0 {
		return nil
	}
	return &t
}

func orNil(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

type planTermsJSON struct {
	ID            string                  `json:"id"`
	Name          string                  `json:"name"`
	Prices        map[string]string       `json:"prices"`
	Includes      []string                `json:"includes"`
	Mailboxes     *int                    `json:"mailboxes"`
	AIEmails      *int                    `json:"ai_emails"`
	Features      []string                `json:"features"`
	PerSeat       bool                    `json:"per_seat"`
	MinSeats      *int                    `json:"min_seats"`
	MaxSeats      *int                    `json:"max_seats"`
	CompanySignIn *companySignInTermsJSON `json:"company_sign_in"`
}

type planJSON struct {
	Plan             string             `json:"plan"`
	Interval         *string            `json:"interval"`
	Status           *string            `json:"status"`
	PeriodEnd        *int64             `json:"period_end"`
	Seats            *int               `json:"seats"`
	SeatsAgreed      *int               `json:"seats_agreed"`
	SeatsUsed        *int               `json:"seats_used"` // members and invitations waiting (store.SeatsUsed): with seats, and always to an Owner
	CompanySignIn    *companySignInJSON `json:"company_sign_in"`
	TrialEndsAt      int64              `json:"trial_ends_at"`
	TrialDaysLeft    *int               `json:"trial_days_left"`
	EndedAt          *int64             `json:"ended_at"`
	SecretsDeleted   bool               `json:"secrets_deleted"`
	SecretsDeletedAt *int64             `json:"secrets_deleted_at"`
	RemovedAt        *int64             `json:"removed_at"`
	ReadOnly         bool               `json:"read_only"`
	Subscribed       bool               `json:"subscribed"`
	Note             *string            `json:"note"`
	Plans            []planTermsJSON    `json:"plans"`
}

// limitOrNil is a limit as the API writes it: null for no limit.
func limitOrNil(n int) *int {
	if n < 0 {
		return nil
	}
	return &n
}

// planJSON is the tenant's plan. full adds what only an Owner sees: the note and the plans
// on sale with their prices; everyone else gets the status alone, so a member still learns
// the trial is ending or the plan has ended.
func (s *server) planJSON(p store.PlanState, full bool) planJSON {
	b := s.billing()
	out := planJSON{Plan: p.Plan.Plan, TrialEndsAt: p.TrialEnd, EndedAt: unix(p.EndedAt), ReadOnly: p.Ended(),
		Subscribed: p.Record != "" && !p.Ended(), Plans: []planTermsJSON{}}
	if full {
		out.Note = orNil(b.Note)
	}
	if !p.Ended() && p.Plan.Plan != store.PlanTrial {
		out.Interval, out.Status, out.PeriodEnd = orNil(p.Interval), orNil(p.Status), unix(p.PeriodEnd)
		if p.Seats > 0 {
			out.Seats, out.SeatsAgreed = &p.Seats, &p.Seats
			if p.SeatsAgreed > 0 { // 0: it moved to a plan without seats, not reported yet
				out.SeatsAgreed = &p.SeatsAgreed
			}
		}
	}
	sold := companySignInSold(b, s.portalTeam() != nil)
	if sold != nil {
		out.CompanySignIn = &companySignInJSON{Allowed: companySignInAllowed(b, p), AddOn: p.CompanySignInAddOn && !p.Ended(), IncludedSeats: includedSeats(sold),
			EndsAt: unix(companySignInEnds(p))}
	}
	if p.Plan.Plan == store.PlanTrial {
		left := int(math.Ceil(float64(p.TrialEnd-s.now().Unix()) / (24 * 3600)))
		out.TrialDaysLeft = &left
	}
	if !full {
		return out
	}
	for _, id := range soldPlans(b) {
		t := b.Plans[id]
		pt := planTermsJSON{ID: id, Name: t.Name, Prices: t.Prices, Includes: append([]string{}, t.Includes...),
			Mailboxes: limitOrNil(t.Limits.Mailboxes), AIEmails: limitOrNil(t.Limits.AIEmails), Features: append([]string{}, t.Features...),
			PerSeat: t.PerSeat}
		if pt.Prices == nil {
			pt.Prices = map[string]string{}
		}
		if t.PerSeat {
			least, most := minSeats(t), maxSeats(t)
			pt.MinSeats, pt.MaxSeats = &least, &most
		}
		if id == store.PlanTeam && sold != nil {
			pt.CompanySignIn = &companySignInTermsJSON{IncludedSeats: includedSeats(sold), Prices: sold.Prices}
		}
		out.Plans = append(out.Plans, pt)
	}
	return out
}

// billingOnly refuses a request with 404 not_available in a build that sells no plans.
func (s *server) billingOnly(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.billing() == nil {
			writeError(w, http.StatusNotFound, "not_available", "Plan and billing is not part of this build of MailRules.", "")
			return
		}
		h(w, r)
	}
}

// currentPlan reads the signed-in user's tenant's plan, answering for a failure.
func (s *server) currentPlan(w http.ResponseWriter, r *http.Request) (store.PlanState, bool) {
	tenantID := viewer(r).TenantID
	p, err := s.store.TenantPlan(r.Context(), tenantID, s.now().Unix())
	if err == nil {
		p, err = s.checkCompanySignIn(r.Context(), tenantID, p, p)
	}
	if err != nil {
		internalError(w, r, err)
		return store.PlanState{}, false
	}
	return p, true
}

func (s *server) handlePlan(w http.ResponseWriter, r *http.Request) {
	if p, ok := s.currentPlan(w, r); ok {
		s.writePlan(w, r, http.StatusOK, p, allowed(r, store.RoleOwner))
	}
}

// writePlan answers with the tenant's plan (planJSON) and how many seats the team uses,
// counted as Members counts them: for a plan with seats, and, to an Owner (full), for any other,
// whose team may be too big for it or for the next one. For a plan that ended it adds what was
// deleted and when the rest is (store.Deletions).
func (s *server) writePlan(w http.ResponseWriter, r *http.Request, status int, p store.PlanState, full bool) {
	out := s.planJSON(p, full)
	if out.Seats != nil || full {
		used, err := s.store.SeatsUsed(r.Context(), viewer(r).TenantID, s.now().Unix())
		if err != nil {
			internalError(w, r, err)
			return
		}
		out.SeatsUsed = &used
	}
	if p.Ended() {
		d, err := s.store.Deletions(r.Context(), viewer(r).TenantID, s.now().Unix())
		if err != nil {
			internalError(w, r, err)
			return
		}
		out.SecretsDeleted, out.SecretsDeletedAt, out.RemovedAt = d.SecretsDeleted, unix(d.SecretsAt), unix(d.RemovedAt)
	}
	writeJSON(w, status, out)
}

// minSeats is the fewest seats of a plan sold by the seat that may be bought.
func minSeats(t ext.PlanTerms) int { return max(t.MinSeats, 1) }

// seatCeiling is the most seats any plan sold by the seat may sell.
const seatCeiling = 1000

// maxSeats is the most seats of a plan sold by the seat that may be bought.
func maxSeats(t ext.PlanTerms) int {
	if t.MaxSeats == 0 {
		return seatCeiling
	}
	return t.MaxSeats
}

// choice is a plan on sale as a request asks for it.
type choice struct {
	plan, interval string
	seats          int // of a plan sold by the seat; 0 for any other
}

// choiceAsked is a choice as a request's body has it, not checked yet.
type choiceAsked struct {
	Plan     string `json:"plan"`
	Interval string `json:"interval"`
	Seats    *int   `json:"seats"`
}

// checkChoice is the plan and interval on sale, and the seats of a plan sold by the seat, that
// in asks for. now is the plan the tenant is subscribed to: it may keep its own number of
// seats when that is more than the plan sells (support gave them), and is the zero PlanState
// for a tenant that is buying one. Its own number is the one last agreed to
// (PlanState.SeatsAgreed): the seats last reported may be behind.
func (s *server) checkChoice(w http.ResponseWriter, in choiceAsked, now store.PlanState) (choice, bool) {
	sold := soldPlans(s.billing())
	t := s.billing().Plans[in.Plan]
	extra := 0 // the seats it has already past what the plan sells
	if t.PerSeat && in.Plan == now.Plan.Plan && now.SeatsAgreed > maxSeats(t) {
		extra = now.SeatsAgreed
	}
	switch {
	case !slices.Contains(sold, in.Plan):
		names := make([]string, len(sold))
		for i, id := range sold {
			names[i] = s.billing().Plans[id].Name
		}
		invalid(w, "plan", "Choose "+strings.Join(names[:len(names)-1], ", ")+" or "+names[len(names)-1]+".")
		return choice{}, false
	case in.Interval != store.IntervalMonth && in.Interval != store.IntervalYear:
		invalid(w, "interval", "Choose monthly or yearly.")
		return choice{}, false
	case t.PerSeat && (in.Seats == nil || (*in.Seats < minSeats(t) || *in.Seats > maxSeats(t)) && (extra == 0 || *in.Seats != extra)):
		msg := fmt.Sprintf("Choose from %d to %d seats. For more, write to support@mailrules.app.", minSeats(t), maxSeats(t))
		if extra > 0 {
			msg = fmt.Sprintf("Choose from %d to %d seats, or keep the %d you have. For any other number, write to support@mailrules.app.", minSeats(t), maxSeats(t), extra)
		}
		invalid(w, "seats", msg)
		return choice{}, false
	case !t.PerSeat && in.Seats != nil:
		invalid(w, "seats", t.Name+" is not sold by the seat.")
		return choice{}, false
	}
	c := choice{plan: in.Plan, interval: in.Interval}
	if t.PerSeat {
		c.seats = *in.Seats
	}
	return c, true
}

// downgradeRefused answers 409 downgrade_refused and returns true when the tenant has more
// mailboxes than c allows, naming them so the person knows which to remove, or more people
// (members and invitations waiting) than its seats. ended is whether the tenant's plan has
// ended, when only an Owner may remove anything (readOnly). An Owner removes their own mailboxes;
// a teammate's only that teammate may, or it goes with them.
func (s *server) downgradeRefused(w http.ResponseWriter, r *http.Request, c choice, ended bool) bool {
	t := s.billing().Plans[c.plan]
	l := limitsOf(s.billing(), store.PlanState{Plan: store.Plan{Plan: c.plan, Seats: c.seats}})
	ctx, tenantID := r.Context(), viewer(r).TenantID
	if l.Seats >= 0 {
		people, err := s.store.SeatsUsed(ctx, tenantID, s.now().Unix())
		if err != nil {
			internalError(w, r, err)
			return true
		}
		if people > l.Seats {
			seats := "seats"
			if l.Seats == 1 {
				seats = "seat"
			}
			writeError(w, http.StatusConflict, "downgrade_refused", fmt.Sprintf("%s with %d %s is fewer than the %d people in your team and invited to it. Remove members or revoke invitations on Members first.",
				t.Name, l.Seats, seats, people), "")
			return true
		}
	}
	if l.Mailboxes < 0 {
		return false
	}
	have, err := s.store.PlacedAccounts(ctx, tenantID)
	if err != nil {
		internalError(w, r, err)
		return true
	}
	over := len(have) - l.Mailboxes
	if over <= 0 {
		return false
	}
	names, mine := make([]string, len(have)), 0
	for i, a := range have {
		names[i] = a.Label
		if a.UserID == user(r).ID {
			mine++
		}
	}
	mailboxes := "mailboxes"
	if l.Mailboxes == 1 {
		mailboxes = "mailbox"
	}
	what, What := "one of them", "One of them"
	if over > 1 {
		what = fmt.Sprintf("%d of them", over)
		What = what
	}
	todo := "Remove " + what + " on Mailboxes first."
	if mine < len(have) {
		todo = What + " must go first. "
		if mine > 0 {
			todo += "Remove your own on Mailboxes. "
		}
		if ended {
			todo += "To remove a teammate's, remove the teammate on Members."
		} else {
			todo += "Only a teammate can remove theirs, or you can remove the teammate on Members."
		}
	}
	team := ""
	if t.PerSeat && mine < len(have) {
		team = fmt.Sprintf(" with %d seats", c.seats)
		if c.seats == 1 {
			team = " with 1 seat"
		}
	}
	writeError(w, http.StatusConflict, "downgrade_refused", fmt.Sprintf("%s%s allows %d %s, and %d are connected: %s. %s",
		t.Name, team, l.Mailboxes, mailboxes, len(have), strings.Join(names, ", "), todo), "")
	return true
}

// changeFailed is what billingFailed says of a change that did not go through. It may have:
// the service can fail to answer after it made the change, and asking again is safe.
const changeFailed = "The billing service did not confirm this change. Try again in a few minutes, or write to support@mailrules.app if it keeps failing."

// paymentFailed is what an Owner reads of a change refused because a payment is due, or because the
// payment for that change was declined.
const paymentFailed = "Your last payment failed, so your plan can't be changed yet. Update the payment method in Manage billing, then try again."

// billingFailed answers for an error of the billing module: 409 cancellation_scheduled, payment_due,
// no_payment_method or charge_limit, with the reason, for a change refused while the subscription is
// cancelled or a payment is due, whose own payment was declined, that has no payment method to charge
// or that came after too many others; 409 email_refused for a checkout with an address the billing
// service does not take; else 503 billing_error with message. The last is
// logged as an error with what in its text: GlitchTip emails once for each text until its issue is
// resolved, so an open one of a plan change must not hide that nobody can buy (MAI-443). what is a
// constant, never anything of the customer's.
func billingFailed(w http.ResponseWriter, r *http.Request, what, message string, err error) {
	switch {
	case errors.Is(err, ext.ErrCancellationScheduled):
		slog.InfoContext(r.Context(), "billing refused a change", "what", what, "error", err.Error())
		writeError(w, http.StatusConflict, "cancellation_scheduled", "You cancelled this plan, so it can't move to a cheaper plan or fewer seats before it ends. Choose the smaller plan once it has ended, or write to support@mailrules.app to undo the cancellation first.", "")
	case errors.Is(err, ext.ErrPaymentDue), errors.Is(err, ext.ErrPaymentDeclined):
		slog.InfoContext(r.Context(), "billing refused a change", "what", what, "error", err.Error())
		writeError(w, http.StatusConflict, "payment_due", paymentFailed, "")
	case errors.Is(err, ext.ErrNoPaymentMethod):
		slog.InfoContext(r.Context(), "billing refused a change", "what", what, "error", err.Error())
		writeError(w, http.StatusConflict, "no_payment_method", "Your plan has no payment method, so this change was not made. Add one in Manage billing, then try again.", "")
	case errors.Is(err, ext.ErrChargeLimit):
		slog.InfoContext(r.Context(), "billing refused a change", "what", what, "error", err.Error())
		writeError(w, http.StatusConflict, "charge_limit", "Your plan was changed too many times in a short while, so this change was not made. Try again in an hour. If that doesn't work, try again tomorrow.", "")
	case errors.Is(err, ext.ErrEmailRefused):
		slog.WarnContext(r.Context(), "the billing service does not accept a buyer's email address: they cannot buy a plan", "what", what, "error", err.Error())
		writeError(w, http.StatusConflict, "email_refused", "Checkout could not start, because our payment service doesn't accept your email address. Write to support@mailrules.app and we'll help you.", "")
	default:
		slog.ErrorContext(r.Context(), "billing failed: "+what, "error", err.Error())
		writeError(w, statusUpstream, "billing_error", message, "")
	}
}

// ownerEmails are the addresses of the tenant's owners, the only people who may buy a plan.
func (s *server) ownerEmails(ctx context.Context, tenantID int64) ([]string, error) {
	members, err := s.store.Members(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, m := range members {
		if m.Role == store.RoleOwner {
			out = append(out, m.Email)
		}
	}
	return out, nil
}

func (s *server) handlePlanCheckout(w http.ResponseWriter, r *http.Request) {
	if !s.managesPlan(w, r) {
		return
	}
	var asked choiceAsked
	if !readJSON(w, r, &asked) {
		return
	}
	c, ok := s.checkChoice(w, asked, store.PlanState{})
	if !ok {
		return
	}
	p, ok := s.currentPlan(w, r)
	if !ok {
		return
	}
	if p.Record != "" && !p.Ended() {
		writeError(w, http.StatusConflict, "subscribed", "You have a plan already. Switch plans instead.", "")
		return
	}
	if s.downgradeRefused(w, r, c, p.Ended()) {
		return
	}
	who := user(r)
	owners, err := s.ownerEmails(r.Context(), who.TenantID)
	if err != nil {
		internalError(w, r, err)
		return
	}
	opened, err := s.store.Checkout(r.Context(), who.TenantID)
	if err != nil {
		internalError(w, r, err)
		return
	}
	checkout, err := s.billing().Checkout(r.Context(), ext.CheckoutRequest{TenantID: who.TenantID, Made: time.Unix(p.Made, 0), Email: who.Email,
		Plan: c.plan, Interval: c.interval, Seats: c.seats, Record: p.Record, OwnerEmails: owners, Opened: opened,
		Keep: func(ctx context.Context, opened string) error { return s.store.KeepCheckout(ctx, who.TenantID, opened) }})
	if errors.Is(err, ext.ErrPaymentPending) {
		writeError(w, http.StatusConflict, "payment_pending",
			"A payment for this workspace is already going through. Your plan changes here once it is confirmed, so please don't pay again.", "")
		return
	}
	if err != nil {
		billingFailed(w, r, "checkout", "Checkout could not start. Try again later, or write to support@mailrules.app if it keeps failing.", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"checkout": json.RawMessage(checkout), "script": s.billing().Script})
}

// closeCheckoutsTimeout is how long closing a tenant's checkouts may hold up the change it follows.
const closeCheckoutsTimeout = 15 * time.Second

// closeCheckouts has the billing module close the tenant's unpaid checkouts once somebody is an
// owner no longer: one they left open in their browser could still be paid, and start a plan nobody
// who may buy one asked for (MAI-416). The change stands whatever comes of it: a failure is logged,
// also when the browser went away.
func (s *server) closeCheckouts(ctx context.Context, tenantID int64) {
	b := s.billing()
	if b == nil || b.CloseCheckouts == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), closeCheckoutsTimeout)
	defer cancel()
	err := func() error {
		opened, err := s.store.Checkout(ctx, tenantID)
		if err != nil {
			return err
		}
		p, err := s.store.TenantPlan(ctx, tenantID, s.now().Unix())
		if err != nil {
			return err
		}
		return b.CloseCheckouts(ctx, ext.OpenCheckouts{TenantID: tenantID, Made: time.Unix(p.Made, 0), Opened: opened})
	}()
	if err != nil {
		slog.ErrorContext(ctx, "somebody is an owner no longer, and a checkout they opened may still be paid", "tenant_id", tenantID, "error", err.Error())
	}
}

// managesPlan reports whether whoever asks may manage the plan and billing at this moment, not when
// the request came, and answers when they may not: they are no Owner any more, or they are leaving
// the team, which has another Owner (MAI-459).
func (s *server) managesPlan(w http.ResponseWriter, r *http.Request) bool {
	v := viewer(r)
	err := s.store.MayManagePlan(r.Context(), v.TenantID, v.UserID)
	var role *store.RoleError
	var leaving *store.PlanLeavingError
	switch {
	case err == nil:
		return true
	case errors.As(err, &role):
		roleRequired(w, role.Need, toManagePlan)
	case errors.As(err, &leaving) && leaving.Own:
		writeError(w, http.StatusForbidden, "role_required", "Your account is being deleted, so you can't manage the plan and billing. Ask another Owner.", "")
	case errors.As(err, &leaving):
		writeError(w, http.StatusForbidden, "role_required", "You are being removed from this team, so you can't manage its plan and billing. Ask another Owner.", "")
	default:
		internalError(w, r, err)
	}
	return false
}

func (s *server) handlePlanChange(w http.ResponseWriter, r *http.Request) {
	var asked choiceAsked
	if !readJSON(w, r, &asked) { // before the turn: a slow browser must not hold it
		return
	}
	ctx, tenantID := r.Context(), viewer(r).TenantID
	// The people counted here are those the subscription must pay for when it has changed.
	end, err := s.SeatTurns.take(ctx, tenantID)
	if err != nil {
		internalError(w, r, err)
		return
	}
	defer end()
	// The one before may have waited long for the billing service: whoever asked may be no Owner now,
	// or be leaving.
	if !s.managesPlan(w, r) {
		return
	}
	// A plan that followed another by the clock is stored first: what is asked for is about it.
	if changed, err := s.store.FollowPlan(store.WithActor(ctx, store.Actor{Name: "Billing service"}), tenantID, s.now().Unix()); err != nil {
		internalError(w, r, err)
		return
	} else if changed {
		s.Hub.Publish(tenantID, 0, events.PlanChanged, nil)
	}
	p, ok := s.currentPlan(w, r)
	if !ok {
		return
	}
	var now store.PlanState
	if p.Record != "" && !p.Ended() {
		now = p
	}
	c, ok := s.checkChoice(w, asked, now) // in the turn: the one before may have changed the seats it has
	if !ok {
		return
	}
	if p.Record == "" || p.Ended() {
		writeError(w, http.StatusConflict, "not_subscribed", "Choose a plan first.", "")
		return
	}
	if err := s.store.ExpireInvitations(ctx, tenantID, s.now().Unix()); err != nil { // the seats they freed are waiting too
		internalError(w, r, err)
		return
	}
	waiting, err := s.store.SeatCheck(ctx, tenantID) // before the count: a seat freed after it stays queued
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		internalError(w, r, err)
		return
	}
	// Written before the mailboxes are counted: one started from here on fits the new plan too.
	wish := store.PlanAsked{Plan: c.plan, Seats: c.seats, At: s.now().UnixMilli()}
	if err := s.store.AskPlan(ctx, tenantID, wish); err != nil {
		internalError(w, r, err)
		return
	}
	notMade := func() {
		if err := s.store.PlanRefused(context.WithoutCancel(ctx), tenantID, wish); err != nil { // it counts for store.AskedFor
			slog.ErrorContext(ctx, "could not forget a change of plan that was not made", "error", err.Error())
		}
	}
	if s.downgradeRefused(w, r, c, false) {
		notMade()
		return
	}
	// Whether the Owner says how many seats the team is to have, some perhaps for people still to
	// come: a seat freed before is then no longer to be given back. Leaving the number as it is, at
	// the other interval, says so only of extra seats, which could not be chosen again, and of a
	// number chosen just before.
	keeps := waiting.TenantID != 0 && c.seats > 0 && (c.seats != p.SeatsAgreed || c.seats > maxSeats(s.billing().Plans[c.plan]) ||
		slices.ContainsFunc(waiting.Kept, func(k store.SeatsChosen) bool { return k.Seats == c.seats }))
	if chosen := (store.SeatsChosen{Record: p.Record, Interval: c.interval, Seats: c.seats}); keeps && !slices.Contains(waiting.Kept, chosen) {
		// Written first: the answer may be lost, or the daemon stop before it has one.
		if err := s.store.KeepSeats(ctx, waiting, append(slices.Clone(waiting.Kept), chosen)); err != nil {
			notMade()
			internalError(w, r, err)
			return
		}
	}
	// With no check waiting, more seats could still be taken for a seat bought in vain, once an
	// invitation fails before anyone knows of them (MAI-438).
	fresh := waiting.TenantID == 0 && c.seats > p.SeatsAgreed
	if fresh {
		now := s.now()
		if err := s.store.ChooseSeats(ctx, tenantID, now.Unix(), now.Add(seatsHeldFor).Unix(), store.SeatsChosen{Record: p.Record, Interval: c.interval, Seats: c.seats}); err != nil {
			notMade()
			internalError(w, r, err)
			return
		}
		waiting.TenantID = tenantID
	}
	// The add-on stays on a Team subscription that keeps the Team plan and goes with any other.
	// Not cut short by the browser leaving: the turn must not end with a change still under way.
	seats, err := s.billing().ChangePlan(context.WithoutCancel(ctx), ext.PlanChange{TenantID: tenantID, Record: p.Record, Plan: c.plan,
		Interval: c.interval, Seats: c.seats, CompanySignIn: p.CompanySignInAddOn && c.plan == store.PlanTeam})
	// Only the billing service knows whether this is the plan already: an earlier change may not be
	// reported yet, or its answer was lost. Where it was, the report is still to come, as after a change.
	same := errors.Is(err, ext.ErrSamePlan)
	if same && (p.Plan.Plan != c.plan || p.Interval != c.interval || p.SeatsAgreed != c.seats) {
		same, seats, err = false, c.seats, nil
	}
	if err != nil {
		if seatsRefused(err) {
			notMade()
		}
		// Seats past what the plan sells can be kept only as far as the billing service sells
		// them at the other interval's price too. Trying again later changes nothing.
		extraNotSold := errors.Is(err, ext.ErrSeatsNotSold) && c.seats > maxSeats(s.billing().Plans[c.plan])
		if fresh && seatsRefused(err) {
			s.settleSeats(ctx, waiting)
		}
		if keeps && (same || seatsRefused(err)) { // it was not made; one asked for before may have been
			kept := waiting.Kept
			if extraNotSold {
				// The Owner is told to write to support to keep the seats, so they stay at the interval
				// they have, for a seat freed before too (MAI-425).
				has := store.SeatsChosen{Record: p.Record, Interval: store.IntervalMonth, Seats: c.seats}
				if c.interval == store.IntervalMonth {
					has.Interval = store.IntervalYear
				}
				if !slices.Contains(kept, has) {
					kept = append(slices.Clone(kept), has)
				}
			}
			if err := s.store.KeepSeats(context.WithoutCancel(ctx), waiting, kept); err != nil {
				slog.ErrorContext(ctx, "could not store which seats stand after a refused change", "error", err.Error())
			}
		}
		if same {
			// It is on that plan now, so none asked for before is still to come (MAI-455).
			if _, err := s.store.SetPlanAgreed(context.WithoutCancel(ctx), tenantID, about(s.billing(), p.Record), c.plan, c.seats, s.now()); err != nil {
				slog.ErrorContext(ctx, "could not store the plan the billing service has", "error", err.Error())
			}
			writeError(w, http.StatusConflict, "same_plan", "This is your plan already.", "")
			return
		}
		if extraNotSold {
			slog.WarnContext(ctx, "billing does not sell the seats a team has at the other interval", "seats", c.seats, "interval", c.interval, "error", err.Error())
			writeError(w, http.StatusConflict, "seats_not_sold", fmt.Sprintf("The billing service can't switch a plan with %d seats by itself, so nothing was changed. Write to support@mailrules.app to switch and keep your %d seats.", c.seats, c.seats), "")
			return
		}
		billingFailed(w, r, "plan change", changeFailed, err)
		return
	}
	still, err := s.store.SetPlanAgreed(context.WithoutCancel(ctx), tenantID, about(s.billing(), p.Record), c.plan, seats, s.now())
	if err != nil {
		slog.ErrorContext(ctx, "could not store the plan the billing service agreed to", "error", err.Error())
	} else if !still {
		billingFailed(w, r, "plan change", changeFailed, errOtherSubscription)
		return
	}
	if keeps || fresh {
		s.settleSeats(ctx, waiting)
	}
	s.writePlan(w, r, http.StatusAccepted, p, true)
}

// settleSeats is store.SettleSeatCheck; a check it could not delete the worker looks at later.
func (s *server) settleSeats(ctx context.Context, check store.SeatCheck) {
	if err := s.store.SettleSeatCheck(context.WithoutCancel(ctx), check); err != nil {
		slog.ErrorContext(ctx, "could not settle a seat check after the owner chose the seats", "error", err.Error())
	}
}

func (s *server) handlePlanPortal(w http.ResponseWriter, r *http.Request) {
	if !s.managesPlan(w, r) {
		return
	}
	p, ok := s.currentPlan(w, r)
	if !ok {
		return
	}
	if p.Record == "" {
		writeError(w, http.StatusConflict, "not_subscribed", "Choose a plan first.", "")
		return
	}
	url, err := s.billing().Portal(r.Context(), viewer(r).TenantID, p.Record)
	if err != nil {
		billingFailed(w, r, "Manage billing", "Manage billing could not be opened. Try again in a few minutes, or write to support@mailrules.app if it keeps failing.", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"url": url})
}

// applyPlan acts on a change of the tenant's plan: a plan that ended stops its mailboxes, one
// bought again starts those that are not paused and still have their secret, and the open
// screens are told.
func (s *server) applyPlan(ctx context.Context, tenantID int64, before, after store.PlanState) {
	if before.Ended() != after.Ended() {
		accounts, err := s.store.TenantAccounts(ctx, tenantID)
		if err != nil {
			slog.ErrorContext(ctx, "could not list the mailboxes of a tenant whose plan changed", "tenant", tenantID, "error", err.Error())
		}
		for _, a := range accounts {
			switch {
			case after.Ended():
				s.StopAccount(a.ID)
			case a.Status != worker.StatusPaused && !a.SecretGone:
				s.StartAccount(a)
			}
		}
	}
	s.Hub.Publish(tenantID, 0, events.PlanChanged, nil)
}

// storedPlan is a module's plan as the store keeps it.
func storedPlan(p ext.Plan) store.Plan {
	out := store.Plan{Plan: p.Plan, Interval: p.Interval, Status: p.Status, Record: p.Record, Seats: p.Seats, CompanySignInAddOn: p.CompanySignInAddOn}
	if !p.PeriodEnd.IsZero() {
		out.PeriodEnd = p.PeriodEnd.Unix()
	}
	if !p.At.IsZero() {
		out.AtMilli = p.At.UnixMilli()
	}
	return out
}

// NextPlan is the build's ext.Billing.Next as the store asks it (store.WithNextPlan), or nil. The
// store asks at every look at the tenant, so an answer that cannot be a plan is reported once for
// each record.
func NextPlan(modules []ext.Module) store.NextPlan {
	b := billingOf(modules)
	if b == nil || b.Next == nil {
		return nil
	}
	var reported sync.Map // the records reported
	return func(record string, at int64) (store.Plan, bool) {
		next, ok := b.Next(record, time.Unix(at, 0))
		p := storedPlan(next)
		if !ok {
			return p, false
		}
		if err := p.Check(); err != nil {
			if _, told := reported.LoadOrStore(record, true); !told {
				slog.Error("a plan ended, and the one the billing module says follows it cannot be used: the tenant's plan has ended", "error", err.Error())
			}
			return p, false
		}
		return p, true
	}
}

// SetPlan records the tenant's plan as the billing module reports it and acts on it (ext.Host).
// The change is recorded in the audit log under the billing service.
func (h host) SetPlan(ctx context.Context, tenantID int64, p ext.Plan) error {
	if _, ok := store.ActorOf(ctx); !ok {
		ctx = store.WithActor(ctx, store.Actor{Name: "Billing service"})
	}
	before, after, err := h.s.store.SetPlan(ctx, tenantID, storedPlan(p), h.s.now().Unix())
	if errors.Is(err, store.ErrNotFound) {
		return ext.ErrNoTenant
	}
	if err != nil {
		return err
	}
	if _, err := h.s.checkCompanySignIn(ctx, tenantID, before, after); err != nil {
		return err
	}
	h.s.applyPlan(ctx, tenantID, before, after)
	return nil
}

// EndPlan has a reported subscription of a tenant nobody is left in ended (ext.Host).
func (h host) EndPlan(ctx context.Context, tenantID int64, record string) (time.Time, bool, error) {
	made, left, err := h.s.store.EndReportedPlan(ctx, tenantID, record, h.s.now().Unix())
	if err != nil || !left {
		return time.Time{}, false, err
	}
	return time.Unix(made, 0), true, nil
}

// Plan returns the tenant's plan as the daemon has it now (ext.Host), with whether it may use
// company sign-in and, for a tenant that lost it, when it stops (checkCompanySignIn, which
// may save that date).
func (h host) Plan(ctx context.Context, tenantID int64) (ext.PlanState, error) {
	p, err := h.s.store.TenantPlan(ctx, tenantID, h.s.now().Unix())
	if errors.Is(err, store.ErrNotFound) {
		return ext.PlanState{}, ext.ErrNoTenant
	}
	if err == nil {
		p, err = h.s.checkCompanySignIn(ctx, tenantID, p, p)
	}
	if err != nil {
		return ext.PlanState{}, err
	}
	t := func(sec int64) time.Time {
		if sec == 0 {
			return time.Time{}
		}
		return time.Unix(sec, 0)
	}
	return ext.PlanState{Plan: ext.Plan{Plan: p.Plan.Plan, Interval: p.Interval, Status: p.Status, PeriodEnd: t(p.PeriodEnd), Record: p.Record,
		Seats: p.Seats, CompanySignInAddOn: p.CompanySignInAddOn}, Made: t(p.Made), TrialEnd: t(p.TrialEnd), EndedAt: t(p.EndedAt),
		CompanySignIn: h.s.portalTeam() != nil && companySignInAllowed(h.s.billing(), p), CompanySignInEnds: t(companySignInEnds(p))}, nil
}

// Who is the signed-in person the request is for (ext.Host).
func (h host) Who(r *http.Request) ext.Who {
	u := user(r)
	return ext.Who{UserID: u.ID, TenantID: u.TenantID, Email: u.Email, Role: u.Role}
}

// origin is a source a checkout script may load from: an https origin, optionally with a
// wildcard for its subdomains.
var origin = regexp.MustCompile(`^https://(\*\.)?[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)+(:[0-9]{1,5})?$`)

// contentPolicy is the Content-Security-Policy of the build: its own origin only, and, for a
// build that sells plans, the origins its checkout script needs, plus inline styles when the
// checkout asks for them (Sources.InlineStyles). Scripts never run inline or through eval.
func contentPolicy(b *ext.Billing) string {
	if b == nil {
		return "default-src 'self'"
	}
	src := b.Sources
	styles := src.Styles
	if src.InlineStyles {
		styles = append([]string{"'unsafe-inline'"}, styles...)
	}
	policy := []string{"default-src 'self'"}
	for _, d := range []struct {
		name    string
		origins []string
	}{{"script-src", src.Scripts}, {"frame-src", src.Frames}, {"connect-src", src.Connect}, {"style-src", styles}, {"img-src", src.Images}} {
		if len(d.origins) > 0 {
			policy = append(policy, d.name+" 'self' "+strings.Join(d.origins, " "))
		}
	}
	return strings.Join(policy, "; ")
}

// checkBilling refuses a Billing the daemon cannot serve: a plan the build sells missing or
// unnamed, a feature that is not one of the build's, a Team plan not sold by the seat or
// another plan that is, a MaxSeats below its MinSeats or past seatCeiling, no Checkout,
// ChangePlan, Portal, Subscription or End, a Script that is not one of the module's Public GET routes, a source that is not an https origin, or company sign-in
// terms it cannot serve (checkCompanySignIn).
func checkBilling(m ext.Module, publicGet map[string]bool, built map[string]bool) error {
	b := m.Billing
	if b.Checkout == nil || b.ChangePlan == nil || b.Portal == nil || b.Subscription == nil || b.End == nil {
		return fmt.Errorf("module %s: Billing needs Checkout, ChangePlan, Portal, Subscription and End", m.Name)
	}
	if err := checkCompanySignIn(m, built[companySignInFeature]); err != nil {
		return err
	}
	known := []string{store.PlanTrial, store.PlanPersonal, store.PlanPro, store.PlanTeam}
	for _, id := range known {
		t, ok := b.Plans[id]
		if !ok && id == store.PlanTeam {
			continue // Team is on sale only when its terms are there
		}
		if !ok || t.Name == "" {
			return fmt.Errorf("module %s: Billing.Plans needs the %s plan, with a name", m.Name, id)
		}
		if t.PerSeat != (id == store.PlanTeam) {
			return fmt.Errorf("module %s: plan %s: only the team plan is sold by the seat (PerSeat), and it must be", m.Name, id)
		}
		if t.PerSeat && (maxSeats(t) < minSeats(t) || maxSeats(t) > seatCeiling) {
			return fmt.Errorf("module %s: plan %s: MaxSeats is %d, and must be from MinSeats (%d) to %d", m.Name, id, t.MaxSeats, minSeats(t), seatCeiling)
		}
		for _, f := range t.Features {
			if !built[f] {
				return fmt.Errorf("module %s: plan %s lists feature %q, which is not one of the build's", m.Name, id, f)
			}
		}
	}
	for id := range b.Plans {
		if !slices.Contains(known, id) {
			return fmt.Errorf("module %s: Billing.Plans has %q, which is not a plan the daemon knows", m.Name, id)
		}
	}
	if !publicGet[b.Script] {
		return fmt.Errorf("module %s: Billing.Script %q is not one of its Public GET routes", m.Name, b.Script)
	}
	for _, list := range [][]string{b.Sources.Scripts, b.Sources.Frames, b.Sources.Connect, b.Sources.Styles, b.Sources.Images} {
		for _, o := range list {
			if !origin.MatchString(o) {
				return fmt.Errorf("module %s: Billing.Sources %q is not an https origin", m.Name, o)
			}
		}
	}
	return nil
}

// endedAskOwner is ext.ErrPlanEnded to someone who cannot buy a plan.
type endedAskOwner struct{}

func (endedAskOwner) Error() string {
	return "Your plan has ended, so MailRules sorts nothing and nothing can be changed. Ask an Owner of your team to subscribe."
}

func (endedAskOwner) Is(target error) bool { return target == ext.ErrPlanEnded }

// planEndedFor is ext.ErrPlanEnded, whose text says what u can do about it.
func planEndedFor(u store.User) error {
	if u.Role != store.RoleOwner {
		return endedAskOwner{}
	}
	return ext.ErrPlanEnded
}

// planEnded is planEndedFor u while their tenant's plan has ended, in a build that sells
// plans: the read-only rule for what a module does on a person's behalf.
func (s *server) planEnded(ctx context.Context, u store.User) error {
	if s.billing() == nil {
		return nil
	}
	p, err := s.store.TenantPlan(ctx, u.TenantID, s.now().Unix())
	if err != nil {
		return fmt.Errorf("the tenant's plan: %w", err)
	}
	if p.Ended() {
		return planEndedFor(u)
	}
	return nil
}
