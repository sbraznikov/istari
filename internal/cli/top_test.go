package cli_test

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/sbraznikov/istari/internal/api"
	"github.com/sbraznikov/istari/internal/cli"
	"github.com/sbraznikov/istari/internal/core"
	"github.com/sbraznikov/istari/internal/harness"
	"github.com/sbraznikov/istari/internal/runner"
	"github.com/sbraznikov/istari/internal/store"
	"github.com/sbraznikov/istari/internal/tickets"
	"github.com/sbraznikov/istari/internal/tickets/github"
	"github.com/sbraznikov/istari/internal/tickets/github/githubtest"
	"github.com/sbraznikov/istari/internal/tickets/journal"
	"github.com/sbraznikov/istari/internal/tui"
)

func TestBoardDetailOmitsTrackerContentAndDoesNotChangeTheTicket(t *testing.T) {
	// Not parallel: sets the process environment's ISTARI_SOCKET and NO_COLOR.
	gh := githubtest.New(t, githubtest.Siblings("acme/service"))
	gh.SeedIn("acme/service", "Content", "Description from tracker\n\n## Acceptance criteria\n- [ ] Show the board", "alex")
	s := serveStore(t, api.ServerOptions{Tracker: github.New(github.Options{BaseURL: gh.URL, Token: gh.Token}), Repos: []tickets.SyncRepo{{Repo: "acme/service", Project: "billing"}}})
	const ref = "gh:acme/service#1"
	if _, err := core.NewTickets(s, core.TicketOptions{}).Recover(context.Background(), "system", core.NewTicket{Ref: ref, Project: "billing", Title: "Content"}, core.TicketPlanning, ""); err != nil {
		t.Fatal(err)
	}
	before := eventsOf(t, s, ref)
	view := sgrRe.ReplaceAllString(topOn(t, "1", "enter").View(), "")
	if !strings.Contains(view, "Content") {
		t.Fatal("detail lost the ticket title")
	}
	for _, hidden := range []string{"Description from tracker", "Acceptance criteria", "Show the board"} {
		if strings.Contains(view, hidden) {
			t.Errorf("detail shows %q", hidden)
		}
	}
	if after := eventsOf(t, s, ref); !slices.Equal(after, before) {
		t.Errorf("opening content changed events: %v, want %v", after, before)
	}
}

