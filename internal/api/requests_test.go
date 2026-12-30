package api_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sbraznikov/istari/internal/api"
	"github.com/sbraznikov/istari/internal/core"
	"github.com/sbraznikov/istari/internal/runner"
	"github.com/sbraznikov/istari/internal/tickets"
	"github.com/sbraznikov/istari/internal/tickets/github"
	"github.com/sbraznikov/istari/internal/tickets/github/githubtest"
	"github.com/sbraznikov/istari/internal/tickets/journal"
)

func requestFixture(t *testing.T) (*directReviewFixture, core.Lease) {
	t.Helper()
	return requestWithCheck(t, "")
}

func requestWithCheck(t *testing.T, extra string) (*directReviewFixture, core.Lease) {
	t.Helper()
	ctx := context.Background()
	f := &directReviewFixture{store: withRuns(t), root: t.TempDir(), gh: githubtest.New(t)}
	cfg := `[requests]
owner="alex"
coordinator="sam"
language="ru"
go_format=true
[checks.format]
run='test -z "$(gofmt -l .)"'
at=["checkpoint"]
` + extra
	remote := filepath.Join(f.root, "remote.git")
	f.git(t, f.root, "init", "--bare", "-b", "main", remote)
	f.git(t, f.root, "clone", remote, "seed")
	f.dir = filepath.Join(f.root, "seed")
	if err := os.MkdirAll(filepath.Join(f.dir, ".istari"), 0755); err != nil {
		t.Fatal(err)
	}
	f.write(t, ".istari/pipeline.toml", cfg)
	f.git(t, f.dir, "add", ".")
	f.git(t, f.dir, "commit", "-m", "policy")
	f.git(t, f.dir, "push", "origin", "main")
	f.gh.Seed("Request", checkedSplitBody, "alex", "istari:in_progress")
	f.gh.SetFile(".istari/pipeline.toml", cfg)
	f.gh.SetPermission("sam", "write")
	f.tracker = github.New(github.Options{BaseURL: f.gh.URL, Token: f.gh.Token})
	f.ref = tickets.Ref{Provider: "gh", Repo: "acme/web", Number: 1}
	f.journal = journal.New(f.tracker, f.store, nil)
	f.wsOpts = runner.WorkspaceOptions{DataDir: t.TempDir(), Remote: func(string) string { return remote }}
	tk, err := core.NewTickets(f.store, core.TicketOptions{}).Recover(ctx, "system", core.NewTicket{Ref: ticketRef, Project: "web", Title: "Request"}, core.TicketInProgress, "")
	if err != nil {
		t.Fatal(err)
	}
	ws, err := runner.NewWorkspaces(f.store, f.wsOpts).Ensure(ctx, tk)
	if err != nil {
		t.Fatal(err)
	}
	f.dir = ws.Dir
	f.restartRequests(t)
	return f, f.addRun(t, "run", directTask("implement"), "implementer", "implementer-1", "token", nil, nil)
}

func (f *directReviewFixture) restartRequests(t *testing.T) {
	if f.srv != nil {
		f.srv.Close()
	}
	f.srv = api.NewServer(f.store, api.ServerOptions{Tracker: f.tracker, Workspaces: f.wsOpts, Stepped: true, Repos: []tickets.SyncRepo{{Repo: "acme/web", Project: "web"}}})
	t.Cleanup(f.srv.Close)
}

func TestAddressedRequestsRetainTheRecipientAndRefuseReports(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"technical", "owner", "unavailable"} {
		t.Run(kind, func(t *testing.T) {
			f, _ := requestFixture(t)
			r := api.AskRequest{Actor: "agent:implementer-1", Kind: kind, Question: "Отчёт о работе", Context: "Сборка остановилась"}
			if code, _ := f.call(t, "ask", "token", r); code == 200 {
				t.Fatal("accepted report")
			}
			tk, err := f.srv.Tickets().Get(context.Background(), ticketRef)
			if err != nil || tk.Hold != "" {
				t.Fatal(tk.Hold, err)
			}
			r.Question = "Как продолжить?"
			want := "sam"
			if kind == "owner" {
				if code, _ := f.call(t, "ask", "token", r); code == 200 {
					t.Fatal("accepted missing options")
				}
				r.Options = []string{"Исправить | Срок изменится", "Отложить | Срок сохранится"}
				r.Recommend = 1
				r.Reason = "Сборка нужна"
				want = "alex"
			}
			if kind == "unavailable" {
				f.gh.SetPermission("sam", "read")
				r.Kind = "technical"
				want = "alex"
			}
			code, body := f.call(t, "ask", "token", r)
			var q journal.Entry
			if code != 200 || json.Unmarshal([]byte(body), &q) != nil || q.Recipient != want {
				t.Fatal(code, body)
			}
			f.restartRequests(t)
			a := api.TicketAnswerRequest{Actor: "human:other", Ref: ticketRef, Question: q.ID, Text: "Сначала проверьте сборку.\n\n> Как продолжить?\n\nПовторите проверку."}
			if code, _ := f.call(t, "ticket.answer", "", a); code == 200 {
				t.Fatal("wrong recipient")
			}
			a.Actor = "human:" + want
			if code, body := f.call(t, "ticket.answer", "", a); code != 200 {
				t.Fatal(code, body)
			}
			entries, err := f.journal.Stored(context.Background(), f.ref)
			if err != nil {
				t.Fatal(err)
			}
			last := entries[len(entries)-1]
			if last.Text != a.Text || last.Actor != a.Actor || last.ID != q.ID {
				t.Fatal(last)
			}
		})
	}
}

