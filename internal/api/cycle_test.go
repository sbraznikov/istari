package api_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sbraznikov/istari/internal/api"
	"github.com/sbraznikov/istari/internal/core"
	"github.com/sbraznikov/istari/internal/exectest"
	"github.com/sbraznikov/istari/internal/runner"
	"github.com/sbraznikov/istari/internal/store"
	"github.com/sbraznikov/istari/internal/tickets/journal"
)

func TestCycleRequestsRequireTheActiveImplementerAndRejectSuppliedResults(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, role, completed, body string
		expired                     bool
		status                      int
	}{
		{name: "active", role: "implementer", body: `{}`, status: 409},
		{name: "expired", role: "implementer", body: `{}`, expired: true, status: 401},
		{name: "wrong ticket", role: "implementer", body: `{"ticket":"gh:acme/web#99"}`, status: 403},
		{name: "reviewer", role: "reviewer", body: `{}`, status: 403},
		{name: "completed", role: "implementer", completed: "done", body: `{}`, status: 409},
		{name: "agent result", role: "implementer", body: `{"result":"green"}`, status: 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := heldOnNeed(t, true)
			now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
			srv := api.NewServer(s, api.ServerOptions{Clock: func() time.Time { return now }})
			t.Cleanup(srv.Close)
			for _, req := range []struct{ op, body string }{
				{"task.create", `{"actor":"human:alex","id":"cycle-task","ticket":"gh:acme/web#2","role":"implementer"}`},
				{"task.claim", `{"actor":"agent:implementer-1","id":"cycle-task"}`},
			} {
				if code, raw := post(t, srv, req.op, req.body); code != 200 {
					t.Fatalf("%s = %d: %s", req.op, code, raw)
				}
			}
			run := runner.Run{ID: "cycle-run", Task: "cycle-task", Ticket: need, Profile: "implementer-1", Role: tc.role, State: runner.RunRunning, Completed: tc.completed}
			data, err := json.Marshal(run)
			if err != nil {
				t.Fatal(err)
			}
			sum := sha256.Sum256([]byte("cycle-token"))
			if _, err := s.Append(context.Background(), store.Event{Type: "run.started", Actor: "system"}, store.Change{Kind: "run", ID: run.ID, Data: data}, store.Change{Kind: "run_token", ID: fmt.Sprintf("%x", sum), Data: json.RawMessage(`{"run":"cycle-run"}`)}); err != nil {
				t.Fatal(err)
			}
			if tc.expired {
				now = now.Add(time.Hour)
			}
			for _, op := range []string{"cycle.red", "cycle.green"} {
				body := strings.Replace(tc.body, "{", `{"actor":"agent:implementer-1",`, 1)
				body = strings.Replace(body, ",}", "}", 1)
				r := httptest.NewRequest(http.MethodPost, "/v1/"+op, strings.NewReader(body))
				r.Header.Set("Authorization", "Bearer cycle-token")
				r.Header.Set("Idempotency-Key", op)
				w := httptest.NewRecorder()
				srv.ServeHTTP(w, r)
				if w.Code != tc.status {
					t.Fatalf("%s = %d: %s, want %d", op, w.Code, w.Body, tc.status)
				}
			}
		})
	}
}

func TestTheCycleAPIExecutesChecksAndRepeatsTheSameRequestWithoutAnotherAttempt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	git := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = dir
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + root, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com"}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v = %v: %s", args, err, out)
		}
	}
	seed := filepath.Join(root, "seed")
	git(root, "init", "-q", "-b", "main", seed)
	if err := os.MkdirAll(filepath.Join(seed, ".istari"), 0o755); err != nil {
		t.Fatal(err)
	}
	exectest.Write(t, filepath.Join(seed, ".istari", "pipeline.toml"), "[checks]\ntest = 'if [ -f feature_test.sh ]; then sh feature_test.sh; fi'\n")
	exectest.Write(t, filepath.Join(seed, "implementation"), "old\n")
	git(seed, "add", ".")
	git(seed, "commit", "-q", "-m", "baseline")
	s := heldOnNeed(t, true)
	options := runner.WorkspaceOptions{DataDir: filepath.Join(root, "data"), Remote: func(string) string { return seed }}
	ticket, err := core.NewTickets(s, core.TicketOptions{}).Get(ctx, need)
	if err != nil {
		t.Fatal(err)
	}
	workspace, err := runner.NewWorkspaces(s, options).Ensure(ctx, ticket)
	if err != nil {
		t.Fatal(err)
	}
	srv := api.NewServer(s, api.ServerOptions{Workspaces: options})
	t.Cleanup(srv.Close)
	for _, req := range []struct{ op, body string }{
		{"task.create", `{"actor":"human:alex","id":"cycle-task","ticket":"gh:acme/web#2","role":"implementer"}`},
		{"task.claim", `{"actor":"agent:implementer-1","id":"cycle-task"}`},
	} {
		if code, raw := post(t, srv, req.op, req.body); code != 200 {
			t.Fatalf("%s = %d: %s", req.op, code, raw)
		}
	}
	run := runner.Run{ID: "cycle-run", Task: "cycle-task", Ticket: need, Profile: "implementer-1", Role: "implementer", State: runner.RunRunning, Dir: workspace.Dir}
	data, err := json.Marshal(run)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte("cycle-token"))
	if _, err := s.Append(ctx, store.Event{Type: "run.started", Actor: "system"}, store.Change{Kind: "run", ID: run.ID, Data: data}, store.Change{Kind: "run_token", ID: fmt.Sprintf("%x", sum), Data: json.RawMessage(`{"run":"cycle-run"}`)}); err != nil {
		t.Fatal(err)
	}
	request := func(op, key, cycle string) journal.CycleEntry {
		t.Helper()
		body, err := json.Marshal(api.CycleRequest{Actor: run.Agent(), Cycle: cycle})
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest(http.MethodPost, "/v1/"+op, strings.NewReader(string(body)))
		r.Header.Set("Authorization", "Bearer cycle-token")
		r.Header.Set(api.IdempotencyHeader, key)
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, r)
		var result journal.CycleEntry
		if w.Code != 200 {
			t.Fatalf("%s = %d: %s", op, w.Code, w.Body)
		}
		if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	exectest.Write(t, filepath.Join(workspace.Dir, "feature_test.sh"), "test \"$(cat implementation)\" = new || { echo missing-implementation; exit 1; }\n")
	red := request("cycle.red", "red-request", "")
	if red.Result != "verified_red" {
		t.Fatalf("red = %+v, want verified_red", red)
	}
	if again := request("cycle.red", "red-request", ""); again.Cycle != red.Cycle || again.Attempt != red.Attempt || again.Result != red.Result {
		t.Fatalf("repeated red = %+v, want %+v", again, red)
	}
	if failed := request("cycle.green", "failed-green", red.Cycle); failed.Result != "failed_green" {
		t.Fatalf("green = %+v, want failed_green", failed)
	}
	exectest.Write(t, filepath.Join(workspace.Dir, "implementation"), "new\n")
	if green := request("cycle.green", "accepted-green", red.Cycle); green.Result != "accepted_green" {
		t.Fatalf("green = %+v, want accepted_green", green)
	}
}
