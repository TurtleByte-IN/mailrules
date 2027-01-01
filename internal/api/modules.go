package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/TurtleByte-IN/mailrules/ext"
	"github.com/TurtleByte-IN/mailrules/internal/composer"
	"github.com/TurtleByte-IN/mailrules/internal/crypto"
	"github.com/TurtleByte-IN/mailrules/internal/events"
	"github.com/TurtleByte-IN/mailrules/internal/models"
	"github.com/TurtleByte-IN/mailrules/internal/store"
)

// optionalRoutes are the endpoints of the contract that a module provides (x-module in
// api/openapi.yaml): feature is how the refusal names it while no module serves the route.
var optionalRoutes = []struct{ method, path, module, feature string }{
	{http.MethodPost, "/api/rules/suggest", "suggest", "Suggest from my mail"},
}

// gatedRoutes are the daemon's own routes that work only with a module of the build
// (x-module in api/openapi.yaml names the feature): each answers 404 not_available while no
// module provides it.
var gatedRoutes = []struct{ method, path, module string }{
	{http.MethodPost, "/api/auth/delete-account", "delete_account"},
	{http.MethodGet, "/api/notifications", "notifications"},
	{http.MethodPost, "/api/notifications/destinations", "notifications"},
	{http.MethodDelete, "/api/notifications/destinations/{id}", "notifications"},
	{http.MethodGet, "/api/activity/questions", "move_questions"},
	{http.MethodPost, "/api/activity/questions/{id}/answer", "move_questions"},
	{http.MethodGet, "/api/plan", "billing"},
	{http.MethodPost, "/api/plan/checkout", "billing"},
	{http.MethodPost, "/api/plan/change", "billing"},
	{http.MethodGet, "/api/plan/portal", "billing"},
	{http.MethodGet, "/api/members", "team"},
	{http.MethodPatch, "/api/members/{id}", "team"},
	{http.MethodDelete, "/api/members/{id}", "team"},
	{http.MethodGet, "/api/invitations", "team"},
	{http.MethodPost, "/api/invitations", "team"},
	{http.MethodDelete, "/api/invitations/{id}", "team"},
	{http.MethodGet, "/api/audit", "team"},
	{http.MethodPost, "/api/plan/company-sign-in", "billing"},
	{http.MethodGet, "/api/company-sign-in", "company_sign_in"},
	{http.MethodPost, "/api/company-sign-in/portal", "company_sign_in"},
}

// moduleRoutes are the routes the modules serve, then a refusal for each optional route of
// the contract none of them serves. The signed-in routes of a module whose feature a plan
// gates answer 403 plan_required to a tenant whose plan does not include it, and one that
// names a Role 403 role_required to anyone with less.
func (s *server) moduleRoutes() []route {
	var out []route
	served := map[string]bool{}
	gated := gatedFeatures(s.billing())
	for _, m := range s.Modules {
		if m.Routes == nil {
			continue
		}
		for _, r := range m.Routes(host{s}) {
			h := r.Handler
			if !r.Public && slices.Contains(gated, m.Name) {
				h = s.planFeatureOnly(m.Name, h)
			}
			rt := route{method: r.Method, path: r.Path, handler: h, public: r.Public, webhook: r.Webhook}
			if !r.Public && r.Role != "" {
				rt = rt.need(r.Role, toUseModule)
			}
			out = append(out, rt)
			served[r.Method+" "+r.Path] = true
		}
	}
	for _, o := range optionalRoutes {
		if served[o.method+" "+o.path] {
			continue
		}
		msg := o.feature + " is not included in this build of MailRules."
		out = append(out, route{method: o.method, path: o.path, handler: func(w http.ResponseWriter, _ *http.Request) {
			writeError(w, http.StatusNotFound, "not_available", msg, "")
		}})
	}
	return out
}

// features are the flags GET /api/settings reports, before a plan has a say
// (tenantFeatures): the later-phase ones, then each module's name, on, oauth_providers while
// a module connects mailboxes with one-click sign-in (GET /api/presets says for which
// providers), notifications while a module delivers rule notifications, draft_replies while a
// module writes draft replies, delete_account while a module signs people in (the hosted
// build), whether or not it can delete them at its sign-in service, billing while a module
// sells plans, team while a module invites people to a tenant, and company_sign_in while that
// module also offers company sign-in.
func (s *server) features() map[string]bool { return buildFeatures(s.Modules) }

