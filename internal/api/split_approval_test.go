package api_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sbraznikov/istari/internal/api"
	"github.com/sbraznikov/istari/internal/core"
	"github.com/sbraznikov/istari/internal/runner"
	"github.com/sbraznikov/istari/internal/store"
	"github.com/sbraznikov/istari/internal/tickets"
	"github.com/sbraznikov/istari/internal/tickets/github"
	"github.com/sbraznikov/istari/internal/tickets/github/githubtest"
	"github.com/sbraznikov/istari/internal/tickets/journal"
	"github.com/sbraznikov/istari/internal/tickets/standard"
)

const checkedSplitBody = "## Context\n\nThe feature needs a file.\n\n## What needs to be done\n\nCreate the feature file.\n\n## Acceptance criteria\n\n- [ ] The feature file exists.\n\n## Out of scope\n\nOther files.\n\n## Dependencies\n\n- Needs: none\n\n---\n\n| Type | Size | Priority | Repository |\n|---|---|---|---|\n| feature | S | P1 | `acme/web` |\n"

// checkedSplitTracker contains the durable journal of an awaiting checked
// split, as plan.submit writes it, without a local database or live planner.
func checkedSplitTracker(t *testing.T) *githubtest.Server {
	t.Helper()
	gh := githubtest.New(t)
	gh.SetPermission("alex", "write")
	gh.Seed("Split the feature", checkedSplitBody, "alex", "istari:planning", "istari:hold:needs_input")
	tracker := github.New(github.Options{BaseURL: gh.URL, Token: gh.Token})
	ref := tickets.Ref{Provider: "gh", Repo: githubtest.Repo, Number: 1}
	split := &tickets.Plan{Repo: githubtest.Repo, Tickets: []tickets.PlanTicket{
		{Key: "base", Title: "The base", Body: checkedSplitBody, Type: "feature", Size: "S", Parent: ticketRef},
		{Key: "top", Title: "The top", Body: checkedSplitBody, Type: "feature", Size: "S", Parent: ticketRef, Needs: []string{"base"}},
	}}
	entries := []journal.Entry{
		{Kind: journal.Plan, Actor: "agent:planner-original", Plan: &journal.PlanEntry{Summary: "Split the feature", Slices: []string{"Build the base", "Build the top"}, SpecChange: "Add the feature file", Split: split, ApprovalQuestion: "original-spec", PlannerRun: "original", PlannerTask: "original-plan"}},
		{Kind: journal.Question, Actor: "agent:planner-original", ID: "original-spec", Text: journal.SpecApproval + "Add the feature file"},
	}
	for _, entry := range entries {
		entry.At = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
		body, err := journal.Render(entry)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tracker.Comment(context.Background(), ref, body); err != nil {
			t.Fatal(err)
		}
	}
	return gh
}

