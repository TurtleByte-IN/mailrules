package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/emersion/go-imap/v2"

	"github.com/TurtleByte-IN/mailrules/ext"
	"github.com/TurtleByte-IN/mailrules/internal/mail/imap/imaptest"
	"github.com/TurtleByte-IN/mailrules/internal/store"
	"github.com/TurtleByte-IN/mailrules/internal/store/storetest"
)

// End to end: a revoked key, a removed model and an outage of the decision model's provider
// each reach the module that takes errors, once each for all the emails that fail, with
// nothing of the emails or the key.
func TestDecisionModelFailuresReachTheModule(t *testing.T) {
	const key = "sk-live-0123456789abcdefghij"
	var status atomic.Int64
	status.Store(http.StatusUnauthorized)
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(int(status.Load()))
		_, _ = fmt.Fprintf(w, `{"error":{"type":"refused","message":"Receipt from orders@shop.example refused for %s"}}`, key)
	}))
	t.Cleanup(model.Close)
	var (
		mu     sync.Mutex
		events []ext.ErrorEvent
	)
	tracker := ext.Module{Name: "tracker", Errors: func(_ context.Context, e ext.ErrorEvent) {
		mu.Lock()
		defer mu.Unlock()
		events = append(events, e)
	}}
	srv := imaptest.Start(t, imap.CapSet{imap.CapIMAP4rev1: {}, imap.CapMove: {}, imap.CapUIDPlus: {}})
	oauth := &fakeOAuth{srv: srv, rotate: map[string]string{}, revoked: map[string]bool{}}
	d := serveWithEnv(t, srv.TLS, map[string]string{"MAILRULES_DECIDER": "openai", "MAILRULES_DECIDER_MODEL": "small-1",
		"OPENAI_BASE_URL": model.URL, "OPENAI_API_KEY": key}, oauth.module(), tracker)
	c := d.c
	hdr, _ := c.do(http.MethodGet, "/api/oauthtest/connect?provider=gmail", nil, http.StatusSeeOther)
	var account int64
	if _, err := fmt.Sscanf(hdr.Get("Location"), "/#/accounts?added=%d", &account); err != nil {
		t.Fatalf("added: %q", hdr.Get("Location"))
	}
	eventually(t, "the mailbox goes live", func() (bool, string) { a := c.account(account); return a.Status == "live", a.Status })
	c.do(http.MethodPost, "/api/rules/batch", map[string]any{"rules": []map[string]any{{"name": "Receipts",
		"intent": "Receipts from shops", "actions": []map[string]any{{"type": "keep"}}}}}, http.StatusCreated)

	failed := func(want int) []int64 {
		t.Helper()
		var ids []int64
		eventually(t, fmt.Sprintf("%d emails have failed", want), func() (bool, string) {
			_, body := c.do(http.MethodGet, "/api/activity", nil, http.StatusOK)
			var page struct {
				Items []struct {
					ID    int64
					State string
				}
			}
			_ = json.Unmarshal(body, &page)
			ids = nil
			for _, it := range page.Items {
				if it.State == "error" {
					ids = append(ids, it.ID)
				}
			}
			return len(ids) == want, string(body)
		})
		return ids
	}
	reported := func(want ...string) {
		t.Helper()
		eventually(t, "the module is handed "+want[len(want)-1], func() (bool, string) {
			mu.Lock()
			defer mu.Unlock()
			return len(events) >= len(want), mustJSON(t, events)
		})
		mu.Lock()
		defer mu.Unlock()
		if len(events) != len(want) {
			t.Fatalf("events = %s", mustJSON(t, events))
		}
		for i, e := range events {
			if e.Attrs["cause"] != want[i] || e.Attrs["provider"] != "openai" || e.Attrs["model"] != "small-1" {
				t.Errorf("event %d = %+v, want %s", i, e, want[i])
			}
			if b := mustJSON(t, e); strings.Contains(b, key) || strings.Contains(b, "sk-") || strings.Contains(b, "shop.example") || strings.Contains(b, "Receipt") {
				t.Errorf("event %d holds the email or the key: %s", i, b)
			}
		}
	}

	for n := range 3 {
		srv.Append(t, "INBOX", receipt(n+1))
	}
	failed(3)
	reported("key_refused")

	status.Store(http.StatusNotFound)
	srv.Append(t, "INBOX", receipt(4))
	ids := failed(4)
	reported("key_refused", "model_gone")

	// The provider goes down: the half hour of retries is cut short by giving up on the
	// emails here, and the person asking for them again meets the outage.
	status.Store(http.StatusServiceUnavailable)
	st, _ := storetest.InDir(t, d.dir)
	for _, id := range ids {
		if _, err := st.AddDecision(t.Context(), store.Decision{MessageID: id, Stage: "none", CreatedAt: 1, ModelFailed: true}, store.StateReview); err != nil {
			t.Fatal(err)
		}
	}
	if _, body := c.do(http.MethodPost, "/api/review/decide-again", nil, http.StatusOK); !strings.Contains(string(body), `"queued":4`) {
		t.Fatalf("decide again = %s", body)
	}
	eventually(t, "the emails are back in Needs review", func() (bool, string) {
		_, body := c.do(http.MethodGet, "/api/review", nil, http.StatusOK)
		return strings.Contains(string(body), `"undecided":4`), string(body)
	})
	reported("key_refused", "model_gone", "unreachable")
}
