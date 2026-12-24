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
	"time"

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

// wait moves the clock on.
func (e *env) wait(d time.Duration) { e.now = e.now.Add(d) }

// outage has the model fail for one new email until MailRules gives up on it.
func (e *env) outage(subject string) {
	e.t.Helper()
	e.failWith(status(503))
	e.process("orders@swiggy.example", subject)
	for range MaxRetries {
		e.wait(RetryEvery)
		if _, err := e.retryDue(); err != nil {
			e.t.Fatal(err)
		}
	}
}

// works has the model answer again, for the emails that are due and one new one.
func (e *env) works(subject string) {
	e.t.Helper()
	e.primary.DecideFunc = answer(e.food.ID, 0.9)
	if _, err := e.retryDue(); err != nil {
		e.t.Fatal(err)
	}
	e.process("orders@swiggy.example", subject)
}

// A failure after the model really worked again is a new one: it has a line of its own
// though the last is not an hour old.
func TestFailureAfterARecoveryIsReported(t *testing.T) {
	t.Run("a key revoked twice", func(t *testing.T) {
		lines := errorLines(t)
		e := newEnv(t)
		e.p.Failures = &Failures{}
		e.failWith(status(401))
		e.process("orders@swiggy.example", "one")
		e.wait(10 * time.Minute)
		e.works("two")
		e.wait(10 * time.Minute)
		e.failWith(status(401))
		e.process("orders@swiggy.example", "three")
		if got := lines(); len(got) != 2 {
			t.Errorf("%d lines, want 2: %v", len(got), got)
		}
	})
	t.Run("a key revoked again at once, once that lasts", func(t *testing.T) {
		lines := errorLines(t)
		e := newEnv(t)
		e.p.Failures = &Failures{}
		e.failWith(status(401))
		e.process("orders@swiggy.example", "one")
		e.works("two")
		e.failWith(status(401))
		e.process("orders@swiggy.example", "three")
		for range 2 {
			e.wait(RetryEvery)
			if _, err := e.retryDue(); err != nil {
				t.Fatal(err)
			}
		}
		if got := lines(); len(got) != 2 {
			t.Errorf("%d lines, want 2: %v", len(got), got)
		}
	})
	t.Run("two outages", func(t *testing.T) {
		lines := errorLines(t)
		e := newEnv(t)
		e.p.Failures = &Failures{}
		e.outage("one")
		e.works("two")
		e.failWith(status(503))
		e.process("orders@swiggy.example", "three")
		e.process("orders@swiggy.example", "four")
		e.outage("five")
		if got := lines(); len(got) != 2 {
			t.Errorf("%d lines, want 2: %v", len(got), got)
		}
	})
}

// A model that fails on and off, or fails some of many tenants' emails, does not flood the
// tracker: over a day, little more than the line an hour of one that stays down.
func TestFlappingModelDoesNotFlood(t *testing.T) {
	asked := models.Asked{Decider: "clef", Provider: "cloudflare", Model: "clef", OperatorModel: true}
	bad := &models.AskError{Asked: asked, Err: status(401)}
	for _, tt := range []struct {
		name  string
		every time.Duration // between two emails
		works func(i int) bool
		most  int
	}{
		{"every other email, one a second", time.Second, func(i int) bool { return i%2 == 0 }, 24},
		{"one email in fifty", time.Second, func(i int) bool { return i%50 != 0 }, 24},
		{"down and up for twelve minutes each", time.Minute, func(i int) bool { return i/12%2 == 1 }, 28},
		{"one refused email retried while others are answered", RetryEvery / 5, func(i int) bool { return i%5 != 0 }, 24},
	} {
		t.Run(tt.name, func(t *testing.T) {
			lines := errorLines(t)
			f, now := &Failures{}, time.Unix(1_800_000_000, 0)
			for i := range int(24 * time.Hour / tt.every) {
				if tt.works(i) {
					f.answered(asked, now)
				} else {
					f.failed(t.Context(), bad, false, now)
				}
				now = now.Add(tt.every)
			}
			if n := len(lines()); n == 0 || n > tt.most {
				t.Errorf("%d lines in a day, want 1 to %d", n, tt.most)
			}
		})
	}
}

// An answer on a hosted tenant's own key does not mean that the operator's key works.
func TestOwnKeyAnswerIsNoRecovery(t *testing.T) {
	lines := errorLines(t)
	asked := models.Asked{Decider: "clef", Provider: "cloudflare", Model: "clef", OperatorModel: true}
	own := asked
	own.OwnKey = true
	f, now := &Failures{}, time.Unix(1_800_000_000, 0)
	for range 3 {
		f.failed(t.Context(), &models.AskError{Asked: asked, Err: status(401)}, false, now)
		f.answered(own, now)
		now = now.Add(15 * time.Minute)
	}
	if got := lines(); len(got) != 1 {
		t.Errorf("%d lines, want 1: %v", len(got), got)
	}
}