func TestDaemonRepairsOnlyTheFormatQuestionOnce(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f, lease := requestFixture(t)
	f.write(t, "test.go", "package example\nfunc  foo( ){}\n")
	if code, body := f.call(t, "checkpoint", "token", api.CheckpointRequest{Actor: "agent:implementer-1", Message: "partial; tests"}); code != 200 || !strings.Contains(body, "red") {
		t.Fatal(code, body)
	}
	if code, body := f.call(t, "ask", "token", api.AskRequest{Actor: "agent:implementer-1", Kind: "format", Question: "Как исправить формат?", Context: "format failed"}); code != 200 {
		t.Fatal(code, body)
	}
	if err := f.journal.Append(ctx, f.ref, journal.Entry{Kind: journal.Question, Actor: "system", Text: "Another decision?", ID: "other"}); err != nil {
		t.Fatal(err)
	}
	if err := runner.NewRuns(f.store, f.srv.Tasks(), nil).EndLeftRunning(ctx, "yield"); err != nil {
		t.Fatal(err)
	}
	if err := f.srv.Tasks().Release(ctx, lease); err != nil {
		t.Fatal(err)
	}
	f.step(t)
	f.restartRequests(t)
	f.step(t)
	data, err := os.ReadFile(filepath.Join(f.dir, "test.go"))
	if err != nil || !strings.Contains(string(data), "func foo() {}") {
		t.Fatalf("%q %v", data, err)
	}
	entries, err := f.journal.Stored(ctx, f.ref)
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, e := range entries {
		if e.Kind == journal.Answer {
			count++
		}
	}
	if count != 1 || len(journal.Summarize(entries).OpenQuestions) != 1 {
		t.Fatal(count, journal.Summarize(entries))
	}
}

