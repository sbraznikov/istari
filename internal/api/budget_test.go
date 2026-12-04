package api_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sbraznikov/istari/internal/api"
	"github.com/sbraznikov/istari/internal/config"
	"github.com/sbraznikov/istari/internal/harness"
	"github.com/sbraznikov/istari/internal/runner"
	"github.com/sbraznikov/istari/internal/store"
)

// withRuns is a store with the records of runs, as the runner keeps them.
func withRuns(t *testing.T, runs ...runner.Run) store.Store {
	t.Helper()
	s, err := store.Open(filepath.Join(t.TempDir(), "istari.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	for _, run := range runs {
		data, err := json.Marshal(run)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Append(context.Background(), store.Event{Type: "run.started", At: run.Started, Actor: "system"},
			store.Change{Kind: "run", ID: run.ID, Data: data}); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

func TestWhoamiGivesTheSameSpendAfterTheRetentionPassRemovedTheRunsUsageEvents(t *testing.T) {
	t.Parallel()
	t0 := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	now := t0.Add(2 * time.Hour) // the usage events are two hours old: older than after
	s, err := store.Open(filepath.Join(t.TempDir(), "istari.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	retention := config.DefaultRetention()
	retention.Events = config.RetentionRule{Mode: config.RetentionDelete, After: "1h"}
	srv := api.NewServer(s, api.ServerOptions{Clock: func() time.Time { return now }, Stepped: true, Retention: &retention})
	t.Cleanup(srv.Close)
	for _, req := range []struct{ op, body string }{
		{"ticket.create", `{"actor":"human:alex","ref":"gh:acme/web#1","project":"web"}`},
		{"task.create", `{"actor":"human:alex","id":"t_1","ticket":"gh:acme/web#1","role":"implementer"}`},
	} {
		if code, body := post(t, srv, req.op, req.body); code != http.StatusOK {
			t.Fatalf("%s: status %d: %s", req.op, code, body)
		}
	}
	// The run and its token as the runner records them, with $1.50 and $2
	// of usage reported at t0.
	token := "tok-1"
	sum := sha256.Sum256([]byte(token))
	run := runner.Run{ID: "r_1", Task: "t_1", Ticket: "gh:acme/web#1", Role: "implementer", Profile: "implementer-1",
		State: runner.RunRunning, Started: t0, BudgetUSD: 5}
	var version int64
	appendRun := func(typ string, payload string, usd float64, more ...store.Change) {
		t.Helper()
		run.Estimate = harness.Usage{CostUSD: usd}
		data, err := json.Marshal(run)
		if err != nil {
			t.Fatal(err)
		}
		changes := append([]store.Change{{Kind: "run", ID: run.ID, Data: data, IfVersion: version}}, more...)
		version++
		if _, err := s.Append(context.Background(), store.Event{Type: typ, At: t0, Actor: run.Agent(), Ticket: run.Ticket, Payload: json.RawMessage(payload)}, changes...); err != nil {
			t.Fatal(err)
		}
	}
	appendRun("run.started", `{"run":"r_1"}`, 0, store.Change{Kind: "run_token", ID: hex.EncodeToString(sum[:]), Data: json.RawMessage(`{"run":"r_1"}`)})
	appendRun(runner.EventRunUsage, `{"run":"r_1","usage":{"cost_usd":1.5},"total_usd":1.5}`, 1.5)
	appendRun(runner.EventRunUsage, `{"run":"r_1","usage":{"cost_usd":2},"total_usd":3.5}`, 3.5)
	// The claim is now: the lease is valid, and the claim follows the usage.
	if code, body := post(t, srv, "task.claim", `{"actor":"agent:implementer-1","id":"t_1"}`); code != http.StatusOK {
		t.Fatalf("task.claim: status %d: %s", code, body)
	}
	whoami := func() api.Whoami {
		t.Helper()
		rec := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodPost, "/v1/whoami", strings.NewReader(`{}`))
		r.Header.Set("Authorization", "Bearer "+token)
		srv.ServeHTTP(rec, r)
		if rec.Code != http.StatusOK {
			t.Fatalf("whoami: status %d: %s", rec.Code, rec.Body)
		}
		var w api.Whoami
		if err := json.Unmarshal(rec.Body.Bytes(), &w); err != nil {
			t.Fatal(err)
		}
		return w
	}
	if w := whoami(); w.SpentUSD != 3.5 || w.BudgetLeftUSD != 1.5 {
		t.Fatalf("whoami before the pass: spent $%v, left $%v; want $3.50 of $5 spent, $1.50 left", w.SpentUSD, w.BudgetLeftUSD)
	}

	if err := srv.Step(context.Background(), api.LoopScheduler); err != nil {
		t.Fatal(err)
	}

	usage, err := s.Read(context.Background(), "", store.Filter{TypePrefix: runner.EventRunUsage}, 0)
	if err != nil || len(usage) != 0 {
		t.Fatalf("run.usage events after the pass = %d, %v; want the pass to remove both", len(usage), err)
	}
	if w := whoami(); w.SpentUSD != 3.5 || w.BudgetLeftUSD != 1.5 {
		t.Errorf("whoami after the pass: spent $%v, left $%v; want $3.50 of $5 spent, $1.50 left as before", w.SpentUSD, w.BudgetLeftUSD)
	}
}

func TestBudgetDailyGivesTheSpendOfTheLocalDayAgainstTheDailyBudget(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.Local)
	s := withRuns(t,
		runner.Run{ID: "today", State: runner.RunRunning, Started: time.Date(2026, 12, 1, 9, 0, 0, 0, time.Local), Usage: harness.Usage{CostUSD: 18.40}},
		runner.Run{ID: "yesterday", State: runner.RunRunning, Started: time.Date(2026, 11, 30, 23, 0, 0, 0, time.Local), Usage: harness.Usage{CostUSD: 7}},
	)
	srv := api.NewServer(s, api.ServerOptions{DailyBudgetUSD: 50, Clock: func() time.Time { return now }})
	t.Cleanup(srv.Close)
	code, body := post(t, srv, "budget.daily", `{}`)
	if code != http.StatusOK {
		t.Fatalf("budget.daily: status %d: %s", code, body)
	}
	var got api.DailyBudget
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatal(err)
	}
	want := api.DailyBudget{Day: "2026-12-01", SpentUSD: 18.40, BudgetUSD: 50}
	if got != want {
		t.Fatalf("budget.daily = %+v, want %+v: the run of 1 December against $50", got, want)
	}
}
