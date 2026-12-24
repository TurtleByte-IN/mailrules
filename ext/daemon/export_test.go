package daemon

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime/pprof"
	"strings"
	"sync"
	"testing"

	"github.com/TurtleByte-IN/mailrules/internal/config"
	"github.com/TurtleByte-IN/mailrules/internal/telemetry"
)

// startedBy runs f and returns the goroutines it started that are still there, as the
// goroutine profile lists them; empty when there are none. A goroutine inherits the profiler
// labels of the one that starts it, so f runs under a label of its own and only what it
// started, directly or not, carries it: not what earlier tests left running.
func startedBy(t *testing.T, f func(context.Context)) string {
	t.Helper()
	pprof.Do(t.Context(), pprof.Labels("started-by", t.Name()), f)
	var all bytes.Buffer
	if err := pprof.Lookup("goroutine").WriteTo(&all, 1); err != nil {
		t.Fatal(err)
	}
	var started []string
	for _, g := range strings.Split(all.String(), "\n\n") {
		if strings.Contains(g, `"started-by":"`+t.Name()+`"`) {
			started = append(started, g)
		}
	}
	return strings.Join(started, "\n\n")
}

// Without OTEL_EXPORTER_OTLP_ENDPOINT the log goes to standard error alone, and nothing
// is started: no goroutine, so no connection either.
func TestStartExportOff(t *testing.T) {
	cfg, err := config.Load(nil, func(k string) string {
		return map[string]string{"OTEL_EXPORTER_OTLP_HEADERS": "X-Obs-Key=tok3n", "MAILRULES_ENVIRONMENT": "staging"}[k]
	})
	if err != nil {
		t.Fatal(err)
	}
	metrics := telemetry.NewMetrics("dev") // before startedBy: Prometheus starts goroutines of its own to register them
	started := startedBy(t, func(ctx context.Context) {
		w, stop, err := startExport(ctx, cfg, "dev", metrics)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(stop)
		if w != os.Stderr {
			t.Errorf("log writer = %T, want os.Stderr", w)
		}
	})
	if started != "" {
		t.Errorf("goroutines were started:\n%s", started)
	}
}

// With an endpoint, what is written to the log writer reaches the receiver, with the
// headers, by the time stop returns. The export runs on goroutines startedBy sees, which is
// what makes TestStartExportOff's "none" mean something.
func TestStartExportOn(t *testing.T) {
	var mu sync.Mutex
	got := map[string]string{} // path -> X-Obs-Key
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		got[r.URL.Path] = r.Header.Get("X-Obs-Key")
		mu.Unlock()
		w.Header().Set("Content-Type", "application/x-protobuf")
	}))
	defer srv.Close()
	cfg, err := config.Load(nil, func(k string) string {
		return map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": srv.URL, "OTEL_EXPORTER_OTLP_HEADERS": "X-Obs-Key=tok3n"}[k]
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	metrics := telemetry.NewMetrics("dev")
	var w io.Writer
	var stop func()
	started := startedBy(t, func(ctx context.Context) {
		w, stop, err = startExport(ctx, cfg, "dev", metrics)
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(started, "daemon.startExport") {
		t.Errorf("the export's goroutine was not seen among those started: %q", started)
	}
	if _, err := w.Write([]byte(`{"level":"INFO","msg":"exported"}` + "\n")); err != nil {
		t.Fatal(err)
	}
	stop()
	mu.Lock()
	defer mu.Unlock()
	if got["/v1/logs"] != "tok3n" || got["/v1/metrics"] != "tok3n" {
		t.Errorf("received %v, want logs and metrics with the header", got)
	}
}
