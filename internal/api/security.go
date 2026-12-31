package api

import (
	"net/http"
	"strings"
	"time"

	"github.com/TurtleByte-IN/mailrules/ext"
	"github.com/TurtleByte-IN/mailrules/internal/store"
)

// Why a password sign-in or change failed (ext.SecurityEvent.Result).
const (
	wrongPassword = "wrong_password"
	rateLimited   = "rate_limited"
)

// TellSecurity hands e to each module that asks (ext.Module.Security).
func TellSecurity(modules []ext.Module, e ext.SecurityEvent) {
	for i := range modules {
		if told := modules[i].Security; told != nil {
			told(e)
		}
	}
}

// Audited returns what tells the modules of the changes the audit log records
// (store.WithAudited), or nil when none asks. Rules and sender rules are how a person sorts
// their mail, not who may do what, and are left out.
func Audited(modules []ext.Module) func(store.Audited) {
	for i := range modules {
		if modules[i].Security == nil {
			continue
		}
		return func(a store.Audited) {
			if strings.HasPrefix(a.Action, "rule") || strings.HasPrefix(a.Action, "sender_rule") {
				return
			}
			TellSecurity(modules, ext.SecurityEvent{Time: time.Unix(a.At, 0), Action: a.Action, Result: ext.SecurityOK,
				IP: a.IP, TenantID: a.TenantID, UserID: a.ActorID})
		}
	}
	return nil
}

// security tells the modules what u did with r, or tried; the zero user is nobody known.
func (s *server) security(r *http.Request, action, result string, u store.User) {
	TellSecurity(s.Modules, ext.SecurityEvent{Time: s.now(), Action: action, Result: result, IP: s.clientIP(r), TenantID: u.TenantID, UserID: u.ID})
}
