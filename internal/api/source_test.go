package api

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/TurtleByte-IN/mailrules/ext"
)

// signUps is a module told of sign-ups (ext.Module.SignedUp), keeping what it was told.
type signUps struct{ got []ext.SignUp }

func (s *signUps) module() ext.Module {
	return ext.Module{Name: "signups", SignedUp: func(_ context.Context, u ext.SignUp) { s.got = append(s.got, u) }}
}

// sourceEnv is a build that signs people in through a module and tells another of sign-ups.
func sourceEnv(t *testing.T) (*env, *signUps) {
	t.Helper()
	told := &signUps{}
	return newEnv(t, signInModule(), told.module()), told
}

// open opens the app's first page with query, as following a link does.
func (e *env) open(query url.Values) reply {
	e.t.Helper()
	r := e.do(http.MethodGet, "/?"+query.Encode(), "")
	if r.status != http.StatusOK {
		e.t.Fatalf("GET /?%s = %d", query.Encode(), r.status)
	}
	return r
}

func TestSourceKeptThroughSignIn(t *testing.T) {
	e, told := sourceEnv(t)
	all := ext.Source{}
	q := url.Values{"fbclid": {"abc"}, "signin_error": {"refused"}, "UTM_SOURCE": {"wrong case"}, "utm_id": {"7"}}
	for _, name := range ext.SourceNames() {
		all[name] = "value of " + name
		q.Set(name, all[name])
	}
	if len(all) != 6 {
		t.Fatalf("the app keeps %d names, want 6", len(all))
	}

	c := e.open(q).setCookies[sourceCookie]
	if c == nil {
		t.Fatal("a page opened with a source set no source cookie")
	}
	if !c.HttpOnly || c.SameSite != http.SameSiteLaxMode || c.Path != "/" || c.MaxAge != ext.SourceHours*3600 || c.Domain != "" {
		t.Errorf("source cookie = %+v, want HttpOnly, SameSite=Lax, Path=/, %d hours, no Domain", c, ext.SourceHours)
	}
	// Pages and calls in between, without a source, leave it alone.
	e.do(http.MethodGet, "/rules", "")
	e.do(http.MethodGet, "/api/auth/me", "")

	e.signInAs("user_a", "a@example.com", "org_a")
	if len(told.got) != 1 {
		t.Fatalf("told of %d sign-ups, want 1", len(told.got))
	}
	got := told.got[0]
	if !got.NewTenant || got.UserID == 0 || got.TenantID == 0 || !maps.Equal(got.Source, all) {
		t.Errorf("sign-up = %+v with %q, want a new tenant with %q", got, map[string]string(got.Source), map[string]string(all))
	}
	if _, kept := e.cookies[sourceCookie]; kept {
		t.Error("the source cookie outlived the sign-in")
	}

	// A signed-in person who opens a link with a source gets no cookie: it would never be used.
	if r := e.open(url.Values{"utm_source": {"signed in"}}); r.setCookies[sourceCookie] != nil {
		t.Error("a signed-in person's source was kept")
	}

	// The same person signing in again, after signing out, is no sign-up, and a source they
	// arrive with then is taken out of the browser all the same.
	if r := e.do(http.MethodPost, "/api/auth/logout", ""); r.status != http.StatusNoContent {
		t.Fatalf("logout = %d", r.status)
	}
	if r := e.open(url.Values{"utm_source": {"later"}}); r.setCookies[sourceCookie] == nil {
		t.Fatal("a signed-out person's source was not kept")
	}
	e.signInAs("user_a", "a@example.com", "org_a")
	if len(told.got) != 1 {
		t.Errorf("a returning person was told as a sign-up: %+v", told.got)
	}
	if _, kept := e.cookies[sourceCookie]; kept {
		t.Error("a returning person's source cookie outlived the sign-in")
	}

	// A teammate joining the organisation is a new user, not a new tenant; the first
	// person's source did not stay for them, and the later link replaces the earlier one.
	b := e.browser()
	b.open(url.Values{"utm_source": {"first"}})
	b.open(url.Values{"ref": {"news.example"}})
	b.signInAs("user_b", "b@example.com", "org_a")
	if len(told.got) != 2 {
		t.Fatalf("told of %d sign-ups, want 2", len(told.got))
	}
	mate := told.got[1]
	if mate.NewTenant || mate.TenantID != got.TenantID || mate.UserID == got.UserID || !maps.Equal(mate.Source, ext.Source{"ref": "news.example"}) {
		t.Errorf("teammate's sign-up = %+v with %q, want the same tenant, not new, from ref news.example", mate, map[string]string(mate.Source))
	}

	// Someone who arrived with no source is told with none.
	c3 := e.browser()
	c3.signInAs("user_c", "c@example.com", "org_c")
	if last := told.got[len(told.got)-1]; len(told.got) != 3 || !last.NewTenant || len(last.Source) != 0 {
		t.Errorf("sign-up without a source = %+v", told.got)
	}
}

