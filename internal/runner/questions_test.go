package runner_test

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sbraznikov/istari/internal/core"
	"github.com/sbraznikov/istari/internal/runner"
	"github.com/sbraznikov/istari/internal/store"
	"github.com/sbraznikov/istari/internal/tickets"
	"github.com/sbraznikov/istari/internal/tickets/journal"
)

type questionsFixture struct {
	questions *runner.Questions
	journal   *journal.Journal
	tickets   *core.Tickets
	run       runner.Run
	ref       tickets.Ref
}

func newQuestions(t *testing.T) *questionsFixture {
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
	clock := func() time.Time { return time.Date(2026, 12, 9, 9, 0, 0, 0, time.UTC) }
	k := core.NewTickets(s, core.TicketOptions{Clock: clock})
	tk, err := k.CreateWith(ctx, "human:alex", core.NewTicket{Ref: "gh:acme/web#48", Project: "web", Title: "Add a cache"})
	if err != nil {
		t.Fatal(err)
	}
	ref, err := tickets.ParseRef(tk.Ref)
	if err != nil {
		t.Fatal(err)
	}
	j := journal.New(nil, s, nil)
	return &questionsFixture{questions: runner.NewQuestions(j, k), journal: j, tickets: k, ref: ref,
		run: runner.Run{ID: "r_q", Ticket: tk.Ref, Role: "implementer", Profile: "implementer-1"}}
}

func (f *questionsFixture) entries(t *testing.T) []journal.Entry {
	t.Helper()
	entries, err := f.journal.Stored(ctx, f.ref)
	if err != nil {
		t.Fatal(err)
	}
	return entries
}

func (f *questionsFixture) hold(t *testing.T) string {
	t.Helper()
	tk, err := f.tickets.Get(ctx, f.run.Ticket)
	if err != nil {
		t.Fatal(err)
	}
	return tk.Hold
}

func TestAnAskedQuestionIsJournaledAndHoldsTheTicketForInput(t *testing.T) {
	t.Parallel()
	f := newQuestions(t)
	if _, err := f.questions.Ask(ctx, f.run, "Which cache: LRU or LFU?"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.questions.Ask(ctx, f.run, "  Keep the old API?\n"); err != nil {
		t.Fatal(err)
	}
	entries := f.entries(t)
	if len(entries) != 2 {
		t.Fatalf("entries = %+v, want two questions", entries)
	}
	want := []journal.Entry{
		{Kind: journal.Question, ID: "r_q-q1", Actor: "agent:implementer-1", Text: "Which cache: LRU or LFU?"},
		{Kind: journal.Question, ID: "r_q-q2", Actor: "agent:implementer-1", Text: "  Keep the old API?\n"},
	}
	for i, w := range want {
		if e := entries[i]; e.Kind != w.Kind || e.ID != w.ID || e.Actor != w.Actor || e.Text != w.Text {
			t.Errorf("entry %d = %+v, want %+v", i, e, w)
		}
	}
	if h := f.hold(t); h != "needs_input" {
		t.Fatalf("hold = %q, want needs_input", h)
	}
}

func TestInHoldModeAnAssumptionIsRefusedAndTheAgentIsToldToAsk(t *testing.T) {
	t.Parallel()
	f := newQuestions(t)
	_, err := f.questions.Assume(ctx, f.run, "LRU.", runner.QuestionSettings{Mode: "hold", MaxAssumptions: 3})
	var ce *core.Error
	if !errors.As(err, &ce) || ce.Code != core.CodeInvalidState || !strings.Contains(ce.Message, "istari ask") {
		t.Fatalf("Assume in hold mode = %v, want invalid_state naming istari ask", err)
	}
	if entries := f.entries(t); len(entries) != 0 {
		t.Fatalf("entries = %+v, want none", entries)
	}
	if h := f.hold(t); h != "" {
		t.Fatalf("hold = %q, want none", h)
	}
}

func TestTheAssumptionBeyondMaxAssumptionsBecomesAQuestionAndHoldsTheTicket(t *testing.T) {
	t.Parallel()
	f := newQuestions(t)
	for _, e := range []journal.Entry{
		{Kind: journal.Seams, Actor: "agent:planner-1", Text: "Seams agreed by the planner, without a human: Cache.Get"},
		{Kind: journal.Size, Actor: "agent:planner-1", Text: "Size S → M: 7 files"},
	} {
		if err := f.journal.Append(ctx, f.ref, e); err != nil {
			t.Fatal(err)
		}
	}
	s := runner.QuestionSettings{Mode: "decide", MaxAssumptions: 3}
	for _, text := range []string{"one", "two", "three"} {
		e, err := f.questions.Assume(ctx, f.run, text, s)
		if err != nil || e.Kind != journal.Assumption {
			t.Fatalf("Assume(%s) = %+v, %v; want an assumption below the limit", text, e, err)
		}
	}
	if h := f.hold(t); h != "" {
		t.Fatalf("hold after three assumptions = %q, want none", h)
	}
	e, err := f.questions.Assume(ctx, f.run, "FOURTH: keep the old API.", s)
	if err != nil {
		t.Fatal(err)
	}
	if e.Kind != journal.Question || e.ID != "r_q-q1" || !strings.Contains(e.Text, "max_assumptions = 3") || !strings.Contains(e.Text, "FOURTH: keep the old API.") {
		t.Fatalf("the fourth Assume = %+v, want a question naming the limit and the assumption", e)
	}
	if h := f.hold(t); h != "needs_input" {
		t.Fatalf("hold = %q, want needs_input", h)
	}
	if n := len(journal.Assumptions(f.entries(t))); n != 3 {
		t.Fatalf("assumptions = %d, want 3", n)
	}
}

func TestInDecideModeAnAssumptionIsJournaledWithoutAHold(t *testing.T) {
	t.Parallel()
	f := newQuestions(t)
	if _, err := f.questions.Assume(ctx, f.run, "LRU: the ticket names no eviction order.", runner.QuestionSettings{Mode: "decide", MaxAssumptions: 3}); err != nil {
		t.Fatal(err)
	}
	entries := f.entries(t)
	if len(entries) != 1 || entries[0].Kind != journal.Assumption || entries[0].Actor != "agent:implementer-1" || entries[0].Text != "LRU: the ticket names no eviction order." {
		t.Fatalf("entries = %+v, want the agent's assumption verbatim", entries)
	}
	if h := f.hold(t); h != "" {
		t.Fatalf("hold = %q, want none", h)
	}
}
