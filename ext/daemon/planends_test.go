package daemon

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/TurtleByte-IN/mailrules/ext"
	"github.com/TurtleByte-IN/mailrules/internal/store"
	"github.com/TurtleByte-IN/mailrules/internal/store/storetest"
)

// The plan of a deleted team is ended by the billing module, asked until it succeeds: across
// restarts, past the 30 days after which the team's data goes, with an error once it has failed
// for over an hour, and once more when the module wants to look again.
func TestPlanEndWorker(t *testing.T) {
	ctx := t.Context()
	var log bytes.Buffer
	before := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	t.Cleanup(func() { slog.SetDefault(before) })

	st, _ := storetest.New(t)
	u, err := st.SignInIdentity(ctx, store.Identity{Provider: "workos", Subject: "owner", Email: "owner@team.test", Tenant: "org_team"}, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.SetPlan(ctx, u.TenantID, store.Plan{Plan: store.PlanPro, Interval: store.IntervalYear, Status: store.StatusActive, Record: "sub_t"}, 2); err != nil {
		t.Fatal(err)
	}
	left := time.Unix(1_000_000, 0)
	if _, err := st.DeleteOwnAccount(ctx, "workos", "owner", left.Unix()); err != nil {
		t.Fatal(err)
	}

	now := left
	var asked []ext.PlanEnd
	answer, fail := ext.PlanEndAnswer{State: "seen"}, errors.New("billing service down")
	// Each look is a new worker: nothing is kept in memory.
	look := func() int {
		t.Helper()
		n := len(asked)
		w := &planEndWorker{store: st, now: func() time.Time { return now }, end: func(_ context.Context, e ext.PlanEnd) (ext.PlanEndAnswer, error) {
			asked = append(asked, e)
			return answer, fail
		}}
		if err := w.once(ctx); err != nil {
			t.Fatal(err)
		}
		return len(asked) - n
	}
	want := ext.PlanEnd{TenantID: u.TenantID, Records: []string{"sub_t"}, Since: left}
	if look() != 1 || !reflect.DeepEqual(asked[0], want) {
		t.Fatalf("asked %+v, want %+v", asked, want)
	}
	if look() != 0 {
		t.Fatal("asked again with no pause")
	}
	for now.Before(left.Add(time.Hour)) {
		if strings.Contains(log.String(), "level=ERROR") {
			t.Fatalf("an error after %s:\n%s", now.Sub(left), log.String())
		}
		now = now.Add(time.Minute)
		look()
	}
	now = left.Add(3 * time.Hour)
	if look() != 1 || !strings.Contains(log.String(), "level=ERROR") || !strings.Contains(log.String(), "still cannot be ended") {
		t.Fatalf("no error after three hours:\n%s", log.String())
	}

	now = left.Add((store.ForgetDays + 1) * 24 * time.Hour)
	if _, err := st.RemoveForgotten(ctx, u.ID, now.Unix()); err != nil {
		t.Fatal(err)
	}
	now = now.Add(24 * time.Hour)
	fail, answer = nil, ext.PlanEndAnswer{State: "ended", Again: now.Add(72 * time.Hour)}
	want.State = "seen"
	if look() != 1 || !reflect.DeepEqual(asked[len(asked)-1], want) {
		t.Fatalf("asked after the data went: %+v, want %+v", asked[len(asked)-1], want)
	}
	now = now.Add(71 * time.Hour)
	if look() != 0 {
		t.Fatal("asked again before the module wanted")
	}
	now, answer = now.Add(time.Hour), ext.PlanEndAnswer{State: "ended"}
	if look() != 1 {
		t.Fatal("not asked again when the module wanted")
	}
	now = now.Add(1000 * time.Hour)
	if look() != 0 {
		t.Fatal("asked again after nothing was left to do")
	}
}

// A build that sells no plans asks nobody and says nothing.
func TestPlanEndWorkerSellingNothing(t *testing.T) {
	ctx := t.Context()
	st, _ := storetest.New(t)
	u, err := st.SignInIdentity(ctx, store.Identity{Provider: "workos", Subject: "owner", Email: "owner@team.test", Tenant: "org_team"}, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.SetPlan(ctx, u.TenantID, store.Plan{Plan: store.PlanPro, Interval: store.IntervalYear, Status: store.StatusActive, Record: "sub_t"}, 2); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DeleteOwnAccount(ctx, "workos", "owner", 3); err != nil {
		t.Fatal(err)
	}
	if err := (&planEndWorker{store: st, end: planEnder([]ext.Module{{Name: "sso"}})}).once(ctx); err != nil {
		t.Fatal(err)
	}
	if es, err := st.WaitingPlanEnds(ctx, time.Now().Unix(), 10); err != nil || len(es) != 0 {
		t.Fatalf("still waiting: %+v, %v", es, err)
	}
}
