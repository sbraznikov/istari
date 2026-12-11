package main_test

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sbraznikov/istari/internal/core"
	"github.com/sbraznikov/istari/internal/exectest"
	"github.com/sbraznikov/istari/internal/tickets/github/githubtest"
)

func TestTicketCreateMakesAPlanOnceAndDepsPrintsItsTree(t *testing.T) {
	t.Parallel()
	gh := githubtest.New(t)
	dataDir := newDataDir(t)
	config := filepath.Join(t.TempDir(), "config.toml")
	cfg := fmt.Sprintf("[daemon]\ndata_dir = %q\n\n[[project]]\nname = \"web\"\nrepo = %q\n", dataDir, githubtest.Repo)
	if err := os.WriteFile(config, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	// Stepped, with no pass: the tickets stay new while deps reads them.
	d := startSteppedDaemon(t, dataDir, config, "PATH="+fakeGH(t, gh.Token), "GITHUB_API_URL="+gh.URL)
	plan := filepath.Join(t.TempDir(), "plan.yaml")
	if err := os.WriteFile(plan, []byte("tickets:\n  - key: base\n    title: The base\n    body: \"## Context\\n\\nFirst.\\n\"\n  - key: top\n    title: On top\n    needs: [base]\n    body: \"## Context\\n\\nNeeds #base.\\n\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var refs map[string]string
	for range 2 { // the same key twice: one plan
		d.mustCLI(t, &refs, "ticket", "create", "--file", plan, "--idempotency-key", "plan-1")
	}
	if gh.IssueCount() != 2 || refs["base"] == "" || refs["top"] == "" {
		t.Fatalf("issues %d, refs %v; want two tickets once", gh.IssueCount(), refs)
	}
	out, stderr, code := d.cli(t, "ticket", "deps")
	if code != 0 || !strings.Contains(out, refs["top"]+"  new") || !strings.Contains(out, "needs "+refs["base"]+"  new") {
		t.Fatalf("ticket deps: exit %d %s\n%s", code, stderr, out)
	}
	other := filepath.Join(t.TempDir(), "other.yaml")
	if err := os.WriteFile(other, []byte("tickets:\n  - key: away\n    title: Elsewhere\n    repo: acme/other\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, stderr, code := d.cli(t, "ticket", "create", "--file", other); code == 0 || !strings.Contains(stderr, "acme/other is no repository istari syncs") || gh.IssueCount() != 2 {
		t.Fatalf("a ticket in a repository istari does not sync: exit %d, %d issues\n%s", code, gh.IssueCount(), stderr)
	}
	md := filepath.Join(t.TempDir(), "one.md")
	if err := os.WriteFile(md, []byte("# A single ticket\n\n## Context\n\nOne.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	d.mustCLI(t, &refs, "ticket", "create", "--file", md)
	if gh.IssueCount() != 3 || gh.Issue(3).Title != "A single ticket" {
		t.Fatalf("a single ticket: %d issues, %+v", gh.IssueCount(), gh.Issue(3))
	}
}

// splitAgent is a planner that submits a split whose child has no size,
// then the same split with the size, in one run.
const splitAgent = `#!/bin/sh
[ "$1" = "--version" ] && { echo "0.0.0 (fake)"; exit 0; }
istari=%[1]q
log=%[2]q
# Only the parent is planned here: its split child is admitted and handed
# out too, and must not write to the log.
[ "$ISTARI_ROLE" = planner ] && [ "$ISTARI_TICKET" = %[3]q ] || exit 1
for size in "" "size: S"; do
  echo "--- submit" >> "$log"
  "$istari" plan submit --file - >> "$log" 2>&1 <<PLAN
summary: Split in one
slices: [the half]
seams: [{name: half, catches: its presence, misses: its content}]
zone: [half.txt (new)]
split:
  tickets:
    - key: half
      title: The half
      type: feature
      $size
      body: |
        ## Context

        Half of it.

        ## What needs to be done

        - The half.

        ## Acceptance criteria

        - [ ] It is there.

        ## Out of scope

        - The other half.

        ## Dependencies

        - Needs: none
PLAN
done
"$istari" complete "done" >> "$log" 2>&1
echo '{"type":"result","subtype":"success","is_error":false,"session_id":"s1","num_turns":1,"result":"ok","total_cost_usd":0.01,"usage":{"input_tokens":1,"output_tokens":1}}'
`

func TestARefusedSplitIsFixedAndResubmittedInTheSameRun(t *testing.T) {
	t.Parallel()
	server := gitServer(t)
	gh := githubtest.New(t)
	gh.SetFile("go.mod", "module x\n")
	n := gh.Seed("Add rate limits", strings.SplitN(conforming, "\n", 2)[1], "alex")
	parentRef := fmt.Sprintf("gh:%s#%d", githubtest.Repo, n)
	dataDir := newDataDir(t)
	log := filepath.Join(t.TempDir(), "agent.log")
	bin := t.TempDir()
	exectest.Write(t, filepath.Join(bin, "claude"), fmt.Sprintf(splitAgent, binary, log, parentRef))
	config := filepath.Join(t.TempDir(), "config.toml")
	cfg := fmt.Sprintf("[daemon]\ndata_dir = %q\n\n[[project]]\nname = \"web\"\nrepo = %q\n", dataDir, githubtest.Repo)
	if err := os.WriteFile(config, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	d := startSteppedDaemon(t, dataDir, config, "GITHUB_SERVER_URL=file://"+server,
		"PATH="+bin+string(os.PathListSeparator)+fakeGH(t, gh.Token), "GITHUB_API_URL="+gh.URL)
	d.step(t, "sync")     // the parent, admitted
	d.step(t, "pipeline") // its plan task and worktree
	type run struct {
		Ticket   string `json:"ticket"`
		State    string `json:"state"`
		Reason   string `json:"reason"`
		Rejected string `json:"rejected"`
	}
	parentRuns := func() []run {
		var all, runs []run
		d.mustCLI(t, &all, "run", "list")
		for _, r := range all {
			if r.Ticket == parentRef { // the child's runs are not this test's
				runs = append(runs, r)
			}
		}
		return runs
	}
	// ended is how each run ended and the daemon's log, for a failure.
	ended := func() string {
		var runs []run
		d.mustCLI(t, &runs, "run", "list")
		return fmt.Sprintf("runs: %+v\ndaemon:\n%s", runs, d.stderr)
	}
	// The harness runs outside the daemon: only its end is polled for.
	for deadline := time.Now().Add(60 * time.Second); ; time.Sleep(200 * time.Millisecond) {
		if runs := parentRuns(); len(runs) == 1 && runs[0].State != "running" {
			break
		}
		if time.Now().After(deadline) {
			out, _ := os.ReadFile(log)
			t.Fatalf("the planner's run did not end in a minute\nagent log:\n%s\n%s", out, ended())
		}
	}
	out, _ := os.ReadFile(log)
	submits := strings.Split(string(out), "--- submit")
	if len(submits) != 3 || !strings.Contains(submits[1], "child half") || !strings.Contains(submits[1], "no size") {
		t.Fatalf("the first submission's answer:\n%s\nwant the child's key and its missing size\n%s", out, ended())
	}
	if gh.IssueCount() != 2 || !strings.HasSuffix(gh.Issue(2).Body, "| feature | S | P1 | `"+githubtest.Repo+"` |\n") {
		t.Fatalf("issues %d, the child %+v; want one child with its table\n%s", gh.IssueCount(), gh.Issue(2), ended())
	}
	if runs := parentRuns(); runs[0].Rejected != "" {
		t.Fatalf("the run = %+v, want it not rejected: the planner fixed the split in it", runs[0])
	}
	d.step(t, "pipeline") // the completed plan moves the parent on
	var parent struct {
		State string `json:"state"`
	}
	d.mustCLI(t, &parent, "ticket", "show", parentRef)
	if parent.State != "in_progress" {
		t.Fatalf("after the run and a pipeline pass the parent is %s, want in_progress: the second plan split it\nagent log:\n%s\n%s", parent.State, out, ended())
	}
	if runs := parentRuns(); len(runs) != 1 {
		t.Fatalf("the parent has %d runs, want the planner's one\n%s", len(runs), ended())
	}
}

// correctingPlanner submits a plan that is no YAML, then a corrected one.
const correctingPlanner = `#!/bin/sh
[ "$1" = "--version" ] && { echo "0.0.0 (fake)"; exit 0; }
istari=%[1]q
log=%[2]q
if [ "$ISTARI_ROLE" = planner ]; then
  printf 'slices: [unclosed\n' | "$istari" plan submit --file - >> "$log" 2>&1
  "$istari" plan submit --file - >> "$log" 2>&1 <<'PLAN'
summary: Write the feature file
slices: [the feature file]
seams: [{name: feature.txt, catches: its presence, misses: its content}]
zone: [feature.txt (new)]
PLAN
  "$istari" complete "planned" >> "$log" 2>&1
fi
echo '{"type":"result","subtype":"success","is_error":false,"session_id":"s1","num_turns":1,"result":"ok","total_cost_usd":0.01,"usage":{"input_tokens":1,"output_tokens":1}}'
`

const planOnlyPipeline = `[checks]
typecheck = "true"
test = "true"
full = "true"
verify_red = false

[[stage]]
name = "plan"
role = "planner"
`

func TestAPlanCorrectedInTheSameRunCompletesThePlanTask(t *testing.T) {
	t.Parallel()
	d, _, _, log := pipelineDaemon(t, planOnlyPipeline, func(log string) string { return fmt.Sprintf(correctingPlanner, binary, log) })
	runs := endedRuns(t, d, log, "planner", 1)
	out, _ := os.ReadFile(log)
	if !strings.Contains(string(out), "yaml") {
		t.Fatalf("the first plan was not refused:\n%s", out)
	}
	if runs[0].Reason != "completed: planned" {
		t.Fatalf("the planner run ended %q, want it completed: its refused plan was corrected\nagent log:\n%s", runs[0].Reason, out)
	}
	if task := showTask(t, d, runs[0].Task); task.State != "completed" {
		t.Fatalf("the plan task is %s, want completed", task.State)
	}
}

// specPlanner logs its brief and plans a spec change the owner must approve;
// its implementer logs its brief and ends.
const specPlanner = `#!/bin/sh
[ "$1" = "--version" ] && { echo "0.0.0 (fake)"; exit 0; }
istari=%[1]q
log=%[2]q
case "$ISTARI_ROLE" in
planner)
  printf 'PLANNER BRIEF START\n%%s\nPLANNER BRIEF END\n' "$*" >> "$log"
  if [ -e "$log.no-plan" ]; then
    "$istari" complete "no new plan" >> "$log" 2>&1
  else
  "$istari" plan submit --file - >> "$log" 2>&1 <<'PLAN'
summary: Write the feature file
slices: [the feature file]
seams: [{name: feature.txt, catches: its presence, misses: its content}]
zone: [feature.txt (new)]
spec_change: |
  SPEC-TEXT: 4.3 says a feature file exists.
PLAN
  "$istari" complete "planned" >> "$log" 2>&1
  fi
  ;;
implementer)
  printf 'BRIEF START\n%%s\nBRIEF END\n' "$*" >> "$log"
  ;;
esac
echo '{"type":"result","subtype":"success","is_error":false,"session_id":"s1","num_turns":1,"result":"ok","total_cost_usd":0.01,"usage":{"input_tokens":1,"output_tokens":1}}'
`

const planImplementPipeline = `[checks]
typecheck = "true"
test = "true"
full = "true"
verify_red = false

[[stage]]
name = "plan"
role = "planner"

[[stage]]
name = "implement"
role = "implementer"
needs = ["plan"]
isolation = "worktree"
`

// specApprovalHeld starts a daemon whose planner plans a spec change and
// returns once the plan task is completed and a pipeline pass has run.
func specApprovalHeld(t *testing.T) (d *daemon, gh *githubtest.Server, n int, log string, plan agentRun) {
	t.Helper()
	d, gh, n, log = pipelineDaemon(t, planImplementPipeline, func(log string) string { return fmt.Sprintf(specPlanner, binary, log) })
	plan = endedRuns(t, d, log, "planner", 1)[0]
	d.waitForEvents(t, fmt.Sprintf("gh:%s#%d", githubtest.Repo, n), "task.completed", 1)
	d.step(t, "pipeline") // a plan without the hold would move the ticket on
	return d, gh, n, log, plan
}

func TestAPlanWithASpecChangeHoldsTheTicketForTheSpecApprovalWithoutALostAttempt(t *testing.T) {
	t.Parallel()
	d, gh, n, log, plan := specApprovalHeld(t)
	ref := fmt.Sprintf("gh:%s#%d", githubtest.Repo, n)
	out, _ := os.ReadFile(log)
	var tk struct{ State, Hold string }
	d.mustCLI(t, &tk, "ticket", "show", ref)
	if tk.State != "planning" || tk.Hold != "needs_input" {
		t.Fatalf("the ticket is %s, hold %q; want planning, held needs_input\nagent log:\n%s", tk.State, tk.Hold, out)
	}
	if task := showTask(t, d, plan.Task); task.State != "completed" || task.Attempts != 0 {
		t.Fatalf("the plan task is %+v, want it completed with no failed attempt", task)
	}
	var question string
	for _, c := range gh.Issue(n).Comments {
		if strings.Contains(c.Body, "**Question**") {
			question = c.Body
		}
	}
	if !strings.Contains(question, "spec approval") || !strings.Contains(question, "SPEC-TEXT: 4.3 says a feature file exists.") {
		t.Fatalf("the question in the ticket = %q, want the spec approval with the spec change\ncomments: %+v", question, gh.Issue(n).Comments)
	}
}

func TestAReplanRoundDoesNotTakeTheRejectedPlan(t *testing.T) {
	t.Parallel()
	d, _, n, log, _ := specApprovalHeld(t)
	ref := fmt.Sprintf("gh:%s#%d", githubtest.Repo, n)
	if err := os.WriteFile(log+".no-plan", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	d.mustCLI(t, nil, "ticket", "answer", ref, "--reject", "wrong section")
	d.step(t, "pipeline") // the replan task runs after the rejection
	runs := endedRuns(t, d, log, "planner", 2)
	var replan agentRun
	for _, r := range runs {
		if strings.HasSuffix(r.Task, "_r2p_plan") {
			replan = r
			break
		}
	}
	if !strings.HasPrefix(replan.Reason, "yielded: ") {
		t.Fatalf("replan run = %+v, want yielded without a plan of this round", replan)
	}
	if task := showTask(t, d, replan.Task); task.State == "completed" || task.Attempts != 0 {
		t.Fatalf("replan task = %+v, want not completed with no failed attempt", task)
	}
	d.step(t, "pipeline")
	var all []agentRun
	d.mustCLI(t, &all, "run", "list")
	for _, r := range all {
		if r.Role == "implementer" {
			t.Fatalf("implementer run = %+v, want none from the rejected plan", r)
		}
	}
	out, err := os.ReadFile(log)
	if err != nil {
		t.Fatalf("reading the agent log: %v", err)
	}
	if !strings.Contains(string(out), "invalid_state") || !strings.Contains(string(out), "istari plan submit") || !strings.Contains(string(out), "istari ask") {
		t.Fatalf("replan refusal = %s, want invalid_state naming istari plan submit and istari ask", out)
	}
}

// latePlanner logs the role and task of each run. Its first planner run ends
// with istari complete and no plan; its next run submits a plan and completes.
const latePlanner = `#!/bin/sh
[ "$1" = "--version" ] && { echo "0.0.0 (fake)"; exit 0; }
istari=%[1]q
log=%[2]q
echo "$ISTARI_ROLE $ISTARI_TASK" >> "$log"
if [ "$ISTARI_ROLE" = planner ]; then
  if [ ! -e "$log.refused" ]; then
    : > "$log.refused"
    "$istari" complete "no plan" >> "$log" 2>&1
  else
    while [ ! -e "$log.continue" ]; do sleep 0.01; done
    "$istari" plan submit --file - >> "$log" 2>&1 <<'PLAN'
summary: Write the feature file
slices: [the feature file]
seams: [{name: feature.txt, catches: its presence, misses: its content}]
zone: [feature.txt (new)]
PLAN
    "$istari" complete "planned" >> "$log" 2>&1
  fi
fi
echo '{"type":"result","subtype":"success","is_error":false,"session_id":"s1","num_turns":1,"result":"ok","total_cost_usd":0.01,"usage":{"input_tokens":1,"output_tokens":1}}'
`

// agentRuns returns the "role task" lines of the agent log, in order.
func agentRuns(t *testing.T, log string) []string {
	t.Helper()
	data, err := os.ReadFile(log)
	if err != nil {
		t.Fatalf("reading the agent log: %v", err)
	}
	var lines []string
	for line := range strings.Lines(string(data)) {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "planner s_") || strings.HasPrefix(line, "implementer s_") {
			lines = append(lines, line)
		}
	}
	return lines
}

func TestAPlannersCompleteWithoutAPlanIsRefusedAndItsTaskReleased(t *testing.T) {
	t.Parallel()
	d, _, n, log := pipelineDaemon(t, planImplementPipeline, func(log string) string { return fmt.Sprintf(latePlanner, binary, log) })
	ref := fmt.Sprintf("gh:%s#%d", githubtest.Repo, n)
	first := endedRuns(t, d, log, "planner", 1)[0]
	if task := showTask(t, d, first.Task); task.State == "completed" || task.Attempts != 0 {
		t.Fatalf("the refused plan task is %+v, want not completed with no failed attempt", task)
	}
	if got := d.eventTypes(t, ref, "task.completed"); len(got) != 0 {
		t.Fatalf("task.completed events = %v, want none before a plan is submitted", got)
	}
	d.step(t, "pipeline")
	var all []agentRun
	d.mustCLI(t, &all, "run", "list")
	for _, r := range all {
		if r.Role == "implementer" {
			t.Fatalf("implementer run = %+v, want none before a plan is submitted", r)
		}
	}
	if err := os.WriteFile(log+".continue", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	runs := endedRuns(t, d, log, "planner", 2)
	out, err := os.ReadFile(log)
	if err != nil {
		t.Fatalf("reading the agent log: %v", err)
	}
	if !strings.Contains(string(out), "istari plan submit") || !strings.Contains(string(out), "istari ask") {
		t.Fatalf("the complete without a plan was not refused naming istari plan submit and istari ask:\n%s", out)
	}
	if runs[0].Task != runs[1].Task {
		t.Fatalf("planner runs of tasks %s and %s, want the refused run's task run again", runs[0].Task, runs[1].Task)
	}
	if got := d.eventTypes(t, ref, "run.yielded"); len(got) != 1 {
		t.Fatalf("run.yielded events = %v, want the refused run's", got)
	}
	d.waitForEvents(t, ref, "task.completed", 1)
	if task := showTask(t, d, runs[0].Task); task.State != "completed" || task.Attempts != 0 {
		t.Fatalf("the plan task is %+v, want it completed by the second run with no failed attempt", task)
	}
	order := agentRuns(t, log)
	if len(order) < 2 || order[0] != "planner "+runs[0].Task || order[1] != "planner "+runs[0].Task {
		t.Fatalf("agent runs %v, want two planner runs before an implementer run", order)
	}
}

// replanner submits a plan in its first run; a later run submits one again
// only when its third argument is "yes", else it completes without a plan.
const replanner = `#!/bin/sh
[ "$1" = "--version" ] && { echo "0.0.0 (fake)"; exit 0; }
istari=%[1]q
log=%[2]q
if [ "$ISTARI_ROLE" = planner ]; then
  if [ -e "$log.planned" ] && [ %[3]q != yes ]; then
    "$istari" complete "no new plan" >> "$log" 2>&1
  else
    : > "$log.planned"
    "$istari" plan submit --file - >> "$log" 2>&1 <<'PLAN'
summary: Write the feature file
slices: [the feature file]
seams: [{name: feature.txt, catches: its presence, misses: its content}]
zone: [feature.txt (new)]
PLAN
    "$istari" complete "planned" >> "$log" 2>&1
  fi
fi
echo '{"type":"result","subtype":"success","is_error":false,"session_id":"s1","num_turns":1,"result":"ok","total_cost_usd":0.01,"usage":{"input_tokens":1,"output_tokens":1}}'
`

// reopenedAfterAPlan runs a ticket through a plan to in_progress, cancels
// and reopens it, and returns once the planner of its new work ends and
// a pipeline pass has run; replan tells whether that task submits a plan.
func reopenedAfterAPlan(t *testing.T, replan string) (state, hold, log string) {
	t.Helper()
	d, _, n, log := pipelineDaemon(t, planOnlyPipeline, func(log string) string { return fmt.Sprintf(replanner, binary, log, replan) })
	ref := fmt.Sprintf("gh:%s#%d", githubtest.Repo, n)
	ticket := func() (string, string) {
		var tk struct{ State, Hold string }
		d.mustCLI(t, &tk, "ticket", "show", ref)
		return tk.State, tk.Hold
	}
	endedRuns(t, d, log, "planner", 1)
	d.waitForEvents(t, ref, "task.completed", 1)
	d.step(t, "pipeline")
	if st, _ := ticket(); st != "in_progress" {
		out, _ := os.ReadFile(log)
		t.Fatalf("after the first plan the ticket is %s, want in_progress\nagent log:\n%s", st, out)
	}
	d.mustCLI(t, nil, "ticket", "cancel", ref)
	d.mustCLI(t, nil, "ticket", "reopen", ref)
	d.step(t, "sync")     // admitted again
	d.step(t, "pipeline") // started, with a new plan task
	if st, h := ticket(); st != "planning" || h != "" {
		t.Fatalf("the reopened ticket is %s, hold %q after its start; want planning: the plan before the cancel does not count (T14)", st, h)
	}
	endedRuns(t, d, log, "planner", 2)
	if replan == "yes" {
		d.waitForEvents(t, ref, "task.completed", 2)
	} else {
		d.waitForEvents(t, ref, "run.yielded", 1)
		if got := d.eventTypes(t, ref, "task.completed"); len(got) != 1 {
			t.Fatalf("task.completed events = %v, want only the task from before the cancel", got)
		}
	}
	d.step(t, "pipeline")
	state, hold = ticket()
	return state, hold, log
}

func TestAReopenedTicketDoesNotTakeThePlanFromBeforeTheCancel(t *testing.T) {
	t.Parallel()
	if st, hold, log := reopenedAfterAPlan(t, "no"); st != "planning" || hold != "" {
		out, _ := os.ReadFile(log)
		t.Fatalf("after a planner ends without a new plan the ticket is %s, hold %q; want planning, no hold\nagent log:\n%s", st, hold, out)
	}
}

func TestAReopenedTicketGoesToInProgressWithANewPlan(t *testing.T) {
	t.Parallel()
	if st, hold, log := reopenedAfterAPlan(t, "yes"); st != "in_progress" || hold != "" {
		out, _ := os.ReadFile(log)
		t.Fatalf("after a new plan the reopened ticket is %s, hold %q; want in_progress (T4)\nagent log:\n%s", st, hold, out)
	}
}

// failingPlanner ends each run without istari complete: the runner fails
// the run's task.
const failingPlanner = `#!/bin/sh
[ "$1" = "--version" ] && { echo "0.0.0 (fake)"; exit 0; }
echo "run of $ISTARI_TASK" >> %q
echo '{"type":"result","subtype":"success","is_error":false,"session_id":"s1","num_turns":1,"result":"ok","total_cost_usd":0.01,"usage":{"input_tokens":1,"output_tokens":1}}'
`

func TestRetryAfterAReopenDoesNotRestartTheTasksFromBeforeTheCancel(t *testing.T) {
	t.Parallel()
	d, _, n, log := pipelineDaemon(t, planOnlyPipeline, func(log string) string { return fmt.Sprintf(failingPlanner, log) })
	ref := fmt.Sprintf("gh:%s#%d", githubtest.Repo, n)
	// exhausted waits until the plan task of the ticket's nth work used up
	// its attempts, and returns the tasks of the ended runs once the ticket
	// is held for it.
	exhausted := func(work int) []string {
		runs := endedRuns(t, d, log, "planner", work*core.DefaultMaxAttempts)
		d.step(t, "pipeline")
		var tk struct{ Hold string }
		d.mustCLI(t, &tk, "ticket", "show", ref)
		if tk.Hold != "attempts_exhausted" {
			t.Fatalf("hold = %q after %d failed runs, want attempts_exhausted", tk.Hold, len(runs))
		}
		var tasks []string
		for _, r := range runs {
			if !slices.Contains(tasks, r.Task) {
				tasks = append(tasks, r.Task)
			}
		}
		return tasks
	}
	old := exhausted(1)[0]
	d.mustCLI(t, nil, "ticket", "cancel", ref)
	d.mustCLI(t, nil, "ticket", "reopen", ref)
	d.step(t, "sync")     // admitted again
	d.step(t, "pipeline") // started, with a new plan task
	tasks := slices.DeleteFunc(exhausted(2), func(id string) bool { return id == old })
	if len(tasks) != 1 {
		t.Fatalf("the plan tasks after the reopen are %v, want one new task besides %s (T14)", tasks, old)
	}
	current := tasks[0]

	d.mustCLI(t, nil, "ticket", "retry", ref)
	if st := showTask(t, d, old).State; st != "failed" {
		t.Fatalf("after retry the plan task from before the cancel is %s, want failed: it does not count for the ticket (T14)", st)
	}
	if st := showTask(t, d, current).State; st == "failed" {
		t.Fatalf("after retry the plan task of the new work is still failed, want it restarted")
	}
}

// filingPlanner files a ticket with istari ticket create, then ends its run.
const filingPlanner = `#!/bin/sh
[ "$1" = "--version" ] && { echo "0.0.0 (fake)"; exit 0; }
istari=%[1]q
log=%[2]q
if [ "$ISTARI_ROLE" = planner ]; then
  printf '# Found while planning\n\n## Context\n\nA gap.\n' > "$ISTARI_RESULT.md"
  "$istari" ticket create --file "$ISTARI_RESULT.md" >> "$log" 2>&1
  echo "create exit $?" >> "$log"
  "$istari" plan submit --file - >> "$log" 2>&1 <<'PLAN'
summary: Write the feature file
slices: [the feature file]
seams: [{name: feature.txt, catches: its presence, misses: its content}]
zone: [feature.txt (new)]
PLAN
  "$istari" complete "filed" >> "$log" 2>&1
fi
echo '{"type":"result","subtype":"success","is_error":false,"session_id":"s1","num_turns":1,"result":"ok","total_cost_usd":0.01,"usage":{"input_tokens":1,"output_tokens":1}}'
`

func TestATicketAnAgentFilesIsCreatedByTheAgentInTail(t *testing.T) {
	t.Parallel()
	d, gh, _, log := pipelineDaemon(t, planOnlyPipeline, func(log string) string { return fmt.Sprintf(filingPlanner, binary, log) })
	endedRuns(t, d, log, "planner", 1)
	if out, _ := os.ReadFile(log); !strings.Contains(string(out), "create exit 0") || gh.IssueCount() != 2 {
		t.Fatalf("the planner's ticket create failed: %d issues\n%s", gh.IssueCount(), out)
	}
	filed := "gh:" + githubtest.Repo + "#2" // the token owner is its author on GitHub
	var events []struct {
		Actor   string
		Payload struct{ Trigger string }
	}
	d.mustCLI(t, &events, "tail", "--ticket", filed, "--type", "ticket.transitioned")
	if len(events) == 0 || events[0].Payload.Trigger != "create" || !strings.HasPrefix(events[0].Actor, "agent:planner") {
		t.Fatalf("transitions of %s = %+v, want create by the planner agent", filed, events)
	}
}

func TestTicketCreateTakesThePriorityOfTheTicketsTable(t *testing.T) {
	t.Parallel()
	gh := githubtest.New(t)
	dataDir := newDataDir(t)
	config := filepath.Join(t.TempDir(), "config.toml")
	cfg := fmt.Sprintf("[daemon]\ndata_dir = %q\n\n[[project]]\nname = \"web\"\nrepo = %q\n", dataDir, githubtest.Repo)
	if err := os.WriteFile(config, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	// Stepped, with no pass: only ticket create writes the priority.
	d := startSteppedDaemon(t, dataDir, config, "PATH="+fakeGH(t, gh.Token), "GITHUB_API_URL="+gh.URL)
	md := filepath.Join(t.TempDir(), "ticket.md")
	if err := os.WriteFile(md, []byte("# Rate limits\n\n## Context\n\nLimits protect the API.\n\n---\n\n| Type | Size | Priority | Repository |\n|---|---|---|---|\n| feature | S | P1 | `acme/web` |\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var refs map[string]string
	d.mustCLI(t, &refs, "ticket", "create", "--file", md)
	var ref string
	for _, r := range refs {
		ref = r
	}
	var tk struct{ Priority string }
	d.mustCLI(t, &tk, "ticket", "show", ref)
	if tk.Priority != "P1" {
		t.Fatalf("priority of %s = %q, want P1 from its table", ref, tk.Priority)
	}
	if labels := gh.Issue(1).Labels; !slices.Contains(labels, "priority:P1") {
		t.Fatalf("labels = %v, want priority:P1", labels)
	}
}

// longPlanner writes a plan of more than 20,000 characters to its result
// file and submits it without --file.
const longPlanner = `#!/bin/sh
[ "$1" = "--version" ] && { echo "0.0.0 (fake)"; exit 0; }
istari=%[1]q
log=%[2]q
if [ "$ISTARI_ROLE" = planner ]; then
  {
    echo "summary: Write the feature file"
    echo "slices:"
    i=0
    while [ $i -lt 300 ]; do
      echo "  - \"slice $i: the feature file grows by one line; its test reads | the line; then the next\""
      i=$((i+1))
    done
    echo "seams: [{name: feature.txt, catches: its presence, misses: its content}]"
    echo "zone: [feature.txt (new)]"
  } > "$ISTARI_RESULT"
  echo "bytes $(wc -c < "$ISTARI_RESULT")" >> "$log"
  "$istari" plan submit >> "$log" 2>&1
  echo "submit exit $?" >> "$log"
  "$istari" complete "planned" >> "$log" 2>&1
fi
echo '{"type":"result","subtype":"success","is_error":false,"session_id":"s1","num_turns":1,"result":"ok","total_cost_usd":0.01,"usage":{"input_tokens":1,"output_tokens":1}}'
`

func TestAPlannerSubmitsAPlanOf20000CharactersThroughItsResultFile(t *testing.T) {
	t.Parallel()
	server := gitServer(t)
	gh := githubtest.New(t)
	gh.SetFile("go.mod", "module x\n")
	n := gh.Seed("Add rate limits", strings.SplitN(conforming, "\n", 2)[1], "alex")
	dataDir := newDataDir(t)
	log := filepath.Join(t.TempDir(), "agent.log")
	bin := t.TempDir()
	exectest.Write(t, filepath.Join(bin, "claude"), fmt.Sprintf(longPlanner, binary, log))
	config := filepath.Join(t.TempDir(), "config.toml")
	cfg := fmt.Sprintf("[daemon]\ndata_dir = %q\n\n[[project]]\nname = \"web\"\nrepo = %q\n", dataDir, githubtest.Repo)
	if err := os.WriteFile(config, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	d := startSteppedDaemon(t, dataDir, config, "GITHUB_SERVER_URL=file://"+server,
		"PATH="+bin+string(os.PathListSeparator)+fakeGH(t, gh.Token), "GITHUB_API_URL="+gh.URL)
	d.step(t, "sync")     // the ticket, admitted
	d.step(t, "pipeline") // its plan task
	for deadline := time.Now().Add(60 * time.Second); ; time.Sleep(200 * time.Millisecond) {
		out, _ := os.ReadFile(log)
		if strings.Contains(string(out), "submit exit") {
			var bytes int
			if _, err := fmt.Sscanf(string(out), "bytes %d", &bytes); err != nil {
				t.Fatalf("no byte count in the agent's log: %v\n%s", err, out)
			}
			if bytes < 20000 || !strings.Contains(string(out), "submit exit 0") {
				t.Fatalf("a plan of %d bytes from the result file was not accepted:\n%s", bytes, out)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no plan submitted after a minute\nagent log:\n%s\ndaemon:\n%s", out, d.stderr)
		}
	}
	comments := gh.Issue(n).Comments
	if !slices.ContainsFunc(comments, func(c githubtest.Comment) bool { return strings.Contains(c.Body, "slice 299: the feature file grows") }) {
		t.Fatalf("the journal has no plan with all its slices: %d comments", len(comments))
	}
}

func TestPlanSubmitWithoutAFileOrAResultFileSaysWhatIsMissing(t *testing.T) {
	t.Parallel()
	d := startDaemon(t, newDataDir(t)) //nolint:forbidigo // no project and no due timer: no loop pass decides the outcome
	_, stderr, code := d.cli(t, "plan", "submit")
	if code == 0 || !strings.Contains(stderr, "ISTARI_RESULT") {
		t.Fatalf("plan submit without --file: exit %d %q, want an error naming ISTARI_RESULT", code, stderr)
	}
}

func TestRefineAndReviewSubmitReadTheResultFileWithoutAFile(t *testing.T) {
	t.Parallel()
	d := startDaemon(t, newDataDir(t)) //nolint:forbidigo // no project and no due timer: no loop pass decides the outcome
	for _, role := range []string{"refine", "review"} {
		t.Run(role, func(t *testing.T) {
			t.Parallel()
			result := filepath.Join(t.TempDir(), "result.yaml")
			submit := func() ([]byte, error) {
				cmd := exec.Command(binary, "--config", d.config, role, "submit")
				cmd.Env = append(os.Environ(), "ISTARI_RESULT="+result)
				return cmd.CombinedOutput()
			}
			if out, err := submit(); err == nil || !strings.Contains(string(out), "write the result there first") {
				t.Fatalf("%s submit before the result file is written: %v\n%s", role, err, out)
			}
			if err := os.WriteFile(result, []byte("verdict: ok\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			out, err := submit()
			// Read and sent: the daemon answers that the result is a role's.
			if err == nil || !strings.Contains(string(out), "token_invalid") {
				t.Fatalf("%s submit from the result file: %v\n%s", role, err, out)
			}
		})
	}
}

func TestPlanSubmitReadsItsPlanFromStandardInput(t *testing.T) {
	t.Parallel()
	d := startDaemon(t, newDataDir(t)) //nolint:forbidigo // no project and no due timer: no loop pass decides the outcome
	cmd := exec.Command(binary, "--config", d.config, "plan", "submit", "--file", "-")
	cmd.Stdin = strings.NewReader("summary: s\n")
	out, err := cmd.CombinedOutput()
	// Read and sent: the daemon answers that a plan is the planner's.
	if err == nil || !strings.Contains(string(out), "token_invalid") {
		t.Fatalf("plan submit from stdin: %v\n%s", err, out)
	}
}

// waitingPlanner submits its plan in run n once the test lets it (the file
// $log.go.n), and completes only when the plan was taken.
const waitingPlanner = `#!/bin/sh
[ "$1" = "--version" ] && { echo "0.0.0 (fake)"; exit 0; }
istari=%[1]q
log=%[2]q
if [ "$ISTARI_ROLE" = planner ]; then
  n=$(( $(cat "$log.n" 2>/dev/null || echo 0) + 1 )); echo $n > "$log.n"
  while [ ! -e "$log.go.$n" ]; do sleep 0.05; done
  if "$istari" plan submit --file - >> "$log" 2>&1 <<'PLAN'
summary: Write the feature file
slices: [the feature file]
seams: [{name: feature.txt, catches: its presence, misses: its content}]
zone: [feature.txt (new)]
PLAN
  then "$istari" complete "planned" >> "$log" 2>&1; fi
fi
echo '{"type":"result","subtype":"success","is_error":false,"session_id":"s1","num_turns":1,"result":"ok","total_cost_usd":0.01,"usage":{"input_tokens":1,"output_tokens":1}}'
`

func TestAPlanSubmittedWhileGitHubRefusesForTheRateLimitCostsNoAttempt(t *testing.T) {
	t.Parallel()
	d, gh, _, log := pipelineDaemon(t, planOnlyPipeline, func(log string) string { return fmt.Sprintf(waitingPlanner, binary, log) })
	// signal lets the planner process of run n submit.
	signal := func(n int) {
		t.Helper()
		if err := os.WriteFile(fmt.Sprintf("%s.go.%d", log, n), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// The planner is another process: the test polls for its first run.
	for deadline := time.Now().Add(60 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		if _, err := os.Stat(log + ".n"); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no planner run started\ndaemon:\n%s", d.stderr)
		}
	}
	gh.SetRateLimit(0, time.Now().Add(2*time.Second))
	signal(1)
	endedRuns(t, d, log, "planner", 1)
	gh.SetRateLimit(5000, time.Now().Add(time.Hour))
	signal(2)
	yielded, completed := yieldedAndCompleted(t, endedRuns(t, d, log, "planner", 2), log)
	out, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), "tracker_unavailable") || strings.Contains(string(out), "invalid_ticket") {
		t.Errorf("the plan submitted while GitHub refuses was not answered as later:\n%s", out)
	}
	if task := showTask(t, d, completed.Task); yielded.Task != completed.Task || task.Attempts != 0 {
		t.Fatalf("the plan task is %+v, want the yielded task handed out again with no failed attempt", task)
	}
}
