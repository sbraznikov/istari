package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/sbraznikov/istari/internal/api"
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
