package daemon

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/TurtleByte-IN/mailrules/ext"
	"github.com/TurtleByte-IN/mailrules/internal/telemetry"
)

type brokenWriter struct{}

func (brokenWriter) Write([]byte) (int, error) { return 0, errors.New("broken") }

// Every module that takes the log gets the line the log writes, redacted, whatever another
// module's writer answers; one that takes none costs nothing.
func TestModuleLogGetsTheLoggedLine(t *testing.T) {
	var own, copied bytes.Buffer
	w := withModuleLogs(&own, []ext.Module{{Name: "plain"}, {Name: "broken", Log: brokenWriter{}}, {Name: "copy", Log: &copied}})
	log := telemetry.NewLogger(w, "info", nil)
	log.Debug("quiet")
	log.Info("a mailbox connected", "account", 7, "password", "hunter2")
	if own.String() != copied.String() || strings.Count(copied.String(), "\n") != 1 {
		t.Fatalf("the module got %q, the log wrote %q", copied.String(), own.String())
	}
	if strings.Contains(copied.String(), "hunter2") || !strings.Contains(copied.String(), `"account":7`) {
		t.Errorf("line = %s", copied.String())
	}
	if withModuleLogs(io.Discard, []ext.Module{{Name: "plain"}}) != io.Discard {
		t.Error("a build whose modules take no log has its writer wrapped")
	}
}
