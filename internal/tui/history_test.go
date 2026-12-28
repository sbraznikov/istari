package tui_test

import (
	"fmt"
	"regexp"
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

func TestWorkTimelineShowsStylesActorsAndAssociatedAnswers(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name               string
		entry              journal.Entry
		label, text, color string
	}{
		{"checkpoint", journal.Entry{Kind: journal.Checkpoint, Checkpoint: &journal.CheckpointEntry{Done: "Saved tests", Commit: "1234567890", Red: true}}, "checkpoint", "Saved tests · 1234567, red", "err"},
		{"plan", journal.Entry{Kind: journal.Plan, Plan: &journal.PlanEntry{Summary: "Plan summary", Slices: []string{"one"}, Seams: []string{"model"}}}, "plan", "1 slices · 1 seams · Plan summary", "review"},
		{"review", journal.Entry{Kind: journal.Review, Review: &journal.ReviewEntry{Verdict: "rework", Summary: "Review summary"}}, "review", "rework · Review summary", "review"},
		{"ci", journal.Entry{Kind: journal.CI, CI: &journal.CIEntry{Check: "test failed", Commit: "abcdef1234"}}, "ci", "test failed · abcdef1", "err"},
		{"question", journal.Entry{Kind: journal.Question, Text: "Which target?"}, "question", "Which target?", "text"},
		{"answer", journal.Entry{Kind: journal.Answer, Text: "Use local refs"}, "answer", "Use local refs", "text"},
		{"decision", journal.Entry{Kind: journal.Decision, Decision: &journal.DecisionEntry{Problem: "Where to save?"}}, "decision", "Where to save?", "warn"},
		{"comment", journal.Entry{Kind: journal.Comment, Text: "Checked recovery"}, "comment", "Checked recovery", "text"},
		{"stage", journal.Entry{Kind: journal.Transition, Transition: &journal.TransitionEntry{From: "ready", To: "planning"}}, "planning", "Started planning.", "review"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := tc.entry
			e.At = time.Date(2026, 12, 28, 16, 32, 0, 0, time.FixedZone("east", 2*60*60))
			e.Actor = "agent:planner-1"
			options := tui.Options{Theme: signalTheme(), Profile: tui.ProfileTrueColor, Width: 90, Height: 25, Projects: []tui.Status{{Tickets: []tui.TicketRow{{Ref: "#1", Title: "Work", State: "planning", Journal: []journal.Entry{e}}}}}}
			view := press(newModel(t, options), "enter").View()
			line := lineOf(t, view, "●")
			for _, want := range []string{"14:32 ● " + tc.label + " planner-1", tc.text} {
				if !strings.Contains(plain(line), want) {
					t.Errorf("timeline line = %q, want %q", plain(line), want)
				}
			}
			if got := runeRoles(line, "●"); len(got) != 1 || got[0] != tc.color {
				t.Errorf("dot roles = %v, want %s", got, tc.color)
			}
			if !regexp.MustCompile("\x1b\\[[0-9;]*1[0-9;]*m" + tc.label).MatchString(line) {
				t.Errorf("entry type is not bold: %q", line)
			}
			options.Profile = tui.ProfileNoColor
			if !strings.Contains(plain(press(newModel(t, options), "enter").View()), tc.text) {
				t.Error("monochrome history lost entry text")
			}
		})
	}
	t.Run("associations", func(t *testing.T) {
		t.Parallel()
		entries := []journal.Entry{
			{Kind: journal.Question, ID: "q1", Text: "First question"},
			{Kind: journal.Answer, ID: "q1", Actor: "human:owner", Text: "First answer"},
			{Kind: journal.Answer, ID: "q1", Actor: "human:owner", Text: "First answer"},
			{Kind: journal.Question, ID: "q2", Text: "Second question"},
			{Kind: journal.Answer, ID: "q2", Text: "Second answer"},
			{Kind: journal.Question, ID: "q3", Text: "Unanswered question"},
			{Kind: journal.Answer, ID: "missing", Text: "Orphan answer"},
			{Kind: journal.Decision, Decision: &journal.DecisionEntry{Problem: "Where to save?", Chosen: "A", ChosenBy: "human:owner", Options: []journal.Option{{Letter: "A", Gist: "Local refs"}}}},
		}
		m := press(newModel(t, tui.Options{Width: 90, Height: 35, Projects: []tui.Status{{Tickets: []tui.TicketRow{{Ref: "#1", Title: "Work", State: "planning", Journal: entries}}}}}), "enter")
		view := plain(m.View())
		if strings.Count(view, "│ answer: First answer · owner") != 2 {
			t.Errorf("distinct recorded answers were lost:\n%s", view)
		}
		for _, want := range []string{"Where to save?", "│ choice: Local refs · owner", "Orphan answer", "Unanswered question", "Second question", "│ answer: Second answer", "First question", "│ answer: First answer"} {
			_, rest, ok := strings.Cut(view, want)
			if !ok {
				t.Fatalf("association omits or misorders %q:\n%s", want, view)
			}
			view = rest
		}
	})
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

