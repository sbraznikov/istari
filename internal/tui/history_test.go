package tui_test

import (
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/sbraznikov/istari/internal/tickets/journal"
	"github.com/sbraznikov/istari/internal/tui"
)

func TestDetailShowsOutcomesInReverseOrderAndKeepsTechnicalNotesInTheJournal(t *testing.T) {
	t.Parallel()
	row := tui.TicketRow{Ref: "#1", Title: "Protect exports", State: "in_progress", Children: []string{"#2"}, Journal: []journal.Entry{
		{Kind: journal.Plan, Plan: &journal.PlanEntry{Summary: "Validate the export"}},
		{Kind: journal.Note, Text: "command_execution raw output"},
		{Kind: journal.Transition, Transition: &journal.TransitionEntry{From: "planning", To: "in_progress"}},
		{Kind: journal.Answer, Text: "Use a separate file", Actor: "human:alex"},
		{Kind: journal.Checkpoint, At: time.Date(2026, 12, 27, 13, 45, 0, 0, time.UTC), Checkpoint: &journal.CheckpointEntry{Done: "Added export validation", Checks: map[string]string{"test": "green", "lint": "red"}, Red: true, Failures: map[string]string{"lint": "internal command output"}}},
	}}
	row.WorkState.PR = "https://github.com/acme/demo/pull/42"
	m := newModel(t, tui.Options{Width: 90, Height: 40, Projects: []tui.Status{{Tickets: []tui.TicketRow{row, {Ref: "#2", Title: "Write tests", State: "in_review"}}}}})
	m = press(m, "enter")
	view := plain(m.View())
	for _, want := range []string{"Protect exports", "13:45", "✗ lint", "✓ test", "#2", "Write tests", "Review", row.WorkState.PR} {
		if !strings.Contains(view, want) {
			t.Errorf("missing %q", want)
		}
	}
	for _, hidden := range []string{"command_execution", "unknown", "unavailable", "internal command output", "JOURNAL", "WORK STATE", "RUN HISTORY"} {
		if strings.Contains(view, hidden) {
			t.Errorf("unexpected %q", hidden)
		}
	}
	for _, want := range []string{"Added export validation", "Use a separate file", "Validate the export"} {
		_, rest, ok := strings.Cut(view, want)
		if !ok {
			t.Fatalf("missing or misplaced outcome %q", want)
		}
		view = rest
	}
	if !strings.Contains(plain(press(m, "J").View()), "command_execution") {
		t.Error("J did not open the full journal")
	}
}

func TestHistoryKeepsAllAgentsAndAttemptsForTheSelectedTicket(t *testing.T) {
	t.Parallel()
	row := tui.TicketRow{Ref: "#1", State: "planning", Title: "Export", Journal: []journal.Entry{
		{Kind: journal.Comment, Actor: "agent:planner-1", Text: "Oldest work"},
		{Kind: journal.Transition, Actor: "agent:planner-1", Transition: &journal.TransitionEntry{From: "ready", To: "planning"}},
		{Kind: journal.Plan, Actor: "agent:planner-1", Plan: &journal.PlanEntry{Summary: "Export plan"}},
		{Kind: journal.Comment, Actor: "agent:planner-1", Text: "Handoff to implementation"},
		{Kind: journal.Transition, Transition: &journal.TransitionEntry{From: "planning", To: "in_progress"}},
		{Kind: journal.Checkpoint, Actor: "agent:implementer-1", Checkpoint: &journal.CheckpointEntry{Done: "Repeated checkpoint"}},
		{Kind: journal.Checkpoint, Actor: "agent:implementer-2", Checkpoint: &journal.CheckpointEntry{Done: "Repeated checkpoint"}},
		{Kind: journal.Comment, Actor: "agent:implementer-2", Text: "Handoff to review"},
		{Kind: journal.Transition, Transition: &journal.TransitionEntry{From: "in_progress", To: "in_review"}},
		{Kind: journal.Review, Actor: "agent:reviewer-1", Review: &journal.ReviewEntry{Verdict: "changes_requested"}},
		{Kind: journal.Comment, Actor: "agent:implementer-2", Text: "Newest work"},
	}}
	options := tui.Options{Width: 90, Height: 45, Projects: []tui.Status{{Tickets: []tui.TicketRow{row, {Ref: "#2", State: "planning", Title: "Other ticket", Journal: []journal.Entry{{Kind: journal.Comment, Text: "Unrelated history"}}}}}}}
	m := newModel(t, options)
	clicked, _ := m.Update(tea.MouseMsg{X: 4, Y: 2, Button: tea.MouseButtonLeft, Action: tea.MouseActionRelease})
	opened := press(newModel(t, options), "enter")
	if clicked.View() != opened.View() {
		t.Fatal("click and Enter show different history")
	}
	for _, model := range []tui.Model{clicked.(tui.Model), opened} {
		view := plain(model.View())
		if strings.Count(view, "Repeated checkpoint") != 2 || strings.Contains(view, "Unrelated history") {
			t.Errorf("history lost distinct attempts or mixed tickets:\n%s", view)
		}
		for _, want := range []string{"Newest work", "reviewer-1", "Handoff to review", "implementer-2", "implementer-1", "Handoff to implementation", "planner-1", "Oldest work"} {
			_, rest, ok := strings.Cut(view, want)
			if !ok {
				t.Fatalf("history omits or misorders %q:\n%s", want, view)
			}
			view = rest
		}
		if !strings.Contains(plain(press(model, "pgdown", "pgdown").View()), "Oldest work") {
			t.Error("oldest entry is unreachable")
		}
	}
	if !strings.Contains(footerOf(opened), "journal") {
		t.Error("detail footer omits the journal key")
	}
}
