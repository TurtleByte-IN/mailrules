package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/TurtleByte-IN/mailrules/ext"
	"github.com/TurtleByte-IN/mailrules/internal/mail"
	"github.com/TurtleByte-IN/mailrules/internal/settings"
	"github.com/TurtleByte-IN/mailrules/internal/store"
	"github.com/TurtleByte-IN/mailrules/internal/worker"
)

// A forgotten person's one-click mailbox loses its refresh token at once and waits in
// reconnect_needed; coming back, Reconnect through the API is refused and signing in to
// the provider again (the module's reconnect) starts it.
func TestModuleForgetOneClickMailbox(t *testing.T) {
	var e *env
	e = newEnvWith(t, func(o *Options) {
		o.ConnectOAuth = func(_ context.Context, acct store.Account, _ *string) (mail.Mailbox, error) { return e.box(acct), nil }
	}, signInModule(), oneClickModule())
	e.signInAs("sub-jo", "jo@example.test", "org-jo")
	r := e.do(http.MethodGet, "/api/oneclick/connect?provider=outlook&address=jo@outlook.test&secret=refresh-1", "")
	if r.status != http.StatusSeeOther {
		t.Fatalf("add = %d %s", r.status, r.raw)
	}
	var acct int64 = 1
	eventually(t, "the one-click mailbox to be live", func() bool {
		a, err := e.st.Account(t.Context(), acct)
		return err == nil && a.OAuth && a.Status == worker.StatusLive
	})

	server := &client{t: t, h: e.h, cookies: map[string]string{}, noCSRF: true}
	if r := server.do(http.MethodPost, forgetPath+"?sub=sub-jo", ""); r.status != http.StatusNoContent {
		t.Fatalf("forget = %d %s", r.status, r.raw)
	}
	if _, err := e.mgr.Mailbox(acct); err == nil {
		t.Error("the one-click mailbox is still running")
	}
	if _, err := e.st.AccountSecret(t.Context(), acct); !errors.Is(err, store.ErrNoSecret) {
		t.Errorf("its refresh token: %v, want ErrNoSecret", err)
	}
	logins := e.logins.Load()

	back := e.browser()
	back.signInAs("sub-jo", "jo@example.test", "org-jo")
	a := back.call(http.MethodGet, fmt.Sprintf("/api/accounts/%d", acct), "", http.StatusOK)["account"].(map[string]any)
	if a["status"] != worker.StatusReconnectNeeded {
		t.Errorf("the one-click mailbox after coming back = %v, want reconnect_needed", a)
	}
	back.refuse(http.MethodPost, fmt.Sprintf("/api/accounts/%d/reconnect", acct), "", http.StatusUnprocessableEntity, "reconnect_needed", "")
	back.refuse(http.MethodPost, fmt.Sprintf("/api/accounts/%d/test", acct), "", http.StatusUnprocessableEntity, "reconnect_needed", "")
	if n := e.logins.Load(); n != logins {
		t.Errorf("%d logins after forget", n-logins)
	}

	// Signing in to the provider again brings it back.
	r = back.do(http.MethodGet, fmt.Sprintf("/api/oneclick/connect?account=%d&address=jo@outlook.test&secret=refresh-2", acct), "")
	if r.status != http.StatusSeeOther {
		t.Fatalf("reconnect = %d %s", r.status, r.raw)
	}
	eventually(t, "the reconnected mailbox to be live", func() bool {
		a, err := e.st.Account(t.Context(), acct)
		_, mbErr := e.mgr.Mailbox(acct)
		return err == nil && a.Status == worker.StatusLive && !a.SecretGone && mbErr == nil
	})
}

// placeWorld is someone alone on a plan of one mailbox whose sign-in was deleted and who is back:
// their mailbox (id 1), added by add, waits without a secret. take connects another mailbox, which
// uses the place, and returns what frees it.
func placeWorld(t *testing.T, e *env, add func()) (back *env, take func() (free func())) {
	t.Helper()
	e.signInAs("sub-jo", "jo@example.test", "org-jo")
	add()
	server := &client{t: t, h: e.h, cookies: map[string]string{}, noCSRF: true}
	if r := server.do(http.MethodPost, forgetPath+"?sub=sub-jo", ""); r.status != http.StatusNoContent {
		t.Fatalf("forget = %d %s", r.status, r.raw)
	}
	back = e.browser()
	back.signInAs("sub-jo", "jo@example.test", "org-jo")
	a, err := e.st.Account(t.Context(), 1)
	if err != nil || !a.SecretGone {
		t.Fatalf("the mailbox once back = %+v, %v; want it without a secret", a, err)
	}
	return back, func() func() {
		other, err := e.st.CreateAccount(t.Context(), store.Account{UserID: a.UserID, Label: "other", Preset: "generic", Host: "h", Port: 993,
			TLSMode: "implicit", Username: "other@example.test"}, "pw")
		if err != nil {
			t.Error(err)
		}
		return func() {
			if _, err := e.st.DeleteAccount(t.Context(), other.ID, e.ck.t.Unix()); err != nil {
				t.Error(err)
			}
		}
	}
}

