package main_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sbraznikov/istari/internal/exectest"
	"github.com/sbraznikov/istari/internal/tickets"
	"github.com/sbraznikov/istari/internal/tickets/github"
	"github.com/sbraznikov/istari/internal/tickets/github/githubtest"
	"github.com/sbraznikov/istari/internal/tickets/journal"
)

// reviewAgent is a reviewer that first tries to move the ticket itself, then
// submits a report with one finding on the Spec axis.
const reviewAgent = `#!/bin/sh
[ "$1" = "--version" ] && { echo "0.0.0 (fake)"; exit 0; }
istari=%[1]q
log=%[2]q
if [ "$ISTARI_ROLE" = reviewer ]; then
  for last; do :; done
  printf '%%s\n' "$last" >> "$log"
  "$istari" ticket cancel "$ISTARI_TICKET" >> "$log" 2>&1
  "$istari" review submit --file - >> "$log" 2>&1 <<'REPORT'
standards: 0 findings
spec: 1 finding, a burst is not refused
findings:
  - {axis: spec, kind: missing, file: feature.txt, line: 1, source: ticket, quote: A burst is refused., text: nothing refuses a burst}
REPORT
  "$istari" complete "reviewed" >> "$log" 2>&1
fi
echo '{"type":"result","subtype":"success","is_error":false,"session_id":"s1","num_turns":1,"result":"ok","total_cost_usd":0.01,"usage":{"input_tokens":1,"output_tokens":1}}'
`

// reviewed is a ticket recovered in in_review, with its branch, its pull
// request and a daemon whose claude is agent.
type reviewed struct {
	d   *daemon
	gh  *githubtest.Server
	ref tickets.Ref
	pr  int
	log string
}

// newReviewed is newSteppedRecovered in in_review, stepped once more: the
// pipeline has opened the review task.
func newReviewed(t *testing.T, agent string) reviewed {
	t.Helper()
	r := newSteppedRecovered(t, agent, "in_review", nil)
	r.d.step(t, "pipeline") // the review task of the recovered ticket
	return r
}

// newSteppedRecovered is a ticket recovered in state, with its branch, its
// pull request, the fake GitHub set up by before ahead of the recover, and a
// stepped daemon whose claude is agent: its PR watch and pipeline run one
// pass per step.
func newSteppedRecovered(t *testing.T, agent, state string, before func(gh *githubtest.Server, pr int)) reviewed {
	t.Helper()
	return recoverWith(t, agent, state, "", before)
}

// recoverWith is newSteppedRecovered with extra appended to the daemon's
// config, e.g. a [defaults] table.
func recoverWith(t *testing.T, agent, state, extra string, before func(gh *githubtest.Server, pr int)) reviewed {
	t.Helper()
	return recoverIn(t, agent, state, fmt.Sprintf("[[project]]\nname = \"web\"\nrepo = %q\n", githubtest.Repo), extra, before)
}