func recoverSplit(t *testing.T, gh *githubtest.Server, baseURL string) keyedFixture {
	t.Helper()
	s, err := store.Open(filepath.Join(t.TempDir(), "istari.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	tracker := github.New(github.Options{BaseURL: baseURL, Token: gh.Token})
	srv := api.NewServer(s, api.ServerOptions{Tracker: tracker, Repos: []tickets.SyncRepo{{Repo: githubtest.Repo, Project: "web"}}, Standards: standard.ForTracker{Tracker: tracker}, Workspaces: runner.WorkspaceOptions{DataDir: t.TempDir(), Server: "file://" + t.TempDir()}, Stepped: true})
	f := keyedFixture{srv: srv, store: s, tickets: core.NewTickets(s, core.TicketOptions{}), tasks: core.NewTasks(s, core.TaskOptions{}), journal: journal.New(tracker, s, nil), ref: tickets.Ref{Provider: "gh", Repo: githubtest.Repo, Number: 1}}
	f.do(t, "recover", "", api.ActorRequest{Actor: human})
	return f
}

func TestRecoverResumesAfterAChildExistsBeforeItsLinkWasWritten(t *testing.T) {
	t.Parallel()
	gh := checkedSplitTracker(t)
	target, err := url.Parse(gh.URL)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	var fail atomic.Bool
	fail.Store(true)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fail.Load() && r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/sub_issues") {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	f := recoverSplit(t, gh, server.URL)
	if err := f.call("ticket.answer", "approve", api.TicketAnswerRequest{Actor: human, Ref: ticketRef, Text: "approved"}); err == nil {
		t.Fatal("approval = success, want tracker link failure")
	}
	if gh.IssueCount() != 2 || gh.Issue(2).State != "open" {
		t.Fatalf("tracker tickets = %d, first child state = %s, want one retained child", gh.IssueCount(), gh.Issue(2).State)
	}
	fail.Store(false)
	again := recoverSplit(t, gh, server.URL)
	var response map[string]any
	if err := again.callHTTP("step", "", map[string]string{"loop": "pipeline"}, &response); err != nil {
		t.Fatal(err)
	}
	assertRecoveredSplit(t, again, gh)
	again.do(t, "recover", "", api.ActorRequest{Actor: human})
	if err := again.callHTTP("step", "", map[string]string{"loop": "pipeline"}, &response); err != nil {
		t.Fatal(err)
	}
	assertRecoveredSplit(t, again, gh)
}

func TestCancelStopsAnInterruptedSplitBeforeTrackerSync(t *testing.T) {
	t.Parallel()
	gh := checkedSplitTracker(t)
	target, err := url.Parse(gh.URL)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	var fail atomic.Bool
	fail.Store(true)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fail.Load() && r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/sub_issues") {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	f := recoverSplit(t, gh, server.URL)
	if err := f.call("ticket.answer", "approve", api.TicketAnswerRequest{Actor: human, Ref: ticketRef, Text: "approved"}); err == nil {
		t.Fatal("approval = success, want tracker link failure")
	}
	if gh.IssueCount() != 2 {
		t.Fatalf("tracker tickets = %d, want parent and first child", gh.IssueCount())
	}
	f.do(t, "ticket.fire", "cancel", api.TicketFireRequest{Actor: human, Ref: ticketRef, Trigger: "cancel"})
	fail.Store(false)
	for range 2 {
		var response map[string]any
		if err := f.callHTTP("step", "", map[string]string{"loop": "pipeline"}, &response); err != nil {
			t.Fatal(err)
		}
	}
	if gh.IssueCount() != 2 || len(gh.SubIssues(1)) != 0 {
		t.Fatalf("tracker tickets = %d, links = %v, want two tickets and no links", gh.IssueCount(), gh.SubIssues(1))
	}
	parent, err := f.tickets.Get(context.Background(), ticketRef)
	if err != nil {
		t.Fatal(err)
	}
	if parent.State != core.TicketCanceled || parent.Hold != "" {
		t.Fatalf("parent = %+v, want canceled without a hold", parent)
	}
}

func assertRecoveredSplit(t *testing.T, f keyedFixture, gh *githubtest.Server) {
	t.Helper()
	if gh.IssueCount() != 3 || len(gh.SubIssues(1)) != 2 {
		t.Fatalf("tracker tickets = %d, children = %v, want three tickets and two children", gh.IssueCount(), gh.SubIssues(1))
	}
	parent, err := f.tickets.Get(context.Background(), ticketRef)
	if err != nil {
		t.Fatal(err)
	}
	if parent.State != core.TicketInProgress || parent.Hold != "" || len(parent.Children) != 2 {
		t.Fatalf("parent = %+v, want completed T5", parent)
	}
	if !strings.Contains(gh.Issue(3).Body, "- Needs: #2") || !strings.Contains(gh.Issue(2).Body, "- Parent: #1") {
		t.Fatalf("child bodies = %s\n%s, want needs and parent links", gh.Issue(2).Body, gh.Issue(3).Body)
	}
	tasks, err := f.tasks.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, task := range tasks {
		if task.Ticket == ticketRef && task.State != core.TaskCompleted && task.State != core.TaskCanceled {
			t.Errorf("parent task = %+v, want ended", task)
		}
	}
}

func TestRecoverRetainsAnAwaitingSplitAndRepeatedRecoveryCreatesNoChildren(t *testing.T) {
	t.Parallel()
	gh := checkedSplitTracker(t)
	f := recoverSplit(t, gh, gh.URL)
	f.do(t, "recover", "", api.ActorRequest{Actor: human})
	if gh.IssueCount() != 1 || f.hold(t) != "needs_input" {
		t.Fatalf("tickets = %d, hold = %s, want only the held parent", gh.IssueCount(), f.hold(t))
	}
	f.do(t, "ticket.answer", "approve", api.TicketAnswerRequest{Actor: human, Ref: ticketRef, Text: "approved"})
	assertRecoveredSplit(t, f, gh)
	var report tickets.SyncReport
	if err := f.callHTTP("sync.run", "", api.Empty{}, &report); err != nil {
		t.Fatal(err)
	}
	again := recoverSplit(t, gh, gh.URL)
	again.do(t, "recover", "", api.ActorRequest{Actor: human})
	assertRecoveredSplit(t, again, gh)
}

func TestATrustedApprovalWaitsForOtherQuestionsAndUnholdFinishesTheSplit(t *testing.T) {
	t.Parallel()
	gh := checkedSplitTracker(t)
	f := recoverSplit(t, gh, gh.URL)
	if err := f.journal.Append(context.Background(), f.ref, journal.Entry{Kind: journal.Question, Actor: "agent:planner-original", ID: "release", Text: "Which release?"}); err != nil {
		t.Fatal(err)
	}
	gh.HumanComment(1, "alex", "original-spec approved")
	var report tickets.SyncReport
	if err := f.callHTTP("sync.run", "", api.Empty{}, &report); err != nil {
		t.Fatal(err)
	}
	if gh.IssueCount() != 1 || f.hold(t) != "needs_input" {
		t.Fatalf("tickets = %d, hold = %s, want only the held parent", gh.IssueCount(), f.hold(t))
	}
	gh.FailComments(`"split_refs"`, 4, http.StatusBadGateway)
	if err := f.call("ticket.answer", "release-answer", api.TicketAnswerRequest{Actor: human, Ref: ticketRef, Question: "release", Text: "December"}); err == nil {
		t.Fatal("answer = success, want interrupted progress write")
	}
	gh.FailComments(`"split_refs"`, 0, http.StatusBadGateway)
	f.do(t, "ticket.unhold_budget", "unhold", api.TicketUnholdBudgetRequest{Actor: human, Ref: ticketRef})
	assertRecoveredSplit(t, f, gh)
}

func TestRecoverFinishesARejectionBeforeItsReplanTasksExisted(t *testing.T) {
	t.Parallel()
	gh := checkedSplitTracker(t)
	f := recoverSplit(t, gh, gh.URL)
	entries, err := f.journal.Stored(context.Background(), f.ref)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.journal.Append(context.Background(), f.ref, journal.Entry{Kind: journal.Answer, Actor: human, ID: "original-spec", Rejected: true, Text: "Keep the old rule"}); err != nil {
		t.Fatal(err)
	}
	entry := entries[0]
	entry.At = time.Time{}
	entry.Plan.SplitDone = true
	if err := f.journal.Append(context.Background(), f.ref, entry); err != nil {
		t.Fatal(err)
	}
	again := recoverSplit(t, gh, gh.URL)
	var response map[string]any
	if err := again.callHTTP("step", "", map[string]string{"loop": "pipeline"}, &response); err != nil {
		t.Fatal(err)
	}
	tasks, err := again.tasks.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	planners := 0
	for _, task := range tasks {
		if task.Role == "planner" && task.State == core.TaskReady {
			planners++
		}
	}
	if planners != 1 || again.hold(t) != "" || gh.IssueCount() != 1 {
		t.Fatalf("planners = %d, hold = %s, tracker tickets = %d, want one replan without children or hold", planners, again.hold(t), gh.IssueCount())
	}
}
