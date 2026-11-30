package main_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sbraznikov/istari/internal/exectest"
	"github.com/sbraznikov/istari/internal/tickets/github/githubtest"
)

// correctingRefiner submits a result that is no YAML, then a corrected one.
const correctingRefiner = `#!/bin/sh
[ "$1" = "--version" ] && { echo "0.0.0 (fake)"; exit 0; }
istari=%[1]q
log=%[2]q
if [ "$ISTARI_ROLE" = refiner ]; then
  printf 'questions: [unclosed\n' | "$istari" refine submit --file - >> "$log" 2>&1
  "$istari" refine submit --file - >> "$log" 2>&1 <<'RESULT'
verdict: needs_input
size: S
questions:
  - Which endpoints count?
RESULT
  "$istari" complete "refined" >> "$log" 2>&1
fi
echo '{"type":"result","subtype":"success","is_error":false,"session_id":"s1","num_turns":1,"result":"ok","total_cost_usd":0.01,"usage":{"input_tokens":1,"output_tokens":1}}'
`

func TestARefineResultCorrectedInTheSameRunCompletesTheRefineTask(t *testing.T) {
	t.Parallel()
	gh := githubtest.New(t)
	gh.Seed("Quotas", "We should add quotas.\n", "alex") // a trusted author's raw ticket: it is refined
	dataDir := newDataDir(t)
	log := filepath.Join(t.TempDir(), "agent.log")
	bin := t.TempDir()
	exectest.Write(t, filepath.Join(bin, "claude"), fmt.Sprintf(correctingRefiner, binary, log))
	config := filepath.Join(t.TempDir(), "config.toml")
	cfg := fmt.Sprintf("[daemon]\ndata_dir = %q\n\n[[project]]\nname = \"web\"\nrepo = %q\n", dataDir, githubtest.Repo)
	if err := os.WriteFile(config, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	d := startSteppedDaemon(t, dataDir, config, "GITHUB_SERVER_URL=file://"+gitServer(t), "PATH="+bin+string(os.PathListSeparator)+fakeGH(t, gh.Token), "GITHUB_API_URL="+gh.URL)
	d.step(t, "sync")     // the raw ticket
	d.step(t, "pipeline") // its refine task

	runs := endedRuns(t, d, log, "refiner", 1)
	out, _ := os.ReadFile(log)
	if !strings.Contains(string(out), "yaml") {
		t.Fatalf("the first result was not refused:\n%s", out)
	}
	if runs[0].Reason != "completed: refined" {
		t.Fatalf("the refiner run ended %q, want it completed: its refused result was corrected\nagent log:\n%s", runs[0].Reason, out)
	}
	if task := settledTask(t, d, runs[0].Task); task.State != "completed" {
		t.Fatalf("the refine task is %s, want completed\ndaemon:\n%s", task.State, d.stderr)
	}
}

// settledTask waits until the task is no longer claimed. The runner records
// the end of a run before it completes the run's task (spec 7.2 steps 6-7).
func settledTask(t *testing.T, d *daemon, id string) taskView {
	t.Helper()
	for deadline := time.Now().Add(90 * time.Second); ; time.Sleep(200 * time.Millisecond) {
		task := showTask(t, d, id)
		if task.State != "claimed" {
			return task
		}
		if time.Now().After(deadline) {
			t.Fatalf("the task %s is still claimed\ndaemon:\n%s", id, d.stderr)
		}
	}
}
