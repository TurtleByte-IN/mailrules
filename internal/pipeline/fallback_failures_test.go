package pipeline

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/TurtleByte-IN/mailrules/internal/models"
	"github.com/TurtleByte-IN/mailrules/internal/store"
)

// unsure has the decision model answer every email without being sure, so that each asks for
// a second opinion, and the fallback answer with err, or well when it is nil.
func (e *env) unsure(err error) {
	e.primary.DecideFunc = answer(e.food.ID, 0.5)
	e.fallback.DecideFunc = func(models.DecideRequest) (models.Decision, models.Usage, error) {
		return models.Decision{RuleID: e.food.ID, Confidence: 0.9}, models.Usage{Provider: "fake", Model: "fallback-1"}, err
	}
}

func newFallbackEnv(t *testing.T) (*env, func() []map[string]any) {
	lines := errorLines(t)
	e := newEnv(t)
	e.p.Failures = &Failures{}
	e.p.Router.OperatorFallback = true
	return e, lines
}

// A fallback model that cannot be asked is one error line for the operator, however many
// emails go without a second opinion: at the first when asking again cannot help, else once
// it has lasted. The line holds nothing of the email or the key, and the emails are settled
// on the decision model's answer as before.
func TestFallbackFailureIsReportedOnce(t *testing.T) {
	for _, tt := range []struct {
		name      string
		err       error
		cause     models.Cause
		status    any
		permanent bool
	}{
		{"a revoked key", status(401), models.CauseKey, 401.0, true},
		{"a removed model", status(404), models.CauseModel, 404.0, true},
		{"a refused request", status(400), models.CauseRequest, 400.0, true},
		{"a provider outage", status(529), models.CauseUnreachable, 529.0, false},
		{"no connection", errors.New("dial tcp: connection refused"), models.CauseUnreachable, nil, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e, lines := newFallbackEnv(t)
			e.unsure(tt.err)
			for i := range 30 { // 29 minutes from the first to the last
				row := e.process("orders@swiggy.example", fmt.Sprintf("order %d", i))
				if row.Message.State != store.StateReview || !strings.HasSuffix(row.Decision.Reason, "(low confidence; fallback failed)") {
					t.Fatalf("state %s, decision %+v", row.Message.State, row.Decision)
				}
				e.wait(time.Minute)
			}
			if got, want := len(lines()), map[bool]int{true: 1, false: 0}[tt.permanent]; got != want {
				t.Fatalf("%d error lines in the first half hour, want %d: %v", got, want, lines())
			}
			for i := range 20 {
				e.process("orders@swiggy.example", fmt.Sprintf("later order %d", i))
			}
			got := lines()
			if len(got) != 1 {
				t.Fatalf("%d error lines after half an hour, want 1: %v", len(got), got)
			}
			l := got[0]
			if l["msg"] != fallbackFailureText[tt.cause] || l["cause"] != string(tt.cause) || l["provider"] != "fake" || l["model"] != "fallback-1" ||
				l["decider"] != "fallback" || l["http_status"] != tt.status {
				t.Errorf("line = %v", l)
			}
			b, _ := json.Marshal(l)
			for _, leak := range []string{"SECRET", "feast", "swiggy", "order ", "me@example.test"} {
				if strings.Contains(string(b), leak) {
					t.Errorf("the line holds %q: %s", leak, b)
				}
			}

			e.wait(FailureEvery)
			e.process("orders@swiggy.example", "much later")
			if got := lines(); len(got) != 2 || got[1]["failures_since_last_line"].(float64) < 19 {
				t.Errorf("an hour later: %v", got)
			}
		})
	}
}

// A short outage between answers is nothing to report, however often it comes.
func TestShortFallbackOutageIsNotReported(t *testing.T) {
	e, lines := newFallbackEnv(t)
	for i := range 40 {
		e.unsure(nil)
		if i%4 != 0 {
			e.unsure(status(529))
		}
		e.process("orders@swiggy.example", fmt.Sprintf("order %d", i))
		e.wait(5 * time.Minute)
	}
	if got := lines(); len(got) != 0 {
		t.Errorf("error lines: %v", got)
	}
}

