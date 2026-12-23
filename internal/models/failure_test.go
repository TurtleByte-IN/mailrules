package models

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/TurtleByte-IN/mailrules/internal/message"
)

// What a decision model's provider answers is classed by whether asking again can help, with
// Cloudflare's replies as it documents them, and the error says whose key the model runs on.
func TestRouteSaysWhyTheModelCannotBeAsked(t *testing.T) {
	cloudflare := func(code string) string {
		return `{"success":false,"result":null,"errors":[{"code":` + code + `,"message":"No such model or task"}]}`
	}
	for _, tt := range []struct {
		name   string
		status int
		body   string
		want   Cause
		code   int
	}{
		{"a revoked token", 401, cloudflare("10000"), CauseKey, 10000},
		{"a token without the permission", 403, cloudflare("10000"), CauseKey, 10000},
		{"an account without credit", 402, `{}`, CauseKey, 0},
		{"a removed model, answered as a bad request", 400, cloudflare("5007"), CauseModel, 5007},
		{"a deprecated model", 410, cloudflare("5028"), CauseModel, 5028},
		{"a model id it does not know", 404, cloudflare("3042"), CauseModel, 3042},
		{"any other bad request", 400, cloudflare("5006"), CauseRequest, 5006},
		{"the day's allocation used up", 429, cloudflare("3036"), CauseUnreachable, 3036},
		{"a timeout", 408, cloudflare("3046"), CauseUnreachable, 3046},
		{"an outage", 503, `<html>down</html>`, CauseUnreachable, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(tt.body))
			}))
			defer srv.Close()
			fallback := &Fake{NameValue: "anthropic"}
			r := &Router{Primary: NewClef(srv.URL, "acct", "token", DefaultClefModel, testDeps()), Fallback: fallback, EscalateBelow: 0.75}
			_, err := r.Route(t.Context(), DecideRequest{Email: message.Summary{}, Candidates: []Candidate{{RuleID: 1, Name: "Food", Intent: "food"}}})
			var ask *AskError
			var se *StatusError
			if !errors.As(err, &ask) || !errors.As(err, &se) || ask.Decider != "clef" || ask.Provider != "cloudflare" || ask.Model == "" || ask.OwnKey {
				t.Fatalf("Route = %v (%+v)", err, ask)
			}
			if got := CauseOf(err); got != tt.want || se.ProviderCode != tt.code || got.Permanent() != (tt.want != CauseUnreachable) {
				t.Errorf("cause %s, provider code %d; want %s, %d", got, se.ProviderCode, tt.want, tt.code)
			}
			if n := len(fallback.Requests()); n != 0 {
				t.Errorf("the fallback was asked %d times in place of the decision model", n)
			}
		})
	}
	if got := CauseOf(context.DeadlineExceeded); got != CauseUnreachable {
		t.Errorf("a call that got no answer = %s", got)
	}
}

func TestRouteSaysWhoseKeyFailed(t *testing.T) {
	refused := &StatusError{Provider: "fake", Code: 401}
	for _, tt := range []struct {
		name    string
		hosted  bool
		metered bool
		own     bool
	}{
		{"self-hosted", false, false, false},
		{"hosted, on the operator's key", true, true, false},
		{"hosted, on the tenant's own key", true, false, true},
	} {
		r := &Router{Hosted: tt.hosted, Metered: func(string) bool { return tt.metered }, Primary: &Fake{NameValue: "fake", DecideFunc: func(DecideRequest) (Decision, Usage, error) {
			return Decision{}, Usage{Provider: "fake", Model: "m"}, refused
		}}}
		_, err := r.Route(t.Context(), DecideRequest{Candidates: []Candidate{{RuleID: 1}}})
		var ask *AskError
		if !errors.As(err, &ask) || ask.OwnKey != tt.own || !errors.Is(err, ErrAuth) {
			t.Errorf("%s: %+v", tt.name, ask)
		}
	}
}
