package api

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/TurtleByte-IN/mailrules/ext"
	"github.com/TurtleByte-IN/mailrules/internal/store"
)

// slowService is a sign-in service that lets go of people. It can be held once: it then tells
// the test whom it was asked about, and answers when the test lets it.
type slowService struct {
	mu    sync.Mutex
	gone  []string // whom it let go of
	calls int
	fail  error          // it does nothing and answers this
	lost  bool           // it does what it is asked, but its answer is an error
	mute  bool           // it cannot say whether someone is still there
	dumb  map[string]int // how many times more it cannot say so about a person
	asked chan string    // when set, gets the next person the service is asked about
	held  chan struct{}  // and the service answers that call once this is closed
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
	v.calls++
	if v.fail != nil {
		return v.fail
	}
	if !slices.Contains(v.gone, subject) {
		v.gone = append(v.gone, subject)
	}
	if v.lost {
		return errors.New("timeout")
	}
	return nil
}

// isGone is its answer to whether it let go of someone.
func (v *slowService) isGone(subject string) (bool, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.mute {
		return false, errors.New("503")
	}
	if n := v.dumb[subject]; n > 0 {
		v.dumb[subject] = n - 1
		return false, errors.New("503")
	}
	return slices.Contains(v.gone, subject), nil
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
		ms[0].DeleteIdentity = func(ctx context.Context, id ext.Identity) error {
			if id.Tenant != "org_team" {
				t.Errorf("asked to delete a person of organisation %q", id.Tenant)
			}
			return svc.letGo(ctx, id.Subject)
		}
		ms[0].Team.MemberRemoved = func(_ context.Context, _ int64, id ext.Identity) (bool, error) {
			if id.Tenant != "org_team" {
				t.Errorf("asked about a member of organisation %q", id.Tenant)
			}
			return svc.isGone(id.Subject)
		}
		ms[0].IdentityDeleted = func(_ context.Context, id ext.Identity) (bool, error) {
			if id.Tenant != "org_team" {
				t.Errorf("asked about a person of organisation %q", id.Tenant)
			}
			return svc.isGone(id.Subject)
		}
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

// job runs the job that settles what is not known, after a wait.
func (w twoOwners) job(t *testing.T, after time.Duration) {
	t.Helper()
	e := w.owner
	e.ck.t = e.ck.t.Add(after)
	if err := w.newJob().Once(t.Context()); err != nil {
		t.Error(err)
	}
}

func (w twoOwners) newJob() LeavingJob {
	e := w.owner
	return NewLeavingJob(Options{Store: e.st, Now: e.ck.now, Hub: e.hub, StopAccount: e.mgr.Stop, Modules: w.modules})
}

func (w twoOwners) path(role string) string {
	return "/api/members/" + strconv.FormatInt(w.ids[role], 10)
}

// kept checks who is left, by role, and that exactly their mailboxes have a password.
func (w twoOwners) kept(t *testing.T, want map[string]string) {
	t.Helper()
	w.people(t, want)
	if n := w.owner.count(`SELECT COUNT(*) FROM settings WHERE key LIKE 'leaving.%'`); n != 0 {
		t.Errorf("%d leaving marks left", n)
	}
}

// people is kept while someone may still be marked.
func (w twoOwners) people(t *testing.T, want map[string]string) {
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
			{name: "the one being removed invites an owner", runningOnly: true,
				first: func(w twoOwners) ask { return ask{w.owner, http.MethodDelete, w.path("admin"), ""} },
				second: func(w twoOwners) ask {
					return ask{w.admin, http.MethodPost, "/api/invitations", `{"email":"x@else.test","role":"owner"}`}
				},
				status: http.StatusForbidden, code: "role_required"},
			{name: "the one being removed revokes an invitation", runningOnly: true,
				first: func(w twoOwners) ask { return ask{w.owner, http.MethodDelete, w.path("admin"), ""} },
				second: func(w twoOwners) ask {
					inv := w.owner.call(http.MethodPost, "/api/invitations", `{"email":"x@else.test","role":"member"}`, http.StatusCreated)["invitation"].(map[string]any)
					return ask{w.admin, http.MethodDelete, "/api/invitations/" + strconv.FormatInt(id(inv["id"]), 10), ""}
				},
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
			var asks sync.WaitGroup
			for i, a := range []ask{{w.owner, http.MethodDelete, w.path("admin"), ""}, {w.admin, http.MethodDelete, w.path("owner"), ""}} {
				asks.Go(func() { <-start; got[i] = a.do() })
			}
			close(start)
			asks.Wait()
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

var both = map[string]string{"owner": store.RoleOwner, "admin": store.RoleOwner, "member": store.RoleMember}

// A sign-in service that fails and still has the person leaves everything as it was. They are
// an owner in full again once it says so after the call can have no effect any more.
func TestFailedRemovalChangesNothing(t *testing.T) {
	w := newTwoOwners(t, false)
	w.svc.set(errors.New("503"), nil, nil)
	for way, out := range leavingWays {
		if r := out(w).do(); r.status != statusUpstream || r.body.Error.Code != "sign_in_error" || r.body.Error.Message != stayed[way] {
			t.Errorf("%s = %d %s, want %q", way, r.status, r.raw, stayed[way])
		}
	}
	w.people(t, both)
	w.svc.set(nil, nil, nil)
	w.job(t, settleAfter-time.Second)
	w.admin.refuse(http.MethodDelete, w.path("owner"), "", http.StatusForbidden, "role_required", "")
	w.job(t, time.Second)
	w.kept(t, both)
	w.admin.call(http.MethodDelete, w.path("owner"), "", http.StatusNoContent)
	w.onlyLetGoOf(t, "user_o")
	w.kept(t, map[string]string{"admin": store.RoleOwner, "member": store.RoleMember})
}

// leavingWays are the two ways out of a team, of the person user_a.
var leavingWays = map[string]func(w twoOwners) ask{
	"removed": func(w twoOwners) ask { return ask{w.owner, http.MethodDelete, w.path("admin"), ""} },
	"deletes their account": func(w twoOwners) ask {
		return ask{w.admin, http.MethodPost, deletePath, `{"email":"admin@team.test"}`}
	},
}

// What the person asking reads: stayed when the service said that the person is still there,
// notSaid when it could not say.
var (
	stayed = map[string]string{
		"removed":               "The sign-in service could not remove this member, so nothing was removed. Try again in a few minutes.",
		"deletes their account": "The sign-in service could not delete your account, so nothing was deleted. Try again in a few minutes.",
	}
	notSaid = map[string]string{
		"removed":               "The sign-in service did not confirm the removal. MailRules keeps checking and finishes it if it went through. If this member is still listed later, remove them again.",
		"deletes their account": "The sign-in service did not confirm the deletion. MailRules keeps checking and finishes it if it went through. If your account still works later, delete it again.",
	}
)

// The sign-in service lets go of a person but its answer is lost: it is asked, and the
// request goes on as if it had answered. A deletion is then asked for once more, for what it
// had not come to.
func TestLostAnswerIsFinishedAtOnce(t *testing.T) {
	for _, plan := range []string{"running", "ended"} {
		for way, out := range leavingWays {
			t.Run(plan+"/"+way, func(t *testing.T) {
				w := newTwoOwners(t, plan == "ended")
				w.svc.lost = true
				if r := out(w).do(); r.status != http.StatusNoContent {
					t.Errorf("= %d %s", r.status, r.raw)
				}
				w.kept(t, map[string]string{"owner": store.RoleOwner, "member": store.RoleMember})
				if want := map[string]int{"removed": 1, "deletes their account": 2}[way]; w.svc.calls != want {
					t.Errorf("the service was asked %d times to let go, want %d", w.svc.calls, want)
				}
			})
		}
	}
}

// The answer is lost and the service cannot say what became of it: nothing is deleted, and
// the owner who stays cannot leave the team without one, however long it takes. Once the
// service can say, the person is forgotten with nobody asking again, or stays.
func TestUnknownOutcomeIsSettledLater(t *testing.T) {
	for _, plan := range []string{"running", "ended"} {
		for way, out := range leavingWays {
			for _, done := range []bool{true, false} {
				t.Run(plan+"/"+way+"/done "+strconv.FormatBool(done), func(t *testing.T) {
					w := newTwoOwners(t, plan == "ended")
					w.svc.lost, w.svc.mute = done, true
					if !done {
						w.svc.fail = errors.New("503")
					}
					if r := out(w).do(); r.status != statusUpstream || r.body.Error.Code != "sign_in_error" || r.body.Error.Message != notSaid[way] {
						t.Errorf("= %d %s, want %q", r.status, r.raw, notSaid[way])
					}
					stuck := func() {
						t.Helper()
						w.people(t, both)
						w.owner.refuse(http.MethodPost, deletePath, `{"email":"owner@team.test"}`, http.StatusConflict, "last_owner", "")
						w.admin.refuse(http.MethodDelete, w.path("member"), "", http.StatusForbidden, "role_required", "")
					}
					stuck()
					w.job(t, settleAfter)
					stuck()
					w.job(t, 48*time.Hour)
					stuck()
					w.svc.mute = false
					w.job(t, askAgain-time.Second) // not asked yet
					stuck()
					w.job(t, time.Second)
					if !done {
						w.kept(t, both)
						w.onlyLetGoOf(t)
						return
					}
					w.kept(t, map[string]string{"owner": store.RoleOwner, "member": store.RoleMember})
					w.owner.refuse(http.MethodPost, deletePath, `{"email":"owner@team.test"}`, http.StatusConflict, "last_owner", "")
					if r := w.admin.do(http.MethodGet, "/api/auth/me", ""); r.status != http.StatusUnauthorized {
						t.Errorf("the person's session answers %d", r.status)
					}
				})
			}
		}
	}
}

// Someone told that the outcome is not known may ask for the same again: while the service
// cannot say, whatever it did the first time, and after it has said that the person stayed.
func TestAskingAgainFinishes(t *testing.T) {
	for _, plan := range []string{"running", "ended"} {
		for way, out := range leavingWays {
			for _, when := range []string{"while, not done", "while, done", "after"} {
				t.Run(plan+"/"+way+"/"+when, func(t *testing.T) {
					w := newTwoOwners(t, plan == "ended")
					w.svc.mute, w.svc.lost = true, when == "while, done"
					if !w.svc.lost {
						w.svc.fail = errors.New("503")
					}
					if r := out(w).do(); r.status != statusUpstream {
						t.Fatalf("the first = %d %s", r.status, r.raw)
					}
					w.svc.fail, w.svc.lost = nil, false
					if when == "after" {
						w.svc.mute = false
						w.job(t, settleAfter)
						w.kept(t, both)
					}
					if r := out(w).do(); r.status != http.StatusNoContent {
						t.Errorf("again = %d %s", r.status, r.raw)
					}
					w.onlyLetGoOf(t, "user_a")
					w.kept(t, map[string]string{"owner": store.RoleOwner, "member": store.RoleMember})
				})
			}
		}
	}
}

// A daemon that stopped in the middle, before or after the sign-in service let go of the
// person: the job finishes it or takes it back after the restart, but not while the request
// may still be running. Removing them again finishes it too.
func TestRemovalAfterTheDaemonStopped(t *testing.T) {
	for _, own := range []bool{false, true} {
		for _, done := range []bool{true, false} {
			t.Run("own "+strconv.FormatBool(own)+"/done "+strconv.FormatBool(done), func(t *testing.T) {
				w := newTwoOwners(t, false)
				by := w.ids["owner"]
				start := func() (store.Leaving, error) {
					return w.owner.st.StartRemoval(t.Context(), w.tenant, by, w.ids["admin"], w.owner.ck.t.Unix())
				}
				if own {
					start = func() (store.Leaving, error) {
						return w.owner.st.StartLeaving(t.Context(), w.tenant, w.ids["admin"], w.owner.ck.t.Unix())
					}
				}
				if _, err := start(); err != nil {
					t.Fatal(err)
				}
				if done {
					w.svc.gone = []string{"user_a"}
				}
				w.job(t, store.LeavingFor-time.Second)
				w.people(t, both)
				w.admin.refuse(http.MethodDelete, w.path("owner"), "", http.StatusForbidden, "role_required", "")
				w.job(t, time.Second)
				if done {
					w.kept(t, map[string]string{"owner": store.RoleOwner, "member": store.RoleMember})
				} else {
					w.kept(t, both)
				}
			})
		}
	}
	t.Run("removed again", func(t *testing.T) {
		w := newTwoOwners(t, false)
		if _, err := w.owner.st.StartRemoval(t.Context(), w.tenant, w.ids["owner"], w.ids["admin"], w.owner.ck.t.Unix()); err != nil {
			t.Fatal(err)
		}
		w.owner.call(http.MethodDelete, w.path("admin"), "", http.StatusNoContent)
		w.kept(t, map[string]string{"owner": store.RoleOwner, "member": store.RoleMember})
	})
}

// The browser going away does not cut the sign-in service's answer short, and the call has an
// end of its own, before the job takes over.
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
	if all := letGoTimeout + 2*askTimeout; all >= store.LeavingFor {
		t.Errorf("a request may take %v, but the job goes on without it after %v", all, store.LeavingFor)
	}
}

// errorsLogged catches what is logged at error from here on.
func errorsLogged(t *testing.T) *bytes.Buffer {
	t.Helper()
	var b bytes.Buffer
	was := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&b, &slog.HandlerOptions{Level: slog.LevelError})))
	t.Cleanup(func() { slog.SetDefault(was) })
	return &b
}

