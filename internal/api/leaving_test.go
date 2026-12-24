package api

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/TurtleByte-IN/mailrules/ext"
	"github.com/TurtleByte-IN/mailrules/internal/store"
)

// slowService is a sign-in service that lets go of people. It can be held once: it then tells
// the test whom it was asked about, and answers when the test lets it.
type slowService struct {
	mu    sync.Mutex
	gone  []string // whom it let go of
	fail  error
	asked chan string   // when set, gets the next person the service is asked about
	held  chan struct{} // and the service answers that call once this is closed
}

func (v *slowService) letGo(_ context.Context, subject string) error {
	v.mu.Lock()
	asked, held := v.asked, v.held
	v.asked = nil
	v.mu.Unlock()
	if asked != nil {
		asked <- subject
		<-held
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.fail != nil {
		return v.fail
	}
	v.gone = append(v.gone, subject)
	return nil
}

func (v *slowService) set(fail error, asked chan string, held chan struct{}) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.fail, v.asked, v.held = fail, asked, held
}

func (v *slowService) letGoOf() []string {
	v.mu.Lock()
	defer v.mu.Unlock()
	return slices.Clone(v.gone)
}

// twoOwners is a team of two owners (user_o and user_a, who was its admin) and a member, each
// with a mailbox, on a plan that runs or has ended.
type twoOwners struct {
	teamWorld
	svc *slowService
}

func newTwoOwners(t *testing.T, ended bool) twoOwners {
	t.Helper()
	svc := &slowService{}
	w := twoOwners{svc: svc, teamWorld: newTeamWorldOf(t, func(ft *fakeTeam, fb *fakeBilling) []ext.Module {
		ms := teamModules(ft, fb)
		ms[0].Team.RemoveMember = func(ctx context.Context, _ int64, id ext.Identity) error { return svc.letGo(ctx, id.Subject) }
		ms[0].DeleteIdentity = func(ctx context.Context, _, subject string) error { return svc.letGo(ctx, subject) }
		return ms
	})}
	w.owner.call(http.MethodPatch, w.path("admin"), `{"role":"owner"}`, http.StatusOK)
	for name, b := range map[string]*env{"o": w.owner, "a": w.admin, "m": w.member} {
		b.call(http.MethodPost, "/api/accounts", strings.ReplaceAll(accountBody, "me@example.test", name+"@example.test"), http.StatusCreated)
	}
	if ended {
		if _, _, err := w.owner.st.SetPlan(t.Context(), w.tenant, store.Plan{Plan: store.PlanEnded, Record: "sub_t"}, w.owner.ck.t.Unix()); err != nil {
			t.Fatal(err)
		}
	}
	return w
}

func (w twoOwners) path(role string) string {
	return "/api/members/" + strconv.FormatInt(w.ids[role], 10)
}

// kept checks who is left, by role, and that exactly their mailboxes have a password.
func (w twoOwners) kept(t *testing.T, want map[string]string) {
	t.Helper()
	ms, err := w.owner.st.Members(t.Context(), w.tenant)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, m := range ms {
		got[strings.TrimSuffix(m.Email, "@team.test")] = m.Role
	}
	if len(got) != len(want) {
		t.Errorf("members = %v, want %v", got, want)
	}
	for who, role := range want {
		if got[who] != role {
			t.Errorf("%s is %q, want %q", who, got[who], role)
		}
	}
	if n := w.owner.count(`SELECT COUNT(*) FROM accounts WHERE length(secret_enc) > 0`); n != len(want) {
		t.Errorf("%d mailbox passwords, want %d", n, len(want))
	}
	if n := w.owner.count(`SELECT COUNT(*) FROM settings WHERE key LIKE 'leaving.%'`); n != 0 {
		t.Errorf("%d leaving marks left", n)
	}
}

func (w twoOwners) onlyLetGoOf(t *testing.T, want ...string) {
	t.Helper()
	if got := w.svc.letGoOf(); !slices.Equal(got, want) {
		t.Errorf("the sign-in service let go of %v, want %v", got, want)
	}
}

type ask struct {
	by                 *env
	method, path, body string
}

