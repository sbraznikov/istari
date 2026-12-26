package main_test

import (
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/sbraznikov/istari/internal/tickets/github/githubtest"
	"github.com/sbraznikov/istari/internal/tickets/journal"
)

func splitSpecAgent(log string) string {
	body := strings.SplitN(strings.SplitN(conforming, "\n", 2)[1], "\n---", 2)[0]
	body = strings.ReplaceAll(body, "`go.mod`", "`feature.txt` (new)")
	body = strings.ReplaceAll(strings.TrimSpace(body), "\n", "\n        ")
	split := "split:\n  tickets:\n"
	for _, key := range []string{"base", "top"} {
		needs := ""
		if key == "top" {
			needs = "      needs: [base]\n"
		}
		split += fmt.Sprintf("    - key: %s\n      title: The %s\n      type: feature\n      size: S\n%s      body: |\n        %s\n", key, key, needs, body)
	}
	agent := fmt.Sprintf(specPlanner, binary, log)
	return strings.Replace(agent, "\nPLAN\n", "\n"+split+"PLAN\n", 1)
}

func restartSplitDaemon(t *testing.T, d *daemon) *daemon {
	t.Helper()
	if err := d.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := d.wait(); err == nil {
		t.Fatal("daemon exit = success, want killed")
	}
	return startSteppedDaemon(t, d.dataDir, d.config, d.cmd.Env...)
}

