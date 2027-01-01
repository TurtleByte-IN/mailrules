package rules

import (
	"testing"
	"time"

	"github.com/TurtleByte-IN/mailrules/internal/message"
)

// An age condition is met once the email is older than it says, in hours or days, and never for
// an email whose arrival is not known; NextAge says when that will be. A sender's mail routed to a
// rule with an age waits for the age too.
func TestAge(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	day := Rule{ID: 1, Enabled: true, Conditions: Cond{All: []Cond{leaf("from_domain", OpEq, "codes.example"), leaf("age_hours", OpGt, 24)}}, Actions: []Action{{Type: ActTrash}}}
	route := []SenderRule{{MatchType: "domain", Value: "codes.example", Verdict: VerdictRoute, RuleID: 1}}
	for _, tc := range []struct {
		name     string
		received time.Time
		acts     bool
		next     time.Time
	}{
		{"just arrived", now, false, now.Add(24*time.Hour + time.Second)},
		{"exactly a day", now.Add(-24 * time.Hour), false, now.Add(time.Second)},
		{"older", now.Add(-24*time.Hour - time.Second), true, time.Time{}},
		{"not known", time.Time{}, false, time.Time{}},
	} {
		sum := message.Summary{From: "no-reply@codes.example", FromDomain: "codes.example", ReceivedAt: tc.received}
		for name, senders := range map[string][]SenderRule{"": nil, ", routed": route} {
			if got := Evaluate(sum, []Rule{day}, senders, Options{Now: now}).Final; (len(got.Actions) > 0) != tc.acts {
				t.Errorf("%s%s: actions = %v, want any: %v", tc.name, name, got.Actions, tc.acts)
			}
		}
		if got := NextAge([]Rule{day}, tc.received, now); !got.Equal(tc.next) {
			t.Errorf("%s: NextAge = %v, want %v", tc.name, got, tc.next)
		}
	}
	two := Rule{Conditions: leaf("age_days", OpGt, 2)}
	if got, want := NextAge([]Rule{day, two}, now.Add(-30*time.Hour), now), now.Add(18*time.Hour+time.Second); !got.Equal(want) {
		t.Errorf("NextAge of two days = %v, want %v", got, want)
	}
}