// buildFeatures are the features of a build with these modules (server.features).
func buildFeatures(modules []ext.Module) map[string]bool {
	out := maps.Clone(features)
	for _, m := range modules {
		out[m.Name] = true
		if m.Mailboxes != nil {
			out["oauth_providers"] = true
		}
		if m.Notifications != nil {
			out["notifications"] = true
		}
		if m.Drafts != nil {
			out["draft_replies"] = true
		}
		if m.Moves != nil {
			out["move_questions"] = true
		}
		if m.SignIn != "" {
			out["delete_account"] = true
		}
		if m.Billing != nil {
			out["billing"] = true
		}
		if m.Team != nil {
			out["team"] = true
			out[companySignInFeature] = out[companySignInFeature] || m.Team.AdminPortal != nil
		}
	}
	return out
}

// host is what a module's routes get of the daemon (ext.Host): the helpers the built-in
// routes answer with, and read-only access to the mail, the rules and the models.
type host struct{ s *server }

func (h host) ReadJSON(w http.ResponseWriter, r *http.Request, v any) bool { return readJSON(w, r, v) }
func (h host) WriteJSON(w http.ResponseWriter, status int, v any)          { writeJSON(w, status, v) }
func (h host) Invalid(w http.ResponseWriter, path, message string)         { invalid(w, path, message) }
func (h host) Fail(w http.ResponseWriter, r *http.Request, err error)      { h.s.modelFail(w, r, err) }
func (h host) WantsStream(r *http.Request) bool                            { return wantsStream(r) }
func (h host) EventStream(w http.ResponseWriter) ext.EventStream {
	return &moduleStream{eventStream{w: w}}
}
func (h host) UserID(r *http.Request) int64 { return user(r).ID }

// Scope refuses an account the signed-in user does not see as it refuses a missing one
// (400 invalid_input at account_id).
func (h host) Scope(w http.ResponseWriter, r *http.Request, in ext.ScopeInput) (ext.Scope, bool) {
	c, ok := h.s.scope(w, r, in)
	return ext.Scope{AccountID: c.AccountID, Folder: c.Folder, Since: c.Since, Limit: c.Limit}, ok
}

// Mail reads an account's mail. The id must come from Scope, which checked that the user
// sees the account.
func (h host) Mail(accountID int64) (ext.Mail, error) {
	mb, err := h.s.reader(accountID)
	if err != nil {
		return nil, err
	}
	return composer.Scanner{Store: h.s.store, Mailbox: mb, AccountID: accountID}, nil
}

// Folders lists an account's folders. The id must come from Scope.
func (h host) Folders(ctx context.Context, accountID int64) ([]string, error) {
	a := &store.Account{ID: accountID}
	return composer.Composer{Store: h.s.store}.Folders(ctx, store.Viewer{}, a)
}

// Rules are the rules of the user's tenant.
func (h host) Rules(ctx context.Context, userID int64) ([]ext.Rule, error) {
	u, err := h.s.store.User(ctx, userID)
	if err != nil {
		return nil, err
	}
	return h.s.store.Rules(ctx, u.TenantID)
}

// errNoUser is what a Host call that needs the signed-in user answers when ctx is not a
// signed-in request's context.
var errNoUser = errors.New("no signed-in user in the context: pass the request's context")

// Composer is the generative model of the signed-in user's tenant; ctx must be the
// request's context.
func (h host) Composer(ctx context.Context) (ext.Generator, error) {
	u, ok := ctxUser(ctx)
	if !ok {
		return nil, errNoUser
	}
	gen, err := h.s.modelSource().Composer(ctx, u.TenantID)
	if err != nil {
		return nil, err // not gen: a nil models.Generator is not a nil ext.Generator
	}
	return gen, nil
}