func TestAReopenedTicketStartsPlanningAfterAnUnansweredSplit(t *testing.T) {
	t.Parallel()
	d, gh, n, log := pipelineDaemon(t, planImplementPipeline, func(log string) string {
		return strings.Replace(splitSpecAgent(log), `"$istari" complete "no new plan"`, `case "$*" in
    *December*) "$istari" complete "no new plan" ;;
    *) "$istari" ask "Which release?" ;;
    esac`, 1)
	})
	plan := endedRuns(t, d, log, "planner", 1)[0]
	ref := fmt.Sprintf("gh:%s#%d", githubtest.Repo, n)
	d.waitForEvents(t, ref, "task.completed", 1)
	if err := os.WriteFile(log+".no-plan", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	d.mustCLI(t, nil, "ticket", "cancel", ref)
	d.mustCLI(t, nil, "ticket", "reopen", ref)
	d.step(t, "sync")
	d.step(t, "pipeline")
	d.step(t, "pipeline")
	var parent struct{ State, Hold string }
	d.mustCLI(t, &parent, "ticket", "show", ref)
	var tasks []struct{ ID, Ticket, Role, State string }
	d.mustCLI(t, &tasks, "task", "list")
	planners := 0
	for _, task := range tasks {
		if task.Ticket == ref && task.Role == "planner" && task.ID != plan.Task {
			planners++
		}
	}
	if parent.State != "planning" || planners != 1 || gh.IssueCount() != 1 {
		t.Fatalf("parent = %+v, new planners = %d, tracker tickets = %d, want planning with one new planner and no children", parent, planners, gh.IssueCount())
	}
	endedRuns(t, d, log, "planner", 2)
	d.mustCLI(t, &parent, "ticket", "show", ref)
	if parent.Hold != "needs_input" {
		t.Fatalf("parent hold = %q, want needs_input for the new question", parent.Hold)
	}
	d.mustCLI(t, nil, "ticket", "answer", ref, "approved")
	d.mustCLI(t, nil, "ticket", "answer", ref, "December")
	d.step(t, "pipeline")
	d.step(t, "pipeline")
	parent.Hold = ""
	d.mustCLI(t, &parent, "ticket", "show", ref)
	if parent.State != "planning" || parent.Hold != "" || gh.IssueCount() != 1 {
		t.Fatalf("parent = %+v, tracker tickets = %d, want planning without a hold or children", parent, gh.IssueCount())
	}
}

func TestARestartFinishesAnApprovedSplitWithoutRepeatingItsChildren(t *testing.T) {
	t.Parallel()
	d, gh, n, log := pipelineDaemon(t, planImplementPipeline, splitSpecAgent)
	endedRuns(t, d, log, "planner", 1)
	ref := fmt.Sprintf("gh:%s#%d", githubtest.Repo, n)
	d.waitForEvents(t, ref, "task.completed", 1)
	d = restartSplitDaemon(t, d)
	// The answer and children exist, but the final plan journal write fails.
	gh.FailComments(`"split_done":true`, 4, http.StatusBadGateway)
	if _, _, code := d.cli(t, "ticket", "answer", ref, "approved", "--idempotency-key", "approve-split"); code == 0 {
		t.Fatal("approval exit = success, want tracker failure")
	}
	gh.FailComments(`"split_done":true`, 0, http.StatusBadGateway)
	if gh.IssueCount() != 3 {
		t.Fatalf("tracker tickets = %d, want parent and two children", gh.IssueCount())
	}
	d = restartSplitDaemon(t, d)
	d.mustCLI(t, nil, "ticket", "answer", ref, "approved", "--idempotency-key", "approve-split")
	d.step(t, "pipeline")
	d.step(t, "pipeline")
	if gh.IssueCount() != 3 || len(gh.SubIssues(n)) != 2 {
		t.Fatalf("tracker tickets after restart = %d, want the same three", gh.IssueCount())
	}
	var recorded *journal.PlanEntry
	for _, comment := range gh.Issue(n).Comments {
		entry, ok, err := journal.Parse(comment.Body)
		if err != nil {
			t.Fatal(err)
		}
		if ok && entry.Kind == journal.Plan {
			recorded = entry.Plan
		}
	}
	if recorded == nil || !recorded.SplitDone {
		t.Fatalf("restored plan = %+v, want the split completed", recorded)
	}
}

func TestASplitWithASpecChangeWaitsForApprovalBeforeCreatingChildren(t *testing.T) {
	t.Parallel()
	d, gh, n, log := pipelineDaemon(t, planImplementPipeline, splitSpecAgent)
	plan := endedRuns(t, d, log, "planner", 1)[0]
	if task := showTask(t, d, plan.Task); task.State != "completed" {
		output, err := os.ReadFile(log)
		if err != nil {
			t.Fatal(err)
		}
		t.Fatalf("plan task = %+v, run = %+v\n%s", task, plan, output)
	}
	ref := fmt.Sprintf("gh:%s#%d", githubtest.Repo, n)
	d.waitForEvents(t, ref, "task.completed", 1)
	d.step(t, "pipeline")
	d.step(t, "pipeline")
	var tk struct{ State, Hold string }
	d.mustCLI(t, &tk, "ticket", "show", ref)
	if tk.State != "planning" || tk.Hold != "needs_input" {
		t.Fatalf("parent = %+v, want planning with needs_input", tk)
	}
	if gh.IssueCount() != 1 {
		t.Fatalf("tracker tickets = %d, want only the parent", gh.IssueCount())
	}
	if task := showTask(t, d, plan.Task); task.State != "completed" || task.Attempts != 0 {
		t.Fatalf("plan task = %+v, want completed with zero attempts", task)
	}
	questions := 0
	var recorded *journal.PlanEntry
	var questionID string
	for _, c := range gh.Issue(n).Comments {
		e, ok, err := journal.Parse(c.Body)
		if err != nil {
			t.Fatal(err)
		}
		if ok && e.Kind == journal.Question {
			questions++
			questionID = e.ID
		}
		if ok && e.Kind == journal.Plan {
			recorded = e.Plan
		}
	}
	if questions != 1 {
		t.Fatalf("approval questions = %d, want 1", questions)
	}
	if recorded == nil || recorded.Split == nil || len(recorded.Split.Tickets) != 2 {
		t.Fatalf("recorded plan = %+v, want the complete pending split", recorded)
	}
	if recorded.ApprovalQuestion != questionID || recorded.PlannerRun == "" || recorded.PlannerTask != plan.Task {
		t.Fatalf("approval identity = %+v, want question %s and task %s", recorded, questionID, plan.Task)
	}
	for i, child := range recorded.Split.Tickets {
		if child.Parent != ref || child.Type != "feature" || child.Size != "S" || !strings.Contains(child.Body, "| feature | S | P1 |") {
			t.Errorf("stored child %d = %+v, want checked metadata and parent %s", i, child, ref)
		}
	}
	if needs := recorded.Split.Tickets[1].Needs; len(needs) != 1 || needs[0] != "base" {
		t.Errorf("stored needs = %v, want [base]", needs)
	}
	var runs []agentRun
	d.mustCLI(t, &runs, "run", "list")
	if len(runs) != 1 || runs[0].Role != "planner" {
		t.Fatalf("runs = %+v, want only the parent planner", runs)
	}
}

func TestApprovingASplitCreatesItsChildrenAndEndsParentTasks(t *testing.T) {
	t.Parallel()
	d, gh, n, log := pipelineDaemon(t, planImplementPipeline, splitSpecAgent)
	plan := endedRuns(t, d, log, "planner", 1)[0]
	ref := fmt.Sprintf("gh:%s#%d", githubtest.Repo, n)
	d.waitForEvents(t, ref, "task.completed", 1)
	d.mustCLI(t, nil, "ticket", "answer", ref, "approved")
	children := gh.SubIssues(n)
	if len(children) != 2 {
		t.Fatalf("children = %v, want two after approval", children)
	}
	var parent struct {
		State, Hold string
		Children    []string
	}
	d.mustCLI(t, &parent, "ticket", "show", ref)
	if parent.State != "in_progress" || parent.Hold != "" {
		t.Fatalf("parent = %+v, want in_progress without a hold", parent)
	}
	if len(parent.Children) != 2 {
		t.Fatalf("parent children = %v, want two", parent.Children)
	}
	for i, child := range parent.Children {
		body := gh.Issue(i + 2).Body
		if !strings.Contains(body, "| feature | S | P1 | `acme/web` |") || !strings.Contains(body, fmt.Sprintf("- Parent: #%d", n)) {
			t.Errorf("child %s body = %s, want inherited metadata and parent", child, body)
		}
		if i == 1 && !strings.Contains(body, "- Needs: #2") {
			t.Errorf("child needs in %s, want #2", body)
		}
	}
	d.step(t, "pipeline")
	d.step(t, "pipeline")
	var tasks []struct{ ID, Ticket, State string }
	d.mustCLI(t, &tasks, "task", "list")
	for _, task := range tasks {
		if task.Ticket == ref && task.State != "completed" && task.State != "canceled" {
			t.Errorf("parent task = %+v, want ended", task)
		}
	}
	if task := showTask(t, d, plan.Task); task.State != "completed" || task.Attempts != 0 {
		t.Errorf("plan task = %+v, want completed without attempts", task)
	}
	var runs []agentRun
	d.mustCLI(t, &runs, "run", "list")
	for _, run := range runs {
		if run.Role == "implementer" && strings.HasPrefix(run.Task, strings.TrimSuffix(plan.Task, "plan")) {
			t.Errorf("parent implementer = %+v, want none", run)
		}
	}
}

func TestRejectingASplitEndsItsPendingPlanAndStartsAReplan(t *testing.T) {
	t.Parallel()
	d, gh, n, log := pipelineDaemon(t, planImplementPipeline, splitSpecAgent)
	plan := endedRuns(t, d, log, "planner", 1)[0]
	ref := fmt.Sprintf("gh:%s#%d", githubtest.Repo, n)
	d.waitForEvents(t, ref, "task.completed", 1)
	if err := os.WriteFile(log+".no-plan", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	d.mustCLI(t, nil, "ticket", "answer", ref, "--reject", "Keep the existing feature file rule")
	var recorded *journal.PlanEntry
	for _, comment := range gh.Issue(n).Comments {
		entry, ok, err := journal.Parse(comment.Body)
		if err != nil {
			t.Fatal(err)
		}
		if ok && entry.Kind == journal.Plan {
			recorded = entry.Plan
		}
	}
	if recorded == nil || !recorded.SplitDone {
		t.Fatalf("rejected plan = %+v, want the pending split ended", recorded)
	}
	var parent struct{ State, Hold string }
	d.mustCLI(t, &parent, "ticket", "show", ref)
	if parent.State != "planning" || parent.Hold != "" {
		t.Fatalf("parent = %+v, want planning without a hold", parent)
	}
	d.step(t, "pipeline")
	runs := endedRuns(t, d, log, "planner", 2)
	var replanned bool
	for _, run := range runs {
		if strings.HasSuffix(run.Task, "_r2p_plan") {
			replanned = true
			if task := showTask(t, d, run.Task); task.Attempts != 0 {
				t.Errorf("replan task = %+v, want zero attempts", task)
			}
		}
	}
	if !replanned || gh.IssueCount() != 1 {
		t.Fatalf("replan = %v, tracker tickets = %d, want replan and only the parent", replanned, gh.IssueCount())
	}
	if task := showTask(t, d, plan.Task); task.State != "completed" || task.Attempts != 0 {
		t.Errorf("original plan task = %+v, want completed without attempts", task)
	}
	output, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(output), "Keep the existing feature file rule") || !strings.Contains(string(output), "SPEC-TEXT") {
		t.Fatalf("planner brief = %s, want rejected text and reason", output)
	}
}

func TestPlansWithOneFeatureRetainTheirSubmissionBehavior(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, state, hold string
		children          int
		agent             func(string) string
	}{
		{"split only", "in_progress", "", 2, func(log string) string {
			return strings.Replace(splitSpecAgent(log), "spec_change: |\n  SPEC-TEXT: 4.3 says a feature file exists.\n", "", 1)
		}},
		{"blank spec change", "in_progress", "", 2, func(log string) string {
			return strings.Replace(splitSpecAgent(log), "spec_change: |\n  SPEC-TEXT: 4.3 says a feature file exists.\n", "spec_change: '  '\n", 1)
		}},
		{"spec change only", "planning", "needs_input", 0, func(log string) string { return fmt.Sprintf(specPlanner, binary, log) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d, gh, n, log := pipelineDaemon(t, planImplementPipeline, tc.agent)
			endedRuns(t, d, log, "planner", 1)
			ref := fmt.Sprintf("gh:%s#%d", githubtest.Repo, n)
			d.waitForEvents(t, ref, "task.completed", 1)
			var parent struct{ State, Hold string }
			d.mustCLI(t, &parent, "ticket", "show", ref)
			if parent.State != tc.state || parent.Hold != tc.hold || len(gh.SubIssues(n)) != tc.children {
				t.Fatalf("parent = %+v, children = %v, want %s/%s and %d children", parent, gh.SubIssues(n), tc.state, tc.hold, tc.children)
			}
		})
	}
}