// Model names the operator did not choose are somebody's free text: none is in a line, and
// thirty of them are a few lines an hour.
func TestTypedModelNamesAreNotReported(t *testing.T) {
	lines := errorLines(t)
	f, now := &Failures{}, time.Unix(1_800_000_000, 0)
	for i := range 300 {
		name := fmt.Sprintf("clef:priya%d@example.com", i%30)
		now = now.Add(time.Second)
		f.failed(t.Context(), &models.AskError{Asked: models.Asked{Decider: "clef", Provider: "cloudflare", Model: name}, Err: status(404)}, false, now)
	}
	got := lines()
	if len(got) != typedLines || got[0]["model"] != models.OtherModel || strings.Contains(fmt.Sprint(got), "priya") {
		t.Errorf("lines = %v", got)
	}
}

// The limit is on lines, not on models: typed models that fail on and off, each failure a new
// one, stay within it in every hour of a day. The operator's own models are not held to it.
func TestTheLimitOnTypedModelsIsOnLines(t *testing.T) {
	for _, operator := range []bool{false, true} {
		lines := errorLines(t)
		f, now, seen := &Failures{}, time.Unix(1_800_000_000, 0), 0
		var at []time.Time
		for i := range 24 * 60 {
			for m := range 30 {
				asked := models.Asked{Decider: "clef", Provider: "cloudflare", Model: fmt.Sprint(m), OperatorModel: operator}
				if i/11%2 == 0 {
					f.failed(t.Context(), &models.AskError{Asked: asked, Err: status(401)}, false, now)
				} else {
					f.answered(asked, now)
				}
			}
			if i%11 == 0 || i < 5 {
				for n := len(lines()); seen < n; seen++ {
					at = append(at, now)
				}
			}
			now = now.Add(time.Minute)
		}
		most := 0
		for i := range at {
			n := 0
			for _, a := range at[i:] {
				if a.Sub(at[i]) < FailureEvery {
					n++
				}
			}
			most = max(most, n)
		}
		if operator && most < 30 || !operator && most != typedLines {
			t.Errorf("operator's %t: %d lines in one hour", operator, most)
		}
		if last := at[len(at)-1]; now.Sub(last) > 2*FailureEvery { // the limit is an hour's, not a day's
			t.Errorf("operator's %t: no line in the last %s of the day", operator, now.Sub(last))
		}
	}
}

// Each provider, role and cause has a limit of its own: one that is used up hides no other.
func TestTheLimitOnTypedModelsIsNotShared(t *testing.T) {
	lines := errorLines(t)
	f, now, want := &Failures{}, time.Unix(1_800_000_000, 0), 0
	for _, of := range []struct {
		provider string
		fallback bool
		code     int
	}{{"cloudflare", false, 401}, {"openai", false, 401}, {"cloudflare", true, 401}, {"cloudflare", false, 404}} {
		for m := range typedLines + 1 {
			asked := models.Asked{Decider: "clef", Provider: of.provider, Model: fmt.Sprint(m), Fallback: of.fallback}
			f.failed(t.Context(), &models.AskError{Asked: asked, Err: status(of.code)}, false, now)
		}
		want += typedLines
		if n := len(lines()); n != want {
			t.Errorf("%+v: %d lines so far, want %d", of, n, want)
		}
	}
}

// A model that kept failing on and off gets its lines further and further apart. After an hour
// without a failure that starts afresh.
func TestTheWaitStartsAfreshAfterAnHourWell(t *testing.T) {
	lines := errorLines(t)
	asked := models.Asked{Decider: "clef", Provider: "cloudflare", Model: "clef", OperatorModel: true}
	f, now := &Failures{}, time.Unix(1_800_000_000, 0)
	// told is how many lines three failures get, each 11 minutes after an answer.
	told := func() int {
		before := len(lines())
		for range 3 {
			f.answered(asked, now)
			now = now.Add(11 * time.Minute)
			f.failed(t.Context(), &models.AskError{Asked: asked, Err: status(401)}, false, now)
		}
		return len(lines()) - before
	}
	for range 7 {
		told()
	}
	if n := told(); n > 1 {
		t.Errorf("%d lines in half an hour after hours of failing on and off", n)
	}
	now = now.Add(2 * time.Hour)
	if n := told(); n != 2 {
		t.Errorf("%d lines in half an hour after two hours well, want 2", n)
	}
}

// A typed name that is also the operator's model is another failure, reported without the name.
func TestATypedNameLikeTheOperators(t *testing.T) {
	lines := errorLines(t)
	f, now := &Failures{}, time.Unix(1_800_000_000, 0)
	for _, operator := range []bool{true, false} {
		f.failed(t.Context(), &models.AskError{Asked: models.Asked{Provider: "cloudflare", Model: "clef", OperatorModel: operator}, Err: status(401)}, false, now)
	}
	if got := lines(); len(got) != 2 || got[0]["model"] != "clef" || got[1]["model"] != models.OtherModel {
		t.Errorf("lines = %v", got)
	}
}

