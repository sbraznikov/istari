package main_test

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sbraznikov/istari/internal/exectest"
	"github.com/sbraznikov/istari/internal/tickets/github/githubtest"
)

// askingRefiner logs its brief; on a brief without answers it asks two
// questions, else one more, so the ticket is held again and stays quiet.
const askingRefiner = `#!/bin/sh
[ "$1" = "--version" ] && { echo "0.0.0 (fake)"; exit 0; }
istari=%[1]q
log=%[2]q
if [ "$ISTARI_ROLE" = refiner ]; then
  printf 'BRIEF START\n%%s\nBRIEF END\n' "$*" >> "$log"
  case "$*" in
  *ANSWER-TWO*) "$istari" refine submit --file - >> "$log" 2>&1 <<'RESULT'
verdict: needs_input
size: S
questions:
  - Anything else?
RESULT
  ;;
  *) "$istari" refine submit --file - >> "$log" 2>&1 <<'RESULT'
verdict: needs_input
size: S
questions:
  - Which endpoints count?
  - Which unit is a quota in?
RESULT
  ;;
  esac
  "$istari" complete "asked" >> "$log" 2>&1
fi
echo '{"type":"result","subtype":"success","is_error":false,"session_id":"s1","num_turns":1,"result":"ok","total_cost_usd":0.01,"usage":{"input_tokens":1,"output_tokens":1}}'
`

func TestTheSpecApprovalLiftsTheHoldAndReachesTheImplementersBrief(t *testing.T) {
	t.Parallel()
	d, _, n, log, _ := specApprovalHeld(t)
	ref := fmt.Sprintf("gh:%s#%d", githubtest.Repo, n)
	var answered struct{ State, Hold string }
	d.mustCLI(t, &answered, "ticket", "answer", ref, "APPROVED-TEXT: approved as written.")
	if answered.Hold != "" {
		t.Fatalf("after the spec approval the hold is %q, want none", answered.Hold)
	}
	d.step(t, "pipeline") // the approved plan moves the ticket on
	var tk struct{ State string }
	d.mustCLI(t, &tk, "ticket", "show", ref)
	if tk.State != "in_progress" {
		t.Fatalf("after the spec approval the ticket is %s, want in_progress", tk.State)
	}
	endedRuns(t, d, log, "implementer", 1)
	out, _ := os.ReadFile(log)
	briefs := strings.Split(string(out), "BRIEF START")
	brief := briefs[len(briefs)-1]
	for _, want := range []string{"spec approval", "SPEC-TEXT: 4.3 says a feature file exists.", "APPROVED-TEXT: approved as written."} {
		if !strings.Contains(brief, want) {
			t.Errorf("the implementer's brief lacks %q:\n%s", want, brief)
		}
	}
}

func TestARejectedSpecChangeLiftsTheHoldAndReadiesANewPlanTask(t *testing.T) {
	t.Parallel()
	d, _, n, log, _ := specApprovalHeld(t)
	ref := fmt.Sprintf("gh:%s#%d", githubtest.Repo, n)
	var answered struct{ State, Hold string }
	d.mustCLI(t, &answered, "ticket", "answer", ref, "--reject", "wrong section")
	if answered.State != "planning" || answered.Hold != "" {
		t.Fatalf("after the rejection the ticket is %s, hold %q; want planning, no hold", answered.State, answered.Hold)
	}
	type taskRow struct{ ID, Ticket, State string }
	tasksOf := func(suffix string) []taskRow {
		var all, of []taskRow
		d.mustCLI(t, &all, "task", "list")
		for _, task := range all {
			if task.Ticket == ref && strings.HasSuffix(task.ID, suffix) {
				of = append(of, task)
			}
		}
		return of
	}
	if impl := tasksOf("_r1_implement"); len(impl) != 1 || impl[0].State != "canceled" {
		t.Fatalf("the implement task of round 1 after the rejection = %+v, want it canceled", impl)
	}
	if plan := tasksOf("_r2p_plan"); len(plan) != 1 || plan[0].State != "ready" {
		t.Fatalf("the plan task of the replan round = %+v, want one, ready", plan)
	}
	d.step(t, "pipeline") // the new plan task runs; its plan asks for the spec approval again
	endedRuns(t, d, log, "planner", 2)
	var tk struct{ State, Hold string }
	d.mustCLI(t, &tk, "ticket", "show", ref)
	if tk.State != "planning" {
		t.Fatalf("after the replan the ticket is %s, want planning", tk.State)
	}
	var runs []agentRun
	d.mustCLI(t, &runs, "run", "list")
	for _, r := range runs {
		if r.Role == "implementer" {
			t.Fatalf("an implementer run started by the rejected plan: %+v", r)
		}
	}
	out, _ := os.ReadFile(log)
	briefs := strings.Split(string(out), "PLANNER BRIEF START")
	brief := briefs[len(briefs)-1]
	for _, want := range []string{"spec approval", "SPEC-TEXT: 4.3 says a feature file exists.", "Rejection", "wrong section"} {
		if !strings.Contains(brief, want) {
			t.Errorf("the next planner's brief lacks %q:\n%s", want, brief)
		}
	}
}