// RecordUsage books a model call to the signed-in user's tenant, marked when it went out on
// an operator key; ctx must be the request's context.
func (h host) RecordUsage(ctx context.Context, purpose string, u ext.Usage) {
	who, ok := ctxUser(ctx)
	if !ok {
		slog.WarnContext(ctx, "could not record model usage", "error", errNoUser.Error())
		return
	}
	var ledger models.UsageStore = store.Ledger{Store: h.s.store, TenantID: who.TenantID}
	if h.s.Settings != nil {
		ledger = h.s.Settings.Ledger(ctx, who.TenantID)
	}
	if err := ledger.AddUsage(ctx, h.s.now().UTC().Format("2006-01-02"), u.Provider, u.Model, purpose, 1,
		u.TokensIn, u.TokensOut, u.CostUSD); err != nil {
		slog.WarnContext(ctx, "could not record model usage", "error", err.Error())
	}
}

// UsageChanged nudges the open streams of the signed-in user's tenant to read their usage
// again; ctx must be the request's. The nudge carries no data (events.Event).
func (h host) UsageChanged(ctx context.Context) {
	who, ok := ctxUser(ctx)
	if !ok {
		slog.WarnContext(ctx, "could not announce a usage change", "error", errNoUser.Error())
		return
	}
	h.s.Hub.Publish(who.TenantID, 0, events.UsageUpdated, nil)
}

// errIdentity is an Identity a module passed with a field missing.
var errIdentity = errors.New("sign in: identity needs a provider, subject, email and tenant")

// SignIn finds or makes the identity's user and starts the browser's session (ext.Host). It
// takes the visitor's source out of the browser (takeSource) whoever signed in, and tells
// the modules of a person it made a user for (ext.Module.SignedUp).
func (h host) SignIn(w http.ResponseWriter, r *http.Request, id ext.Identity) (int64, error) {
	in := store.Identity{Provider: id.Provider, Subject: id.Subject, Email: strings.TrimSpace(id.Email), Tenant: id.Tenant}
	if in.Provider == "" || in.Subject == "" || in.Email == "" || in.Tenant == "" {
		return 0, errIdentity
	}
	made, err := h.s.signInSeated(r.Context(), in)
	if err != nil {
		return 0, err
	}
	u := made.User
	src := h.s.takeSource(w, r)
	if made.NewUser {
		for i := range h.s.Modules {
			if told := h.s.Modules[i].SignedUp; told != nil {
				told(r.Context(), ext.SignUp{UserID: u.ID, TenantID: u.TenantID, NewTenant: made.NewTenant, Source: src})
			}
		}
	}
	if err := h.s.startSession(w, r, u.ID); err != nil {
		return 0, fmt.Errorf("sign in: start session: %w", err)
	}
	h.s.security(r, ext.SecuritySignIn, ext.SecurityOK, u)
	return u.ID, nil
}

// EndSessions ends every session of the identity's user (ext.Host).
func (h host) EndSessions(ctx context.Context, provider, subject string) error {
	return h.s.store.EndIdentitySessions(ctx, provider, subject)
}

// EndSessionsBefore ends the sessions of the identity's user that started at before or earlier
// (ext.Host).
func (h host) EndSessionsBefore(ctx context.Context, provider, subject string, before time.Time) error {
	if before.IsZero() {
		return errors.New("end sessions: no time to end them before")
	}
	return h.s.store.EndIdentitySessionsBefore(ctx, provider, subject, before.Unix())
}

// ForgetIdentity ends the identity's sessions, frees its email, deletes its secrets and
// schedules the removal of the rest of its data (ext.Host). It is recorded in the tenant's
// audit log under the sign-in service.
func (h host) ForgetIdentity(ctx context.Context, provider, subject string) error {
	if _, ok := store.ActorOf(ctx); !ok {
		ctx = store.WithActor(ctx, store.Actor{Name: "Sign-in service"})
	}
	return h.s.forgetIdentity(ctx, provider, subject, h.s.store.ForgetIdentity)
}

// PeopleLeaving lists who is being removed or deletes their own account in the tenant of the
// organisation (ext.Host).
func (h host) PeopleLeaving(ctx context.Context, provider, organisation string) ([]string, error) {
	return h.s.store.PeopleLeaving(ctx, provider, organisation)
}

// RemovedMember reports whether the team of id.Tenant removed them for good (ext.Host).
func (h host) RemovedMember(ctx context.Context, id ext.Identity) (bool, error) {
	return h.s.store.RemovedMember(ctx, store.Identity{Provider: id.Provider, Subject: id.Subject, Email: id.Email, Tenant: id.Tenant}, h.s.now().Unix())
}