// Two models with typed names are two: an answer from one is no recovery of the other, and
// each failure has its own line.
func TestTypedModelsAreToldApart(t *testing.T) {
	typed := func(name string, fallback bool) models.Asked {
		return models.Asked{Fallback: fallback, Decider: "clef", Provider: "cloudflare", Model: name}
	}
	for _, fallback := range []bool{false, true} {
		one, other := typed("priya's", fallback), typed("asha's", fallback)
		t.Run(fmt.Sprintf("an answer, fallback %t", fallback), func(t *testing.T) {
			lines := errorLines(t)
			f, now := &Failures{}, time.Unix(1_800_000_000, 0)
			for range 4 { // 45 minutes: a recovery in between would give a second line
				f.failed(t.Context(), &models.AskError{Asked: one, Err: status(401)}, false, now)
				f.answered(other, now)
				now = now.Add(15 * time.Minute)
			}
			if got := lines(); len(got) != 1 {
				t.Errorf("%d lines, want 1: %v", len(got), got)
			}
		})
		t.Run(fmt.Sprintf("a second failure, fallback %t", fallback), func(t *testing.T) {
			lines := errorLines(t)
			f, now := &Failures{}, time.Unix(1_800_000_000, 0)
			for range 5 {
				f.failed(t.Context(), &models.AskError{Asked: one, Err: status(401)}, false, now)
				f.failed(t.Context(), &models.AskError{Asked: other, Err: status(401)}, false, now)
			}
			if got := lines(); len(got) != 2 || strings.Contains(fmt.Sprint(got), "priya") || strings.Contains(fmt.Sprint(got), "asha") {
				t.Errorf("%d lines, want 2 without a name: %v", len(got), got)
			}
		})
	}
	t.Run("an outage", func(t *testing.T) {
		lines := errorLines(t)
		f, now := &Failures{}, time.Unix(1_800_000_000, 0)
		for range 31 {
			f.answered(typed("asha's", true), now)
			f.failed(t.Context(), &models.AskError{Asked: typed("priya's", true), Err: status(503)}, false, now)
			now = now.Add(time.Minute)
		}
		if got := lines(); len(got) != 1 {
			t.Errorf("%d lines after half an hour, want 1: %v", len(got), got)
		}
	})
}

// What typed names leave in memory goes a day after the last failure.
func TestOldFailuresAreForgotten(t *testing.T) {
	errorLines(t)
	f, now := &Failures{}, time.Unix(1_800_000_000, 0)
	for i := range 100 {
		f.failed(t.Context(), &models.AskError{Asked: models.Asked{Provider: "cloudflare", Model: fmt.Sprint(i)}, Err: status(404)}, false, now)
		now = now.Add(time.Hour)
	}
	if n := len(f.known); n != 24 {
		t.Errorf("%d failures remembered, want a day's", n)
	}
}

// Sort again while the month's allowance is used up, or with no model set, changes nothing:
// the emails are back in Needs review and can still be sorted again.
func TestDecideAgainKeepsTheOffer(t *testing.T) {
	for _, tt := range []struct {
		name  string
		block func(e *env)
		why   string
	}{
		{"allowance used up", func(e *env) { e.withAllowance(0, 0, "primary", "fallback") }, ReasonAllowance},
		{"no model set", func(e *env) { e.p.Router = nil }, ReasonNoModel},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t)
			ctx := t.Context()
			if err := e.st.SetAccountStatus(ctx, e.p.Account.ID, "live", "", 1); err != nil {
				t.Fatal(err)
			}
			e.outage("one")
			e.outage("two")
			router := e.p.Router
			row := e.process("orders@swiggy.example", "one more")
			tt.block(e)
			for range 2 {
				if got, err := e.st.DecideAgain(ctx, e.user.Viewer(), e.now.Unix()); err != nil || got[e.p.Account.ID] != 2 {
					t.Fatalf("DecideAgain = %v, %v; want 2", got, err)
				}
				if n, err := e.retryDue(); n != 2 || err != nil {
					t.Fatal(n, err)
				}
				if n, err := e.st.CountUndecided(ctx, e.user.Viewer()); n != 2 || err != nil {
					t.Fatalf("undecided = %d, %v; want 2", n, err)
				}
			}
			// An email the model never failed for gets no offer from it.
			e.wait(RetryEvery)
			if _, err := e.retryDue(); err != nil {
				t.Fatal(err)
			}
			if row = e.row(row.Message.Location()); row.Message.State != store.StateReview || row.Decision.Reason != tt.why || row.Decision.ModelFailed {
				t.Errorf("state %s, decision %+v", row.Message.State, row.Decision)
			}
			e.p.Router, e.p.Allowance = router, nil
			e.primary.DecideFunc = answer(e.food.ID, 0.9)
			if _, err := e.st.DecideAgain(ctx, e.user.Viewer(), e.now.Unix()); err != nil {
				t.Fatal(err)
			}
			if n, err := e.retryDue(); n != 2 || err != nil || len(e.exec.applied()) != 2 {
				t.Errorf("once it can: ran %d, %v, applied %v", n, err, e.exec.applied())
			}
		})
	}
}