func TestDefaultHistoryKeepsPendingItemsAndOnDemandJournalAndRunAccess(t *testing.T) {
	t.Parallel()
	var opened []string
	row := tui.TicketRow{Ref: "#1", Title: "Restore checkpoint", State: "in_progress", Children: []string{"#2"}, Runs: []tui.TicketRun{{ID: "attempt-1", Profile: "implementer-1"}, {ID: "attempt-2", Profile: "implementer-2"}}, Journal: []journal.Entry{
		{Kind: journal.Comment, Text: "Checked recovery rules"},
		{Kind: journal.Note, Text: "command_execution private raw events"},
		{Kind: journal.Question, ID: "answered", Text: "Previous question"},
		{Kind: journal.Answer, ID: "answered", Text: "Previous answer"},
		{Kind: journal.Decision, Decision: &journal.DecisionEntry{Problem: "Choose snapshot storage", Status: "proposed", Recommended: "A", Options: []journal.Option{{Letter: "A", Gist: "Local refs"}}}},
		{Kind: journal.CI, CI: &journal.CIEntry{Check: "test failed", Output: "CI raw output"}},
		{Kind: journal.Checkpoint, Checkpoint: &journal.CheckpointEntry{Done: "Saved recovery", Checks: map[string]string{"test": "red"}, Failures: map[string]string{"test": "checkpoint raw output"}}},
	}}
	row.WorkState.PR = "https://github.com/acme/service/pull/42"
	m := press(newModel(t, tui.Options{Width: 90, Height: 45, Projects: []tui.Status{{Tickets: []tui.TicketRow{row, {Ref: "#2", Title: "Child recovery", State: "in_review"}}, Waiting: []tui.WaitingItem{{Ticket: "#1", Kind: tui.WaitingQuestion, Question: "pending", Text: "Keep current files?"}}}}, RunLog: func(id string) ([]string, error) {
		opened = append(opened, id)
		return []string{"Full transcript"}, nil
	}}), "enter")
	view := plain(m.View())
	for _, want := range []string{"Restore checkpoint", "Keep current files?", "Choose snapshot storage", "WORK HISTORY", "Saved recovery", "Checked recovery rules", "✗ test", "Review", "Child recovery"} {
		_, rest, ok := strings.Cut(view, want)
		if !ok {
			t.Fatalf("default detail omits or misorders %q:\n%s", want, view)
		}
		view = rest
	}
	view = plain(m.View())
	if !strings.Contains(view, row.WorkState.PR) {
		t.Error("delivery link is missing")
	}
	for _, hidden := range []string{"command_execution", "raw events", "CI raw output", "checkpoint raw output", "Full transcript", "RUN HISTORY"} {
		if strings.Contains(view, hidden) {
			t.Errorf("default history includes %q", hidden)
		}
	}
	if !strings.Contains(plain(press(m, "J").View()), "command_execution private raw events") {
		t.Error("journal does not retain technical notes")
	}
	if press(m, "J", "J").View() != m.View() {
		t.Error("J does not return to default history")
	}
	if !strings.Contains(plain(press(m, "A").View()), "PREVIOUS ANSWERS") {
		t.Error("A does not show previous answers")
	}
	m = press(m, "R")
	if !strings.Contains(plain(m.View()), "attempt-1 implementer-1") {
		t.Error("R does not show recorded runs")
	}
	m = press(m, "l", "esc", "]", "l")
	if strings.Join(opened, ",") != "attempt-1,attempt-2" || !strings.Contains(plain(m.View()), "Full transcript") {
		t.Errorf("recorded run logs = %v, want both attempts", opened)
	}
}

