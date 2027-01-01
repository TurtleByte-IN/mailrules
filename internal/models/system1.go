package models

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"
)

// Jev (TypeSafe, served by OpenRouter), Clef (Cloudflare Workers AI) and the decision
// models Ollama runs (ollama_decision.go) share the "System One" wire format: a state, a map of
// typed questions, and an answer with a probability per option. Shapes follow
// https://openrouter.ai/docs/guides/community/jev-tutorial and
// https://developers.cloudflare.com/workers-ai/models/clef/ (read 2026-10-06).

const (
	// DefaultJevURL and DefaultClefURL are the providers' public hosts.
	DefaultJevURL  = "https://openrouter.ai"
	DefaultClefURL = "https://api.cloudflare.com"
	// DefaultJevModel is pinned so tuned thresholds do not move under us.
	DefaultJevModel  = "typesafe/jev-1.13"
	DefaultClefModel = "clef"

	s1Question = "rule"
	s1None     = "none"
)

type system1 struct {
	name, provider string
	model          string // ledger and price-table id
	wireModel      string // the "model" field of the request
	url            string
	header         http.Header // carries the credential
	deps           Deps
	maxOptions     int               // most options one question may have, "none" included; 0 = no limit
	explain        func(error) error // rewords a failed call for a person; nil = as it is
}

// NewJev decides with Jev through OpenRouter's Decisions API.
func NewJev(baseURL, apiKey, model string, deps Deps) Decider {
	return &system1{
		name: "jev", provider: "openrouter", model: model, wireModel: model,
		url:    strings.TrimRight(baseURL, "/") + "/api/alpha/decisions",
		header: http.Header{"Authorization": {"Bearer " + apiKey}},
		deps:   deps,
	}
}

// NewClef decides with Clef on Workers AI. model is "clef" or "clef-flash".
func NewClef(baseURL, accountID, apiToken, model string, deps Deps) Decider {
	model = strings.TrimPrefix(model, "@cf/cloudflare/")
	id := "@cf/cloudflare/" + model
	return &system1{
		name: "clef", provider: "cloudflare", model: id, wireModel: model,
		url:    strings.TrimRight(baseURL, "/") + "/client/v4/accounts/" + accountID + "/ai/run/" + id,
		header: http.Header{"Authorization": {"Bearer " + apiToken}},
		deps:   deps,
	}
}

func (s *system1) Name() string { return s.name }

type s1Choice struct {
	Type         string            `json:"type"`
	Instructions string            `json:"instructions"`
	Criteria     map[string]string `json:"criteria"`
}

type s1Request struct {
	Model     string              `json:"model"`
	State     string              `json:"state"`
	Questions map[string]s1Choice `json:"questions"`
}

type s1Response struct {
	Answers map[string]struct {
		Choice        string             `json:"choice"`
		Probabilities map[string]float64 `json:"probabilities"`
	} `json:"answers"`
	Usage struct {
		InputTokens  int      `json:"input_tokens"`
		OutputTokens int      `json:"output_tokens"`
		Cost         *float64 `json:"cost"` // USD; OpenRouter reports it, Workers AI does not
	} `json:"usage"`
}

func (s *system1) Decide(ctx context.Context, req DecideRequest) (Decision, Usage, error) {
	d, _, u, err := s.DecideSpread(ctx, req)
	return d, u, err
}

// errTooLong means the email and the rules together do not fit the model.
var errTooLong = errors.New("the email and the rules are too long for the model")