func TestSourceUnknownNamesDropped(t *testing.T) {
	e, told := sourceEnv(t)
	if r := e.open(url.Values{"gclid": {"x"}, "utm_id": {"1"}, "email": {"a@example.com"}, "utm_source": {""}}); r.setCookies[sourceCookie] != nil {
		t.Error("a page opened with no known source name set the source cookie")
	}
	// A file of the app is not a page: its query is not read.
	if r := e.do(http.MethodGet, "/favicon.svg?utm_source=x", ""); r.setCookies[sourceCookie] != nil {
		t.Error("a file request set the source cookie")
	}
	e.open(url.Values{"utm_medium": {"cpc", "second"}, "email": {"a@example.com"}, "utm_sourcee": {"x"}})
	e.signInAs("user_a", "a@example.com", "org_a")
	if len(told.got) != 1 || !maps.Equal(told.got[0].Source, ext.Source{"utm_medium": "cpc"}) {
		t.Errorf("source = %+v, want utm_medium=cpc only", told.got)
	}
}

func TestSourceValueCut(t *testing.T) {
	e, told := sourceEnv(t)
	long := strings.Repeat("é", ext.SourceValueMax+50) // two bytes a character: cut by characters, not bytes
	q := url.Values{"utm_source": {long}, "utm_medium": {strings.Repeat("a", ext.SourceValueMax)}, "utm_term": {"bad \xff bytes"}}
	// The longest a source gets still fits in a cookie.
	for _, name := range []string{"utm_campaign", "utm_content", "ref"} {
		q.Set(name, strings.Repeat("\U0001F600", 4*ext.SourceValueMax))
	}
	c := e.open(q).setCookies[sourceCookie]
	if size := len(c.String()); size > 4096 {
		t.Errorf("source cookie is %d bytes, more than a browser keeps", size)
	}
	e.signInAs("user_a", "a@example.com", "org_a")
	if len(told.got) != 1 {
		t.Fatalf("told of %d sign-ups, want 1", len(told.got))
	}
	src := told.got[0].Source
	if want := strings.Repeat("é", ext.SourceValueMax); src["utm_source"] != want {
		t.Errorf("utm_source is %d characters, want it cut to %d", len([]rune(src["utm_source"])), ext.SourceValueMax)
	}
	if src["utm_medium"] != strings.Repeat("a", ext.SourceValueMax) {
		t.Errorf("a value of exactly %d characters was changed", ext.SourceValueMax)
	}
	if src["ref"] != strings.Repeat("\U0001F600", ext.SourceValueMax) {
		t.Errorf("ref is %d characters, want %d", len([]rune(src["ref"])), ext.SourceValueMax)
	}
	if v, ok := src["utm_term"]; ok {
		t.Errorf("a value that is not UTF-8 was kept: %q", v)
	}
}

