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
		if i%5 < 2 {
			e.unsure(status(529))
		}
		e.process("orders@swiggy.example", fmt.Sprintf("order %d", i))
		e.wait(5 * time.Minute)
	}
	if got := lines(); len(got) != 0 {
		t.Errorf("error lines: %v", got)
	}
}

// A fallback that fails for most emails is reported once it has done so for half an hour,
// even if it answers now and then, and not again until an hour later. One that fails for
// fewer, or only for a short time, is not, however much mail comes.
func TestFlakyFallbackIsReported(t *testing.T) {
	const minute = time.Minute
	asked := models.Asked{Fallback: true, Decider: "clef", Provider: "cloudflare", Model: "clef", OperatorModel: true}
	for _, tt := range []struct {
		name  string
		every time.Duration                      // between two emails
		fails func(i int, at time.Duration) bool // the i-th email, at after the first
		first time.Duration                      // by when there is a line; 0 = never one
	}{
		{"one answer every 20 minutes", minute, func(i int, _ time.Duration) bool { return i%20 != 10 }, 31 * minute},
		{"one answer every 20 minutes, much mail", time.Second, func(i int, _ time.Duration) bool { return i%1200 != 600 }, 31 * minute},
		{"three emails of four, little mail", 7 * minute, func(i int, _ time.Duration) bool { return i%4 != 3 }, 45 * minute},
		{"two emails of three", minute, func(i int, _ time.Duration) bool { return i%3 != 2 }, 36 * minute},
		{"two emails of three, one every 20 minutes", 20 * minute, func(i int, _ time.Duration) bool { return i%3 != 2 }, 90 * minute},
		{"every other email", minute, func(i int, _ time.Duration) bool { return i%2 == 0 }, 0},
		{"every other email, as many in each spell", minute / 2, func(i int, _ time.Duration) bool { return i%2 == 0 }, 0},
		{"one email of three", minute, func(i int, _ time.Duration) bool { return i%3 == 0 }, 0},
		{"half of a few emails", 12 * minute, func(i int, _ time.Duration) bool { return i%8 < 2 || i%8 == 3 }, 0},
		{"down for 10 minutes every hour", minute, func(_ int, at time.Duration) bool { return at%time.Hour < 10*minute }, 0},
		{"down for 20 minutes every 2 hours, much mail", time.Second, func(_ int, at time.Duration) bool { return at%(2*time.Hour) < 20*minute }, 0},
		{"a blip with much mail, then an email that fails now and then", minute, func(i int, at time.Duration) bool { return at < 5*minute || i%30 == 0 }, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			lines := errorLines(t)
			f, start := &Failures{}, time.Unix(1_800_000_000, 0)
			const day = 24 * time.Hour
			var first, last time.Duration
			seen := 0
			for i, at := 0, time.Duration(0); at < day; i, at = i+1, at+tt.every {
				if tt.fails(i, at) {
					f.failed(t.Context(), &models.AskError{Asked: asked, Err: status(503)}, false, start.Add(at))
				} else {
					f.answered(asked, start.Add(at))
				}
				if tt.fails(i, at) && tt.every >= minute {
					if n := len(lines()); n > seen {
						if seen > 0 && at-last < FailureEvery {
							t.Errorf("a line at %s and one at %s", last, at)
						}
						seen, last = n, at
					}
				}
				if first == 0 && at <= 2*time.Hour && len(lines()) > 0 {
					first = at
				}
			}
			n := len(lines())
			if tt.first == 0 {
				if n != 0 {
					t.Errorf("%d lines in a day, want none", n)
				}
				return
			}
			if first < fallbackOutage || first > tt.first {
				t.Errorf("the first line after %s, want one between %s and %s", first, fallbackOutage, tt.first)
			}
			if n < 2 || n > 24 {
				t.Errorf("%d lines in a day, want one an hour at most", n)
			}
		})
	}
}

// A long outage is over soon after the fallback works again: the short blips that follow are
// not counted to it.
func TestBlipsAfterALongFallbackOutage(t *testing.T) {
	lines := errorLines(t)
	asked := models.Asked{Fallback: true, Decider: "clef", Provider: "cloudflare", Model: "clef", OperatorModel: true}
	f, now := &Failures{}, time.Unix(1_800_000_000, 0)
	during := 0
	for i := range 10 * 60 { // a minute each: down for 3 hours, then for 5 minutes every hour
		if i == 3*60 {
			during = len(lines())
		}
		if i < 3*60 || i%60 >= 55 {
			f.failed(t.Context(), &models.AskError{Asked: asked, Err: status(503)}, false, now)
		} else {
			f.answered(asked, now)
		}
		now = now.Add(time.Minute)
	}
	if n := len(lines()); during != 3 || n != during {
		t.Errorf("%d lines in the outage and %d after it, want 3 and none", during, n-during)
	}
}

// An outage is over once the fallback has answered and not failed for an hour, however little
// mail there was to show it: one failure after that is no outage.
func TestOneFailureLongAfterAFallbackOutage(t *testing.T) {
	lines := errorLines(t)
	asked := models.Asked{Fallback: true, Decider: "clef", Provider: "cloudflare", Model: "clef", OperatorModel: true}
	f, now := &Failures{}, time.Unix(1_800_000_000, 0)
	fail := func() { f.failed(t.Context(), &models.AskError{Asked: asked, Err: status(503)}, false, now) }
	for range 9 {
		fail()
		now = now.Add(5 * time.Minute)
	}
	f.answered(asked, now)
	now = now.Add(2 * time.Hour)
	fail()
	if got := lines(); len(got) != 1 {
		t.Errorf("%d lines, want the outage's own: %v", len(got), got)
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
	// Only an outage is judged by spells: a key refused for a while, and refused again after an
	// answer, is told again without a wait for the hour.
	t.Run("a key refused twice", func(t *testing.T) {
		e, lines := newFallbackEnv(t)
		for i, err := range []error{status(401), status(401), status(401), status(401), nil, nil, status(401)} {
			e.unsure(err)
			e.process("orders@swiggy.example", fmt.Sprintf("order %d", i))
			e.wait(6 * time.Minute)
		}
		if got := lines(); len(got) != 2 {
			t.Errorf("%d lines, want 2: %v", len(got), got)
		}
	})
	t.Run("two outages", func(t *testing.T) {
		e, lines := newFallbackEnv(t)
		outage := func(n int) {
			e.unsure(status(503))
			for i := range 7 { // 30 minutes
				e.process("orders@swiggy.example", fmt.Sprintf("outage %d order %d", n, i))
				e.wait(5 * time.Minute)
			}
		}
		outage(1)
		e.unsure(nil)
		for i := range 4 { // one answer alone may be luck (TestFlakyFallbackIsReported)
			e.process(fmt.Sprintf("shop%d@swiggy.example", i), "fine")
			e.wait(5 * time.Minute)
		}
		outage(2) // its line comes 55 minutes after the first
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
		f.answered(asked, now)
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
