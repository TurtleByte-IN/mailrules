package daemon

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/TurtleByte-IN/mailrules/ext"
	"github.com/TurtleByte-IN/mailrules/internal/store"
)

// Each command on people's data is told when it starts and when it ends, with the account's
// number and nothing that was typed; the others are not told.
func TestCommandsAreTold(t *testing.T) {
	t.Setenv("MAILRULES_DATA_DIR", t.TempDir())
	var got []string
	m := ext.Module{Name: "keeper", Security: func(e ext.SecurityEvent) {
		if e.Time.IsZero() || e.UserID != 0 || e.IP != "" {
			t.Errorf("told %+v", e)
		}
		got = append(got, fmt.Sprintf("%s %s %d", e.Action, e.Result, e.TenantID))
	}}
	for _, args := range [][]string{{"dry-run", "on"}, {"accounts", "list"}, {"accounts", "test", "ann@team.test"}, {"version"}, {"rules", "validate", "none.yaml"}, {"accounts", "ann@team.test"}} {
		_ = Run(args, "test", m)
	}
	want := []string{
		"command.dry_run_on started 0", fmt.Sprintf("command.dry_run_on ok %d", store.SelfHostTenant),
		"command.accounts_list started 0", "command.accounts_list ok 0",
		"command.accounts_test started 0", "command.accounts_test failed 0",
	}
	if !slices.Equal(got, want) {
		t.Errorf("told\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}
