package main_test

import (
	"fmt"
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