func (a ask) do() reply { return a.by.do(a.method, a.path, a.body) }

// tab is another tab of the browser: its cookies, for a request beside the browser's own.
func tab(e *env) *env {
	c := *e.client
	c.cookies = maps.Clone(c.cookies)
	b := *e
	b.client = &c
	return &b
}

// Two owners who take each other, or themselves, out of the team while the first request
// waits for the sign-in service: the second is refused, the service never hears of it, and
// the team keeps an owner, its member and their mailbox passwords.
func TestTeamKeepsAnOwnerWhileOneLeaves(t *testing.T) {
	for _, plan := range []string{"running", "ended"} {
		for _, c := range []struct {
			name          string
			first, second func(w twoOwners) ask
			status        int
			code          string
			runningOnly   bool // the ended plan serves no role change at all
		}{
			{name: "both remove the other",
				first:  func(w twoOwners) ask { return ask{w.owner, http.MethodDelete, w.path("admin"), ""} },
				second: func(w twoOwners) ask { return ask{w.admin, http.MethodDelete, w.path("owner"), ""} },
				status: http.StatusForbidden, code: "role_required"},
			{name: "the one being removed removes the member",
				first:  func(w twoOwners) ask { return ask{w.owner, http.MethodDelete, w.path("admin"), ""} },
				second: func(w twoOwners) ask { return ask{w.admin, http.MethodDelete, w.path("member"), ""} },
				status: http.StatusForbidden, code: "role_required"},
			{name: "the one who stays deletes their account",
				first:  func(w twoOwners) ask { return ask{w.owner, http.MethodDelete, w.path("admin"), ""} },
				second: func(w twoOwners) ask { return ask{w.owner, http.MethodPost, deletePath, `{"email":"owner@team.test"}`} },
				status: http.StatusConflict, code: "last_owner"},
			{name: "both delete their account",
				first:  func(w twoOwners) ask { return ask{w.admin, http.MethodPost, deletePath, `{"email":"admin@team.test"}`} },
				second: func(w twoOwners) ask { return ask{w.owner, http.MethodPost, deletePath, `{"email":"owner@team.test"}`} },
				status: http.StatusConflict, code: "last_owner"},
			{name: "the one deleting their account removes the other",
				first:  func(w twoOwners) ask { return ask{w.admin, http.MethodPost, deletePath, `{"email":"admin@team.test"}`} },
				second: func(w twoOwners) ask { return ask{w.admin, http.MethodDelete, w.path("owner"), ""} },
				status: http.StatusForbidden, code: "role_required"},
			{name: "the one being removed takes the other's role", runningOnly: true,
				first:  func(w twoOwners) ask { return ask{w.owner, http.MethodDelete, w.path("admin"), ""} },
				second: func(w twoOwners) ask { return ask{w.admin, http.MethodPatch, w.path("owner"), `{"role":"member"}`} },
				status: http.StatusForbidden, code: "role_required"},
			{name: "the one who stays steps down", runningOnly: true,
				first:  func(w twoOwners) ask { return ask{w.owner, http.MethodDelete, w.path("admin"), ""} },
				second: func(w twoOwners) ask { return ask{w.owner, http.MethodPatch, w.path("owner"), `{"role":"member"}`} },
				status: http.StatusConflict, code: "last_owner"},
		} {
			if c.runningOnly && plan == "ended" {
				continue
			}
			t.Run(plan+"/"+c.name, func(t *testing.T) {
				w := newTwoOwners(t, plan == "ended")
				asked, held := make(chan string, 4), make(chan struct{})
				w.svc.set(nil, asked, held)
				first := make(chan reply, 1)
				a := c.first(w)
				a.by = tab(a.by) // the same person may send both requests
				go func() { first <- a.do() }()
				select {
				case sub := <-asked:
					if sub != "user_a" {
						t.Errorf("the service was asked to let go of %s first", sub)
					}
				case r := <-first:
					t.Fatalf("the first = %d %s, before the service was asked anything", r.status, r.raw)
				}
				r := c.second(w).do()
				close(held)
				if r.status != c.status || r.body.Error.Code != c.code {
					t.Errorf("the second = %d %s, want %d %s", r.status, r.raw, c.status, c.code)
				}
				if r := <-first; r.status != http.StatusNoContent {
					t.Errorf("the first = %d %s", r.status, r.raw)
				}
				w.onlyLetGoOf(t, "user_a")
				w.kept(t, map[string]string{"owner": store.RoleOwner, "member": store.RoleMember})
			})
		}
	}
}

