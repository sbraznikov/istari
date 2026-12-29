package api_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/sbraznikov/istari/internal/api"
	"github.com/sbraznikov/istari/internal/core"
	"github.com/sbraznikov/istari/internal/harness"
	"github.com/sbraznikov/istari/internal/runner"
	"github.com/sbraznikov/istari/internal/store"
)

func TestTopPollReturnsSnapshotDeltaAndGenerationReset(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	s := withRuns(t, runner.Run{ID: "r1", Started: at, State: runner.RunEnded, Transcript: "/private/transcript", Dir: "/private/worktree", Usage: harness.Usage{CostUSD: 2}})
	srv := api.NewServer(s, api.ServerOptions{Clock: func() time.Time { return at }})
	t.Cleanup(srv.Close)
	poll := func(server *api.Server, token string) struct {
		Token string
		Reset bool
		Runs  []json.RawMessage
		Daily api.DailyBudget
	} {
		t.Helper()
		request, err := json.Marshal(map[string]string{"token": token})
		if err != nil {
			t.Fatal(err)
		}
		code, body := post(t, server, "top.poll", string(request))
		if code != http.StatusOK {
			t.Fatalf("top.poll = %d: %s", code, body)
		}
		if strings.Contains(body, "/private/") {
			t.Fatalf("top.poll exposes private paths: %s", body)
		}
		var out struct {
			Token string
			Reset bool
			Runs  []json.RawMessage
			Daily api.DailyBudget
		}
		if err := json.Unmarshal([]byte(body), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	snapshot := poll(srv, "")
	if !snapshot.Reset || snapshot.Token == "" || len(snapshot.Runs) != 1 || snapshot.Daily.SpentUSD != 2 {
		t.Fatalf("snapshot = %+v, want reset with one run and $2", snapshot)
	}
	idle := poll(srv, snapshot.Token)
	if idle.Reset || len(idle.Runs) != 0 || idle.Daily.SpentUSD != 2 {
		t.Fatalf("idle = %+v, want unchanged delta and $2", idle)
	}
	decoded, err := base64.RawURLEncoding.DecodeString(snapshot.Token)
	if err != nil {
		t.Fatal(err)
	}
	malformed := base64.RawURLEncoding.EncodeToString(append(decoded[:len(decoded)-20], []byte("/0000000000000000000")...))
	for _, token := range []string{"invalid", "v99:unsupported", malformed} {
		if reset := poll(srv, token); !reset.Reset || len(reset.Runs) != 1 {
			t.Fatalf("invalid token reset = %+v", reset)
		}
	}
	restarted := api.NewServer(s, api.ServerOptions{Clock: func() time.Time { return at }})
	t.Cleanup(restarted.Close)
	if reset := poll(restarted, snapshot.Token); !reset.Reset || len(reset.Runs) != 1 || reset.Token == snapshot.Token {
		t.Fatalf("restart reset = %+v", reset)
	}
}

func TestTopPollKeepsSpendQueueAndHoldsCorrectAcrossClients(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 13, 23, 59, 0, 0, time.FixedZone("daemon", 3600))
	now := at
	s := withRuns(t)
	srv := api.NewServer(s, api.ServerOptions{Clock: func() time.Time { return now }})
	t.Cleanup(srv.Close)
	const ref = "gh:acme/web#1"
	write := func(kind, id string, value any) {
		t.Helper()
		var version int64
		if old, err := s.Get(context.Background(), kind, id); err == nil {
			version = old.Version
		}
		data, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Append(context.Background(), store.Event{Type: kind + ".updated", Ticket: ref, At: now}, store.Change{Kind: kind, ID: id, IfVersion: version, Data: data}); err != nil {
			t.Fatal(err)
		}
	}
	tk := core.Ticket{Ref: ref, Project: "web", State: core.TicketInProgress}
	task := core.Task{ID: "t1", Ticket: ref, Role: "implementer", State: core.TaskReady}
	run := runner.Run{ID: "r1", Ticket: ref, Started: at, State: runner.RunRunning, Usage: harness.Usage{CostUSD: 2}}
	write("ticket", ref, tk)
	write("task", task.ID, task)
	write("run", run.ID, run)
	token := ""
	for _, tc := range []struct {
		name    string
		change  func()
		spent   float64
		waiting string
	}{
		{"queued", func() {}, 2, "implementer: queued"},
		{"claimed", func() {
			task.State = core.TaskClaimed
			task.Owner = "agent:implementer-1"
			write("task", task.ID, task)
		}, 2, "agent: implementer-1 (implementer)"},
		{"usage correction", func() { run.Usage.CostUSD = 1.25; write("run", run.ID, run) }, 1.25, "agent: implementer-1 (implementer)"},
		{"hold", func() { tk.Hold = "paused"; write("ticket", ref, tk) }, 1.25, "hold: paused"},
		{"clear hold", func() { tk.Hold = ""; write("ticket", ref, tk) }, 1.25, "agent: implementer-1 (implementer)"},
		{"complete", func() {
			task.State = core.TaskCompleted
			write("task", task.ID, task)
			run.State = runner.RunEnded
			write("run", run.ID, run)
		}, 1.25, "-"},
		{"local midnight", func() { now = at.Add(2 * time.Minute) }, 0, "-"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Not parallel: each case advances the same monitoring clients.
			tc.change()
			for _, previous := range []string{token, ""} {
				body, err := json.Marshal(api.TopPollRequest{Token: previous})
				if err != nil {
					t.Fatal(err)
				}
				code, response := post(t, srv, "top.poll", string(body))
				if code != http.StatusOK {
					t.Fatalf("poll = %d: %s", code, response)
				}
				var poll api.TopPoll
				if err := json.Unmarshal([]byte(response), &poll); err != nil {
					t.Fatal(err)
				}
				if poll.Daily.SpentUSD != tc.spent {
					t.Errorf("spend = %v, want %v", poll.Daily.SpentUSD, tc.spent)
				}
				if len(poll.Tickets) > 0 && poll.Tickets[0].Waiting != tc.waiting {
					t.Errorf("waiting = %q, want %q", poll.Tickets[0].Waiting, tc.waiting)
				}
				token = poll.Token
			}
		})
	}
}