// A failure after the fallback really worked again is a new one, with a line of its own
// though the last is not an hour old. An unreadable answer shows that it can be asked.
func TestFallbackFailureAfterARecoveryIsReported(t *testing.T) {
	for _, tt := range []struct {
		name string
		back error
	}{
		{"it answers", nil},
		{"it answers what cannot be read", models.ErrBadOutput},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e, lines := newFallbackEnv(t)
			for i, err := range []error{status(401), tt.back, status(401)} {
				e.unsure(err)
				e.process("orders@swiggy.example", fmt.Sprintf("order %d", i))
				e.wait(10 * time.Minute)
			}
			if got := lines(); len(got) != 2 {
				t.Errorf("%d lines, want 2: %v", len(got), got)
			}
		})
	}
	t.Run("two outages", func(t *testing.T) {
		e, lines := newFallbackEnv(t)
		outage := func(n int) {
			e.unsure(status(503))
			for i := range 8 {
				e.process("orders@swiggy.example", fmt.Sprintf("outage %d order %d", n, i))
				e.wait(5 * time.Minute)
			}
		}
		outage(1)
		e.unsure(nil)
		e.process("orders@swiggy.example", "fine")
		outage(2)
		if got := lines(); len(got) != 2 {
			t.Errorf("%d lines, want 2: %v", len(got), got)
		}
	})
}

// The decision model answering says nothing about the fallback, even when both are the same
// model of the same provider, and each has its own line.
func TestFallbackAndDecisionModelAreReportedApart(t *testing.T) {
	lines := errorLines(t)
	asked := models.Asked{Decider: "anthropic", Provider: "anthropic", Model: "claude", OperatorModel: true}
	second := asked
	second.Fallback = true
	f, now := &Failures{}, time.Unix(1_800_000_000, 0)
	for range 3 {
		f.answered(asked)
		f.failed(t.Context(), &models.AskError{Asked: second, Err: status(401)}, false, now)
		now = now.Add(15 * time.Minute)
	}
	f.failed(t.Context(), &models.AskError{Asked: asked, Err: status(401)}, false, now)
	got := lines()
	if len(got) != 2 || got[0]["msg"] != fallbackFailureText[models.CauseKey] || got[1]["msg"] != failureText[models.CauseKey] {
		t.Errorf("lines = %v", got)
	}
}

// The key of a hosted tenant is theirs to put right: no error line. On the operator's key, a
// model name the tenant typed is not in it.
func TestFallbackOfAHostedTenant(t *testing.T) {
	for _, tt := range []struct {
		name     string
		operator []string // whose calls are on the operator's keys
		want     int
	}{
		{"on its own key", []string{"primary"}, 0},
		{"on the operator's key", []string{"fallback"}, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e, lines := newFallbackEnv(t)
			e.withAllowance(100, 0, tt.operator...)
			e.p.Router.Hosted, e.p.Router.OperatorFallback = true, false
			e.unsure(status(404))
			for i := range 3 {
				e.process("orders@swiggy.example", fmt.Sprintf("order %d", i))
			}
			got := lines()
			if len(got) != tt.want {
				t.Fatalf("%d lines, want %d: %v", len(got), tt.want, got)
			}
			if tt.want > 0 && (got[0]["model"] != models.OtherModel || strings.Contains(fmt.Sprint(got), "fallback-1")) {
				t.Errorf("line = %v", got[0])
			}
		})
	}
}

// A daemon that stops while the fallback is asked is no failure of the model.
func TestStoppingIsNoFallbackFailure(t *testing.T) {
	e, lines := newFallbackEnv(t)
	ctx, stop := context.WithCancel(t.Context())
	stop()
	asked := models.Asked{Fallback: true, Decider: "fallback", Provider: "fake", Model: "fallback-1", OperatorModel: true}
	e.p.fallbackAsked(ctx, Outcome{Fallback: &asked, FallbackErr: &models.AskError{Asked: asked, Err: status(401)}})
	if got := lines(); len(got) != 0 {
		t.Errorf("error lines: %v", got)
	}
}
