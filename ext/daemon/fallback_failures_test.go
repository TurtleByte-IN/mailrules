package daemon

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/emersion/go-imap/v2"

	"github.com/TurtleByte-IN/mailrules/ext"
	"github.com/TurtleByte-IN/mailrules/internal/mail/imap/imaptest"
)

// claudeAt sends what the daemon asks Anthropic to a test's server instead.
type claudeAt struct {
	to   *url.URL
	next http.RoundTripper
}

func (c claudeAt) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Host == "api.anthropic.com" {
		r = r.Clone(r.Context())
		r.URL.Scheme, r.URL.Host, r.Host = c.to.Scheme, c.to.Host, c.to.Host
	}
	return c.next.RoundTrip(r)
}

// End to end: while the decision model is unsure of every email and the key of the fallback
// model is refused, the emails are settled without a second opinion and the module that takes
// errors is told once, with nothing of the emails or the key.
func TestFallbackModelFailureReachesTheModule(t *testing.T) {
	const key = "sk-ant-0123456789abcdefghij"
	decider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"id":"c1","object":"chat.completion","created":1,"model":"small-1","choices":[{"index":0,"finish_reason":"tool_calls","message":{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"answer","arguments":"{\"rule_id\":0,\"confidence\":0.3,\"reason\":\"Not sure\"}"}}]}}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
	}))
	t.Cleanup(decider.Close)
	claude := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = fmt.Fprintf(w, `{"type":"error","error":{"type":"authentication_error","message":"Receipt from orders@shop.example refused for %s"}}`, key)
	}))
	t.Cleanup(claude.Close)
	to, err := url.Parse(claude.URL)
	if err != nil {
		t.Fatal(err)
	}
	old := http.DefaultTransport
	http.DefaultTransport = claudeAt{to, old}
	t.Cleanup(func() { http.DefaultTransport = old }) // runs once the daemon has stopped

	var (
		mu     sync.Mutex
		events []ext.ErrorEvent
	)
	tracker := ext.Module{Name: "tracker", Errors: func(_ context.Context, e ext.ErrorEvent) {
		mu.Lock()
		defer mu.Unlock()
		events = append(events, e)
	}}
	srv := imaptest.Start(t, imap.CapSet{imap.CapIMAP4rev1: {}, imap.CapMove: {}, imap.CapUIDPlus: {}})
	oauth := &fakeOAuth{srv: srv, rotate: map[string]string{}, revoked: map[string]bool{}}
	c := serveWithEnv(t, srv.TLS, map[string]string{"MAILRULES_DECIDER": "openai", "MAILRULES_DECIDER_MODEL": "small-1",
		"OPENAI_BASE_URL": decider.URL, "OPENAI_API_KEY": "sk-openai", "ANTHROPIC_API_KEY": key}, oauth.module(), tracker).c
	hdr, _ := c.do(http.MethodGet, "/api/oauthtest/connect?provider=gmail", nil, http.StatusSeeOther)
	var account int64
	if _, err := fmt.Sscanf(hdr.Get("Location"), "/#/accounts?added=%d", &account); err != nil {
		t.Fatalf("added: %q", hdr.Get("Location"))
	}
	eventually(t, "the mailbox goes live", func() (bool, string) { a := c.account(account); return a.Status == "live", a.Status })
	c.do(http.MethodPost, "/api/rules/batch", map[string]any{"rules": []map[string]any{{"name": "Receipts",
		"intent": "Receipts from shops", "actions": []map[string]any{{"type": "keep"}}}}}, http.StatusCreated)

	for n := range 3 {
		srv.Append(t, "INBOX", receipt(n+1))
	}
	eventually(t, "three emails are settled without a second opinion", func() (bool, string) {
		_, body := c.do(http.MethodGet, "/api/activity", nil, http.StatusOK)
		return strings.Count(string(body), "fallback failed") == 3, string(body)
	})
	eventually(t, "the module is told", func() (bool, string) {
		mu.Lock()
		defer mu.Unlock()
		return len(events) > 0, "no event"
	})
	mu.Lock()
	defer mu.Unlock()
	if len(events) != 1 {
		t.Fatalf("events = %s", mustJSON(t, events))
	}
	e := events[0]
	if !strings.HasPrefix(e.Message, "the fallback model cannot be asked") || e.Attrs["cause"] != "key_refused" || e.Attrs["provider"] != "anthropic" || e.Attrs["model"] != "claude-haiku-4-5" {
		t.Errorf("event = %+v", e)
	}
	if b := mustJSON(t, e); strings.Contains(b, "sk-") || strings.Contains(b, "shop.example") || strings.Contains(b, "Receipt") {
		t.Errorf("the event holds the email or the key: %s", b)
	}
}