// DecideSpread implements Spreader: the decision, and the probability of every option offered.
// With more rules than fit one question, it asks about them in groups and then once more
// about each group's pick; the decision and the spread are then that last answer's.
func (s *system1) DecideSpread(ctx context.Context, req DecideRequest) (Decision, map[int64]float64, Usage, error) {
	perAsk := len(req.Candidates)
	if s.maxOptions > 0 {
		perAsk = min(perAsk, s.maxOptions-1) // "none" is always an option
	}
	total := Usage{Provider: s.provider, Model: s.model}
	for {
		var picks []Candidate
		var last map[int64]float64
		best := Decision{Confidence: 1} // none, as sure as the least sure group
		var err error
		groups := 0
		for group := range slices.Chunk(req.Candidates, max(perAsk, 1)) {
			var d Decision
			var u Usage
			d, last, u, err = s.ask(ctx, DecideRequest{Email: req.Email, Candidates: group})
			total = addUsage(total, u)
			if err != nil {
				break
			}
			groups++
			if groups == 1 || d.Confidence < best.Confidence {
				best = d
			}
			for _, c := range group {
				if c.RuleID == d.RuleID {
					picks = append(picks, c)
				}
			}
		}
		switch {
		case errors.Is(err, errTooLong) && min(perAsk, len(req.Candidates)) > 2:
			perAsk = (min(perAsk, len(req.Candidates)) + 1) / 2 // at least 2, so each round leaves fewer rules
		case err != nil:
			return Decision{}, nil, total, err
		case groups == 1:
			return best, last, total, nil
		case len(picks) == 0:
			return best, map[int64]float64{0: best.Confidence}, total, nil
		default:
			req.Candidates = picks
		}
	}
}

// ask puts the email and its candidate rules to the model as one question.
func (s *system1) ask(ctx context.Context, req DecideRequest) (Decision, map[int64]float64, Usage, error) {
	u := Usage{Provider: s.provider, Model: s.model}
	criteria := map[string]string{s1None: "None of these"}
	ids := map[string]int64{s1None: 0}
	for _, c := range req.Candidates {
		key := fmt.Sprintf("rule_%d", c.RuleID)
		criteria[key] = ruleText(c)
		ids[key] = c.RuleID
	}
	body := s1Request{
		Model: s.wireModel,
		State: RenderEmail(req.Email),
		Questions: map[string]s1Choice{s1Question: {
			Type: "choice", Instructions: "Which of these rules does this email match?", Criteria: criteria,
		}},
	}

	// Workers AI's REST API wraps a model's output in {"result": ...}; the
	// Clef page documents only the inner object, so both shapes are accepted.
	var env struct {
		Result json.RawMessage `json:"result"`
		s1Response
	}
	start := time.Now()
	err := s.deps.Caller.Do(ctx, Call{s.provider, s.model}, func(ctx context.Context) error {
		return postJSON(ctx, s.deps.client(), s.name, s.url, s.header, body, &env)
	})
	u.Latency = time.Since(start)
	if err != nil {
		if s.explain != nil {
			err = s.explain(err)
		}
		return Decision{}, nil, u, err
	}
	resp := env.s1Response
	if len(env.Result) > 0 && string(env.Result) != "null" {
		if err := json.Unmarshal(env.Result, &resp); err != nil {
			return Decision{}, nil, u, fmt.Errorf("%s: %w: result is not the expected JSON", s.name, ErrBadOutput)
		}
	}

	u.TokensIn, u.TokensOut = resp.Usage.InputTokens, resp.Usage.OutputTokens
	if resp.Usage.Cost != nil {
		u.CostUSD = *resp.Usage.Cost
	} else {
		u.CostUSD = s.deps.Prices.Cost(s.provider, s.model, u.TokensIn, u.TokensOut, 0, 0)
	}
	ans, ok := resp.Answers[s1Question]
	if !ok || ans.Choice == "" {
		return Decision{}, nil, u, fmt.Errorf("%s: %w: no answer to the question", s.name, ErrBadOutput)
	}
	id, ok := ids[ans.Choice]
	if !ok {
		id = -1 // not an option we offered; allow turns it into "none"
	}
	// Confidence is the probability of the chosen option (backend plan), not
	// the provider's "confidence" field, which measures how peaked the spread is.
	spread := map[int64]float64{}
	for key, p := range ans.Probabilities {
		if ruleID, offered := ids[key]; offered { // an option we did not offer is not a candidate
			spread[ruleID] = p
		}
	}
	return allow(req.Candidates, Decision{RuleID: id, Confidence: ans.Probabilities[ans.Choice]}), spread, u, nil
}