// A hostile value reaches the module as data, unchanged, and nothing else: not the page,
// not a header as it came, not the log, and not what printing the source gives.
func TestSourceHostileValues(t *testing.T) {
	var logged bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logged, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(old) })

	e, told := sourceEnv(t)
	hostile := ext.Source{
		"utm_source":   `<script>alert(1)</script>`,
		"utm_campaign": "line one\r\nSet-Cookie: mailrules_session=stolen\n\x00\x1b[31m",
		"ref":          `evil.example"; Domain=example.com; <img src=x onerror=alert(1)>`,
	}
	q := url.Values{}
	for name, v := range hostile {
		q.Set(name, v)
	}
	plain := e.open(nil)
	page := e.open(q)
	if !bytes.Equal(page.raw, plain.raw) { // whichever page is built in: the app has a script of its own
		t.Errorf("the page changes with a hostile value: %s", page.raw)
	}
	e.signInAs("user_a", "a@example.com", "org_a")
	if len(told.got) != 1 || !maps.Equal(told.got[0].Source, hostile) {
		t.Fatalf("the module was told %d times, or of changed values", len(told.got))
	}

	src := told.got[0].Source
	slog.Info("signed up", "source", src, "sign_up", told.got[0])
	printed := fmt.Sprint(src) + fmt.Sprintf("%v %+v %#v %s %q", src, told.got[0], src, src, src)
	marks := []string{"script", "alert", "Set-Cookie", "stolen", "evil.example", "onerror", "line one", "\x1b"}
	for where, text := range map[string]string{
		"the log":               logged.String(),
		"printing the source":   printed,
		"the cookie's own text": page.setCookies[sourceCookie].String(),
	} {
		for _, mark := range marks {
			if strings.Contains(text, mark) {
				t.Errorf("%s shows %q of a hostile value: %s", where, mark, text)
			}
		}
	}
	if want := "source(utm_source, utm_campaign, ref)"; fmt.Sprint(src) != want {
		t.Errorf("printing a source gives %q, want %q", fmt.Sprint(src), want)
	}
	if n := len(page.header.Values("Set-Cookie")); n != 1 { // the source alone; a break-out would add one
		t.Errorf("the page set %d cookies: %q", n, page.header.Values("Set-Cookie"))
	}
}

// The cookie is the browser's to rewrite: whatever it holds, the sign-in works, and a
// source read back from it is cut as one from a URL is.
func TestSourceCookieUntrusted(t *testing.T) {
	long := encodeSource(ext.Source{"utm_source": strings.Repeat("x", 400), "ref": "ok"})
	for name, tt := range map[string]struct {
		value string
		want  ext.Source
	}{
		"not base64":   {"<script>", nil},
		"empty":        {"", nil},
		"cut short":    {encodeSource(ext.Source{"ref": "news.example"})[:6], nil},
		"extra bytes":  {encodeSource(ext.Source{"ref": "news.example"}) + "AAAA", nil},
		"a long value": {long, ext.Source{"utm_source": strings.Repeat("x", ext.SourceValueMax), "ref": "ok"}},
	} {
		t.Run(name, func(t *testing.T) {
			e, told := sourceEnv(t)
			e.cookies[sourceCookie] = tt.value
			e.signInAs("user_a", "a@example.com", "org_a")
			if len(told.got) != 1 || !maps.Equal(told.got[0].Source, tt.want) {
				t.Errorf("told %d times; source is not %q", len(told.got), map[string]string(tt.want))
			}
			if e.me()["user"] == nil {
				t.Error("not signed in")
			}
		})
	}
}

// A build where no module is told of sign-ups, self-host among them, keeps no source.
func TestSourceNotKeptWithoutModule(t *testing.T) {
	q := url.Values{"utm_source": {"newsletter"}, "ref": {"news.example"}}
	for name, e := range map[string]*env{"self-host": newEnv(t), "sign-in module only": newEnv(t, signInModule())} {
		if r := e.open(q); r.setCookies[sourceCookie] != nil {
			t.Errorf("%s: the source cookie was set", name)
		}
	}
}