// Coming back to a plan whose places are used, the one-click mailbox stays stopped: the module is
// told there is no place before the provider is asked for anything, and also when the place goes
// while the provider answers.
func TestReconnectOneClickFindsNoPlace(t *testing.T) {
	logins := 0
	during := func() {}
	var e *env
	e = newEnvWith(t, func(o *Options) {
		o.ConnectOAuth = func(_ context.Context, acct store.Account, secret *string) (mail.Mailbox, error) {
			if secret != nil {
				logins++
				during()
			}
			return e.box(acct), nil
		}
	}, signInModule(), oneClickModule(), limitsModule(ext.Limits{Mailboxes: 1}))
	back, take := placeWorld(t, e, func() {
		if r := e.do(http.MethodGet, "/api/oneclick/connect?provider=outlook&address=jo@outlook.test&secret=refresh-1", ""); r.status != http.StatusSeeOther {
			t.Fatalf("add = %d %s", r.status, r.raw)
		}
	})
	logins = 0
	reconnect := func(when, want string, asked int) {
		t.Helper()
		r := back.do(http.MethodGet, "/api/oneclick/connect?account=1&address=jo@outlook.test&secret=refresh-2", "")
		if got := r.header.Get("Location"); got != "/#/accounts?"+want || logins != asked {
			t.Errorf("%s: %d %s %s after %d logins; want %s after %d", when, r.status, got, r.raw, logins, want, asked)
		}
		if _, err := e.st.AccountSecret(t.Context(), 1); (err == nil) != (want == "reconnected=1") {
			t.Errorf("%s: its refresh token: %v", when, err)
		}
	}
	free := take()
	reconnect("no place", "mailbox_error=no_place", 0)
	free()
	during = func() { free = take() }
	reconnect("the place goes during the login", "mailbox_error=no_place", 1)
	free()
	during = func() {}
	reconnect("room", "reconnected=1", 2)
}

// The same with a password, sent together with a new server and name: nothing is dialed without a
// place, and when the place goes during the login none of the edits is saved.
func TestNewPasswordFindsNoPlace(t *testing.T) {
	logins := 0
	during := func() {}
	var e *env
	e = newEnvWith(t, func(o *Options) {
		o.Connect = func(_ context.Context, acct store.Account, _ string) (mail.Mailbox, string, error) {
			logins++
			during()
			return e.box(acct), acct.Username, nil
		}
	}, signInModule(), limitsModule(ext.Limits{Mailboxes: 1}))
	back, take := placeWorld(t, e, func() { e.call(http.MethodPost, "/api/accounts", accountBody, http.StatusCreated) })
	was, err := e.st.Account(t.Context(), 1)
	if err != nil {
		t.Fatal(err)
	}
	logins = 0
	const edit = `{"password":"app-password-5678","host":"imap2.example.test","label":"Renamed"}`
	// Jo is the Owner, so is told what an Owner can do.
	todo := "Choose a larger plan or more seats on Plan and billing, or remove a mailbox or a teammate first."
	refused := func(when string, asked int) {
		t.Helper()
		want := "This mailbox stays stopped: your plan allows 1 mailbox, and 1 other is connected. " + todo
		r := back.do(http.MethodPatch, "/api/accounts/1", edit)
		if r.status != http.StatusConflict || r.body.Error.Code != "mailbox_limit" || r.body.Error.Path != "password" || r.body.Error.Message != want || logins != asked {
			t.Errorf("%s: %d %s after %d logins; want %q after %d", when, r.status, r.raw, logins, want, asked)
		}
		if a, err := e.st.Account(t.Context(), 1); err != nil || !a.SecretGone || a.Label != was.Label || a.Host != was.Host {
			t.Errorf("%s: the mailbox is now %+v, %v; want nothing changed", when, a, err)
		}
	}
	free := take()
	refused("no place", 0)
	free()
	during = func() { free = take() }
	refused("the place goes during the login", 1)
	during = func() {}
	// No larger plan can be bought while a payment is due (MAI-464).
	if _, _, err := e.st.SetPlan(t.Context(), was.TenantID, store.Plan{Plan: store.PlanPersonal, Interval: store.IntervalMonth, Status: store.StatusPastDue,
		Record: "sub_t"}, e.ck.t.Unix()); err != nil {
		t.Fatal(err)
	}
	todo = "Your last payment failed, so your plan can't be made larger yet. Update the payment method on Plan and billing, or remove a mailbox or a teammate first."
	refused("no place, a payment due", 1)
	free()
	back.call(http.MethodPatch, "/api/accounts/1", edit, http.StatusOK)
	if a, err := e.st.Account(t.Context(), 1); err != nil || a.SecretGone || a.Label != "Renamed" || a.Host != "imap2.example.test" {
		t.Errorf("once there is room: %+v, %v", a, err)
	}
}

