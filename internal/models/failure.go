package models

import (
	"errors"
	"fmt"
	"net/http"
)

// AskError says that a model could not be asked, or its answer not read: which model it was,
// whose key it runs on, and what went wrong. It is Route's error when that is the primary
// decider, and Result.FallbackErr when it is the fallback.
type AskError struct {
	Asked
	Err error
}

// Asked is a model the router asked: its primary decider, or its fallback.
type Asked struct {
	Fallback        bool   // asked for a second opinion, not as the primary decider
	Decider         string // the decider's name, such as "clef"
	Provider, Model string // as Usage names them
	// OwnKey: the model runs on a key a tenant of a hosted build saved itself, so only that
	// tenant can put it right. False for every key the operator holds, self-hosted included.
	OwnKey bool
	// OperatorModel: the operator chose Model (Router.OperatorModel, Router.OperatorFallback).
	OperatorModel bool
}

// OtherModel stands for every model name the operator did not choose.
const OtherModel = "(not set by the operator)"

// ReportedModel is the model's name as the operator may be told it: OtherModel for a name
// somebody else typed, such as a rule's own model, since that is free text.
func (a Asked) ReportedModel() string {
	if a.OperatorModel {
		return a.Model
	}
	return OtherModel
}

func (e *AskError) Error() string {
	role := "primary decider"
	if e.Fallback {
		role = "fallback"
	}
	return fmt.Sprintf("%s %s: %v", role, e.Decider, e.Err)
}

func (e *AskError) Unwrap() error { return e.Err }

// Cause classes why a model could not be asked.
type Cause string

// The causes. Only CauseUnreachable may pass by itself.
const (
	CauseKey         Cause = "key_refused"     // the key, or the account behind it (no credit, not allowed)
	CauseModel       Cause = "model_gone"      // the provider no longer has the model
	CauseRequest     Cause = "request_refused" // any other refusal that the same request would meet again
	CauseUnreachable Cause = "unreachable"     // down, overloaded, rate limited, timed out or not reached
)

// Permanent reports whether asking again cannot help until a person changes something.
func (c Cause) Permanent() bool { return c != CauseUnreachable }

// Workers AI's codes for a model it does not have, which it answers with HTTP 400, 404 and
// 410 (https://developers.cloudflare.com/workers-ai/platform/errors/, read 2026-12-23).
var modelGoneCodes = map[int]bool{5007: true, 3042: true, 5028: true}

// CauseOf classes the error of a failed call. The rest is by HTTP status, since each
// provider words its refusals differently.
func CauseOf(err error) Cause {
	var se *StatusError
	if !errors.As(err, &se) {
		return CauseUnreachable
	}
	switch {
	case se.Cause != "":
		return se.Cause
	case modelGoneCodes[se.ProviderCode], se.Code == http.StatusNotFound, se.Code == http.StatusGone:
		return CauseModel
	case se.Code == http.StatusUnauthorized, se.Code == http.StatusForbidden, se.Code == http.StatusPaymentRequired:
		return CauseKey
	case se.Code == http.StatusRequestTimeout, se.Code == http.StatusTooEarly, se.Code == http.StatusTooManyRequests:
		return CauseUnreachable
	case se.Code >= 400 && se.Code < 500:
		return CauseRequest
	}
	return CauseUnreachable
}