// forgetIdentity forgets a person with forget: store.ForgetIdentity for one the sign-in
// service deleted, store.DeleteOwnAccount for one who deleted their own account. The
// person's mailboxes are stopped first, so nothing is logged in to them when their secrets
// go, and again after, for one started meanwhile (it could no longer log in; this ends a
// session it has). An owner who leaves a team that goes on leaves no checkout open.
func (s *server) forgetIdentity(ctx context.Context, provider, subject string,
	forget func(ctx context.Context, provider, subject string, now int64) (store.Forget, error)) error {
	before, err := s.store.IdentityMailboxes(ctx, provider, subject)
	if err != nil {
		return err
	}
	for _, id := range before {
		s.StopAccount(id)
	}
	f, err := forget(ctx, provider, subject, s.now().Unix())
	if err != nil {
		return err
	}
	for _, id := range f.Accounts {
		s.StopAccount(id)
		if a, err := s.store.Account(ctx, id); err == nil {
			s.Hub.Publish(f.TenantID, id, events.AccountStatus, a)
		}
	}
	if f.UserID != 0 {
		slog.InfoContext(ctx, "forgot a deleted person", "user_id", f.UserID, "tenant_id", f.TenantID,
			"mailbox_secrets_deleted", len(f.Accounts), "model_keys_deleted", f.Keys)
	}
	if f.OwnerLeft {
		s.closeCheckouts(ctx, f.TenantID)
	}
	return nil
}

// SignInFailed sends the browser to the sign-in screen with code (ext.Host).
func (h host) SignInFailed(w http.ResponseWriter, r *http.Request, code string) {
	h.s.security(r, ext.SecuritySignIn, code, store.User{})
	http.Redirect(w, r, "/?signin_error="+url.QueryEscape(code), http.StatusSeeOther)
}

// SignInFailedAtService tells the modules of a sign-in the service refused by itself (ext.Host).
func (h host) SignInFailedAtService(ctx context.Context, f ext.FailedSignIn) error {
	e := ext.SecurityEvent{Time: f.Time, Action: ext.SecuritySignIn, Result: f.Reason, IP: f.IP}
	if f.Subject != "" {
		var err error
		if e.UserID, e.TenantID, err = h.s.store.IdentityUser(ctx, f.Provider, f.Subject); err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
	}
	TellSecurity(h.s.Modules, e)
	return nil
}

// signIn is the module that signs people in, or nil in a build with password sign-in.
func (s *server) signIn() *ext.Module {
	for i := range s.Modules {
		if s.Modules[i].SignIn != "" {
			return &s.Modules[i]
		}
	}
	return nil
}

