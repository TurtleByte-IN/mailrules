package api

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/TurtleByte-IN/mailrules/ext"
	"github.com/TurtleByte-IN/mailrules/internal/store"
	"github.com/TurtleByte-IN/mailrules/internal/store/storetest"
)

// A module that asks is told of sign-ins, worked and failed, and of what the audit log records,
// with numbers and the address, and never with an email address or a name.
func TestSecurityEvents(t *testing.T) {
	var got []ext.SecurityEvent
	modules := []ext.Module{{Name: "keeper", Security: func(e ext.SecurityEvent) { got = append(got, e) }}}
	st, _ := storetest.New(t)
	st = st.WithAudited(Audited(modules))
	s := &server{Options: Options{Modules: modules}, store: st, now: time.Now}
	id := ext.Identity{Provider: "workos", Subject: "user_1", Email: "ann@team.test", Tenant: "org_1"}
	req := func() *http.Request {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil)
		r.RemoteAddr = "203.0.113.9:4711"
		return r
	}
	uid, err := host{s}.SignIn(httptest.NewRecorder(), req(), id)
	if err != nil {
		t.Fatal(err)
	}
	u, err := st.User(t.Context(), uid)
	if err != nil {
		t.Fatal(err)
	}
	host{s}.SignInFailed(httptest.NewRecorder(), req(), ext.SignInRefused)
	at := time.Unix(1_800_000_000, 0)
	for _, sub := range []string{"user_1", "user_unknown", ""} {
		if err := (host{s}).SignInFailedAtService(t.Context(), ext.FailedSignIn{Provider: "workos", Subject: sub, Time: at, IP: "198.51.100.7", Reason: "invalid_credentials"}); err != nil {
			t.Fatal(err)
		}
	}
	ctx := store.WithActor(store.WithTenant(t.Context(), u.TenantID), store.Actor{UserID: uid, Name: id.Email, IP: "203.0.113.9"})
	for _, action := range []string{store.AuditSettingsChanged, store.AuditRuleCreated, store.AuditSenderRuleSet, store.AuditRulesReordered} {
		if err := st.Audit(ctx, u.TenantID, action, "ann@team.test", "Ann's things"); err != nil {
			t.Fatal(err)
		}
	}
	var lines []string
	for _, e := range got {
		if e.Time.IsZero() {
			t.Errorf("%s has no time", e.Action)
		}
		lines = append(lines, fmt.Sprintf("%s %s %s known=%t", e.Action, e.Result, e.IP, e.UserID == uid && e.TenantID == u.TenantID))
	}
	want := []string{
		"member.joined ok  known=true",
		"sign_in ok 203.0.113.9 known=true",
		"sign_in refused 203.0.113.9 known=false",
		"sign_in invalid_credentials 198.51.100.7 known=true",
		"sign_in invalid_credentials 198.51.100.7 known=false",
		"sign_in invalid_credentials 198.51.100.7 known=false",
		"settings.changed ok 203.0.113.9 known=true",
	}
	if !slices.Equal(lines, want) {
		t.Errorf("told\n%s\nwant\n%s", strings.Join(lines, "\n"), strings.Join(want, "\n"))
	}
	if all := fmt.Sprintf("%+v", got); strings.Contains(all, "@") || strings.Contains(all, "Ann") {
		t.Errorf("a name or an address was told: %s", all)
	}
	if Audited([]ext.Module{{Name: "plain"}}) != nil {
		t.Error("a build where no module asks tells somebody")
	}
}

// A change that is rolled back is not told.
func TestSecurityEventOnlyOnceStored(t *testing.T) {
	st, db := storetest.New(t)
	told := 0
	st = st.WithAudited(func(store.Audited) { told++ })
	ctx := store.WithActor(t.Context(), store.Actor{UserID: 1, Name: "ann@team.test"})
	if _, err := db.ExecContext(ctx, "DROP TABLE audit_log"); err != nil {
		t.Fatal(err)
	}
	if err := st.Audit(ctx, store.SelfHostTenant, store.AuditSettingsChanged, "", ""); err == nil || told != 0 {
		t.Errorf("err = %v, told %d times; want an error and nobody told", err, told)
	}
}
