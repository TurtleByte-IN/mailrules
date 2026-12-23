package pipeline

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"

	"github.com/TurtleByte-IN/mailrules/internal/models"
	"github.com/TurtleByte-IN/mailrules/internal/store"
)

// errorLines collects what is logged at error level until the test ends.
func errorLines(t *testing.T) func() []map[string]any {
	t.Helper()
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelError})))
	t.Cleanup(func() { slog.SetDefault(old) })
	return func() []map[string]any {
		t.Helper()
		var out []map[string]any
		for line := range strings.Lines(buf.String()) {
			var m map[string]any
			if err := json.Unmarshal([]byte(line), &m); err != nil {
				t.Fatal(err)
			}
			out = append(out, m)
		}
		return out
	}
}

// failWith makes the decision model answer every email with err.
func (e *env) failWith(err error) {
	e.primary.DecideFunc = func(models.DecideRequest) (models.Decision, models.Usage, error) {
		return models.Decision{}, models.Usage{Provider: "fake", Model: "primary-1"}, err
	}
}

const secretDetail = "Weekend feast sk-live-SECRET"

func status(code int) error {
	return &models.StatusError{Provider: "fake", Code: code, Detail: secretDetail, RequestID: "req_1"}
}

// A decision model that cannot be asked is one error line for the operator, however many
// emails fail: at the first email when trying again cannot help, else once an email is
// given up on. The line names the model and the cause and nothing of the email or the key.
func TestFailureIsReportedOnce(t *testing.T) {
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
		{"a provider outage", status(503), models.CauseUnreachable, 503.0, false},
		{"no connection", errors.New("dial tcp: connection refused"), models.CauseUnreachable, nil, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			lines := errorLines(t)
			e := newEnv(t)
			e.p.Failures = &Failures{}
			e.failWith(tt.err)
			for i := range 20 {
				e.process("orders@swiggy.example", fmt.Sprintf("order %d", i))
			}
			if got, want := len(lines()), map[bool]int{true: 1, false: 0}[tt.permanent]; got != want {
				t.Fatalf("%d error lines after the first tries, want %d: %v", got, want, lines())
			}
			start := e.now
			for range MaxRetries {
				e.now = e.now.Add(RetryEvery)
				if n, err := e.retryDue(); n != 20 || err != nil {
					t.Fatal(n, err)
				}
			}
			got := lines()
			if len(got) != 1 || e.now.Sub(start) >= FailureEvery {
				t.Fatalf("%d error lines after all were given up on, want 1: %v", len(got), got)
			}
			l := got[0]
			if l["msg"] != failureText[tt.cause] || l["cause"] != string(tt.cause) || l["provider"] != "fake" || l["model"] != "primary-1" ||
				l["decider"] != "primary" || l["http_status"] != tt.status {
				t.Errorf("line = %v", l)
			}
			b, _ := json.Marshal(l)
			for _, leak := range []string{"SECRET", "feast", "swiggy", "order ", "me@example.test"} {
				if strings.Contains(string(b), leak) {
					t.Errorf("the line holds %q: %s", leak, b)
				}
			}

			// Still failing an hour later: one more line, which says how many went before it.
			e.now = e.now.Add(FailureEvery)
			id := e.process("orders@swiggy.example", "late").Message.ID
			if err := e.st.SetMessageState(t.Context(), id, store.StateError, MaxRetries-1, 1); err != nil {
				t.Fatal(err)
			}
			if n, err := e.retryDue(); n != 1 || err != nil {
				t.Fatal(n, err)
			}
			if got := lines(); len(got) != 2 || got[1]["failures_since_last_line"].(float64) < 19 {
				t.Errorf("an hour later: %v", got)
			}
		})
	}
}