// CheckModules refuses a build whose modules, or mode (MAILRULES_MODE), the daemon cannot
// serve: a Webhook route that is not Public, a SignIn or SignOut that does not name one of
// its module's Public GET routes, a SignOut or DeleteIdentity without SignIn, more than one
// module with SignIn, and cloud mode with no module that signs people in; a Mailboxes with no
// Login, with a provider other than gmail or outlook, with gmail but no Google client ID
// (or Google without gmail, or an admin help page not on https), or whose Connect is not
// one of its module's signed-in GET routes, and more than one module with Mailboxes; a
// MailboxForm for a provider other than proton, or whose Path is not one of its module's
// signed-in POST routes under /api/, and two forms for one provider; a MailboxRemoved with
// neither Mailboxes nor MailboxForms; a Notifications with no Notify or no kind, or a kind
// other than webhook or slack, and more than one module with Notifications; a Drafts with no
// Write, and more than one module with Drafts; a Moves with no Moved or a negative Every,
// and more than one module with Moves; a Billing the daemon
// cannot serve (checkBilling), and more than one module with Billing; and a Keys the daemon
// cannot use (KeyModule). The daemon calls it before it serves anything.
func CheckModules(mode string, modules []ext.Module) error {
	var signIn, mailboxes, notifiers, drafters, movers, billers, teams, helpers []string
	built := buildFeatures(modules)
	forms := map[string]string{} // provider: the module whose form connects it
	for _, m := range modules {
		publicGet, signedInGet, signedInPost := map[string]bool{}, map[string]bool{}, map[string]bool{}
		if m.Routes != nil {
			for _, r := range m.Routes(host{&server{}}) {
				if r.Webhook && !r.Public {
					return fmt.Errorf("module %s: route %s %s is a Webhook but not Public", m.Name, r.Method, r.Path)
				}
				if r.Role != "" && (store.RoleRank(r.Role) == 0 || r.Public) {
					return fmt.Errorf("module %s: route %s %s has Role %q: it must be one of the Role constants, on a route that is not Public", m.Name, r.Method, r.Path, r.Role)
				}
				if r.Method == http.MethodGet {
					publicGet[r.Path] = publicGet[r.Path] || r.Public
					signedInGet[r.Path] = signedInGet[r.Path] || !r.Public
				}
				if r.Method == http.MethodPost && !r.Public {
					signedInPost[r.Path] = true
				}
			}
		}
		if mb := m.Mailboxes; mb != nil {
			if mb.Login == nil || len(mb.Providers) == 0 {
				return fmt.Errorf("module %s: Mailboxes needs Login and at least one provider", m.Name)
			}
			for _, p := range mb.Providers {
				if !slices.Contains(oneClickPresets, p) {
					return fmt.Errorf("module %s: Mailboxes provider %q must be one of %s", m.Name, p, strings.Join(oneClickPresets, ", "))
				}
			}
			if err := checkGoogle(m.Name, mb); err != nil {
				return err
			}
			if !signedInGet[mb.Connect] {
				return fmt.Errorf("module %s: Mailboxes Connect %q is not one of its GET routes served to a signed-in user", m.Name, mb.Connect)
			}
			mailboxes = append(mailboxes, m.Name)
		}
		for _, f := range m.MailboxForms {
			if !slices.Contains(formPresets, f.Provider) {
				return fmt.Errorf("module %s: MailboxForm provider %q must be one of %s", m.Name, f.Provider, strings.Join(formPresets, ", "))
			}
			if !signedInPost[f.Path] || !strings.HasPrefix(f.Path, "/api/") {
				return fmt.Errorf("module %s: MailboxForm Path %q is not one of its POST routes under /api/ served to a signed-in user", m.Name, f.Path)
			}
			if other, ok := forms[f.Provider]; ok {
				return fmt.Errorf("modules %s and %s both have a sign-in form for %s", other, m.Name, f.Provider)
			}
			forms[f.Provider] = m.Name
		}
		if m.MailboxRemoved != nil && m.Mailboxes == nil && len(m.MailboxForms) == 0 {
			return fmt.Errorf("module %s: MailboxRemoved is set without Mailboxes or MailboxForms", m.Name)
		}
		if n := m.Notifications; n != nil {
			if n.Notify == nil || len(n.Kinds) == 0 {
				return fmt.Errorf("module %s: Notifications needs Notify and at least one kind", m.Name)
			}
			for _, k := range n.Kinds {
				if !slices.Contains(notificationKinds, k) {
					return fmt.Errorf("module %s: Notifications kind %q must be one of %s", m.Name, k, strings.Join(notificationKinds, ", "))
				}
			}
			notifiers = append(notifiers, m.Name)
		}
		if d := m.Drafts; d != nil {
			if d.Write == nil {
				return fmt.Errorf("module %s: Drafts needs Write", m.Name)
			}
			drafters = append(drafters, m.Name)
		}
		if mv := m.Moves; mv != nil {
			if mv.Moved == nil || mv.Every < 0 {
				return fmt.Errorf("module %s: Moves needs Moved and an Every that is not negative", m.Name)
			}
			movers = append(movers, m.Name)
		}
		if m.SignOut != "" && m.SignIn == "" {
			return fmt.Errorf("module %s: SignOut is set without SignIn", m.Name)
		}
		if m.DeleteIdentity != nil && m.SignIn == "" {
			return fmt.Errorf("module %s: DeleteIdentity is set without SignIn", m.Name)
		}
		if (m.DeleteIdentity == nil) != (m.IdentityDeleted == nil) {
			return fmt.Errorf("module %s: DeleteIdentity and IdentityDeleted need each other", m.Name)
		}
		for field, path := range map[string]string{"SignIn": m.SignIn, "SignOut": m.SignOut} {
			if path != "" && !publicGet[path] {
				return fmt.Errorf("module %s: %s %q is not one of its Public GET routes", m.Name, field, path)
			}
		}
		if m.SignIn != "" {
			signIn = append(signIn, m.Name)
		}
		if m.Billing != nil {
			if err := checkBilling(m, publicGet, built); err != nil {
				return err
			}
			billers = append(billers, m.Name)
		}
		if t := m.Team; t != nil {
			if t.Invite == nil || t.Revoke == nil || t.RemoveMember == nil || t.MemberRemoved == nil {
				return fmt.Errorf("module %s: Team needs Invite, Revoke, RemoveMember and MemberRemoved", m.Name)
			}
			if (t.AdminPortal == nil) != (t.Connection == nil) {
				return fmt.Errorf("module %s: Team needs AdminPortal and Connection together, or neither", m.Name)
			}
			teams = append(teams, m.Name)
		}
		if h := m.SetupHelp; h != nil {
			if u, err := url.Parse(h.PricingURL); err != nil || u.Scheme != "https" || u.Host == "" {
				return fmt.Errorf("module %s: SetupHelp PricingURL %q must be an https URL", m.Name, h.PricingURL)
			}
			helpers = append(helpers, m.Name)
		}
	}
	if len(signIn) > 1 {
		return fmt.Errorf("more than one module signs people in: %s", strings.Join(signIn, ", "))
	}
	if len(mailboxes) > 1 {
		return fmt.Errorf("more than one module connects mailboxes with one-click sign-in: %s", strings.Join(mailboxes, ", "))
	}
	if len(notifiers) > 1 {
		return fmt.Errorf("more than one module delivers rule notifications: %s", strings.Join(notifiers, ", "))
	}
	if len(drafters) > 1 {
		return fmt.Errorf("more than one module writes draft replies: %s", strings.Join(drafters, ", "))
	}
	if len(movers) > 1 {
		return fmt.Errorf("more than one module learns from the person's moves: %s", strings.Join(movers, ", "))
	}
	if len(billers) > 1 {
		return fmt.Errorf("more than one module sells plans: %s", strings.Join(billers, ", "))
	}
	if len(teams) > 1 {
		return fmt.Errorf("more than one module invites people to a team: %s", strings.Join(teams, ", "))
	}
	if len(helpers) > 1 {
		return fmt.Errorf("more than one module asks for the setup-help emails: %s", strings.Join(helpers, ", "))
	}
	if len(helpers) == 1 && (len(signIn) == 0 || len(billers) == 0) {
		return fmt.Errorf("module %s: SetupHelp needs a module that signs people in and one that sells plans, and this build lacks one", helpers[0])
	}
	if len(teams) == 1 && len(signIn) == 0 {
		return fmt.Errorf("module %s: Team needs a module that signs people in, and this build has none", teams[0])
	}
	if mode == "cloud" && len(signIn) == 0 {
		return errors.New("MAILRULES_MODE=cloud needs a module that signs people in, and this build has none")
	}
	_, err := KeyModule(modules)
	return err
}