// Removals that the service says nothing about are one error once they have hung for hours, one a
// day from then on and one when another joins them, also over restarts, until they are settled.
// Each has a text of its own within what GlitchTip groups by, and none has an address.
func TestLongUnknownOutcomeIsReported(t *testing.T) {
	w := newTwoOwners(t, false)
	w.svc.fail, w.svc.mute = errors.New("503 for admin@team.test"), true
	out := func(who string) {
		t.Helper()
		w.owner.refuse(http.MethodDelete, w.path(who), "", statusUpstream, "sign_in_error", "")
	}
	log := errorsLogged(t)
	said := map[string]bool{}
	// wait runs the job as often as it runs in a day, each a job of its own as after a restart,
	// and checks what it logs meanwhile.
	wait := func(d time.Duration, want ...string) {
		t.Helper()
		log.Reset()
		for ; d > 0; d -= askAgain {
			w.job(t, min(d, askAgain))
		}
		lines := strings.Split(strings.TrimSpace(log.String()), "\n")
		if log.Len() == 0 {
			lines = nil
		}
		if len(lines) != len(want) {
			t.Fatalf("logged %q, want %q", lines, want)
		}
		for i, line := range lines {
			_, msg, _ := strings.Cut(line, `msg="`)
			if !strings.HasPrefix(msg, want[i]+": ") || strings.Contains(line, "@") {
				t.Errorf("logged %q, want %q, without an address", line, want[i])
			}
			if said[msg[:99]] {
				t.Errorf("the same to GlitchTip as one before: %q", msg)
			}
			said[msg[:99]] = true
		}
	}
	admin, member := w.ids["admin"], w.ids["member"]
	out("admin")
	wait(store.LeavingAlertAfter - time.Second)
	wait(askAgain, fmt.Sprintf("1 removal hangs (user %d; for 2 hours)", admin))
	wait(time.Hour)
	out("member")
	two := func(age string) string {
		return fmt.Sprintf("2 removals hang (users %d, %d; the oldest for %s)", member, admin, age)
	}
	wait(store.LeavingAlertAfter+askAgain, two("5 hours"))
	wait(3*24*time.Hour, two("1 day"), two("2 days"), two("3 days"))
	w.people(t, both)
	w.svc.mute = false
	w.svc.gone = []string{"user_a", "user_m"}
	wait(3 * 24 * time.Hour)
	w.kept(t, map[string]string{"owner": store.RoleOwner})
}

