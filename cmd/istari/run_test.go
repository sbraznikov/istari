package main_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sbraznikov/istari/internal/api"
	"github.com/sbraznikov/istari/internal/runner"
	"github.com/sbraznikov/istari/internal/store"
)

// removedTranscriptDaemon is a stepped daemon with transcripts delete after
// 1h, whose run r_old ended 2h ago; one scheduler step has removed its
// transcript.
func removedTranscriptDaemon(t *testing.T) *daemon {
	t.Helper()
	dataDir := newDataDir(t)
	s, err := store.Open(filepath.Join(dataDir, api.DatabaseName))
	if err != nil {
		t.Fatal(err)
	}
	transcript := filepath.Join(dataDir, "runs", "r_old.jsonl")
	if err := os.MkdirAll(filepath.Dir(transcript), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(transcript, []byte(`{"kind":"text","text":"working"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	run := runner.Run{ID: "r_old", Task: "t_1", Ticket: "gh:acme/web#1", Role: "implementer", Profile: "implementer-1",
		Transcript: transcript, State: runner.RunEnded, Started: now.Add(-3 * time.Hour), Ended: now.Add(-2 * time.Hour)}
	data, err := json.Marshal(run)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Append(context.Background(), store.Event{Type: runner.EventRunStarted, At: run.Started, Actor: run.Agent()},
		store.Change{Kind: "run", ID: run.ID, Data: data}); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	config := writeDaemonConfig(t, dataDir, "[retention.transcripts]", `mode = "delete"`, `after = "1h"`)
	d := startSteppedDaemon(t, dataDir, config)
	d.step(t, "scheduler") // the first tick runs the retention pass
	if _, err := os.Stat(transcript); err == nil {
		t.Fatal("the step left the transcript of the run that ended 2h ago")
	}
	return d
}

func TestRunLogsOfARemovedTranscriptSaysItIsRemoved(t *testing.T) {
	t.Parallel()
	d := removedTranscriptDaemon(t)
	for _, args := range [][]string{{"run", "logs", "r_old"}, {"run", "logs", "-f", "r_old"}} {
		out, stderr, code := run(t, append([]string{"--config", d.config}, args...)...)
		if code != 0 || !strings.HasPrefix(out, "the transcript of run r_old was removed on ") {
			t.Errorf("istari %v = %q, %q, exit %d; want the removed message and exit 0", args, out, stderr, code)
		}
	}
	out, stderr, code := run(t, "--config", d.config, "--json", "run", "logs", "r_old")
	var got struct {
		Run     string    `json:"run"`
		Removed time.Time `json:"removed"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil || code != 0 || got.Run != "r_old" || got.Removed.IsZero() {
		t.Errorf("istari --json run logs = %q, %q, exit %d; want an object with run and removed", out, stderr, code)
	}
}

func TestMetricsKeepSavedRunsWhenEventsAreMissing(t *testing.T) {
	t.Parallel()
	d := removedTranscriptDaemon(t)
	var m struct {
		Runs    int
		Seconds float64 `json:"run_seconds"`
		Partial bool    `json:"partial_history"`
	}
	d.mustCLI(t, &m, "tail", "--ticket", "gh:acme/web#1", "--metrics")
	if m.Runs != 1 || m.Seconds != 3600 || !m.Partial {
		t.Fatalf("metrics = %+v, want one hour and partial history", m)
	}
	out, stderr, code := run(t, "--config", d.config, "tail", "--ticket", "gh:acme/web#1", "--metrics")
	if code != 0 || !strings.Contains(out, "Incomplete event history") {
		t.Fatalf("output = %s, %s, exit %d", out, stderr, code)
	}
	d.mustCLI(t, &m, "tail", "--ticket", "gh:acme/web#1", "--project", "another", "--metrics")
	if m.Runs != 0 || m.Seconds != 0 {
		t.Fatalf("unrelated project = %+v, want no runs", m)
	}
}
