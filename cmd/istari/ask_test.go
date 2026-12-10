package main_test

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/sbraznikov/istari/internal/tickets/github/githubtest"
)

// agentLog reads the log of the fake agents; a log that cannot be read
// stops the test with the cause.
func agentLog(t *testing.T, path string) []byte {
	t.Helper()
	out, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("agent log: %v", err)
	}
	return out
}

// askingImplementer plans in one slice; the implementer logs its brief and,
// on a brief without the answer, asks a question and ends its run, as
// istari ask tells it to.
const askingImplementer = `#!/bin/sh
[ "$1" = "--version" ] && { echo "0.0.0 (fake)"; exit 0; }
istari=%[1]q
log=%[2]q
case "$ISTARI_ROLE" in
planner)
  "$istari" plan submit --file - >> "$log" 2>&1 <<'PLAN'
summary: Write the feature file
slices: [the feature file]
seams: [{name: feature.txt, catches: its presence, misses: its content}]
zone: [feature.txt (new)]
PLAN
  "$istari" complete "planned" >> "$log" 2>&1
  ;;
implementer)
  printf 'BRIEF START\n%%s\nBRIEF END\n' "$*" >> "$log"
  case "$*" in
  *ANSWER-ASK*) "$istari" complete "answered" >> "$log" 2>&1 ;;
  *)
    "$istari" ask "ASK-TEXT: LRU or LFU?" >> "$log" 2>&1 ;;
  esac
  ;;
esac
echo '{"type":"result","subtype":"success","is_error":false,"session_id":"s1","num_turns":1,"result":"ok","total_cost_usd":0.01,"usage":{"input_tokens":1,"output_tokens":1}}'
`

// assumingAgent records an assumption in each role, then does the least
// work of its role.
const assumingAgent = `#!/bin/sh
[ "$1" = "--version" ] && { echo "0.0.0 (fake)"; exit 0; }
istari=%[1]q
log=%[2]q
"$istari" assume "ASSUMED by $ISTARI_ROLE" >> "$log" 2>&1
case "$ISTARI_ROLE" in
planner)
  "$istari" plan submit --file - >> "$log" 2>&1 <<'PLAN'
summary: Write the feature file
slices: [the feature file]
seams: [{name: feature.txt, catches: its presence, misses: its content}]
zone: [feature.txt (new)]
PLAN
  ;;
reviewer)
  "$istari" review submit --file - >> "$log" 2>&1 <<'REPORT'
standards: 0 findings
spec: 0 findings
findings: []
REPORT
  ;;
esac
"$istari" complete "done" >> "$log" 2>&1
echo '{"type":"result","subtype":"success","is_error":false,"session_id":"s1","num_turns":1,"result":"ok","total_cost_usd":0.01,"usage":{"input_tokens":1,"output_tokens":1}}'
`

// assumedBy fails t unless the ticket's comments have an assumption entry
// of each role.
func assumedBy(t *testing.T, gh *githubtest.Server, n int, log string, roles ...string) {
	t.Helper()
	var bodies []string
	for _, c := range gh.Issue(n).Comments {
		bodies = append(bodies, c.Body)
	}
	all := strings.Join(bodies, "\n")
	for _, role := range roles {
		want := "**Assumption** — agent:" + role + "-1"
		if !strings.Contains(all, want) || !strings.Contains(all, "ASSUMED by "+role) {
			out := agentLog(t, log)
			t.Errorf("the ticket has no assumption of the %s (%q)\ncomments:\n%s\nagent log:\n%s", role, want, all, out)
		}
	}
}

func TestThePlannerAndTheImplementerRecordAssumptions(t *testing.T) {
	t.Parallel()
	d, gh, n, log := pipelineDaemon(t, planImplementPipeline, func(log string) string { return fmt.Sprintf(assumingAgent, binary, log) })
	d.releaseImplementer(t, fmt.Sprintf("gh:%s#%d", githubtest.Repo, n), log)
	endedRuns(t, d, log, "implementer", 1)
	assumedBy(t, gh, n, log, "planner", "implementer")
}

func TestTheReviewerRecordsAnAssumption(t *testing.T) {
	t.Parallel()
	r := newReviewed(t, assumingAgent)
	endedReviews(t, r.d, r.log, 1)
	assumedBy(t, r.gh, r.ref.Number, r.log, "reviewer")
	// The pull request was opened before the review: its description gets
	// the assumption too (spec 7.1).
	if body := r.gh.Issue(r.pr).Body; !strings.Contains(body, "## Assumptions\n\n- ASSUMED by reviewer") {
		t.Fatalf("the pull request description has no Assumptions section with the reviewer's assumption:\n%s", body)
	}
}

// The TUI is in this process: its client must not reach the daemon of the
// run that started the test (S7.8).
func TestAnImplementersQuestionHoldsTheTicketAndItsAnswerReachesTheNextBrief(t *testing.T) {
	// Not parallel: sets the process environment's ISTARI_SOCKET, ISTARI_TOKEN and NO_COLOR.
	t.Setenv("ISTARI_SOCKET", "")
	t.Setenv("ISTARI_TOKEN", "")
	t.Setenv("NO_COLOR", "1")
	d, _, n, log := pipelineDaemon(t, planImplementPipeline, func(log string) string { return fmt.Sprintf(askingImplementer, binary, log) })
	ref := fmt.Sprintf("gh:%s#%d", githubtest.Repo, n)
	d.releaseImplementer(t, ref, log)
	asked := endedRuns(t, d, log, "implementer", 1)[0]
	out := agentLog(t, log)
	if !strings.HasPrefix(asked.Reason, "yielded: ") || !strings.Contains(string(out), "end your run") {
		t.Fatalf("the asking run ended %q, want it yielded and the agent told to end its run\nagent log:\n%s", asked.Reason, out)
	}
	if task := showTask(t, d, asked.Task); task.Attempts != 0 || task.State == "failed" {
		t.Fatalf("the implement task is %s with %d attempts after a question, want no attempt spent", task.State, task.Attempts)
	}
	var shown struct{ Hold, Waiting string }
	d.mustCLI(t, &shown, "ticket", "show", ref)
	if shown.Hold != "needs_input" || !strings.Contains(shown.Waiting, "ASK-TEXT: LRU or LFU?") {
		t.Fatalf("ticket show = %+v, want the hold needs_input waiting for the question\nagent log:\n%s", shown, out)
	}
	if v := view(operatorTop(t, d, "human:alex", ref)); !strings.Contains(v, "ASK-TEXT") {
		t.Fatalf("the Decisions screen lacks the question:\n%s", v)
	}
	var answered struct{ Hold string }
	d.mustCLI(t, &answered, "ticket", "answer", ref, "ANSWER-ASK: LRU.")
	if answered.Hold != "" {
		t.Fatalf("after the answer the hold is %q, want none", answered.Hold)
	}
	d.step(t, "pipeline")
	endedRuns(t, d, log, "implementer", 2)
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		out = agentLog(t, log)
		if strings.Count(string(out), "BRIEF START") >= 2 || time.Now().After(deadline) {
			break
		}
	}
	briefs := strings.Split(string(out), "BRIEF START")
	brief := briefs[len(briefs)-1]
	for _, want := range []string{"ASK-TEXT: LRU or LFU?", "ANSWER-ASK: LRU."} {
		if !strings.Contains(brief, want) {
			t.Errorf("the next implementer's brief lacks %q:\n%s", want, brief)
		}
	}
}
