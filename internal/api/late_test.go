package api

import (
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/TurtleByte-IN/mailrules/ext"
)

// The module ends the sessions that had started when a person was removed, and those only; no
// time at all ends none and is an error, for the module to have it sent again.
func TestModuleEndsEarlierSessions(t *testing.T) {
	e := newEnv(t, signInModule())
	old, server := e.browser(), e.browser()
	old.signInAs("user_1", "ann@example.com", "org_1")
	removed := e.ck.t.Unix()
	e.ck.t = e.ck.t.Add(time.Minute)
	again := e.browser()
	again.signInAs("user_1", "ann@example.com", "org_1")

	if r := server.do(http.MethodPost, webhookPath+"?sub=user_1&before=0", ""); r.status < 500 {
		t.Errorf("no time = %d, want an error", r.status)
	}
	old.me()
	for range 2 {
		if r := server.do(http.MethodPost, webhookPath+"?sub=user_1&before="+strconv.FormatInt(removed, 10), ""); r.status != http.StatusNoContent {
			t.Fatalf("webhook = %d %s", r.status, r.raw)
		}
		old.call(http.MethodGet, "/api/auth/me", "", http.StatusUnauthorized)
		again.me()
	}
}

// The module accepts the invitation a notice names, and no newer one for the same address.
func TestModuleAcceptsTheInvitationItSent(t *testing.T) {
	w := newTeamWorld(t)
	w.owner.call(http.MethodPost, "/api/invitations", `{"email":"new@team.test","role":"member"}`, http.StatusCreated)
	accept := func(rec string) reply {
		return w.owner.browser().do(http.MethodPost, teamAccept+"?tenant="+strconv.FormatInt(w.tenant, 10)+"&email=+new@team.test&record="+rec, "")
	}
	for _, rec := range []string{"", "inv_older"} {
		if r := accept(rec); r.status != http.StatusOK || !strings.Contains(string(r.raw), ext.ErrNoInvitation.Error()) {
			t.Errorf("record %q = %d %s, want ErrNoInvitation", rec, r.status, r.raw)
		}
	}
	for range 2 {
		if r := accept("inv_new@team.test"); r.status != http.StatusNoContent {
			t.Errorf("its own record = %d %s", r.status, r.raw)
		}
	}
}
