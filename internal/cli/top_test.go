package cli_test

import (
	"context"
	"encoding/json"
	"io"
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
	"github.com/sbraznikov/istari/internal/tickets/journal"
	"github.com/sbraznikov/istari/internal/tui"
)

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

func TestTopOnTheTicketsTabShowsTheRowsAndThePreviewFromTheDaemon(t *testing.T) {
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
		"─ 5 open · 1 done today ─",
		"new refining",
		"service#210       L   New report format",
		"├ service#211",
		"└ core#57         ·   Add format to component",
		"in_review 2/3",
		"in_progress",
		"service#198",
		"╭─ service#210 ",
		"P2 · size L · $4.10 / $30",
		"branch istari/210/report-format",
		"Last checkpoint  slice 1 green (77b0f13)",
		"● checkpoint slice 1 green · 77b0f13",
		"● ready → in_progress",
	} {
		if !strings.Contains(frame, want) {
			t.Errorf("the frame has no %q:\n%s", want, frame)
		}
	}
	for _, row := range []struct{ ref, age, spend string }{
		{"service#210", " 3h ", " 4.10 "},
		{"service#211", " 35m ", " 0.00 "},
	} {
		line := ""
		for l := range strings.SplitSeq(frame, "\n") {
			if strings.Contains(l, row.ref+" ") && !strings.Contains(l, "╭─") {
				line = l
				break
			}
		}
		if !strings.Contains(line, row.age) || !strings.Contains(line, row.spend) {
			t.Errorf("the row of %s = %q, want the age%sand the spend%s", row.ref, line, row.age, row.spend)
		}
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
