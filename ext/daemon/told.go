package daemon

import (
	"context"
	"time"

	"github.com/TurtleByte-IN/mailrules/ext"
	"github.com/TurtleByte-IN/mailrules/internal/api"
)

// toldCommands are the commands that read or change what people keep in MailRules, by the name
// they are told as (ext.SecurityCommand). The others touch settings, files or the schema only.
var toldCommands = map[string]map[string]string{
	"accounts": {"add": "accounts_add", "list": "accounts_list", "test": "accounts_test"},
	"users":    {"reset-password": "users_reset_password"},
	"rules":    {"import": "rules_import", "export": "rules_export"},
	"dry-run":  {"": "dry_run_show", "on": "dry_run_on", "off": "dry_run_off"},
}

type commandTenant struct{}

// commandOn notes whose data the command running in ctx is about (tellCommand).
func commandOn(ctx context.Context, tenantID int64) {
	if t, ok := ctx.Value(commandTenant{}).(*int64); ok {
		*t = tenantID
	}
}

// tellCommand tells the modules that ask (ext.Module.Security) that the command args name was
// started. ended tells how it ended, never why: an error can hold what was typed.
func tellCommand(ctx context.Context, args []string, modules []ext.Module) (_ context.Context, ended func(error)) {
	sub := ""
	if len(args) > 1 {
		sub = args[1]
	}
	name, ok := toldCommands[args[0]][sub]
	if !ok {
		return ctx, func(error) {}
	}
	tenant := new(int64)
	tell := func(result string) {
		api.TellSecurity(modules, ext.SecurityEvent{Time: time.Now(), Action: ext.SecurityCommand + name, Result: result, TenantID: *tenant})
	}
	tell(ext.SecurityStarted)
	return context.WithValue(ctx, commandTenant{}, tenant), func(err error) {
		if err != nil {
			tell(ext.SecurityFailed)
			return
		}
		tell(ext.SecurityOK)
	}
}