func TestAnswersInACommentAndFromTheCLILiftNeedsInputAndReachTheNextRefinersBrief(t *testing.T) {
	t.Parallel()
	gh := githubtest.New(t)
	gh.SetPermission("mallory", "read")
	n := gh.Seed("Quotas", "We should add quotas.\n", "alex") // a trusted author's raw ticket: it is refined
	ref := fmt.Sprintf("gh:%s#%d", githubtest.Repo, n)
	dataDir := newDataDir(t)
	log := filepath.Join(t.TempDir(), "agent.log")
	bin := t.TempDir()
	exectest.Write(t, filepath.Join(bin, "claude"), fmt.Sprintf(askingRefiner, binary, log))
	config := filepath.Join(t.TempDir(), "config.toml")
	cfg := fmt.Sprintf("[daemon]\ndata_dir = %q\n\n[[project]]\nname = \"web\"\nrepo = %q\n", dataDir, githubtest.Repo)
	if err := os.WriteFile(config, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	d := startSteppedDaemon(t, dataDir, config, "GITHUB_SERVER_URL=file://"+gitServer(t), "PATH="+bin+string(os.PathListSeparator)+fakeGH(t, gh.Token), "GITHUB_API_URL="+gh.URL)
	d.step(t, "sync")     // the raw ticket
	d.step(t, "pipeline") // its refine task and run
	endedRuns(t, d, log, "refiner", 1)
	// A run ends before its task's outcome is recorded; the next refine
	// needs this one completed.
	for deadline := time.Now().Add(30 * time.Second); len(d.eventTypes(t, ref, "task.completed")) == 0; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the refine task did not complete\ndaemon:\n%s", d.stderr)
		}
	}
	hold := func() string {
		t.Helper()
		var tk struct{ Hold string }
		d.mustCLI(t, &tk, "ticket", "show", ref)
		return tk.Hold
	}
	if h := hold(); h != "needs_input" {
		out, _ := os.ReadFile(log)
		t.Fatalf("after the refiner's questions the hold is %q, want needs_input\nagent log:\n%s", h, out)
	}
	var second string
	for _, c := range gh.Issue(n).Comments {
		if m := regexp.MustCompile(`\*\*Question\*\* (\S+-q2)`).FindStringSubmatch(c.Body); m != nil {
			second = m[1]
		}
	}
	if second == "" {
		t.Fatalf("no second question in the ticket: %+v", gh.Issue(n).Comments)
	}

	gh.HumanComment(n, "mallory", "MALLORY: no quotas at all.")
	gh.HumanComment(n, "alex", "ANSWER-ONE: the public endpoints.")
	d.step(t, "sync")
	if h := hold(); h != "needs_input" {
		t.Fatalf("after one answer of two the hold is %q, want needs_input", h)
	}
	if _, stderr, code := d.cli(t, "ticket", "unhold", ref); code != 1 || !strings.Contains(stderr, "invalid_state") || !strings.Contains(stderr, "istari ticket answer") {
		t.Fatalf("unhold with a question open: exit %d, %s; want invalid_state naming istari ticket answer", code, stderr)
	}
	if h := hold(); h != "needs_input" {
		t.Fatalf("after the refused unhold the hold is %q, want needs_input", h)
	}
	if _, stderr, code := d.cli(t, "ticket", "answer", "--actor", "agent:refiner-1", ref, "--question", second, "AGENT: requests."); code == 0 || !strings.Contains(stderr, "human_only") {
		t.Fatalf("an agent's answer: exit %d, %s; want human_only", code, stderr)
	}
	if _, stderr, code := d.cli(t, "ticket", "answer", ref, "--question", second, "--reject", "REJECTED: no spec here."); code != 1 || !strings.Contains(stderr, "invalid_state") {
		t.Fatalf("a rejection of a question that is no spec approval: exit %d, %s; want invalid_state", code, stderr)
	}
	if h := hold(); h != "needs_input" {
		t.Fatalf("after the refused rejection the hold is %q, want needs_input", h)
	}
	before := len(actors(t, d, ref))
	var answered struct{ Hold string }
	d.mustCLI(t, &answered, "ticket", "answer", ref, "--question", second, "ANSWER-TWO: requests per minute.")
	if answered.Hold != "" {
		t.Fatalf("after both answers the hold is %q, want none", answered.Hold)
	}
	// With no --actor, the answer is the tracker login's, the login gh gives.
	if got := actors(t, d, ref)[before:]; !slices.Contains(got, "human:"+testLogin) {
		t.Fatalf("the actors of the answer's events = %v, want human:%s", got, testLogin)
	}
	d.step(t, "pipeline") // the check is repeated: a second refine
	endedRuns(t, d, log, "refiner", 2)
	out, _ := os.ReadFile(log)
	briefs := strings.Split(string(out), "BRIEF START")
	next := briefs[len(briefs)-1]
	for _, want := range []string{"Which endpoints count?", "ANSWER-ONE: the public endpoints.", "Which unit is a quota in?", "ANSWER-TWO: requests per minute."} {
		if !strings.Contains(next, want) {
			t.Errorf("the next refiner's brief lacks %q:\n%s", want, next)
		}
	}
	for _, not := range []string{"MALLORY", "AGENT: requests.", "REJECTED"} {
		if strings.Contains(string(out), not) {
			t.Errorf("a refiner's brief has %q, which is no answer", not)
		}
	}
}
