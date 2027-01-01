package models

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// What a person setting Ollama up can get wrong is said in words that tell what to do. The
// replies are Ollama 0.40.26's own, and an older server's for a path it does not have.
func TestOllamaDecisionFailures(t *testing.T) {
	tests := []struct {
		name  string
		reply reply
		want  string
		cause Cause
	}{
		{"Ollama too old", reply{404, "404 page not found"}, "update Ollama to 0.35 or later", CauseRequest},
		{"model not pulled", reply{404, `{"error":"model 'tev1:4b' not found"}`}, "run ollama pull tev1:4b", CauseModel},
		{"a chat model", reply{400, `{"error":"model \"llama3.2\" is not a llama.cpp decision model"}`}, "for a chat model choose ollama instead", CauseRequest},
		{"any other refusal as it is", reply{400, `{"error":"state must not be empty"}`}, "400 Bad Request: state must not be empty", CauseRequest},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			url, got := fakeProvider(t, tt.reply)
			_, _, err := NewOllamaDecision(url, "tev1:4b", testDeps()).Decide(t.Context(), testRequest)
			if err == nil || !strings.Contains(err.Error(), tt.want) || CauseOf(err) != tt.cause || got.hits != 1 {
				t.Errorf("err = %v (%s) after %d calls, want %q (%s) after one", err, CauseOf(err), got.hits, tt.want, tt.cause)
			}
			if auth := got.header.Get("Authorization"); auth != "" {
				t.Errorf("sent an Authorization header: %q", auth)
			}
		})
	}
	t.Run("server not reachable", func(t *testing.T) {
		srv := httptest.NewServer(http.NotFoundHandler())
		srv.Close()
		_, _, err := NewOllamaDecision(srv.URL, "tev1:4b", testDeps()).Decide(t.Context(), testRequest)
		if err == nil || !strings.Contains(err.Error(), "the Ollama server cannot be reached") || CauseOf(err) != CauseUnreachable {
			t.Errorf("err = %v, want it to say the server cannot be reached", err)
		}
	})
}

// A cold model takes longer to load than other providers take to answer. Only this decider
// waits for it, and its calls still count against the shared cap.
func TestOllamaDecisionWaitsForLoading(t *testing.T) {
	deps := testDeps()
	before := deps.Caller.Timeout
	d := NewOllamaDecision("http://o", "tev1:4b", deps).(*system1)
	if d.deps.Caller.Timeout != ollamaDecisionTimeout || deps.Caller.Timeout != before || d.deps.Caller.sem != deps.Caller.sem {
		t.Errorf("timeout %v, the others' %v (was %v)", d.deps.Caller.Timeout, deps.Caller.Timeout, before)
	}
}

// One question takes 24 options at most, so more rules than that are asked about in groups,
// and the picks of the groups once more.
func TestOllamaDecisionManyRules(t *testing.T) {
	tests := []struct {
		name      string
		rules     int
		match     []string // the options the model picks when it is offered one
		wantCalls int
		want      int64
	}{
		{"23 rules fit one question", 23, []string{"rule_23"}, 1, 23},
		{"one group has a match", 60, []string{"rule_40"}, 4, 40},
		{"two groups do: the last question chooses", 60, []string{"rule_40", "rule_3"}, 4, 40},
		{"none does", 60, nil, 3, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			calls := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				var req s1Request
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Error(err)
				}
				offered := req.Questions[s1Question].Criteria
				if len(offered) < 2 || len(offered) > ollamaMaxOptions || offered[s1None] == "" {
					t.Errorf("offered %d options", len(offered))
				}
				pick := s1None
				for _, m := range tt.match {
					if _, ok := offered[m]; ok {
						pick = m
						break
					}
				}
				_, _ = io.WriteString(w, fmt.Sprintf(`{"answers":{"rule":{"choice":%q,"probabilities":{%q:0.9}}},"usage":{"input_tokens":10}}`, pick, pick))
			}))
			defer srv.Close()
			req := DecideRequest{Email: testEmail}
			for i := range tt.rules {
				req.Candidates = append(req.Candidates, Candidate{RuleID: int64(i + 1), Name: fmt.Sprint("Rule ", i+1), Intent: "x"})
			}
			d, spread, u, err := NewOllamaDecision(srv.URL, "tev1:4b", testDeps()).(Spreader).DecideSpread(t.Context(), req)
			if err != nil || d.RuleID != tt.want || d.Confidence != 0.9 || spread[tt.want] != 0.9 {
				t.Errorf("decision %+v, spread %v, err %v; want rule %d", d, spread, err, tt.want)
			}
			if calls != tt.wantCalls || u.TokensIn != 10*tt.wantCalls {
				t.Errorf("%d calls, %d tokens; want %d calls, all counted", calls, u.TokensIn, tt.wantCalls)
			}
		})
	}
	// Ollama never cuts a question short: it refuses one that is too long, and a smaller
	// group of rules can still fit. An email that is too long by itself ends in advice.
	for _, fits := range []int{5, 1} {
		t.Run(fmt.Sprintf("only %d rules fit", fits), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req s1Request
				_ = json.NewDecoder(r.Body).Decode(&req)
				offered := req.Questions[s1Question].Criteria
				if len(offered)-1 > fits {
					w.WriteHeader(http.StatusBadRequest)
					_, _ = io.WriteString(w, `{"error":"prompt 0 has 2510 tokens; expected 1–2048 (input is never truncated)"}`)
					return
				}
				pick := s1None
				if _, ok := offered["rule_7"]; ok {
					pick = "rule_7"
				}
				_, _ = io.WriteString(w, fmt.Sprintf(`{"answers":{"rule":{"choice":%q,"probabilities":{%q:0.9}}}}`, pick, pick))
			}))
			defer srv.Close()
			req := DecideRequest{Email: testEmail}
			for i := range 20 {
				req.Candidates = append(req.Candidates, Candidate{RuleID: int64(i + 1), Name: "R", Intent: "x"})
			}
			d, _, err := NewOllamaDecision(srv.URL, "tev1:4b", testDeps()).Decide(t.Context(), req)
			if fits == 1 {
				if err == nil || !strings.Contains(err.Error(), "lower MAILRULES_BODY_CHARS") || CauseOf(err) != CauseRequest {
					t.Errorf("err = %v, want advice on what to shorten", err)
				}
			} else if err != nil || d.RuleID != 7 {
				t.Errorf("decision %+v, %v; want rule 7", d, err)
			}
		})
	}
	t.Run("a failed group fails the decision", func(t *testing.T) {
		url, _ := fakeProvider(t, reply{404, `{"error":"model 'x' not found"}`})
		req := DecideRequest{Email: testEmail, Candidates: make([]Candidate, 30)}
		var se *StatusError
		if _, _, err := NewOllamaDecision(url, "x", testDeps()).Decide(t.Context(), req); !errors.As(err, &se) || se.Code != 404 {
			t.Errorf("err = %v, want the 404", err)
		}
	})
}
