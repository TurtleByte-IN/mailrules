package daemon

import (
	"context"
	"encoding/base64"
	"net/http"
	"testing"
	"time"

	"github.com/TurtleByte-IN/mailrules/ext"
	"github.com/TurtleByte-IN/mailrules/internal/config"
	"github.com/TurtleByte-IN/mailrules/internal/store"
	"github.com/TurtleByte-IN/mailrules/internal/store/storetest"
)

// A daemon that starts with an account deletion interrupted finishes it, with nobody asking.
func TestDaemonFinishesAnInterruptedDeletion(t *testing.T) {
	dir := t.TempDir()
	st, db := storetest.InDir(t, dir)
	u, err := st.SignInIdentity(t.Context(), store.Identity{Provider: "p", Subject: "s", Email: "a@example.test", Tenant: "org_a"}, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.StartLeaving(t.Context(), u.TenantID, u.ID, 1); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"MAILRULES_DATA_DIR": dir, "MAILRULES_LISTEN": "127.0.0.1:0", "LOG_LEVEL": "error",
		"MAILRULES_MASTER_KEY": base64.StdEncoding.EncodeToString(storetest.Master)}
	cfg, err := config.Load(nil, func(k string) string { return env[k] })
	if err != nil {
		t.Fatal(err)
	}
	asked := make(chan ext.Identity, 1)
	signIn := ext.Module{Name: "m", SignIn: "/api/m/start",
		Routes: func(ext.Host) []ext.Route {
			return []ext.Route{{Method: http.MethodGet, Path: "/api/m/start", Public: true, Handler: func(http.ResponseWriter, *http.Request) {}}}
		},
		DeleteIdentity: func(context.Context, ext.Identity) error { return nil },
		IdentityDeleted: func(_ context.Context, id ext.Identity) (bool, error) {
			asked <- id
			return true, nil
		}}
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- serveIMAP(ctx, cfg, "test", []ext.Module{signIn}, nil) }()
	select {
	case id := <-asked:
		if id != (ext.Identity{Provider: "p", Subject: "s", Tenant: "org_a"}) {
			t.Errorf("asked about %+v", id)
		}
	case err := <-done:
		t.Fatalf("serve: %v", err)
	case <-time.After(30 * time.Second):
		t.Error("the sign-in service was never asked")
	}
	stop() // waits for the job
	if err := <-done; err != nil {
		t.Errorf("serve: %v", err)
	}
	var forgotten int
	if err := db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM forgotten WHERE user_id = ?`, u.ID).Scan(&forgotten); err != nil || forgotten != 1 {
		t.Errorf("forgotten = %d, %v; want the person", forgotten, err)
	}
}