func TestHistoryScrollsByLinesAndPagesAndKeepsLogicalEntryRanges(t *testing.T) {
	t.Parallel()
	for _, width := range []int{90, 150} {
		t.Run(fmt.Sprint(width), func(t *testing.T) {
			t.Parallel()
			row := tui.TicketRow{Ref: "#1", Title: "History navigation", State: "planning"}
			for i := 1; i <= 20; i++ {
				row.Journal = append(row.Journal, journal.Entry{Kind: journal.Comment, Text: fmt.Sprintf("Entry %02d\ncontinued work\nlast line %02d", i, i)})
			}
			m := newModel(t, tui.Options{Width: width, Height: 20, Projects: []tui.Status{{Tickets: []tui.TicketRow{row, {Ref: "#2", Title: "Next ticket", State: "planning", Journal: []journal.Entry{{Kind: journal.Comment, Text: "Next history"}}}}}}})
			board := m.View()
			m = press(m, "enter")
			initial := m.View()
			view := plain(initial)
			if !regexp.MustCompile(`WORK HISTORY · UTC\s+1–[1-5] of 20`).MatchString(view) || !strings.Contains(view, "older entries") {
				t.Fatalf("initial range counts wrapped lines or lacks older entries:\n%s", view)
			}
			if !strings.Contains(footerOf(m), "scroll") {
				t.Error("detail footer omits scrolling")
			}
			for _, pair := range [][2]string{{"down", "up"}, {"ctrl+d", "ctrl+u"}, {"pgdown", "pgup"}} {
				if press(m, pair[0]).View() == initial {
					t.Errorf("%s did not scroll", pair[0])
				}
				if press(m, pair[0], pair[1]).View() != initial {
					t.Errorf("%s did not restore the newest position", pair[1])
				}
			}
			seen := ""
			for range 100 {
				seen += plain(m.View())
				m = press(m, "down")
			}
			for i := 1; i <= 20; i++ {
				if !strings.Contains(seen, fmt.Sprintf("Entry %02d", i)) {
					t.Errorf("scroll lost entry %d", i)
				}
			}
			bottom := m.View()
			if !strings.Contains(plain(bottom), "last line 01") || strings.Contains(plain(bottom), "older entries") {
				t.Error("oldest entry is unreachable or has an older-entry indicator")
			}
			if press(m, "pgdown").View() != bottom || press(m, "up").View() == bottom {
				t.Error("bottom offset is not clamped")
			}
			next, _ := m.Update(tea.WindowSizeMsg{Width: width - 10, Height: 24})
			m = next.(tui.Model)
			if !strings.Contains(plain(m.View()), "last line 01") || press(m, "up").View() == m.View() {
				t.Error("resize did not clamp the oldest position")
			}
			for range 100 {
				m = press(m, "up")
			}
			if !strings.Contains(plain(m.View()), "Entry 20") {
				t.Error("cannot return to newest entry")
			}
			next, _ = m.Update(tea.WindowSizeMsg{Width: width, Height: 20})
			m = next.(tui.Model)
			if press(m, "esc").View() != board {
				t.Error("Escape changed board selection or scroll")
			}
			if !strings.Contains(plain(press(m, "esc", "down", "enter").View()), "Next history") {
				t.Error("another ticket did not reset the detail position")
			}
		})
	}
}