// A person the sign-in service deleted, forgotten through ext.Host.ForgetIdentity: signed
// out at once, their mailbox stopped and its password deleted, their tenant's model keys
// deleted, their email free for the service's new id for them, who gets a new, empty user.
// The old identity coming back within the wait gets its mailbox back, stopped and asking
// for a new password, which starts it again.
func TestModuleForgetIdentity(t *testing.T) {
	e := newEnv(t, signInModule())
	e.signInAs("sub-old", "cara@example.test", "org-cara")
	acct := e.tenantAccount("cara@imap.example.test")
	tenant := e.tenantOf("cara@example.test")
	key := "sk-test-cara"
	if err := e.sett.Apply(t.Context(), tenant, settings.Patch{Keys: map[string]string{"openai_api_key": key}}); err != nil {
		t.Fatal(err)
	}

	server := &client{t: t, h: e.h, cookies: map[string]string{}, noCSRF: true}
	for range 2 { // the second call changes nothing
		if r := server.do(http.MethodPost, forgetPath+"?sub=sub-old", ""); r.status != http.StatusNoContent {
			t.Fatalf("forget = %d %s", r.status, r.raw)
		}
	}
	if r := e.do(http.MethodGet, "/api/accounts", ""); r.status != http.StatusUnauthorized {
		t.Errorf("after forget the old session answers %d %s", r.status, r.raw)
	}
	// Stopped at once, its password and the model key deleted, and nothing logs in again.
	if _, err := e.mgr.Mailbox(acct); err == nil {
		t.Error("the forgotten person's mailbox is still running")
	}
	if n := e.count(`SELECT COUNT(*) FROM accounts WHERE length(secret_enc) > 0 OR length(dek_enc) > 0`); n != 0 {
		t.Errorf("%d mailbox secrets left", n)
	}
	if n := e.count(`SELECT COUNT(*) FROM settings WHERE key LIKE 'key.%'`); n != 0 {
		t.Errorf("%d model keys left", n)
	}
	logins := e.logins.Load()

	// The same person under a new id: no email_in_use, and nothing of the old user.
	fresh := e.browser()
	if to := fresh.signInAs("sub-new", "cara@example.test", "org-cara-2"); to != "/" {
		t.Fatalf("the new identity was sent to %q", to)
	}
	if got := fresh.call(http.MethodGet, "/api/accounts", "", http.StatusOK)["items"].([]any); len(got) != 0 {
		t.Errorf("the new identity sees %v", got)
	}

	// The old identity coming back keeps its user and mailbox (its email is taken now, so
	// it signs in with another one). The mailbox waits for a new password; Reconnect does
	// not start it; the model key stays unset.
	back := e.browser()
	if to := back.signInAs("sub-old", "cara@old.example.test", "org-cara"); to != "/" {
		t.Fatalf("the old identity coming back was sent to %q", to)
	}
	got := back.call(http.MethodGet, "/api/accounts", "", http.StatusOK)["items"].([]any)
	if len(got) != 1 || id(got[0].(map[string]any)["id"]) != acct {
		t.Fatalf("the old identity's accounts = %v, want %d", got, acct)
	}
	if a := got[0].(map[string]any); a["status"] != worker.StatusAuthFailed {
		t.Errorf("the mailbox after coming back = %v, want auth_failed", a)
	}
	if n := e.count(`SELECT COUNT(*) FROM forgotten`); n != 0 {
		t.Errorf("%d removals still wait", n)
	}
	path := fmt.Sprintf("/api/accounts/%d", acct)
	back.refuse(http.MethodPost, path+"/reconnect", "", http.StatusUnprocessableEntity, "auth_failed", "password")
	back.refuse(http.MethodPost, path+"/test", "", http.StatusUnprocessableEntity, "auth_failed", "password")
	time.Sleep(20 * time.Millisecond)
	if n := e.logins.Load(); n != logins {
		t.Errorf("%d logins after forget", n-logins)
	}
	if _, err := e.mgr.Mailbox(acct); err == nil {
		t.Error("the mailbox runs without a password")
	}
	if keys := back.call(http.MethodGet, "/api/settings", "", http.StatusOK)["keys"].(map[string]any); keys["openai_api_key"] != settings.KeyNone {
		t.Errorf("the model key after coming back = %v, want none", keys["openai_api_key"])
	}

	// A new password starts it again.
	back.call(http.MethodPatch, path, `{"password":"app-password-5678"}`, http.StatusOK)
	eventually(t, "the mailbox to be live again", func() bool {
		a, err := e.st.Account(t.Context(), acct)
		_, mbErr := e.mgr.Mailbox(acct)
		return err == nil && a.Status == worker.StatusLive && !a.SecretGone && mbErr == nil
	})
}
