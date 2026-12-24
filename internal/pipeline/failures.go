package pipeline

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/TurtleByte-IN/mailrules/internal/models"
)

// FailureEvery is how often one lasting failure of one model is logged at error level.
const FailureEvery = time.Hour

// settled is how long a model must go without a failure, having answered, to have really
// recovered, or without an answer to have really failed again. It is more than the retry
// job ever leaves between two tries of one failing email, so an email that alone is refused
// while others are answered does not look like a model that keeps recovering.
const settled = 2 * RetryEvery

// fallbackOutage is how long a fallback model must stay out of reach, giving no answer, for
// that to be logged: as long as the decision model has before an email is given up on. The
// fallback is asked once per email, so there is no giving up to go by.
const fallbackOutage = MaxRetries * RetryEvery

// Failures logs, at error level, that a decision model or a fallback model cannot be asked,
// however many emails and mailboxes that is: one line per provider, model, role and cause
// when it starts, and one every FailureEvery while it lasts. A failure after a real recovery
// is a new one, with a line of its own; the wait before it doubles each time, from settled
// up to FailureEvery, so a model that fails on and off soon gets no more lines than one that
// stays down. All the pipelines of a daemon share one. The zero value is ready to use.
type Failures struct {
	mu    sync.Mutex
	known map[failure]*course
}

type failure struct {
	fallback        bool   // Asked.Fallback: one model can work in one role and be refused in the other
	provider, model string // the model as Asked.ReportedModel names it
	cause           models.Cause
}

// course is how one failure has gone so far.
type course struct {
	failed   time.Time     // the last failure
	since    time.Time     // the first failure after the last answer
	answered bool          // the model answered after failed
	worked   bool          // the model answered after the last line
	fresh    bool          // no line yet about the failure as it is now
	line     time.Time     // the last line; zero = none
	wait     time.Duration // how long after line a fresh failure may have its own
	unsaid   int           // failures since that line
}

// failureText is each cause's message. Error trackers group by message, so each cause has
// its own: a provider's outage left open there must not hide a key that is refused later.
var failureText = map[models.Cause]string{
	models.CauseKey:         "the decision model cannot be asked: the provider refuses the key or its account",
	models.CauseModel:       "the decision model cannot be asked: the provider does not have the model",
	models.CauseRequest:     "the decision model cannot be asked: the provider refuses the request",
	models.CauseUnreachable: "the decision model cannot be asked: the provider cannot be reached",
}

// fallbackFailureText is failureText for the fallback model.
var fallbackFailureText = map[models.Cause]string{
	models.CauseKey:         "the fallback model cannot be asked: the provider refuses the key or its account",
	models.CauseModel:       "the fallback model cannot be asked: the provider does not have the model",
	models.CauseRequest:     "the fallback model cannot be asked: the provider refuses the request",
	models.CauseUnreachable: "the fallback model cannot be asked: the provider cannot be reached",
}

// failed takes note of err when it is a model's failure (models.AskError), and logs it when
// a line is due and either trying again cannot help or MailRules gave up on the email
// (gaveUp) or, for the fallback model, the outage has lasted fallbackOutage. A model on a
// hosted tenant's own key is left out: only that tenant can put it right (the decision
// model's failure is told to them in Needs review). The line says which model, if the operator
// chose it, and the kind of failure, in fields of its own, never the provider's words or a
// name somebody typed: those can hold anything, and the line may leave the machine.
func (f *Failures) failed(ctx context.Context, err error, gaveUp bool, now time.Time) {
	var ask *models.AskError
	if !errors.As(err, &ask) || ask.OwnKey {
		return
	}
	cause := models.CauseOf(err)
	unsaid, ok := f.due(failure{ask.Fallback, ask.Provider, ask.ReportedModel(), cause}, cause.Permanent() || gaveUp, now)
	if !ok {
		return
	}
	attrs := []any{"decider", ask.Decider, "provider", ask.Provider, "model", ask.ReportedModel(), "cause", string(cause), "failures_since_last_line", unsaid}
	var se *models.StatusError
	if errors.As(err, &se) {
		attrs = append(attrs, "http_status", se.Code)
		if se.ProviderCode != 0 {
			attrs = append(attrs, "provider_code", se.ProviderCode)
		}
	}
	text := failureText[cause]
	if ask.Fallback {
		text = fallbackFailureText[cause]
	}
	slog.ErrorContext(ctx, text, attrs...)
}

// answered takes note that a model answered, which ends whatever was wrong with it. One on
// a hosted tenant's own key says nothing about the operator's.
func (f *Failures) answered(m models.Asked) {
	if f == nil || m.OwnKey {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for k, c := range f.known {
		if k.fallback == m.Fallback && k.provider == m.Provider && k.model == m.ReportedModel() {
			c.answered, c.worked = true, true
		}
	}
}

// due takes note of one more failure k and reports whether a line about it is to be written
// now, and how many failures went unsaid since the last one. worth is false for a failure
// that may yet pass; a fallback's is worth a line once it has lasted.
func (f *Failures) due(k failure, worth bool, now time.Time) (unsaid int, ok bool) {
	if f == nil {
		return 0, worth
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	c := f.known[k]
	if c == nil {
		c = &course{failed: now, since: now, fresh: true, wait: settled}
		if f.known == nil {
			f.known = map[failure]*course{}
		}
		f.known[k] = c
	}
	quiet := now.Sub(c.failed)
	if c.answered {
		c.since, c.answered = now, false
		c.fresh = c.fresh || quiet > settled
	}
	c.fresh = c.fresh || c.worked && now.Sub(c.since) >= settled
	if quiet >= FailureEvery {
		c.wait = settled // it was well for long: nothing to hold back
	}
	c.failed = now
	if !worth && (!k.fallback || now.Sub(c.since) < fallbackOutage) {
		return 0, false
	}
	since := now.Sub(c.line)
	if !c.line.IsZero() && since < FailureEvery && (!c.fresh || since < c.wait) {
		c.unsaid++
		return 0, false
	}
	if !c.line.IsZero() && c.fresh {
		c.wait = min(2*c.wait, FailureEvery)
	}
	unsaid = c.unsaid
	c.line, c.unsaid, c.fresh, c.worked = now, 0, false, false
	return unsaid, true
}