// Someone asked for twice has two marks. When the service cannot say about the first but does about
// the second in the same run, they do not hang: nothing is logged about them, nor again about someone
// else who was reported less than a day ago. One who then really hangs is still reported.
func TestSettledInTheSameRunIsNotReported(t *testing.T) {
	for _, gone := range []bool{true, false} {
		for _, other := range []bool{false, true} {
			t.Run("gone "+strconv.FormatBool(gone)+"/another hangs "+strconv.FormatBool(other), func(t *testing.T) {
				w := newTwoOwners(t, false)
				start := func(who string) {
					t.Helper()
					if _, err := w.owner.st.StartRemoval(t.Context(), w.tenant, w.ids["owner"], w.ids[who], w.owner.ck.t.Unix()); err != nil {
						t.Fatal(err)
					}
				}
				log := errorsLogged(t)
				run := func(after time.Duration, want string) {
					t.Helper()
					log.Reset()
					w.job(t, after)
					if got := log.String(); want == "" && got != "" || want != "" && (strings.Count(got, "level=ERROR") != 1 || !strings.Contains(got, `msg="`+want+": ")) {
						t.Errorf("logged %q, want %q", got, want)
					}
				}
				admin, member := w.ids["admin"], w.ids["member"]
				w.svc.dumb = map[string]int{"user_m": 99}
				if other {
					start("member")
					run(store.LeavingAlertAfter, fmt.Sprintf("1 removal hangs (user %d; for 2 hours)", member))
				}
				start("admin")
				start("admin")
				w.svc.dumb["user_a"] = 1
				if gone {
					w.svc.gone = []string{"user_a"}
				}
				run(store.LeavingAlertAfter, "")
				if gone {
					w.people(t, map[string]string{"owner": store.RoleOwner, "member": store.RoleMember})
					return
				}
				w.people(t, both)
				w.svc.dumb["user_a"] = 99 // the mark that is left hangs from here on
				want := fmt.Sprintf("1 removal hangs (user %d; for 2 hours)", admin)
				if other {
					want = fmt.Sprintf("2 removals hang (users %d, %d; the oldest for 4 hours)", admin, member)
				}
				run(askAgain, want)
				run(askAgain, "")
			})
		}
	}
}