func TestRequestWaitsForAnExistingHardNeedWithoutAnOwnerQuestion(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f, _ := requestFixture(t)
	dep := "gh:acme/web#2"
	r := api.AskRequest{Actor: "agent:implementer-1", Kind: "dependency", Dependency: dep, Question: "Ожидание"}
	if code, _ := f.call(t, "ask", "token", r); code == 200 {
		t.Fatal("accepted nonexistent dependency")
	}
	k := f.srv.Tickets()
	if _, err := k.Recover(ctx, "system", core.NewTicket{Ref: dep, Project: "web", Title: "Prerequisite"}, core.TicketAwaitingApproval, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := k.SetNeeds(ctx, "system", ticketRef, []string{dep}, nil); err != nil {
		t.Fatal(err)
	}
	if code, body := f.call(t, "ask", "token", r); code != 200 {
		t.Fatal(code, body)
	}
	tk, err := k.Get(ctx, ticketRef)
	if err != nil || tk.Hold != "waiting_dependency" {
		t.Fatal(tk.Hold, err)
	}
	if _, err := k.Fire(ctx, "system", dep, "merged"); err != nil {
		t.Fatal(err)
	}
	f.step(t)
	tk, err = k.Get(ctx, ticketRef)
	if err != nil || tk.Hold != "" {
		t.Fatal(tk.Hold, err)
	}
	if len(f.journalAPI(t).WorkState.OpenQuestions) != 0 {
		t.Fatal("unexpected question")
	}
}

func TestFormatRecoveryResumesAnUnpausedTaskWithoutAnotherAttempt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f, lease := requestFixture(t)
	dep := "gh:acme/web#2"
	if _, err := f.srv.Tickets().Recover(ctx, "system", core.NewTicket{Ref: dep, Project: "web", Title: "Publication prerequisite"}, core.TicketInProgress, "paused"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.srv.Tickets().SetNeeds(ctx, "system", ticketRef, []string{dep}, []string{dep}); err != nil {
		t.Fatal(err)
	}
	f.write(t, "example.go", "package example\nfunc  foo( ){}\n")
	if code, body := f.call(t, "checkpoint", "token", api.CheckpointRequest{Actor: "agent:implementer-1", Message: "partial; tests"}); code != 200 {
		t.Fatal(code, body)
	}
	r := api.AskRequest{Actor: "agent:implementer-1", Kind: "format", Question: "Как исправить формат?", Context: "format failed"}
	for range 2 {
		if code, body := f.call(t, "ask", "token", r); code != 200 {
			t.Fatal(code, body)
		}
	}
	if err := runner.NewRuns(f.store, f.srv.Tasks(), nil).EndLeftRunning(ctx, "yield"); err != nil {
		t.Fatal(err)
	}
	if err := f.srv.Tasks().Release(ctx, lease); err != nil {
		t.Fatal(err)
	}
	if err := f.srv.Tasks().Pause(ctx, human, "web"); err != nil {
		t.Fatal(err)
	}
	f.step(t)
	if got := len(f.journalAPI(t).WorkState.OpenQuestions); got != 1 {
		t.Fatal(got)
	}
	if err := f.srv.Tasks().Resume(ctx, human, "web"); err != nil {
		t.Fatal(err)
	}
	f.step(t)
	tk, err := f.srv.Tickets().Get(ctx, ticketRef)
	if err != nil || tk.Hold != "" {
		t.Fatal(tk.Hold, err)
	}
	task, err := f.srv.Tasks().Get(ctx, lease.Task)
	if err != nil || task.State != core.TaskReady {
		t.Fatal(task, err)
	}
	if len(f.journalAPI(t).WorkState.OpenQuestions) != 0 {
		t.Fatal("format question still open")
	}
}

func TestCheckpointRoutesMissingToolsToTheTechnicalCoordinator(t *testing.T) {
	t.Parallel()
	f, _ := requestWithCheck(t, "\n[checks.lint]\nrun='istari-absent-tool-123'\nat=['checkpoint']\n")
	if code, body := f.call(t, "checkpoint", "token", api.CheckpointRequest{Actor: "agent:implementer-1", Message: "save; test"}); code != 200 {
		t.Fatal(code, string(body))
	}
	entries, err := f.journal.Stored(context.Background(), f.ref)
	if err != nil || len(entries) == 0 {
		t.Fatal(err)
	}
	last := entries[len(entries)-1]
	if last.Kind != journal.Question || last.Route != "technical" || last.Recipient != "sam" || !strings.Contains(last.Evidence, "lint") {
		t.Fatalf("missing technical request: %s %s", last.Kind, last.Text)
	}
}

func TestIndependentCasesStayInTheRunUntilOneCombinedQuestion(t *testing.T) {
	t.Parallel()
	f, _ := requestFixture(t)
	ctx := context.Background()
	if err := f.journal.Append(ctx, f.ref, journal.Entry{Kind: journal.Plan, Actor: "agent:planner", Plan: &journal.PlanEntry{Summary: "Compare", Variants: []string{"de", "en"}}}); err != nil {
		t.Fatal(err)
	}
	r := api.AskRequest{Actor: "agent:implementer-1", Kind: "owner", Question: "Какие варианты принять?", Options: []string{"Оба | Изменение", "Ни один | Пауза"}, Reason: "Конфликт", Recommend: 2, Context: "Checks"}
	if code, _ := f.call(t, "ask", "token", r); code == 200 {
		t.Fatal("skipped cases")
	}
	r.Cases = []string{"de=blocked:one"}
	code, body := f.call(t, "ask", "token", r)
	if code != 200 || !strings.Contains(body, "en") {
		t.Fatal(code, body)
	}
	if tk, err := f.srv.Tickets().Get(ctx, ticketRef); err != nil || tk.Hold != "" {
		t.Fatal(tk.Hold, err)
	}
	r.Cases = []string{"en=blocked:two"}
	code, body = f.call(t, "ask", "token", r)
	if code != 200 || !strings.Contains(body, "one") || !strings.Contains(body, "two") {
		t.Fatal(code, body)
	}
	if tk, err := f.srv.Tickets().Get(ctx, ticketRef); err != nil || tk.Hold != "needs_input" {
		t.Fatal(tk.Hold, err)
	}
	reply := journal.Reply{Actor: "human:alex", Text: "de=keep"}
	if _, err := f.journal.Answer(ctx, f.srv.Tickets(), f.ref, reply); err == nil {
		t.Fatal("incomplete answer accepted")
	}
	reply.Text += "\nen=defer"
	if _, err := f.journal.Answer(ctx, f.srv.Tickets(), f.ref, reply); err != nil {
		t.Fatal(err)
	}
}

func TestCompletedCasesAllowLaterQuestions(t *testing.T) {
	t.Parallel()
	f, _ := requestFixture(t)
	if err := f.journal.Append(context.Background(), f.ref, journal.Entry{Kind: journal.Plan, Actor: "agent:planner", Plan: &journal.PlanEntry{Summary: "Compare", Variants: []string{"de", "en"}}}); err != nil {
		t.Fatal(err)
	}
	r := api.AskRequest{Actor: "agent:implementer-1", Kind: "owner", Question: "Какую версию взять?", Options: []string{"Первую | Правка", "Вторую | Пауза"}, Reason: "Различия", Recommend: 2, Context: "Checks", Cases: []string{"de=pass:first", "en=pass:second"}}
	if code, _ := f.call(t, "ask", "token", r); code != 200 {
		t.Fatal(code)
	}
	r.Cases = nil
	if code, _ := f.call(t, "ask", "token", r); code != 200 {
		t.Fatal(code)
	}
	if tk, err := f.srv.Tickets().Get(context.Background(), ticketRef); err != nil || tk.Hold != "needs_input" {
		t.Fatal(tk.Hold, err)
	}
}
