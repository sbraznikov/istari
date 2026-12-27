package tui_test

import (
	"strings"
	"testing"
	"time"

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
	for _, hidden := range []string{"command_execution", "planning →", "unknown", "unavailable", "internal command output", "JOURNAL", "WORK STATE", "RUN HISTORY"} {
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

func TestHistoryKeepsRecentResultsAndTheJournalRetainsOlderEntries(t *testing.T) {
	t.Parallel()
	row := tui.TicketRow{Ref: "#1", State: "planning", Title: "Export", Journal: []journal.Entry{{Kind: journal.Answer, Text: "Old answer"}}}
	for _, name := range []string{"One", "Two", "Three", "Four", "Five", "Six", "Seven", "Eight", "Eight"} {
		row.Journal = append(row.Journal, journal.Entry{Kind: journal.Checkpoint, Checkpoint: &journal.CheckpointEntry{Done: name}})
	}
	m := press(newModel(t, tui.Options{Width: 90, Height: 45, Projects: []tui.Status{{Tickets: []tui.TicketRow{row}}}}), "enter")
	view := plain(m.View())
	if strings.Contains(view, "Old answer") || strings.Count(view, "Eight") != 1 || !strings.Contains(view, "One") {
		t.Error("expected eight recent distinct outcomes")
	}
	if !strings.Contains(plain(press(m, "J").View()), "Old answer") {
		t.Error("journal lost the old answer")
	}
	if !strings.Contains(footerOf(m), "journal") {
		t.Error("detail footer omits the journal key")
	}
}