// recoverIn is recoverWith whose config has project as its project block.
func recoverIn(t *testing.T, agent, state, project, extra string, before func(gh *githubtest.Server, pr int)) reviewed {
	t.Helper()
	server := gitServer(t)
	gh := githubtest.New(t)
	gh.SetFile("go.mod", "module x\n")
	n := gh.Seed("Add rate limits", strings.SplitN(conforming, "\n", 2)[1], "alex", "istari:"+state)
	branch := fmt.Sprintf("istari/%d/add-rate-limits", n)
	seed := filepath.Join(server, "seed")
	git(t, seed, "switch", "-q", "-c", branch)
	if err := os.WriteFile(filepath.Join(seed, "feature.txt"), []byte("the feature\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, seed, "add", ".")
	git(t, seed, "commit", "-q", "-m", "feature")
	git(t, seed, "push", "-q", "origin", branch)
	pr := gh.SeedPull(branch, "feature")
	cmd := exec.Command("git", "rev-parse", "HEAD")
	cmd.Dir = seed
	head, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	gh.SetHeadSHA(pr, strings.TrimSpace(string(head)))
	if before != nil {
		before(gh, pr)
	}
	// The journal says where the pull request is: recover watches it again.
	ref := tickets.Ref{Provider: "gh", Repo: githubtest.Repo, Number: n}
	body, err := journal.Render(journal.Entry{Kind: journal.Checkpoint, Actor: "agent:implementer-1", At: time.Now().UTC(),
		Checkpoint: &journal.CheckpointEntry{Done: "pull request opened", PR: fmt.Sprintf("https://github.com/%s/pull/%d", githubtest.Repo, pr)}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := github.New(github.Options{BaseURL: gh.URL, Token: gh.Token}).Comment(context.Background(), ref, body); err != nil {
		t.Fatal(err)
	}

	dataDir := newDataDir(t)
	log := filepath.Join(t.TempDir(), "agent.log")
	bin := t.TempDir()
	exectest.Write(t, filepath.Join(bin, "claude"), fmt.Sprintf(agent, binary, log))
	config := filepath.Join(t.TempDir(), "config.toml")
	cfg := fmt.Sprintf("[daemon]\ndata_dir = %q\n\n%s\n%s", dataDir, project, extra)
	if err := os.WriteFile(config, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	env := []string{"GITHUB_SERVER_URL=file://" + server, "PATH=" + bin + string(os.PathListSeparator) + fakeGH(t, gh.Token), "GITHUB_API_URL=" + gh.URL}
	d := startSteppedDaemon(t, dataDir, config, env...)
	d.mustCLI(t, nil, "recover")
	return reviewed{d: d, gh: gh, ref: ref, pr: pr, log: log}
}

func TestAReviewersFindingIsPublishedAndReturnsTheTicketForRework(t *testing.T) {
	t.Parallel()
	r := newReviewed(t, reviewAgent)
	d, gh, ref, pr, log := r.d, r.gh, r.ref, r.pr, r.log

	d.waitForEvents(t, ref.String(), "task.completed", 1) // the review task
	d.step(t, "pipeline")                                 // the finding returns the ticket for rework
	out, _ := os.ReadFile(log)
	var tk struct{ State string }
	d.mustCLI(t, &tk, "ticket", "show", ref.String())
	if tk.State != "in_progress" {
		t.Fatalf("the ticket is %s, want in_progress (T7)\nagent log:\n%s\ndaemon:\n%s", tk.State, out, d.stderr)
	}
	if !strings.Contains(string(out), "token_forbidden") {
		t.Fatalf("the reviewer's own transition was not refused:\n%s", out)
	}
	if !strings.Contains(string(out), "`feature.txt` (outside the plan's zone)") {
		t.Fatalf("the reviewer's brief does not list the changed file (the journal has no plan, so no zone):\n%s", out)
	}
	reviews := gh.Issue(pr).Reviews
	if len(reviews) != 1 || !strings.Contains(reviews[0].Body, "## Spec") || !strings.Contains(reviews[0].Body, "nothing refuses a burst") {
		t.Fatalf("reviews = %+v, want the report published under its axis", reviews)
	}
}

// correctingReviewer submits a report that is no YAML, then a corrected one.
const correctingReviewer = `#!/bin/sh
[ "$1" = "--version" ] && { echo "0.0.0 (fake)"; exit 0; }
istari=%[1]q
log=%[2]q
if [ "$ISTARI_ROLE" = reviewer ]; then
  printf 'standards: [unclosed\n' | "$istari" review submit --file - >> "$log" 2>&1
  "$istari" review submit --file - >> "$log" 2>&1 <<'REPORT'
standards: 0 findings
spec: 1 finding, a burst is not refused
findings:
  - {axis: spec, kind: missing, file: feature.txt, line: 1, source: ticket, quote: A burst is refused., text: nothing refuses a burst}
REPORT
  "$istari" complete "reviewed" >> "$log" 2>&1
fi
echo '{"type":"result","subtype":"success","is_error":false,"session_id":"s1","num_turns":1,"result":"ok","total_cost_usd":0.01,"usage":{"input_tokens":1,"output_tokens":1}}'
`

func TestAReportCorrectedInTheSameRunCompletesTheReview(t *testing.T) {
	t.Parallel()
	r := newReviewed(t, correctingReviewer)
	reviewers := endedReviews(t, r.d, r.log, 1)
	out, _ := os.ReadFile(r.log)
	if !strings.Contains(string(out), "yaml") {
		t.Fatalf("the first report was not refused:\n%s", out)
	}
	if reviewers[0].Reason != "completed: reviewed" {
		t.Fatalf("the reviewer run ended %q, want it completed: its refused report was corrected\nagent log:\n%s", reviewers[0].Reason, out)
	}
	// A completed task gets no second attempt: the review is not done again.
	if task := showTask(t, r.d, reviewers[0].Task); task.State != "completed" {
		t.Fatalf("the review task is %s, want completed", task.State)
	}
	entries := 0
	for _, c := range r.gh.Issue(r.ref.Number).Comments {
		if strings.Contains(c.Body, "**Review**") {
			entries++
		}
	}
	if entries != 1 || len(r.gh.Issue(r.pr).Reviews) != 1 {
		t.Fatalf("review entries = %d, pull request reviews = %d, want one of each", entries, len(r.gh.Issue(r.pr).Reviews))
	}
}

func TestAnAcceptedReportRecordsTheReviewedHeadAndTask(t *testing.T) {
	t.Parallel()
	r := newReviewed(t, cleanReviewer)
	run := endedReviews(t, r.d, r.log, 1)[0]
	var workspaces []struct{ Ticket, Dir string }
	r.d.mustCLI(t, &workspaces, "workspace", "list")
	var dir string
	for _, ws := range workspaces {
		if ws.Ticket == r.ref.String() {
			dir = ws.Dir
		}
	}
	if dir == "" {
		t.Fatal("the reviewed ticket has no worktree")
	}
	cmd := exec.Command("git", "rev-parse", "HEAD")
	cmd.Dir = dir
	head, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	var entries []struct {
		Payload struct {
			Review struct{ Head, Task string }
		}
	}
	r.d.mustCLI(t, &entries, "tail", "--ticket", r.ref.String(), "--type", "journal.review")
	if len(entries) != 1 || entries[0].Payload.Review.Head != strings.TrimSpace(string(head)) || entries[0].Payload.Review.Task != run.Task {
		t.Fatalf("review entries = %+v, want head %s and task %s", entries, head, run.Task)
	}
}

// silentReviewer completes without a report.
const silentReviewer = `#!/bin/sh
[ "$1" = "--version" ] && { echo "0.0.0 (fake)"; exit 0; }
istari=%[1]q
log=%[2]q
[ "$ISTARI_ROLE" = reviewer ] && "$istari" complete "looks fine" >> "$log" 2>&1
echo '{"type":"result","subtype":"success","is_error":false,"session_id":"s1","num_turns":1,"result":"ok","total_cost_usd":0.01,"usage":{"input_tokens":1,"output_tokens":1}}'
`

func TestAReviewerCannotCompleteWithoutAReport(t *testing.T) {
	t.Parallel()
	r := newReviewed(t, silentReviewer)
	for deadline := time.Now().Add(60 * time.Second); ; time.Sleep(200 * time.Millisecond) {
		var runs []struct{ Role, State, Reason string }
		r.d.mustCLI(t, &runs, "run", "list")
		if len(runs) > 0 && runs[0].State == "ended" {
			if !strings.Contains(runs[0].Reason, "without istari complete") {
				t.Fatalf("the run ended %q, want it failed: its complete was refused", runs[0].Reason)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no reviewer run ended after a minute: %+v\n%s", runs, r.d.stderr)
		}
	}
	out, _ := os.ReadFile(r.log)
	if !strings.Contains(string(out), "istari review submit") {
		t.Fatalf("the refusal does not say what is missing:\n%s", out)
	}
	var tk struct{ State string }
	r.d.mustCLI(t, &tk, "ticket", "show", r.ref.String())
	if tk.State != "in_review" {
		t.Fatalf("the ticket is %s, want in_review: no report, no verdict", tk.State)
	}
}

// earlyReviewAgent plays the planner and the implementer like stageAgent,
// the implementer once the test lets it (the file $log.go), and as the
// reviewer submits the report given as %[3]s and ends its run
// without istari complete, as a refused submit tells it to.
const earlyReviewAgent = `#!/bin/sh
[ "$1" = "--version" ] && { echo "0.0.0 (fake)"; exit 0; }
istari=%[1]q
log=%[2]q
echo "$ISTARI_ROLE $ISTARI_TASK" >> "$log"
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
  while [ ! -e "$log.go" ]; do sleep 0.05; done
  echo "the feature" > feature.txt
  "$istari" checkpoint "The feature file; next the pull request" >> "$log" 2>&1
  "$istari" pr open --title "Add the feature" --body-file - >> "$log" 2>&1 <<'BODY'
## Summary

The feature file.

## Evidence

- Before: none. After: feature.txt.

## Merge Danger

**Door:** two-way

**Blast Radius:** none
BODY
  "$istari" complete "implemented" --evidence - >> "$log" 2>&1 <<DATA
{"head":"$(git rev-parse HEAD)","items":{"slice:1":{"status":"done","evidence":"feature.txt"},"criterion:1":{"status":"done","evidence":"burst test"}}}
DATA
  ;;
reviewer)
  "$istari" review submit --file - >> "$log" 2>&1 <<'REPORT'
%[3]s
REPORT
  "$istari" complete "reviewed" >> "$log" 2>&1
  ;;
esac
echo '{"type":"result","subtype":"success","is_error":false,"session_id":"s1","num_turns":1,"result":"ok","total_cost_usd":0.01,"usage":{"input_tokens":1,"output_tokens":1}}'
`

// earlyReviewPipeline gives review only implement to wait for, so the review
// task is handed out while the ticket is still in_progress (as before #137).
const earlyReviewPipeline = `[checks]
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

[[stage]]
name = "review"
role = "reviewer"
needs = ["implement"]
`

// earlyReview starts a daemon on a ready ticket of a project with
// earlyReviewPipeline, whose reviewer submits report. It returns once the
// ticket is in_progress and its implementer may run.
func earlyReview(t *testing.T, report string) (d *daemon, gh *githubtest.Server, ticket int, log string) {
	t.Helper()
	d, gh, ticket, log = pipelineDaemon(t, earlyReviewPipeline, func(log string) string { return fmt.Sprintf(earlyReviewAgent, binary, log, report) })
	d.releaseImplementer(t, fmt.Sprintf("gh:%s#%d", githubtest.Repo, ticket), log)
	return d, gh, ticket, log
}

// pipelineDaemon starts a stepped daemon on a ready ticket of a project with
// pipeline, whose claude is the script agent writes for the agent log. It
// steps sync and pipeline once: the task of the first stage is open; any
// later pass is the caller's.
func pipelineDaemon(t *testing.T, pipeline string, agent func(log string) string) (d *daemon, gh *githubtest.Server, ticket int, log string) {
	t.Helper()
	return projectDaemon(t, pipeline, nil, agent)
}

// projectDaemon is pipelineDaemon for a project web of the repository of the
// fake GitHub and the sibling repositories siblings, each with the link none.
func projectDaemon(t *testing.T, pipeline string, siblings []string, agent func(log string) string) (d *daemon, gh *githubtest.Server, ticket int, log string) {
	t.Helper()
	server := gitServer(t)
	seed := filepath.Join(server, "seed")
	if err := os.MkdirAll(filepath.Join(seed, ".istari"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(seed, ".istari", "pipeline.toml"), []byte(pipeline), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, seed, "add", ".")
	git(t, seed, "commit", "-q", "-m", "pipeline")
	git(t, seed, "push", "-q", "origin", "main")
	repos := fmt.Sprintf("repo = %q\n", githubtest.Repo)
	if len(siblings) > 0 {
		repos = fmt.Sprintf("\n[[project.repos]]\nrepo = %q\nprimary = true\n", githubtest.Repo)
	}
	for _, sibling := range siblings {
		bare := filepath.Join(server, filepath.FromSlash(sibling)+".git")
		git(t, server, "init", "-q", "--bare", "-b", "main", bare)
		git(t, seed, "push", "-q", bare, "main")
		repos += fmt.Sprintf("\n[[project.repos]]\nrepo = %q\nlink = \"none\"\n", sibling)
	}

	gh = githubtest.New(t, githubtest.Siblings(siblings...))
	gh.SetFile("go.mod", "module x\n")
	gh.SetFile(".istari/pipeline.toml", pipeline) // the stages are read from the repository's main branch
	ticket = gh.Seed("Add rate limits", strings.SplitN(conforming, "\n", 2)[1], "alex")
	dataDir := newDataDir(t)
	log = filepath.Join(t.TempDir(), "agent.log")
	bin := t.TempDir()
	exectest.Write(t, filepath.Join(bin, "claude"), agent(log))
	config := filepath.Join(t.TempDir(), "config.toml")
	cfg := fmt.Sprintf("[daemon]\ndata_dir = %q\n\n[[project]]\nname = \"web\"\n%s", dataDir, repos)
	if err := os.WriteFile(config, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	d = startSteppedDaemon(t, dataDir, config, "GITHUB_SERVER_URL=file://"+server,
		"PATH="+bin+string(os.PathListSeparator)+fakeGH(t, gh.Token), "GITHUB_API_URL="+gh.URL)
	d.step(t, "sync")     // the ticket, admitted
	d.step(t, "pipeline") // the task of its first stage
	return d, gh, ticket, log
}

// agentRun is a run of any role as run list shows it.
type agentRun struct{ Role, Task, State, Reason string }

// endedReviews waits until n reviewer runs have ended and returns them.
func endedReviews(t *testing.T, d *daemon, log string, n int) []agentRun {
	t.Helper()
	return endedRuns(t, d, log, "reviewer", n)
}

// endedRuns waits until n runs of role have ended and the task of each is
// settled, and returns them. The runner records the end of a run before it
// gives back or completes the run's task and writes the events of the end
// (spec 7.2). A task is settled when it is no longer claimed, or when a later
// run of the task is running: that run holds the new claim.
func endedRuns(t *testing.T, d *daemon, log, role string, n int) []agentRun {
	t.Helper()
	for deadline := time.Now().Add(90 * time.Second); ; time.Sleep(200 * time.Millisecond) {
		var runs, ended []agentRun
		d.mustCLI(t, &runs, "run", "list")
		for _, r := range runs {
			if r.Role == role && r.State == "ended" {
				ended = append(ended, r)
			}
		}
		var unsettled []string
		if len(ended) >= n {
			for _, r := range ended {
				if showTask(t, d, r.Task).State == "claimed" && !runningTask(runs, r.Task) {
					unsettled = append(unsettled, r.Task)
				}
			}
			if len(unsettled) == 0 {
				return ended
			}
		}
		if time.Now().After(deadline) {
			out, _ := os.ReadFile(log)
			t.Fatalf("%d %s runs ended, want %d; tasks still claimed by an ended run: %v; runs: %+v\nagent log:\n%s\ndaemon:\n%s", len(ended), role, n, unsettled, runs, out, d.stderr)
		}
	}
}

// runningTask reports whether a run of the task is running.
func runningTask(runs []agentRun, task string) bool {
	return slices.ContainsFunc(runs, func(r agentRun) bool { return r.Task == task && r.State == "running" })
}

type taskView struct {
	State    string
	Attempts int
}

func showTask(t *testing.T, d *daemon, id string) taskView {
	t.Helper()
	var task taskView
	d.mustCLI(t, &task, "task", "show", id)
	return task
}

const validReport = `standards: 0 findings
spec: 0 findings
findings: []`

func TestAnEarlyReviewIsAcceptedWithoutChecks(t *testing.T) {
	t.Parallel()
	d, gh, n, log := earlyReview(t, validReport)
	runs := endedReviews(t, d, log, 1)
	out, _ := os.ReadFile(log)
	if strings.Contains(string(out), "is in_progress") {
		t.Fatalf("early review was refused:\n%s", out)
	}
	for _, r := range runs {
		if strings.HasPrefix(r.Reason, "yielded: ") {
			t.Fatalf("a reviewer run ended %q, want accepted report", r.Reason)
		}
	}
	if task := showTask(t, d, runs[0].Task); task.Attempts != 0 || task.State == "failed" {
		t.Fatalf("the review task is %s with %d attempts after refused submits, want no attempt spent", task.State, task.Attempts)
	}
	var notes int
	for _, c := range gh.Issue(n).Comments {
		if strings.Contains(c.Body, "handed out before") {
			notes++
			if !strings.Contains(c.Body, "in_progress") {
				t.Fatalf("the journal entry does not name the ticket's state:\n%s", c.Body)
			}
		}
	}
	if notes != 0 {
		t.Fatalf("early refusal notes = %d, want 0", notes)
	}
}

func TestAnEarlyCleanReportSurvivesRestartAndGreenCI(t *testing.T) {
	t.Parallel()
	d, gh, n, log := earlyReview(t, validReport)
	endedReviews(t, d, log, 1)
	ref := fmt.Sprintf("gh:%s#%d", githubtest.Repo, n)
	var reports []struct {
		Payload struct {
			Review struct{ Head string }
		}
	}
	d.mustCLI(t, &reports, "tail", "--ticket", ref, "--type", "journal.review")
	if len(reports) != 1 || reports[0].Payload.Review.Head == "" {
		t.Fatalf("reports = %+v, want one report with a head", reports)
	}
	if err := d.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	d.wait() //nolint:errcheck // wait reports the kill
	d = startSteppedDaemon(t, d.dataDir, d.config, d.cmd.Env...)
	head := reports[0].Payload.Review.Head
	gh.SetHeadSHA(gh.IssueCount(), head)
	gh.SetChecks(head, githubtest.Check{Name: "test", Status: "in_progress"})
	d.step(t, "watch")
	d.step(t, "pipeline")
	var pending struct{ State string }
	d.mustCLI(t, &pending, "ticket", "show", ref)
	if pending.State != "in_progress" {
		t.Fatalf("pending CI state = %s, want in_progress", pending.State)
	}
	gh.SetChecks(head, githubtest.Check{Name: "test", Status: "completed", Conclusion: "success"})
	d.step(t, "watch")
	d.step(t, "pipeline")
	d.step(t, "pipeline")
	var tk struct{ State string }
	d.mustCLI(t, &tk, "ticket", "show", ref)
	if tk.State != "awaiting_approval" {
		t.Fatalf("state = %s, want awaiting_approval", tk.State)
	}
	d.mustCLI(t, &reports, "tail", "--ticket", ref, "--type", "journal.review")
	if len(reports) != 1 {
		t.Fatalf("reports = %d, want 1", len(reports))
	}
}

func TestAnEarlyReportForAnUnpushedHeadIsRefused(t *testing.T) {
	t.Parallel()
	d, _, n, log := pipelineDaemon(t, earlyReviewPipeline, func(log string) string {
		agent := fmt.Sprintf(earlyReviewAgent, binary, log, validReport)
		return strings.Replace(agent, "reviewer)\n", "reviewer)\n  git commit --allow-empty -m unpushed\n", 1)
	})
	d.releaseImplementer(t, fmt.Sprintf("gh:%s#%d", githubtest.Repo, n), log)
	runs := endedReviews(t, d, log, 1)
	if runs[0].Reason == "" || !strings.Contains(runs[0].Reason, "head") {
		t.Fatalf("review reason = %q, want a head refusal", runs[0].Reason)
	}
}

func TestANewHeadAfterReviewCannotMerge(t *testing.T) {
	t.Parallel()
	d, gh, n, log := earlyReview(t, validReport)
	endedReviews(t, d, log, 1)
	ref := fmt.Sprintf("gh:%s#%d", githubtest.Repo, n)
	var reports []struct {
		Payload struct {
			Review struct{ Head string }
		}
	}
	d.mustCLI(t, &reports, "tail", "--ticket", ref, "--type", "journal.review")
	if len(reports) != 1 {
		t.Fatalf("reports = %d, want 1", len(reports))
	}
	pr := gh.IssueCount()
	gh.SetHeadSHA(pr, reports[0].Payload.Review.Head)
	gh.SetChecks(reports[0].Payload.Review.Head, githubtest.Check{Name: "test", Status: "completed", Conclusion: "success"})
	d.step(t, "watch")
	d.step(t, "pipeline")
	d.step(t, "pipeline")
	gh.SetHeadSHA(pr, "new-head")
	gh.SetChecks("new-head", githubtest.Check{Name: "test", Status: "completed", Conclusion: "success"})
	d.step(t, "watch")
	d.step(t, "pipeline")
	if gh.Issue(pr).Merged {
		t.Fatal("an obsolete report authorized merge")
	}
}

func TestANewHeadCannotUseAnEarlyCleanReport(t *testing.T) {
	t.Parallel()
	d, gh, n, log := earlyReview(t, validReport)
	endedReviews(t, d, log, 1)
	pr := gh.IssueCount()
	gh.SetHeadSHA(pr, "new-head")
	gh.SetChecks("new-head", githubtest.Check{Name: "test", Status: "completed", Conclusion: "success"})
	d.step(t, "watch")
	d.step(t, "pipeline")
	d.step(t, "pipeline")
	var tk struct{ State string }
	d.mustCLI(t, &tk, "ticket", "show", fmt.Sprintf("gh:%s#%d", githubtest.Repo, n))
	if tk.State == "awaiting_approval" {
		t.Fatal("an old-head report authorized approval")
	}
}

func TestEarlyFindingsStartReworkWithoutChecks(t *testing.T) {
	t.Parallel()
	d, _, n, log := earlyReview(t, `standards: 0 findings
spec: 1 finding
findings:
  - {axis: spec, kind: missing, file: feature.txt, line: 1, source: ticket, quote: A burst is refused., text: nothing refuses a burst}`)
	endedReviews(t, d, log, 1)
	d.step(t, "pipeline")
	var tasks []struct {
		ID string `json:"id"`
	}
	d.mustCLI(t, &tasks, "task", "list")
	for _, task := range tasks {
		if strings.Contains(task.ID, "r2_implement") {
			return
		}
	}
	t.Fatalf("ticket %d has no rework task before CI: %+v", n, tasks)
}

func TestAReviewRefusedForAYAMLErrorStillCostsAnAttempt(t *testing.T) {
	t.Parallel()
	d, _, ticket, log := earlyReview(t, "findings: [")
	runs := endedReviews(t, d, log, 1)
	if !strings.HasPrefix(runs[0].Reason, "rejected: ") {
		t.Fatalf("the reviewer run ended %q, want it rejected", runs[0].Reason)
	}
	d.waitForEvents(t, fmt.Sprintf("gh:%s#%d", githubtest.Repo, ticket), "task.failed", 1) // the run ends before its task fails
	if task := showTask(t, d, runs[0].Task); task.Attempts < 1 {
		t.Fatalf("the review task has %d attempts after a YAML error, want the failed one counted", task.Attempts)
	}
}

// replyingAgent is a reviewer that tries to reply to a finding, then submits
// one; and an implementer that replies to a finding the review does not
// have, then to the one it has.
const replyingAgent = `#!/bin/sh
[ "$1" = "--version" ] && { echo "0.0.0 (fake)"; exit 0; }
istari=%[1]q
log=%[2]q
case "$ISTARI_ROLE" in
reviewer)
  "$istari" review reply --finding 1 "a reviewer's reply" >> "$log" 2>&1
  "$istari" review submit --file - >> "$log" 2>&1 <<'REPORT'
standards: 0 findings
spec: 1 finding, a burst is not refused
findings:
  - {axis: spec, kind: missing, file: feature.txt, line: 1, source: ticket, quote: A burst is refused., text: nothing refuses a burst}
REPORT
  "$istari" complete "reviewed" >> "$log" 2>&1
  ;;
implementer)
  "$istari" review reply --finding 2 "no such finding" >> "$log" 2>&1
  "$istari" review reply --finding 1 "The proxy in front refuses a burst already." >> "$log" 2>&1
  "$istari" complete "replied" >> "$log" 2>&1
  ;;
esac
echo '{"type":"result","subtype":"success","is_error":false,"session_id":"s1","num_turns":1,"result":"ok","total_cost_usd":0.01,"usage":{"input_tokens":1,"output_tokens":1}}'
`

func TestTheImplementerRepliesToAFindingOfTheLatestReview(t *testing.T) {
	t.Parallel()
	r := newReviewed(t, replyingAgent)
	review := endedReviews(t, r.d, r.log, 1)[0].Task
	r.d.waitForEvents(t, r.ref.String(), "task.completed", 1) // the review task
	r.d.step(t, "pipeline")                                   // the finding returns the ticket for rework
	endedRuns(t, r.d, r.log, "implementer", 1)
	out, _ := os.ReadFile(r.log)
	if !strings.Contains(string(out), "token_forbidden") {
		t.Fatalf("a reviewer's reply was not refused:\n%s", out)
	}
	if !strings.Contains(string(out), "finding 2 is not in the latest review") {
		t.Fatalf("a reply to finding 2 of a review with one finding was not refused:\n%s", out)
	}
	var replies []string
	for _, c := range r.gh.Issue(r.ref.Number).Comments {
		if strings.Contains(c.Body, "**Reply**") {
			replies = append(replies, c.Body)
		}
	}
	want := "**Reply** to finding 1 of review " + review + " — agent:"
	if len(replies) == 0 || !strings.HasPrefix(replies[0], want) || !strings.Contains(replies[0], "The proxy in front refuses a burst already.") {
		t.Fatalf("reply entries = %q, want one starting %q with the text\nagent log:\n%s", replies, want, out)
	}
}

func TestCheckpointOnOpenPRRequiresPublicationBeforeReview(t *testing.T) {
	t.Parallel()
	const cfg = `[merge]
require_ci = false
[checks]
test = "true"
full = "true"
verify_red = false
`
	d, gh, n, log := pipelineDaemon(t, cfg, func(log string) string {
		script := fmt.Sprintf(earlyReviewAgent, binary, log, validReport)
		update := `  echo second > feature.txt
  "$istari" checkpoint "second; update PR" >> "$log" 2>&1
  git rev-parse HEAD > "$log.head"
  while [ ! -e "$log.watch" ]; do sleep 0.05; done
  "$istari" complete "premature" >> "$log" 2>&1 && exit 0
` + implementerOpens[strings.Index(implementerOpens, "  \"$istari\" pr open"):] + "\n  git rev-parse HEAD > \"$log.delivered\"\n"
		return strings.Replace(script, `  "$istari" complete "implemented"`, update+`  "$istari" complete "implemented"`, 1)
	})
	ref := fmt.Sprintf("gh:%s#%d", githubtest.Repo, n)
	d.releaseImplementer(t, ref, log)
	var head string
	waitFor(t, d, log, "second checkpoint", func() bool {
		b, _ := os.ReadFile(log + ".head")
		head = strings.TrimSpace(string(b))
		return len(head) == 40
	})
	pr := findPull(gh)
	gh.SetHeadSHA(pr, head)
	d.step(t, "watch")
	if err := os.WriteFile(log+".watch", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	endedRuns(t, d, log, "implementer", 1)
	delivered, err := os.ReadFile(log + ".delivered")
	if err != nil {
		t.Fatal(err)
	}
	head = strings.TrimSpace(string(delivered))
	gh.SetHeadSHA(pr, head)
	if got := d.eventTypes(t, ref, "vcs.pushed"); len(got) != 2 || gh.IssueCount() != pr {
		out, _ := os.ReadFile(log)
		t.Fatalf("want two publications on one PR, got %v: %s", got, out)
	}
	d.step(t, "watch")
	d.step(t, "pipeline")
	endedReviews(t, d, log, 1)
	d.step(t, "pipeline")
	d.step(t, "pipeline")
	var tk struct{ State string }
	d.mustCLI(t, &tk, "ticket", "show", ref)
	var reports []struct {
		Payload struct{ Review struct{ Head string } }
	}
	d.mustCLI(t, &reports, "tail", "--ticket", ref, "--type", "journal.review")
	if tk.State != "awaiting_approval" || len(reports) != 1 || reports[0].Payload.Review.Head != head {
		out, _ := os.ReadFile(log)
		t.Fatalf("state %s, reports %+v, want one review of %s before approval: %s", tk.State, reports, head, out)
	}
}

func TestRedCheckpointCannotUpdateAnExistingPullRequest(t *testing.T) {
	t.Parallel()
	const cfg = `[merge]
require_ci = false
[checks]
test = "grep feature feature.txt"
full = "true"
verify_red = false
`
	d, gh, n, log := pipelineDaemon(t, cfg, func(log string) string {
		script := fmt.Sprintf(earlyReviewAgent, binary, log, validReport)
		open := implementerOpens[strings.Index(implementerOpens, "  \"$istari\" pr open"):]
		update := `  echo broken > feature.txt
  "$istari" checkpoint "broken; fix" >> "$log" 2>&1
` + strings.Replace(open, "|| exit 0", "&& exit 0", 1) + `
  "$istari" complete "premature" >> "$log" 2>&1 && exit 0
  echo "fixed feature" > feature.txt
  "$istari" checkpoint "fixed; update" >> "$log" 2>&1
` + open + "\n"
		return strings.Replace(script, `  "$istari" complete "implemented"`, update+`  "$istari" complete "implemented"`, 1)
	})
	ref := fmt.Sprintf("gh:%s#%d", githubtest.Repo, n)
	d.releaseImplementer(t, ref, log)
	endedRuns(t, d, log, "implementer", 1)
	out, _ := os.ReadFile(log)
	if !strings.Contains(string(out), "failed checkpoint checks: test") || len(d.eventTypes(t, ref, "vcs.pushed")) != 2 || gh.IssueCount() != 2 {
		t.Fatalf("want a named failure and a successful update on the same PR: %s", out)
	}
}

func TestHeldReviewOfAnUnpublishedHeadReturnsToImplementationOnce(t *testing.T) {
	t.Parallel()
	d, gh, n, log := pipelineDaemon(t, "[merge]\nrequire_ci = false\n", func(log string) string {
		agent := fmt.Sprintf(earlyReviewAgent, binary, log, validReport)
		return strings.Replace(agent, "reviewer)\n", `reviewer)
  "$istari" ask "The tracked head differs. How do I proceed?" >> "$log" 2>&1
  exit 0
`, 1)
	})
	ref := fmt.Sprintf("gh:%s#%d", githubtest.Repo, n)
	d.releaseImplementer(t, ref, log)
	endedRuns(t, d, log, "implementer", 1)
	d.step(t, "pipeline")
	endedReviews(t, d, log, 1)
	d.mustCLI(t, nil, "pause", "--all")
	gh.SetHeadSHA(findPull(gh), strings.Repeat("b", 40))
	d.step(t, "watch")
	d.step(t, "pipeline")
	d.mustCLI(t, nil, "ticket", "answer", ref, "Update this PR and run the checks.")
	d.step(t, "pipeline")
	d.step(t, "pipeline")
	var tk struct{ State, Hold string }
	d.mustCLI(t, &tk, "ticket", "show", ref)
	var tasks []struct {
		Role, State string
		Attempts    int
	}
	d.mustCLI(t, &tasks, "task", "list")
	var ready int
	for _, task := range tasks {
		if task.Role == "implementer" && task.State == "ready" {
			ready++
		}
		if task.Role == "reviewer" && (task.Attempts != 0 || task.State == "ready") {
			t.Fatalf("unexpected reviewer task %+v", task)
		}
	}
	if tk.State != "in_progress" || tk.Hold != "" || ready != 1 || len(d.eventTypes(t, ref, "journal.review")) != 0 {
		t.Fatalf("want one implementer and no report, got %+v %+v", tk, tasks)
	}
}

func TestLiveHeadAdvanceDuringReviewSpendsNoAttempt(t *testing.T) {
	t.Parallel()
	d, gh, n, log := pipelineDaemon(t, "[merge]\nrequire_ci = false\n", func(log string) string {
		agent := fmt.Sprintf(earlyReviewAgent, binary, log, validReport)
		return strings.Replace(agent, "reviewer)\n", `reviewer)
  touch "$log.review"
  while [ ! -e "$log.submit" ]; do sleep 0.05; done
`, 1)
	})
	ref := fmt.Sprintf("gh:%s#%d", githubtest.Repo, n)
	d.releaseImplementer(t, ref, log)
	endedRuns(t, d, log, "implementer", 1)
	d.step(t, "pipeline")
	waitFor(t, d, log, "reviewer", func() bool { _, err := os.Stat(log + ".review"); return err == nil })
	d.mustCLI(t, nil, "pause", "--all")
	gh.SetHeadSHA(findPull(gh), strings.Repeat("c", 40))
	if err := os.WriteFile(log+".submit", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	run := endedReviews(t, d, log, 1)[0]
	if task := showTask(t, d, run.Task); task.Attempts != 0 || len(d.eventTypes(t, ref, "journal.review")) != 0 {
		t.Fatalf("stale review spent an attempt or recorded a report: %+v", task)
	}
	d.step(t, "pipeline")
	if taskState(t, d, ref, "implementer") != "ready" {
		t.Fatal("the new head needs an implementer")
	}
}
