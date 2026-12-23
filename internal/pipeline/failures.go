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

// Failures logs, at error level, that a decision model cannot be asked: one line per
// provider, model and cause, then at most one more every FailureEvery while emails keep
// failing, however many emails and mailboxes that is. All the pipelines of a daemon share
// one. The zero value is ready to use.
type Failures struct {
	mu   sync.Mutex
	last map[failure]*logged
}

type failure struct {
	provider, model string
	cause           models.Cause
}

type logged struct {
	at     time.Time
	unsaid int // failures since that line
}

// failureText is each cause's message. Error trackers group by message, so each cause has
// its own: a provider's outage left open there must not hide a key that is refused later.
var failureText = map[models.Cause]string{
	models.CauseKey:         "the decision model cannot be asked: the provider refuses the key or its account",
	models.CauseModel:       "the decision model cannot be asked: the provider does not have the model",
	models.CauseRequest:     "the decision model cannot be asked: the provider refuses the request",
	models.CauseUnreachable: "the decision model cannot be asked: the provider cannot be reached",
}

// report logs err, a failure to decide an email, when it is the decision model's and either
// trying again cannot help or MailRules gave up on the email (gaveUp). A model on a hosted
// tenant's own key is left out: only that tenant can put it right, and Needs review tells
// them why. The line says which model and the kind of failure, in fields of its own, never
// the provider's words: those can repeat the request, and the line may leave the machine.
func (f *Failures) report(ctx context.Context, err error, gaveUp bool, now time.Time) {
	var ask *models.AskError
	if !errors.As(err, &ask) || ask.OwnKey {
		return
	}
	cause := models.CauseOf(err)
	if !cause.Permanent() && !gaveUp {
		return
	}
	repeats, ok := f.due(failure{ask.Provider, ask.Model, cause}, now)
	if !ok {
		return
	}
	attrs := []any{"decider", ask.Decider, "provider", ask.Provider, "model", ask.Model, "cause", string(cause), "failures_since_last_line", repeats}
	var se *models.StatusError
	if errors.As(err, &se) {
		attrs = append(attrs, "http_status", se.Code)
		if se.ProviderCode != 0 {
			attrs = append(attrs, "provider_code", se.ProviderCode)
		}
	}
	slog.ErrorContext(ctx, failureText[cause], attrs...)
}

// due reports whether a line about k may be written now, and how many failures went
// unsaid since the last one.
func (f *Failures) due(k failure, now time.Time) (unsaid int, ok bool) {
	if f == nil {
		return 0, true
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	l := f.last[k]
	if l != nil && now.Sub(l.at) < FailureEvery {
		l.unsaid++
		return 0, false
	}
	if f.last == nil {
		f.last = map[failure]*logged{}
	}
	if l != nil {
		unsaid = l.unsaid
	}
	f.last[k] = &logged{at: now}
	return unsaid, true
}
