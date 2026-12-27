package main_test

import (
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/sbraznikov/istari/internal/tickets/github/githubtest"
)

func TestIncompleteEvidenceKeepsTheImplementerInTheSameRun(t *testing.T) {
	t.Parallel()
	d, gh, n, log := pipelineDaemon(t, "[merge]\nrequire_ci = false\n[checks]\ntest = \"true\"\nfull = \"true\"\nverify_red = false\n", func(log string) string {
		script := fmt.Sprintf(earlyReviewAgent, binary, log, validReport)
		script = strings.Replace(script, "slices: [the feature file]", "slices: [the feature file, the limit]", 1)
		start := strings.Index(script, `  "$istari" complete "implemented"`)
		end := start + strings.Index(script[start:], "\nDATA") + len("\nDATA")
		return strings.Replace(script, script[start:end], `  "$istari" complete "unfinished" >> "$log" 2>&1 && exit 0
  head=$(git rev-parse HEAD)
  "$istari" complete --evidence - >> "$log" 2>&1 <<DATA && exit 0
{"head":"$head","items":{"slice:1":{"status":"done","evidence":"feature.txt"},"slice:2":{"status":"done","evidence":" "},"criterion:1":{"status":"open"}}}
DATA
  touch "$log.partial"
  while [ ! -e "$log.finish" ]; do sleep 0.05; done
  "$istari" complete --evidence - >> "$log" 2>&1 <<DATA
{"head":"$head","items":{"slice:2":{"status":"done","evidence":"limit test"},"criterion:1":{"status":"done","evidence":"burst test"}}}
DATA
  "$istari" complete "again" >> "$log" 2>&1
  "$istari" checkpoint "extra; too late" >> "$log" 2>&1`, 1)
	})
	ref := fmt.Sprintf("gh:%s#%d", githubtest.Repo, n)
	d.releaseImplementer(t, ref, log)
	waitFor(t, d, log, "partial submission or premature exit", func() bool {
		_, err := os.Stat(log + ".partial")
		return err == nil || taskState(t, d, ref, "implementer") == "completed"
	})
	d.step(t, "pipeline")
	out, _ := os.ReadFile(log)
	if taskState(t, d, ref, "implementer") != "claimed" || !strings.Contains(string(out), "criterion:1") || !strings.Contains(string(out), "slice:2") || strings.Contains(string(out), "reviewer ") {
		t.Fatalf("work left implementation or missing diagnostics: %s", out)
	}
	if err := os.WriteFile(log+".finish", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	runs := endedRuns(t, d, log, "implementer", 1)
	if task := showTask(t, d, runs[0].Task); task.State != "completed" || task.Attempts != 0 {
		out, _ = os.ReadFile(log)
		t.Fatalf("task %+v, want completed without attempts: %s", task, out)
	}
	out, _ = os.ReadFile(log)
	if !strings.Contains(string(out), "already complete") {
		t.Fatalf("checkpoint after completion: %s, want refusal", out)
	}
	if got := len(d.eventTypes(t, ref, "run.completed")); got != 2 {
		t.Fatalf("completion events %d, want one planner and one implementer", got)
	}
	d.step(t, "pipeline")
	endedReviews(t, d, log, 1)
	d.step(t, "pipeline")
	if got := len(d.eventTypes(t, ref, "journal.review")); got != 1 || gh.IssueCount() != 2 {
		t.Fatalf("reviews %d, issues %d, want one review and one PR", got, gh.IssueCount())
	}
}