// Another cause is news of its own, though a line about this model was just written.
func TestFailureOfAnotherCauseIsReported(t *testing.T) {
	lines := errorLines(t)
	e := newEnv(t)
	e.p.Failures = &Failures{}
	for i, code := range []int{401, 401, 404, 401} {
		e.failWith(status(code))
		e.process("orders@swiggy.example", fmt.Sprintf("order %d", i))
	}
	var msgs []any
	for _, l := range lines() {
		msgs = append(msgs, l["msg"])
	}
	if want := []any{failureText[models.CauseKey], failureText[models.CauseModel]}; !slices.Equal(msgs, want) {
		t.Errorf("lines = %v, want %v", msgs, want)
	}
}

// A hosted tenant's own key is theirs to put right: no error line, and the reason in Needs
// review tells them what the provider answered.
func TestOwnKeyFailureIsNotTheOperators(t *testing.T) {
	lines := errorLines(t)
	e := newEnv(t)
	e.p.Failures = &Failures{}
	e.withAllowance(3, 0)
	e.p.Router.Hosted = true
	e.failWith(status(401))
	row := e.process("orders@swiggy.example", "order 1")
	for range MaxRetries {
		e.now = e.now.Add(RetryEvery)
		if _, err := e.retryDue(); err != nil {
			t.Fatal(err)
		}
	}
	if got := lines(); len(got) != 0 {
		t.Errorf("error lines: %v", got)
	}
	if row = e.row(row.Message.Location()); row.Message.State != store.StateReview || !strings.Contains(row.Decision.Reason, "401") || !row.Decision.ModelFailed {
		t.Errorf("state %s, decision %+v", row.Message.State, row.Decision)
	}
}

// An email decided again goes through the normal steps; while the model still fails it goes
// straight back to Needs review and can be asked for again, and a failure to reach the
// mailbox meanwhile does not lose it either.
func TestDecideAgain(t *testing.T) {
	e := newEnv(t)
	ctx := t.Context()
	if err := e.st.SetAccountStatus(ctx, e.p.Account.ID, "live", "", 1); err != nil {
		t.Fatal(err)
	}
	e.failWith(status(503))
	row := e.process("orders@swiggy.example", "order 1")
	for range MaxRetries {
		e.now = e.now.Add(RetryEvery)
		if _, err := e.retryDue(); err != nil {
			t.Fatal(err)
		}
	}
	again := func(want int) {
		t.Helper()
		if n, err := e.st.CountUndecided(ctx, e.user.Viewer()); n != 1 || err != nil {
			t.Fatalf("undecided = %d, %v", n, err)
		}
		if got, err := e.st.DecideAgain(ctx, e.user.Viewer(), e.now.Unix()); err != nil || got[e.p.Account.ID] != 1 {
			t.Fatalf("DecideAgain = %v, %v", got, err)
		}
		if n, err := e.retryDue(); n != want || err != nil {
			t.Fatalf("ran %d, %v", n, err)
		}
	}

	again(1)
	if row = e.row(row.Message.Location()); row.Message.State != store.StateReview || !strings.HasPrefix(row.Decision.Reason, "Gave up after 1 retry: ") {
		t.Fatalf("still failing: state %s, decision %+v", row.Message.State, row.Decision)
	}

	// The mailbox fails while the email waits its turn: tried like any failed email.
	mb := e.p.Mailbox
	e.p.Mailbox = &flaky{Mailbox: e.mb, fetchErr: errors.New("connection reset")}
	again(1)
	for range MaxRetries - 1 {
		e.now = e.now.Add(RetryEvery)
		if _, err := e.retryDue(); err != nil {
			t.Fatal(err)
		}
	}
	e.p.Mailbox = mb

	e.primary.DecideFunc = answer(e.food.ID, 0.9)
	again(1)
	if row = e.row(row.Message.Location()); row.Message.State != store.StateActed || row.Decision.ModelFailed || !slices.Equal(e.exec.applied(), []string{"move:Food"}) {
		t.Errorf("after recovery: state %s, applied %v", row.Message.State, e.exec.applied())
	}
	if n, err := e.st.CountUndecided(ctx, e.user.Viewer()); n != 0 || err != nil {
		t.Errorf("undecided = %d, %v", n, err)
	}
}
