package daemon

import (
	"testing"

	"github.com/TurtleByte-IN/mailrules/ext"
	"github.com/TurtleByte-IN/mailrules/internal/worker"
)

// The third setup-help email says what the build's trial allows, and names the cheapest
// paid plan that allows the same; the free build asks for no setup-help emails.
func TestTrialTerms(t *testing.T) {
	if setupHelp(nil) != nil {
		t.Error("a build with no module sends setup-help emails")
	}
	plans := func(personal, pro ext.Limits) []ext.Module {
		return []ext.Module{{Name: "sso"}, {Name: "plans", SetupHelp: &ext.SetupHelp{}, Billing: &ext.Billing{Plans: map[string]ext.PlanTerms{
			ext.PlanTrial:    {Name: "Trial", Limits: ext.Limits{Mailboxes: 3, AIEmails: 3000, Seats: 1}},
			ext.PlanPersonal: {Name: "Personal", Limits: personal},
			ext.PlanPro:      {Name: "Pro", Limits: pro},
		}}}}
	}
	for _, c := range []struct {
		name          string
		personal, pro ext.Limits
		want          worker.TrialTerms
	}{
		{"like Personal", ext.Limits{Mailboxes: 3, AIEmails: 3000}, ext.Limits{Mailboxes: 10, AIEmails: 20000},
			worker.TrialTerms{Mailboxes: 3, AIEmails: 3000, SameAs: "Personal"}},
		{"like Pro", ext.Limits{Mailboxes: 1, AIEmails: 3000}, ext.Limits{Mailboxes: 3, AIEmails: 3000},
			worker.TrialTerms{Mailboxes: 3, AIEmails: 3000, SameAs: "Pro"}},
		{"like neither", ext.Limits{Mailboxes: 3, AIEmails: 5000}, ext.Limits{Mailboxes: 10, AIEmails: 20000},
			worker.TrialTerms{Mailboxes: 3, AIEmails: 3000}},
	} {
		t.Run(c.name, func(t *testing.T) {
			ms := plans(c.personal, c.pro)
			if setupHelp(ms) == nil {
				t.Fatal("the build's setup-help emails were not found")
			}
			if got := trialTerms(ms); got != c.want {
				t.Errorf("trialTerms = %+v, want %+v", got, c.want)
			}
		})
	}
}
