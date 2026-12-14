package api

import (
	"strings"
	"testing"

	"github.com/TurtleByte-IN/mailrules/ext"
)

// A build's setup-help emails are checked before it serves: they need a module that signs
// people in and one that sells plans, an https page of prices, and one module asking.
func TestCheckModulesSetupHelp(t *testing.T) {
	help := func(url string) ext.Module {
		return ext.Module{Name: "help", SetupHelp: &ext.SetupHelp{PricingURL: url}}
	}
	const pricing = "https://mailrules.example/pricing"
	for _, c := range []struct {
		name    string
		modules []ext.Module
		want    string
	}{
		{"sound", []ext.Module{signInModule(), limitsModule(ext.Limits{Mailboxes: 3}), help(pricing)}, ""},
		{"no sign-in", []ext.Module{limitsModule(ext.Limits{Mailboxes: 3}), help(pricing)}, "SetupHelp needs a module that signs people in and one that sells plans"},
		{"no plans", []ext.Module{signInModule(), help(pricing)}, "SetupHelp needs a module that signs people in and one that sells plans"},
		{"no page of prices", []ext.Module{signInModule(), limitsModule(ext.Limits{Mailboxes: 3}), help("")}, "must be an https URL"},
		{"prices over http", []ext.Module{signInModule(), limitsModule(ext.Limits{Mailboxes: 3}), help("http://mailrules.example/pricing")}, "must be an https URL"},
		{"asked for twice", []ext.Module{signInModule(), limitsModule(ext.Limits{Mailboxes: 3}), help(pricing), help(pricing)}, "more than one module asks for the setup-help emails"},
	} {
		t.Run(c.name, func(t *testing.T) {
			err := CheckModules("selfhost", c.modules)
			if (c.want == "") != (err == nil) || err != nil && !strings.Contains(err.Error(), c.want) {
				t.Errorf("CheckModules = %v, want %q", err, c.want)
			}
		})
	}
}
