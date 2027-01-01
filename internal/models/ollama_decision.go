package models

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// DefaultOllamaDecisionModel is the decision model asked for when none is named.
const DefaultOllamaDecisionModel = "tev1:4b"

const (
	// ollamaMaxOptions is the most options every model takes in one question: Ollama's guide
	// says 26, but Ollama 0.40.26 refuses more than 24 for Tev1.
	ollamaMaxOptions = 24
	// ollamaDecisionTimeout allows for loading the model: Ollama unloads one that was not asked
	// for five minutes, and gives up loading it again when the request ends first.
	ollamaDecisionTimeout = 2 * time.Minute
)

// NewOllamaDecision decides with a decision model (tev1, nimble) on the user's own Ollama
// server, through its System One endpoint (https://docs.ollama.com/api/systemone). It needs
// no key. baseURL is OLLAMA_URL.
func NewOllamaDecision(baseURL, model string, deps Deps) Decider {
	caller := *deps.Caller // shares the cap on calls in flight
	caller.Timeout = max(caller.Timeout, ollamaDecisionTimeout)
	deps.Caller = &caller
	return &system1{
		name: "ollama-decision", provider: "ollama", model: model, wireModel: model,
		url:  strings.TrimRight(baseURL, "/") + "/v1/systemone",
		deps: deps, maxOptions: ollamaMaxOptions,
		explain: func(err error) error { return explainOllama(err, model) },
	}
}

// explainOllama says what to do about the failures a person setting Ollama up can meet: an
// Ollama without the endpoint, a model that is not there or is no decision model, an email
// too long for the model, and a server that does not answer.
func explainOllama(err error, model string) error {
	var se *StatusError
	if !errors.As(err, &se) {
		switch {
		case errors.Is(err, ErrBadOutput), errors.Is(err, context.Canceled):
			return err
		case errors.Is(err, context.DeadlineExceeded):
			return fmt.Errorf("the Ollama server did not answer in time; a smaller model such as tev1:0.8b is faster: %w", err)
		}
		return fmt.Errorf("the Ollama server cannot be reached; check that it runs and that its URL is right as seen from MailRules: %w", err)
	}
	told := *se
	switch {
	case se.Code == http.StatusNotFound && se.Detail == "":
		// Ollama words every refusal of its own; a bare 404 is a server without the endpoint.
		told.Cause = CauseRequest
		told.Detail = "this server has no decision endpoint: update Ollama to 0.35 or later, and check the Ollama server URL"
	case se.Code == http.StatusNotFound:
		told.Detail = "the Ollama server does not have this model: run ollama pull " + model + " on it"
	case se.Code == http.StatusRequestEntityTooLarge,
		se.Code == http.StatusBadRequest && (strings.Contains(se.Detail, "tokens") || strings.Contains(se.Detail, "context")):
		told.Detail += " (the email and the rules are too long for this model: shorten the rules, or lower MAILRULES_BODY_CHARS)"
		return &tooLong{&told}
	case se.Code == http.StatusBadRequest && strings.Contains(se.Detail, "decision"):
		told.Detail += " (only decision models such as tev1:4b or nimble work here; for a chat model choose ollama instead)"
	}
	return &told
}

// tooLong is a refusal that is errTooLong too.
type tooLong struct{ *StatusError }

func (e *tooLong) Unwrap() error        { return e.StatusError }
func (e *tooLong) Is(target error) bool { return target == errTooLong }