// The same with nothing held: whichever comes first wins.
func TestOwnersRemoveEachOtherAtOnce(t *testing.T) {
	for _, plan := range []string{"running", "ended"} {
		t.Run(plan, func(t *testing.T) {
			w := newTwoOwners(t, plan == "ended")
			start := make(chan struct{})
			var got [2]reply
			var both sync.WaitGroup
			for i, a := range []ask{{w.owner, http.MethodDelete, w.path("admin"), ""}, {w.admin, http.MethodDelete, w.path("owner"), ""}} {
				both.Go(func() { <-start; got[i] = a.do() })
			}
			close(start)
			both.Wait()
			won, stays, gone := 0, "owner", "user_a"
			if got[1].status == http.StatusNoContent {
				won, stays, gone = 1, "admin", "user_o"
			}
			// The loser is refused, or signed out already when the winner was done before it began.
			lost := got[1-won]
			if got[won].status != http.StatusNoContent || lost.status != http.StatusForbidden && lost.status != http.StatusUnauthorized {
				t.Errorf("answers = %d %s and %d %s; want one removal and one refusal", got[0].status, got[0].raw, got[1].status, got[1].raw)
			}
			w.onlyLetGoOf(t, gone)
			w.kept(t, map[string]string{stays: store.RoleOwner, "member": store.RoleMember})
		})
	}
}

// A sign-in service that fails leaves everything as it was: the person it kept is an owner
// in full again at once.
func TestFailedRemovalChangesNothing(t *testing.T) {
	w := newTwoOwners(t, false)
	w.svc.set(errors.New("503"), nil, nil)
	w.owner.refuse(http.MethodDelete, w.path("admin"), "", http.StatusBadGateway, "sign_in_error", "")
	w.admin.refuse(http.MethodPost, deletePath, `{"email":"admin@team.test"}`, http.StatusBadGateway, "sign_in_error", "")
	w.kept(t, map[string]string{"owner": store.RoleOwner, "admin": store.RoleOwner, "member": store.RoleMember})
	w.svc.set(nil, nil, nil)
	w.admin.call(http.MethodDelete, w.path("owner"), "", http.StatusNoContent)
	w.onlyLetGoOf(t, "user_o")
	w.kept(t, map[string]string{"admin": store.RoleOwner, "member": store.RoleMember})
}

// A daemon that stopped after the sign-in service let go of a person, before it forgot them:
// they decide nothing about the team until the mark lapses, and removing them again finishes.
func TestRemovalAfterTheDaemonStopped(t *testing.T) {
	w := newTwoOwners(t, false)
	if _, err := w.owner.st.StartRemoval(t.Context(), w.tenant, w.ids["owner"], w.ids["admin"], w.owner.ck.t.Unix()); err != nil {
		t.Fatal(err)
	}
	w.admin.refuse(http.MethodDelete, w.path("owner"), "", http.StatusForbidden, "role_required", "")
	w.owner.call(http.MethodDelete, w.path("admin"), "", http.StatusNoContent)
	w.kept(t, map[string]string{"owner": store.RoleOwner, "member": store.RoleMember})
}

// The browser going away does not cut the sign-in service's answer short, and the call has an
// end of its own, before the mark lapses.
func TestLetGoOutlivesTheBrowser(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	err := (&server{}).letGo(ctx, store.Leaving{}, func(ctx context.Context) error {
		if _, ok := ctx.Deadline(); !ok {
			t.Error("the call has no end")
		}
		return ctx.Err()
	})
	if err != nil {
		t.Errorf("letGo of a closed browser = %v", err)
	}
	if letGoTimeout >= store.LeavingFor {
		t.Errorf("the service has %v, but the mark lapses after %v", letGoTimeout, store.LeavingFor)
	}
}