// A mark that cannot be read is reported once, and keeps nobody else from their turn.
func TestUnreadableMarkStopsNobodyElse(t *testing.T) {
	w := newTwoOwners(t, false)
	st, now := w.owner.st, w.owner.ck.t.Unix()
	if _, err := st.StartRemoval(t.Context(), w.tenant, w.ids["owner"], w.ids["admin"], now); err != nil {
		t.Fatal(err)
	}
	w.svc.gone = []string{"user_a"}
	if _, err := w.owner.db.ExecContext(t.Context(), `INSERT INTO settings (tenant_id, key, value) VALUES (1, 'leaving.0.X', 'soon'), (1, 'leaving.who.X', '1 1 1'), (1, 'leaving.1.Y', '1 1 1 1')`); err != nil {
		t.Fatal(err)
	}
	log := errorsLogged(t)
	w.owner.ck.t = w.owner.ck.t.Add(store.LeavingFor)
	job := w.newJob()
	for range 3 {
		if err := job.Once(t.Context()); err != nil {
			t.Error(err)
		}
	}
	w.people(t, map[string]string{"owner": store.RoleOwner, "member": store.RoleMember})
	if got := log.String(); strings.Count(got, "level=ERROR") != 3 || strings.Count(got, "leaving.0.X") != 1 {
		t.Errorf("errors logged = %q, want each unreadable mark once", got)
	}
}