// KeyModule is the key provider of the build's module that holds the keys (ext.Module.Keys),
// nil when none does. It refuses more than one, and a KeyID that is empty, longer than 255
// bytes or the master key's ("master").
func KeyModule(modules []ext.Module) (ext.KeyProvider, error) {
	var p ext.KeyProvider
	var named []string
	for _, m := range modules {
		if m.Keys == nil {
			continue
		}
		switch id := m.Keys.KeyID(); {
		case id == "" || len(id) > 255:
			return nil, fmt.Errorf("module %s: Keys has a KeyID of %d bytes; it needs 1 to 255", m.Name, len(id))
		case id == crypto.MasterKeyID:
			return nil, fmt.Errorf("module %s: Keys has the KeyID %q, which is the master key's", m.Name, id)
		}
		p = m.Keys
		named = append(named, m.Name)
	}
	if len(named) > 1 {
		return nil, fmt.Errorf("more than one module holds the keys: %s", strings.Join(named, ", "))
	}
	return p, nil
}

// moduleStream is eventStream as a module writes it (ext.EventStream).
type moduleStream struct{ es eventStream }

func (m *moduleStream) Send(event string, v any) { m.es.send(event, v) }
func (m *moduleStream) Started() bool            { return m.es.started }
func (m *moduleStream) Fail(err error, code, message string) {
	m.es.send("error", streamFailure(err, code, message))
}
