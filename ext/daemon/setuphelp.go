package daemon

import (
	"github.com/TurtleByte-IN/mailrules/ext"
	"github.com/TurtleByte-IN/mailrules/internal/worker"
)

// setupHelp is the build's setup-help emails (ext.Module.SetupHelp), nil when no module asks
// for them: the free build sends none.
func setupHelp(modules []ext.Module) *ext.SetupHelp {
	for _, m := range modules {
		if m.SetupHelp != nil {
			return m.SetupHelp
		}
	}
	return nil
}

// trialTerms is what the build's trial includes (ext.Billing.Plans), as the third
// setup-help email says it: the same as the cheapest paid plan with the same mailboxes and
// AI-sorted emails, when one has them. api.CheckModules made sure the build sells plans.
func trialTerms(modules []ext.Module) worker.TrialTerms {
	var t worker.TrialTerms
	for _, m := range modules {
		if m.Billing == nil {
			continue
		}
		l := m.Billing.Plans[ext.PlanTrial].Limits
		t.Mailboxes, t.AIEmails = l.Mailboxes, l.AIEmails
		for _, id := range []string{ext.PlanPersonal, ext.PlanPro} {
			if p := m.Billing.Plans[id]; p.Limits.Mailboxes == l.Mailboxes && p.Limits.AIEmails == l.AIEmails {
				t.SameAs = p.Name
				break
			}
		}
	}
	return t
}