// reportFormatDaemon serves the project billing of docs/tui/tickets.png:
// service#210 split into service#211 and core#57 of another project, with
// a journal and two runs; service#198 in its second review round; and a
// ticket done today.
func reportFormatDaemon(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	s := serveStore(t, api.ServerOptions{})
	k := core.NewTickets(s, core.TicketOptions{})
	tasks := core.NewTasks(s, core.TaskOptions{})
	must := func(_ any, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, tk := range []struct {
		ref, project, title string
		state               core.TicketState
	}{
		{"gh:acme/service#210", "billing", "New report format", core.TicketInProgress},
		{"gh:acme/service#211", "billing", "Use new report format", core.TicketInProgress},
		{"gh:o/core#57", "core-lib", "Add format to component", core.TicketInProgress},
		{"gh:acme/service#198", "billing", "Fix cache stampede", core.TicketInReview},
		{"gh:acme/service#215", "billing", "make login faster", core.TicketNew},
		{"gh:acme/service#100", "billing", "Done today", core.TicketDone},
	} {
		must(k.Recover(ctx, "system", core.NewTicket{Ref: tk.ref, Project: tk.project, Title: tk.title}, tk.state, ""))
	}
	must(k.SetSize(ctx, "human:alex", "gh:acme/service#210", "L"))
	must(k.SetChildren(ctx, "system", "gh:acme/service#210", []string{"gh:acme/service#211", "gh:o/core#57"}))
	must(k.SetPriority(ctx, "human:alex", "gh:acme/service#211", "P1"))
	must(tasks.Create(ctx, "system", core.NewTask{ID: "s_0123456789_r2_review", Ticket: "gh:acme/service#198", Project: "billing", Role: "reviewer"}))
	must(tasks.Create(ctx, "system", core.NewTask{ID: "s_0123456789_r1_refine", Ticket: "gh:acme/service#215", Project: "billing", Role: "refiner"}))

	now := time.Now().UTC()
	j := journal.New(nil, s, nil)
	appendTo := func(ref string, e journal.Entry) {
		t.Helper()
		r, err := tickets.ParseRef(ref)
		if err != nil {
			t.Fatal(err)
		}
		if err := j.Append(ctx, r, e); err != nil {
			t.Fatal(err)
		}
	}
	appendTo("gh:acme/service#210", journal.Entry{Kind: journal.Transition, At: now.Add(-3 * time.Hour), Actor: "system",
		Transition: &journal.TransitionEntry{From: "ready", To: "in_progress"}})
	appendTo("gh:acme/service#210", journal.Entry{Kind: journal.Checkpoint, At: now.Add(-2 * time.Hour), Actor: "agent:implementer-1",
		Checkpoint: &journal.CheckpointEntry{Done: "slice 1 green", Branch: "istari/210/report-format", Commit: "77b0f13"}})
	appendTo("gh:acme/service#211", journal.Entry{Kind: journal.Transition, At: now.Add(-35 * time.Minute), Actor: "system",
		Transition: &journal.TransitionEntry{From: "ready", To: "in_progress"}})

	// Two ended runs of service#210, as the runner records them: the daemon
	// has no other way in for a run without a harness.
	for i, cost := range []float64{4.00, 0.10} {
		run := runner.Run{ID: "r_" + string(rune('a'+i)), Ticket: "gh:acme/service#210", Project: "billing", State: runner.RunEnded, Usage: harness.Usage{CostUSD: cost}}
		data, err := json.Marshal(run)
		if err != nil {
			t.Fatal(err)
		}
		must(s.Append(ctx, store.Event{Type: runner.EventRunStarted, Actor: "system", Project: "billing", Ticket: run.Ticket, Payload: []byte("{}")},
			store.Change{Kind: "run", ID: run.ID, Data: data}))
	}
}

func TestBoardDetailShowsTheRecordedDirectDeliverySelection(t *testing.T) {
	// Not parallel: sets the process environment's ISTARI_SOCKET and NO_COLOR.
	s := serveStore(t, api.ServerOptions{})
	k := core.NewTickets(s, core.TicketOptions{})
	const ref = "gh:acme/service#10"
	if _, err := k.Recover(context.Background(), "system", core.NewTicket{Ref: ref, Project: "billing", Title: "Direct delivery"}, core.TicketAwaitingApproval, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := k.SelectDelivery(context.Background(), "system", ref, core.DeliverySettings{Mode: "direct", TargetBranch: "release"}); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	r, err := tickets.ParseRef(ref)
	if err != nil {
		t.Fatal(err)
	}
	j := journal.New(nil, s, nil)
	if err := j.Append(ctx, r, journal.Entry{Actor: "system", Kind: journal.Note, Text: "Candidate", Candidate: &journal.CandidateEntry{Mode: "direct", Target: "release", Base: "abc", Candidate: "def", Round: "one", Results: &journal.CheckpointEntry{Checks: map[string]string{"lint": "green"}}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := core.NewTasks(s, core.TaskOptions{}).Create(ctx, "system", core.NewTask{ID: "s_0123456789_r1_approve", Ticket: ref, Project: "billing", Role: "human"}); err != nil {
		t.Fatal(err)
	}
	code, out, stderr := run(t, "ticket", "show", ref)
	if code != 0 || !strings.Contains(out, "direct approval") || !strings.Contains(out, "Check lint green") || strings.Contains(out, "pull request") {
		t.Fatalf("ticket show %d %s %s", code, out, stderr)
	}
	view := sgrRe.ReplaceAllString(topOn(t, "1", "enter").View(), "")
	for _, want := range []string{"Delivery direct", "Target release", "DIRECT APPROVAL", "Check lint green"} {
		if !strings.Contains(view, want) {
			t.Errorf("detail omits %q:\n%s", want, view)
		}
	}
}

func TestTopAppliesActivityChecksQuestionsAndApprovalByTheNextPoll(t *testing.T) {
	// Not parallel: sets the daemon socket and NO_COLOR environment.
	at := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	now := at
	s := serveStore(t, api.ServerOptions{Clock: func() time.Time { return now }})
	const ref = "gh:acme/service#1"
	tk := core.Ticket{Ref: ref, Project: "billing", Title: "Live activity", State: core.TicketInProgress, Size: "M", Updated: at}
	task := core.Task{ID: "s_0123456789_r1_implement", Ticket: ref, Project: "billing", Role: "implementer", State: core.TaskReady}
	run := runner.Run{ID: "r_live", Task: task.ID, Ticket: ref, Project: "billing", Profile: "implementer-1", State: runner.RunRunning, Started: at}
	write := func(kind, id string, value any) {
		t.Helper()
		var version int64
		if old, err := s.Get(context.Background(), kind, id); err == nil {
			version = old.Version
		}
		data, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Append(context.Background(), store.Event{Type: kind + ".updated", Ticket: ref, At: now}, store.Change{Kind: kind, ID: id, Data: data, IfVersion: version}); err != nil {
			t.Fatal(err)
		}
	}
	event := func(kind string, value any) {
		t.Helper()
		data, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Append(context.Background(), store.Event{Type: kind, Ticket: ref, Task: task.ID, Run: run.ID, At: now, Payload: data}); err != nil {
			t.Fatal(err)
		}
	}
	write("ticket", ref, tk)
	write("task", task.ID, task)
	m := topOn(t, "1")
	for _, tc := range []struct {
		name   string
		change func()
		want   string
	}{
		{"queue", func() {}, "implement: queued"},
		{"run start", func() {
			task.State = core.TaskClaimed
			task.Owner = "agent:implementer-1"
			task.LeaseUntil = at.Add(time.Minute)
			write("task", task.ID, task)
			write("run", run.ID, run)
		}, "1/4 slots"},
		{"check start", func() {
			event(runner.EventCheckStarted, runner.CheckEvent{Moment: runner.MomentCheckpoint, Check: "test"})
		}, "checkpoint: test running"},
		{"check time", func() { now = at.Add(time.Minute) }, "checkpoint: test running 1m"},
		{"check end", func() {
			event(runner.EventCheckEnded, runner.CheckEvent{Moment: runner.MomentCheckpoint, Check: "test"})
		}, "implementer-1"},
		{"lease renewal", func() { task.LeaseUntil = at.Add(3 * time.Minute); write("task", task.ID, task) }, "1/4 slots"},
		{"usage", func() { run.Usage.CostUSD = 2; write("run", run.ID, run) }, "$2"},
		{"usage correction", func() { run.Usage.CostUSD = 1; write("run", run.ID, run) }, "$1"},
		{"hold", func() { tk.Hold = "needs_input"; write("ticket", ref, tk) }, "Needs you 1"},
		{"question", func() {
			event(journal.EventPrefix+string(journal.Question), journal.Entry{ID: "q_live", Kind: journal.Question, At: now, Text: "Choose the region?"})
		}, "Choose the region?"},
		{"answer", func() {
			event(journal.EventPrefix+string(journal.Answer), journal.Entry{ID: "q_live", Kind: journal.Answer, At: now, Text: "Europe"})
			tk.Hold = ""
			write("ticket", ref, tk)
		}, "Needs you 0"},
		{"checkpoint", func() {
			event(journal.EventPrefix+string(journal.Checkpoint), journal.Entry{ID: "cp_live", Kind: journal.Checkpoint, At: now, Checkpoint: &journal.CheckpointEntry{Done: "Saved live work"}})
		}, "1/4 slots"},
		{"run complete", func() {
			run.State = runner.RunEnded
			run.Ended = now
			write("run", run.ID, run)
			task.State = core.TaskCompleted
			write("task", task.ID, task)
		}, "0/4 slots"},
		{"approval", func() {
			tk.State = core.TicketAwaitingApproval
			write("ticket", ref, tk)
			task.ID = "s_0123456789_r1_approve"
			task.Role = "github_review"
			task.State = core.TaskReady
			task.Owner = ""
			write("task", task.ID, task)
		}, "Needs you 1"},
		{"approval complete", func() { task.State = core.TaskCompleted; write("task", task.ID, task) }, "Needs you 0"},
		{"daily rollover", func() { now = at.Add(24 * time.Hour) }, "$0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Not parallel: cases advance one client and daemon clock.
			tc.change()
			next, _ := m.Update(tui.PollMsg{})
			m = next.(tui.Model)
			frame := sgrRe.ReplaceAllString(m.View(), "")
			if tc.name == "check end" && strings.Contains(frame, "test running") {
				t.Errorf("ended check remains in frame: %s", frame)
			}
			if !strings.Contains(frame, tc.want) {
				t.Fatalf("frame has no %q: %s", tc.want, frame)
			}
		})
	}
}

func TestTopHelpDescribesTheTicketBoard(t *testing.T) {
	t.Parallel()
	code, stdout, stderr := run(t, "top", "--help")
	if code != cli.ExitOK || !strings.Contains(stdout, "ticket board") || strings.Contains(stdout, "agents, tickets and decisions") {
		t.Fatalf("top help: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
}

func TestBoardLastActivitySortIncludesRecordedJournalActivity(t *testing.T) {
	// Not parallel: sets the process environment's ISTARI_SOCKET and NO_COLOR.
	s := serveStore(t, api.ServerOptions{})
	k := core.NewTickets(s, core.TicketOptions{Clock: func() time.Time { return time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC) }})
	for _, ref := range []string{"gh:acme/service#1", "gh:acme/service#2"} {
		if _, err := k.Recover(context.Background(), "system", core.NewTicket{Ref: ref, Project: "billing"}, core.TicketPlanning, ""); err != nil {
			t.Fatal(err)
		}
	}
	ref, err := tickets.ParseRef("gh:acme/service#2")
	if err != nil {
		t.Fatal(err)
	}
	if err := journal.New(nil, s, nil).Append(context.Background(), ref, journal.Entry{Kind: journal.Note, Actor: "system", Text: "Recent activity"}); err != nil {
		t.Fatal(err)
	}
	frame := sgrRe.ReplaceAllString(topOn(t, "1", "s", "s").View(), "")
	if strings.Index(frame, "service#2 P2") > strings.Index(frame, "service#1 P2") {
		t.Errorf("last activity sort ignores the journal:\n%s", frame)
	}
}

func TestBoardCompletedTodayUsesTheRecordedCompletionRatherThanMetadataActivity(t *testing.T) {
	// Not parallel: sets the process environment's ISTARI_SOCKET and NO_COLOR.
	s := serveStore(t, api.ServerOptions{})
	const ref = "gh:acme/service#1"
	if _, err := core.NewTickets(s, core.TicketOptions{}).Recover(context.Background(), "system", core.NewTicket{Ref: ref, Project: "billing"}, core.TicketDone, ""); err != nil {
		t.Fatal(err)
	}
	parsed, err := tickets.ParseRef(ref)
	if err != nil {
		t.Fatal(err)
	}
	if err := journal.New(nil, s, nil).Append(context.Background(), parsed, journal.Entry{Kind: journal.Transition, Actor: "system", At: time.Now().UTC().AddDate(0, 0, -1), Transition: &journal.TransitionEntry{From: "in_progress", To: "done"}}); err != nil {
		t.Fatal(err)
	}
	if frame := sgrRe.ReplaceAllString(topOn(t, "1").View(), ""); !strings.Contains(frame, "0 done today") || !strings.Contains(frame, "Done (0)") {
		t.Errorf("board treats metadata activity as completion:\n%s", frame)
	}
}

func TestBoardDetailExpandsRecordedRunHistory(t *testing.T) {
	// Not parallel: sets the process environment's ISTARI_SOCKET and NO_COLOR.
	reportFormatDaemon(t)
	view := sgrRe.ReplaceAllString(topOn(t, "1", "/", "#210", "enter", "enter", "R").View(), "")
	for _, want := range []string{"RUN HISTORY", "r_a", "$4.00", "r_b", "$0.10"} {
		if !strings.Contains(view, want) {
			t.Errorf("run history omits %q:\n%s", want, view)
		}
	}
}

func TestTheBoardFeedIncludesHistoryAndOnlyProjectCards(t *testing.T) {
	// Not parallel: sets the process environment's ISTARI_SOCKET and NO_COLOR.
	reportFormatDaemon(t)
	m := topOn(t, "1", "H")
	frame := sgrRe.ReplaceAllString(m.View(), "")
	for _, want := range []string{"New report format", "Use new report format", "Done today", "0/2 children"} {
		if !strings.Contains(frame, want) {
			t.Errorf("board has no %q:\n%s", want, frame)
		}
	}
	if strings.Contains(frame, "Add format to component") {
		t.Errorf("board includes a card from another project:\n%s", frame)
	}
}

func TestTopBoardAndDetailShowProjectTicketsAndRecordedCheckpoint(t *testing.T) {
	// Not parallel: sets the process environment's ISTARI_SOCKET and NO_COLOR.
	reportFormatDaemon(t)
	t.Setenv("NO_COLOR", "1")
	m, err := cli.TopModel(context.Background(), &cli.Options{Config: themeInstall(t, billingConfig, nil)}, "", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	for _, msg := range []tea.Msg{tea.WindowSizeMsg{Width: 160, Height: 31}, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("2")}} {
		next, _ := m.Update(msg)
		m = next.(tui.Model)
	}
	frame := sgrRe.ReplaceAllString(m.View(), "")
	for _, want := range []string{
		"Board · Needs you",
		"Implementation (2)",
		"Review (1)",
		"service#210 P2", "New report format",
		"service#211 P1", "Use new report format",
		"0/2 children done",
		"service#198",
	} {
		if !strings.Contains(frame, want) {
			t.Errorf("the frame has no %q:\n%s", want, frame)
		}
	}
	for _, row := range []struct{ ref, age string }{
		{"service#210", "3h"},
		{"service#211", "35m"},
	} {
		_, after, _ := strings.Cut(frame, row.ref+" ")
		line, _, _ := strings.Cut(after, "╰")
		if !strings.Contains(line, row.age) {
			t.Errorf("the card of %s = %q, want stage age %s", row.ref, line, row.age)
		}
	}
	if strings.Contains(frame, "Add format to component") {
		t.Errorf("board includes a child from another project:\n%s", frame)
	}
	frame = sgrRe.ReplaceAllString(topOn(t, "1", "/", "#210", "enter", "enter").View(), "")
	for _, want := range []string{"New report format", "slice 1 green", "core#57", "CHILDREN"} {
		if !strings.Contains(frame, want) {
			t.Errorf("detail omits %q:\n%s", want, frame)
		}
	}
}

// serveRun serves the istari API on a socket of its own, as serveDaemon
// does, with the project billing: a ticket on hold, a ticket with a
// claimed implementer task and its running run, and a ticket with a ready
// planner task. The run started at the time serveRun returns; its
// transcript has a message of the old format (no time), then a Read 1m
// and a message 3m after the start.
func serveRun(t *testing.T) time.Time {
	t.Helper()
	ctx := context.Background()
	s := serveStore(t, api.ServerOptions{})
	k := core.NewTickets(s, core.TicketOptions{})
	for _, row := range []struct {
		ref   string
		state core.TicketState
	}{
		{"gh:acme/service#2", core.TicketNew}, {"gh:acme/service#211", core.TicketInProgress}, {"gh:acme/service#214", core.TicketPlanning}, {"gh:acme/service#215", core.TicketInReview},
	} {
		if _, err := k.Recover(ctx, "system", core.NewTicket{Ref: row.ref, Project: "billing"}, row.state, ""); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := k.SetHold(ctx, "system", "gh:acme/service#2", "needs_input"); err != nil {
		t.Fatal(err)
	}
	tasks := core.NewTasks(s, core.TaskOptions{})
	impl, err := tasks.Create(ctx, "system", core.NewTask{ID: "s_0000000211_r1_implement", Ticket: "gh:acme/service#211", Project: "billing", Role: "implementer"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tasks.Claim(ctx, "agent:implementer-1", impl.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := tasks.Create(ctx, "system", core.NewTask{ID: "s_0000000214_r1_plan", Ticket: "gh:acme/service#214", Project: "billing", Role: "planner"}); err != nil {
		t.Fatal(err)
	}
	started := time.Now().UTC().Add(-12*time.Minute - 30*time.Second).Truncate(time.Second)
	at := func(d time.Duration) string { return started.Add(d).Format(time.RFC3339) }
	transcript := filepath.Join(t.TempDir(), "r_1.jsonl")
	lines := `{"kind":"message","text":"Reading the report format."}` + "\n" +
		`{"kind":"tool_call","tool":"Read","tool_input":{"file_path":"src/report/format.go"},"at":"` + at(time.Minute) + `"}` + "\n" +
		`{"kind":"usage","usage":{"input_tokens":10,"output_tokens":5,"cache_read_tokens":0,"cache_write_tokens":0,"cost_usd":0.01},"at":"` + at(time.Minute+10*time.Second) + `"}` + "\n" +
		`{"kind":"message","text":"Writing the format test.","at":"` + at(3*time.Minute) + `"}` + "\n"
	if err := os.WriteFile(transcript, []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}
	// The reviewer of service#215 works in its second round, a conflict
	// round (the task ID has the marker "c").
	review, err := tasks.Create(ctx, "system", core.NewTask{ID: "s_0000000215_r2c_review", Ticket: "gh:acme/service#215", Project: "billing", Role: "reviewer"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tasks.Claim(ctx, "agent:reviewer-1", review.ID); err != nil {
		t.Fatal(err)
	}
	for _, run := range []runner.Run{
		{ID: "r_1", Task: impl.ID, Ticket: "gh:acme/service#211", Project: "billing", Role: "implementer",
			Profile: "implementer-1", Transcript: transcript, State: runner.RunRunning, Started: started},
		{ID: "r_2", Task: review.ID, Ticket: "gh:acme/service#215", Project: "billing", Role: "reviewer",
			Profile: "reviewer-1", Transcript: filepath.Join(t.TempDir(), "r_2.jsonl"), State: runner.RunRunning, Started: started},
	} {
		data, err := json.Marshal(run)
		if err != nil {
			t.Fatal(err)
		}
		// The run as runner.Runs records it at its start (run.started).
		if _, err := s.Append(ctx, store.Event{Type: runner.EventRunStarted, Actor: run.Agent(), Ticket: run.Ticket, Run: run.ID},
			store.Change{Kind: "run", ID: run.ID, Data: data}); err != nil {
			t.Fatal(err)
		}
	}
	// A checkpoint of an earlier run of service#211, then, between the Read
	// and the last message, a checkpoint and a lease renewal of this run.
	for _, e := range []store.Event{
		{Type: journal.EventPrefix + string(journal.Checkpoint), At: started.Add(-time.Hour), Ticket: "gh:acme/service#211",
			Payload: json.RawMessage(`{"checkpoint":{"done":"slice of an earlier run","commit":"0123456789ab","checks":{"unit":"green"}}}`)},
		{Type: journal.EventPrefix + string(journal.Checkpoint), At: started.Add(2 * time.Minute), Ticket: "gh:acme/service#211",
			Payload: json.RawMessage(`{"checkpoint":{"done":"slice 1 green","commit":"a41c9e2f0000","checks":{"unit":"green"}}}`)},
		{Type: "task.renewed", At: started.Add(2*time.Minute + 30*time.Second), Ticket: "gh:acme/service#211", Task: impl.ID},
		// The checks of the next checkpoint: typecheck ended green, flaky runs.
		{Type: runner.EventCheckStarted, At: started.Add(2*time.Minute + 40*time.Second), Ticket: "gh:acme/service#211", Task: impl.ID, Run: "r_1",
			Payload: json.RawMessage(`{"check":"typecheck","moment":"checkpoint"}`)},
		{Type: runner.EventCheckEnded, At: started.Add(2*time.Minute + 44*time.Second), Ticket: "gh:acme/service#211", Task: impl.ID, Run: "r_1",
			Payload: json.RawMessage(`{"check":"typecheck","moment":"checkpoint","result":"green","took":4.2}`)},
		{Type: runner.EventCheckStarted, At: started.Add(2*time.Minute + 50*time.Second), Ticket: "gh:acme/service#211", Task: impl.ID, Run: "r_1",
			Payload: json.RawMessage(`{"check":"flaky","moment":"checkpoint"}`)},
	} {
		if _, err := s.Append(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	return started
}

func TestTopShowsRunsUnderTheirBoardTicketsWithoutInventedProgress(t *testing.T) {
	// Not parallel: sets the process environment's ISTARI_SOCKET and NO_COLOR.
	serveRun(t)
	t.Setenv("NO_COLOR", "1")
	frame := sgrRe.ReplaceAllString(topOn(t, "1").View(), "")
	for _, want := range []*regexp.Regexp{
		regexp.MustCompile(`2/4 slots`),
		regexp.MustCompile(`service#211 P2`),
		regexp.MustCompile(`implementer-1`),
		regexp.MustCompile(`reviewer-1`), regexp.MustCompile(`round 2 of 3`),
	} {
		if !want.MatchString(frame) {
			t.Errorf("the frame has no line that matches %q:\n%s", want, frame)
		}
	}
	for _, hidden := range []string{"╭─ Queue ", "╭─ Activity ", "Reading the report format.", "slice 3", "planner-1"} {
		if strings.Contains(frame, hidden) {
			t.Errorf("Agents still shows %q", hidden)
		}
	}
}

func TestBoardShowsTheRecordedCheckpointCheckOperation(t *testing.T) {
	// Not parallel: sets the process environment's ISTARI_SOCKET and NO_COLOR.
	serveRun(t)
	frame := sgrRe.ReplaceAllString(topOn(t, "1", "/", "#211", "enter").View(), "")
	if !strings.Contains(frame, "checkpoint: flaky running") {
		t.Errorf("board omits the running checkpoint check:\n%s", frame)
	}
	frame = sgrRe.ReplaceAllString(topOn(t, "1", "/", "#211", "enter", "enter").View(), "")
	if !strings.Contains(frame, "Operation implementer-1 · implement · checkpoint: flaky running") {
		t.Errorf("detail omits the recorded operation:\n%s", frame)
	}
}

func TestTopReadsTheTranscriptOnlyWhenTheOperatorOpensTheLog(t *testing.T) {
	// Not parallel: sets the process environment's ISTARI_SOCKET and NO_COLOR.
	path := filepath.Join(t.TempDir(), "loop")
	if err := os.Symlink("loop", path); err != nil {
		t.Fatal(err)
	}
	serveDaemonSeeded(t, api.ServerOptions{}, func(ctx context.Context, k *core.Tickets) {
		if _, err := k.Recover(ctx, "system", core.NewTicket{Ref: "gh:acme/service#211", Project: "billing"}, core.TicketInProgress, ""); err != nil {
			t.Fatal(err)
		}
	}, runner.Run{ID: "r_1", Project: "billing", Ticket: "gh:acme/service#211", Role: "implementer", Profile: "implementer-1", State: runner.RunRunning, Transcript: path, Started: time.Now().UTC()})
	t.Setenv("NO_COLOR", "1")
	m, err := cli.TopModel(context.Background(), &cli.Options{Config: themeInstall(t, billingConfig, nil)}, "", io.Discard)
	if err != nil {
		t.Fatalf("Agents read the transcript before l: %v", err)
	}
	next, _ := m.Update(tea.WindowSizeMsg{Width: 160, Height: 31})
	next, _ = next.Update(tui.PollMsg{})
	before := sgrRe.ReplaceAllString(next.(tui.Model).View(), "")
	if strings.Contains(before, "daemon not available") {
		t.Errorf("Agents poll read the transcript: %s", before)
	}
	next, _ = next.Update(tea.KeyMsg{Type: tea.KeyEnter})
	next, _ = next.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("l")})
	after := sgrRe.ReplaceAllString(next.(tui.Model).View(), "")
	if after == before || strings.Contains(after, "Log r_1") {
		t.Errorf("l did not show the transcript read error: %s", after)
	}
}

func TestTopOpensTheFullRunLogOnDemand(t *testing.T) {
	// Not parallel: sets the process environment's ISTARI_SOCKET and NO_COLOR.
	serveRun(t)
	t.Setenv("NO_COLOR", "1")
	m, err := cli.TopModel(context.Background(), &cli.Options{Config: themeInstall(t, billingConfig, nil)}, "", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	next, _ := m.Update(tea.WindowSizeMsg{Width: 160, Height: 31})
	for _, key := range []tea.KeyMsg{{Type: tea.KeyRunes, Runes: []rune("/")}, {Type: tea.KeyRunes, Runes: []rune("#211")}, {Type: tea.KeyEnter}, {Type: tea.KeyEnter}, {Type: tea.KeyRunes, Runes: []rune("l")}} {
		next, _ = next.Update(key)
	}
	view := sgrRe.ReplaceAllString(next.(tui.Model).View(), "")
	for _, want := range []string{"Log r_1", "Reading the report format.", "Writing the format test."} {
		if !strings.Contains(view, want) {
			t.Errorf("full log lacks %q: %s", want, view)
		}
	}
	next, _ = next.Update(tea.KeyMsg{Type: tea.KeyEsc})
	if view := sgrRe.ReplaceAllString(next.(tui.Model).View(), ""); !strings.Contains(view, "╭─ service#211 ") {
		t.Errorf("esc did not return to ticket detail: %s", view)
	}
}

// inOrder fails the test unless the frame has a line that matches each of
// the patterns, one line after the other.
func inOrder(t *testing.T, frame string, patterns ...string) {
	t.Helper()
	ls := strings.Split(frame, "\n")
	i := 0
	for _, p := range patterns {
		re := regexp.MustCompile(p)
		for i < len(ls) && !re.MatchString(ls[i]) {
			i++
		}
		if i == len(ls) {
			t.Fatalf("after the lines before it, the frame has no line that matches %q:\n%s", p, frame)
		}
		i++
	}
}

func TestTopShowsTheSpendOfTheDayAgainstTheDailyBudgetInTheHeader(t *testing.T) {
	// Not parallel: sets the process environment's ISTARI_SOCKET and NO_COLOR.
	now := time.Now()
	serveDaemonWith(t, api.ServerOptions{DailyBudgetUSD: 50, Clock: func() time.Time { return now }},
		runner.Run{ID: "r1", Project: "billing", State: runner.RunRunning, Started: now, Usage: harness.Usage{CostUSD: 18.40}})
	t.Setenv("NO_COLOR", "1")
	header := strings.Split(sgrRe.ReplaceAllString(top(t, "--config", themeInstall(t, billingConfig, nil)), ""), "\n")[0]
	// docs/tui/agents.png: 18.40 of 50 is 37%, 4 of 10 meter cells.
	if want := "$18.40 / $50 ━━━━──────"; !strings.HasSuffix(header, want) {
		t.Errorf("header = %q, want it to end with %q", header, want)
	}
}

// waitingDaemon serves the project billing with the items of
// docs/tui/decisions.png and tickets that wait for no human, and returns
// its store. ISTARI_SOCKET points the CLI at it.
func waitingDaemon(t *testing.T) store.Store {
	t.Helper()
	ctx := context.Background()
	s := serveStore(t, api.ServerOptions{})
	k := core.NewTickets(s, core.TicketOptions{})
	must := func(_ any, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, tk := range []struct {
		ref, title string
		state      core.TicketState
		hold       string
	}{
		{"gh:acme/service#205", "Merge through the queue", core.TicketPlanning, "needs_input"},
		{"gh:acme/service#209", "Rate limits", core.TicketNew, "needs_input"},
		{"gh:acme/service#190", "Retry webhook delivery", core.TicketAwaitingApproval, ""},
		{"gh:acme/service#177", "Export to CSV", core.TicketInProgress, "budget_exceeded"},
		{"gh:acme/service#178", "Add CI", core.TicketInProgress, "needs_input"},
		{"gh:acme/service#180", "Use rate limits", core.TicketReady, "waiting_dependency"},
		{"gh:acme/service#181", "Fix typo", core.TicketInProgress, ""},
	} {
		must(k.Recover(ctx, "system", core.NewTicket{Ref: tk.ref, Project: "billing", Title: tk.title}, tk.state, tk.hold))
	}
	must(core.NewTasks(s, core.TaskOptions{}).Create(ctx, "system", core.NewTask{ID: "s_0123456789_r1_approve", Ticket: "gh:acme/service#190", Project: "billing", Role: "github_review"}))

	now := time.Now().UTC()
	j := journal.New(nil, s, nil)
	for _, e := range []struct {
		ref   string
		entry journal.Entry
	}{
		{"gh:acme/service#205", journal.Entry{Kind: journal.Question, At: now.Add(-5 * time.Hour), Actor: "agent:planner-1", ID: "r_1-spec",
			Text: "spec approval: docs/design.md\n- 7.4: the merge waits for the checks of the merge queue."}},
		{"gh:acme/service#209", journal.Entry{Kind: journal.Question, At: now.Add(-4 * time.Hour), Actor: "agent:refiner-1", ID: "r_2-q1", Text: "Which endpoints?"}},
		{"gh:acme/service#209", journal.Entry{Kind: journal.Answer, At: now.Add(-4 * time.Hour), Actor: "human:alex", ID: "r_2-q1", Text: "The public ones."}},
		{"gh:acme/service#209", journal.Entry{Kind: journal.Question, At: now.Add(-3 * time.Hour), Actor: "agent:refiner-1", ID: "r_2-q2", Text: "Rate limit key: tenant or API key?"}},
		{"gh:acme/service#190", journal.Entry{Kind: journal.Checkpoint, At: now.Add(-7 * time.Hour), Actor: "agent:implementer-1",
			Checkpoint: &journal.CheckpointEntry{Done: "slice 3 green", PR: "https://github.com/acme/service/pull/482"}}},
		{"gh:acme/service#190", journal.Entry{Kind: journal.Note, At: now.Add(-6 * time.Hour), Actor: "system",
			Text: "auto-merge refused at h1: the change touches migrations/. The pull request waits for a human's approval as in after_approval (spec 4.8)"}},
	} {
		r, err := tickets.ParseRef(e.ref)
		if err != nil {
			t.Fatal(err)
		}
		if err := j.Append(ctx, r, e.entry); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

// decisionsTop is istari top of the waitingDaemon on the Decisions tab,
// with keys pressed, as the operator human:alex.
func decisionsTop(t *testing.T, keys ...string) tui.Model {
	t.Helper()
	return topOn(t, "3", keys...)
}

// topOn is istari top of the daemon at ISTARI_SOCKET on the tab key tab,
// with keys pressed, as the operator human:alex.
func topOn(t *testing.T, tab string, keys ...string) tui.Model {
	t.Helper()
	t.Setenv("NO_COLOR", "1")
	m, err := cli.TopModel(context.Background(), &cli.Options{Config: themeInstall(t, billingConfig, nil), Actor: "human:alex"}, "", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	msgs := []tea.Msg{tea.WindowSizeMsg{Width: 160, Height: 60}, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(tab)}}
	for _, k := range keys {
		msg := tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(k)}
		if k == "enter" {
			msg = tea.KeyMsg{Type: tea.KeyEnter}
		}
		msgs = append(msgs, msg)
	}
	for _, msg := range msgs {
		next, command := m.Update(msg)
		if key, ok := msg.(tea.KeyMsg); ok && key.String() == "y" && command != nil {
			next, _ = next.Update(command())
		}
		m = next.(tui.Model)
	}
	return m
}

func TestTopBoardShowsTheTicketsThatWaitForAHuman(t *testing.T) {
	// Not parallel: sets the process environment's ISTARI_SOCKET and NO_COLOR.
	waitingDaemon(t)
	frame := sgrRe.ReplaceAllString(decisionsTop(t, "n").View(), "")
	if header := strings.Split(frame, "\n")[0]; !strings.Contains(header, "Needs you 5") {
		t.Errorf("header = %q, want five tickets that need the operator", header)
	}
	inOrder(t, frame,
		`service#209 P2`, `Rate limits`,
		`Rate limit key: tenant or API key\? · 3h`,
		`service#205 P2`, `Merge through the queue`,
		`spec approval: docs/design.md`,
		`service#177 P2`, `Export to CSV`,
		`service#178 P2`, `Add CI`,
		`service#190 P2`, `Retry webhook delivery`,
	)
	inOrder(t, sgrRe.ReplaceAllString(decisionsTop(t, "/", "#190", "enter", "enter").View(), ""),
		`PULL REQUEST`,
		`https://github.com/acme/service/pull/482`,
		`AUTO-MERGE`,
		`the change touches migrations/`,
	)
}

func TestDecisionsLeavesOutAPullRequestWhoseApproveTaskIsDone(t *testing.T) {
	// Not parallel: sets the process environment's ISTARI_SOCKET and NO_COLOR.
	ctx := context.Background()
	s := serveStore(t, api.ServerOptions{})
	k := core.NewTickets(s, core.TicketOptions{})
	tasks := core.NewTasks(s, core.TaskOptions{})
	for ref, title := range map[string]string{"gh:acme/service#48": "Merge queued", "gh:acme/service#190": "Retry webhook delivery"} {
		if _, err := k.Recover(ctx, "system", core.NewTicket{Ref: ref, Project: "billing", Title: title}, core.TicketAwaitingApproval, ""); err != nil {
			t.Fatal(err)
		}
	}
	for _, nt := range []core.NewTask{
		{ID: "s_4848484848_r1_approve", Ticket: "gh:acme/service#48", Project: "billing", Role: "github_review"},
		{ID: "s_0123456789_r1_approve", Ticket: "gh:acme/service#190", Project: "billing", Role: "github_review"},
	} {
		if _, err := tasks.Create(ctx, "system", nt); err != nil {
			t.Fatal(err)
		}
	}
	lease, err := tasks.Claim(ctx, "human:alex", "s_4848484848_r1_approve")
	if err != nil {
		t.Fatal(err)
	}
	if err := tasks.Complete(ctx, lease); err != nil {
		t.Fatal(err)
	}

	frame := sgrRe.ReplaceAllString(decisionsTop(t, "n").View(), "")
	if header := strings.Split(frame, "\n")[0]; !strings.Contains(header, "Needs you 1") {
		t.Errorf("header = %q, want one ticket that needs the operator", header)
	}
	inOrder(t, frame, `Delivery \(1\)`, `service#190 `)
	if strings.Contains(frame, "service#48 ") {
		t.Errorf("the frame lists service#48, whose approve task is done:\n%s", frame)
	}
}

// eventsOf are the events of the ticket ref in s as "type by actor".
func eventsOf(t *testing.T, s store.Store, ref string) []string {
	t.Helper()
	events, err := s.Read(context.Background(), "", store.Filter{Ticket: ref}, 0)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range events {
		out = append(out, e.Type+" by "+e.Actor)
	}
	return out
}

// The items of waitingDaemon are, in the order of the screen: the spec
// approval of service#205, the question of service#209, the pull request
// of service#190, the holds of service#177 and service#178.
func TestADecisionIsTheAPICallOfItsCLICommandByTheOperator(t *testing.T) {
	// Not parallel: sets the process environment's ISTARI_SOCKET and NO_COLOR.
	cases := []struct {
		name, ref string
		keys      []string
		want      []string
	}{
		{"an answer", "gh:acme/service#209", []string{"a", "tenant", "enter", "y"},
			[]string{"journal.answer by human:alex", "ticket.hold_cleared by human:alex"}},
		{"a spec approval", "gh:acme/service#205", []string{"a", "y"},
			[]string{"journal.answer by human:alex", "ticket.hold_cleared by human:alex"}},
		{"an unhold", "gh:acme/service#178", []string{"u", "y"},
			[]string{"ticket.hold_cleared by human:alex"}},
		{"an unhold with the budget spent", "gh:acme/service#177", []string{"U", "y"},
			[]string{"ticket.budget_waived by human:alex", "ticket.hold_cleared by human:alex"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := waitingDaemon(t)
			before := len(eventsOf(t, s, c.ref))
			m := decisionsTop(t, slices.Concat([]string{"n", "/", c.ref, "enter"}, c.keys)...)
			if got := eventsOf(t, s, c.ref)[before:]; !slices.Equal(got, c.want) {
				t.Errorf("the events of %s = %v, want %v", c.ref, got, c.want)
			}
			if frame := sgrRe.ReplaceAllString(m.View(), ""); !strings.Contains(frame, "Needs you 4") {
				t.Errorf("the frame after the decision has no Needs you count of 4:\n%s", frame)
			}
		})
	}
}

// footerLine is the last line of the frame of m, without colors.
func footerLine(m tui.Model) string {
	lines := strings.Split(sgrRe.ReplaceAllString(m.View(), ""), "\n")
	return lines[len(lines)-1]
}

func TestATicketActionIsTheAPICallOfItsCLICommandByTheOperator(t *testing.T) {
	// Not parallel: sets the process environment's ISTARI_SOCKET and NO_COLOR.
	const ref = "gh:acme/service#181"
	// The filter selects the row of service#181 (Fix typo, no hold).
	selectIt := []string{"/", "Fix typo", "enter"}
	cases := []struct {
		name string
		keys []string
		want []string
	}{
		{"a pause", []string{"p", "y"}, []string{"ticket.hold_set by human:alex"}},
		{"a pause, then an unpause", []string{"p", "y", "p", "y"}, []string{"ticket.hold_set by human:alex", "ticket.hold_cleared by human:alex"}},
		{"a cancel", []string{"x", "y"}, []string{"ticket.transitioned by human:alex"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := waitingDaemon(t)
			before := len(eventsOf(t, s, ref))
			m := topOn(t, "2", slices.Concat(selectIt, c.keys)...)
			if got := eventsOf(t, s, ref)[before:]; !slices.Equal(got, c.want) {
				t.Errorf("the events of %s = %v, want %v (footer %q)", ref, got, c.want, footerLine(m))
			}
		})
	}
}

func TestAStopOfARunIsRunStopAndItsRefusalShowsInTheFooter(t *testing.T) {
	// Not parallel: sets the process environment's ISTARI_SOCKET and NO_COLOR.
	serveRun(t)
	// The daemon of the test has no runner: run.stop refuses.
	m := topOn(t, "1", "/", "#211", "enter", "S", "y")
	if got, want := footerLine(m), "✗ invalid_state: the runner is off"; !strings.HasPrefix(got, want) {
		t.Errorf("footer = %q, want it to start with %q", got, want)
	}
}

func TestLShowsTheFullLogOfTheSelectedRun(t *testing.T) {
	// Not parallel: sets the process environment's ISTARI_SOCKET and NO_COLOR.
	serveRun(t)
	frame := sgrRe.ReplaceAllString(topOn(t, "1", "/", "#211", "enter", "enter", "l").View(), "")
	inOrder(t, frame, `╭─ Log r_1 `, `│ Reading the report format\. +│`, `│ ▸ Read +│`, `│ Writing the format test\. +│`)
}

func TestARefusedDecisionShowsTheReasonOfTheAPIAndChangesNothing(t *testing.T) {
	// Not parallel: sets the process environment's ISTARI_SOCKET and NO_COLOR.
	s := waitingDaemon(t)
	const ref = "gh:acme/service#190"
	before := eventsOf(t, s, ref)
	// The daemon of the test watches no pull request: it refuses the
	// approval of one.
	m := decisionsTop(t, "/", "#190", "enter", "a", "y")
	lines := strings.Split(sgrRe.ReplaceAllString(m.View(), ""), "\n")
	if footer := lines[len(lines)-1]; !strings.HasPrefix(footer, "✗ ") {
		t.Errorf("footer = %q, want the reason of the refusal", footer)
	}
	if got := eventsOf(t, s, ref); !slices.Equal(got, before) {
		t.Errorf("the events of %s after the refusal = %v, want them unchanged %v", ref, got, before)
	}
}
