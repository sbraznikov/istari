package tui_test

import (
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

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
		{"green checkpoint", journal.Entry{Kind: journal.Checkpoint, Checkpoint: &journal.CheckpointEntry{Done: "Saved work"}}, "checkpoint", "Saved work", "ok"},
		{"checkpoint", journal.Entry{Kind: journal.Checkpoint, Checkpoint: &journal.CheckpointEntry{Done: "Saved tests", Commit: "1234567890", Red: true}}, "checkpoint", "Saved tests · 1234567, red", "err"},
		{"plan", journal.Entry{Kind: journal.Plan, Plan: &journal.PlanEntry{Summary: "Plan summary", Slices: []string{"one"}, Seams: []string{"model"}}}, "plan", "1 slices · 1 seams · Plan summary", "review"},
		{"review", journal.Entry{Kind: journal.Review, Review: &journal.ReviewEntry{Verdict: "rework", Summary: "Review summary"}}, "review", "rework · Review summary", "review"},
		{"ci", journal.Entry{Kind: journal.CI, CI: &journal.CIEntry{Check: "test failed", Commit: "abcdef1234"}}, "ci", "test failed · abcdef1", "err"},
		{"question", journal.Entry{Kind: journal.Question, Text: "Which target?"}, "question", "Which target?", "info"},
		{"answer", journal.Entry{Kind: journal.Answer, Text: "Use local refs"}, "answer", "Use local refs", "info"},
		{"decision", journal.Entry{Kind: journal.Decision, Decision: &journal.DecisionEntry{Problem: "Where to save?"}}, "decision", "Where to save?", "warn"},
		{"comment", journal.Entry{Kind: journal.Comment, Text: "Checked recovery"}, "comment", "Checked recovery", "info"},
		{"stage", journal.Entry{Kind: journal.Transition, Transition: &journal.TransitionEntry{From: "ready", To: "planning"}}, "planning", "Started planning.", "review"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := tc.entry
			e.At = time.Date(2026, 12, 28, 16, 32, 0, 0, time.FixedZone("east", 2*60*60))
			e.Actor = "agent:planner-1"
			theme := signalTheme()
			theme.Colors[tui.RoleInfo] = "#112233"
			options := tui.Options{Theme: theme, Profile: tui.ProfileTrueColor, Width: 90, Height: 25, Projects: []tui.Status{{Tickets: []tui.TicketRow{{Ref: "#1", Title: "Work", State: "planning", Journal: []journal.Entry{e}}}}}}
			view := press(newModel(t, options), "enter").View()
			line := lineOf(t, view, "●")
			for _, want := range []string{"14:32 ● " + tc.label + " planner-1", tc.text} {
				if !strings.Contains(plain(line), want) {
					t.Errorf("timeline line = %q, want %q", plain(line), want)
				}
			}
			color := map[string]string{"ok": "38;2;0;255;0", "err": "38;2;255;0;0", "review": "38;2;255;0;255", "warn": "38;2;255;255;0", "info": "38;2;17;34;51"}[tc.color]
			if !regexp.MustCompile("\x1b\\[[0-9;]*" + color + "[0-9;]*m●").MatchString(line) {
				t.Errorf("dot line = %q, want %s color", line, tc.color)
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
		{Kind: journal.Checkpoint, Actor: "agent:implementer-1", Checkpoint: &journal.CheckpointEntry{Done: "Repeated checkpoint", Commit: "1111111"}},
		{Kind: journal.Checkpoint, Actor: "agent:implementer-2", Checkpoint: &journal.CheckpointEntry{Done: "Repeated checkpoint", Commit: "2222222"}},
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
		if strings.Count(view, "Repeated checkpoint") != 2 || strings.Count(view, "●") != 11 || strings.Contains(view, "Unrelated history") {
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

func TestDetailShowsOnlyTheLatestPendingDecisionForEachProblem(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		status  string
		chosen  string
		pending int
	}{
		{name: "chosen proposal", status: "chosen", chosen: "A"},
		{name: "dismissed proposal", status: "dismissed"},
		{name: "repeated proposal", status: "proposed", pending: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			entries := []journal.Entry{
				{Kind: journal.Decision, Decision: &journal.DecisionEntry{Problem: "Choose snapshot storage", Status: "proposed"}},
				{Kind: journal.Decision, Decision: &journal.DecisionEntry{Problem: "Choose recovery policy", Status: "proposed"}},
				{Kind: journal.Decision, Decision: &journal.DecisionEntry{Problem: "Choose snapshot storage", Status: tc.status, Chosen: tc.chosen}},
			}
			m := press(newModel(t, tui.Options{Width: 90, Height: 45, Projects: []tui.Status{{Tickets: []tui.TicketRow{{Ref: "#1", Title: "Restore checkpoint", State: "planning", Journal: entries}}}}}), "enter")
			view := plain(m.View())
			pending, history, ok := strings.Cut(view, "WORK HISTORY")
			if !ok {
				t.Fatalf("detail omits work history:\n%s", view)
			}
			if got := strings.Count(pending, "Choose snapshot storage"); got != tc.pending {
				t.Errorf("pending snapshot decisions = %d, want %d:\n%s", got, tc.pending, pending)
			}
			if got := strings.Count(pending, "Choose recovery policy"); got != 1 {
				t.Errorf("pending recovery decisions = %d, want 1:\n%s", got, pending)
			}
			if got := strings.Count(history, "Choose snapshot storage"); got != 2 {
				t.Errorf("recorded snapshot decisions = %d, want 2:\n%s", got, history)
			}
		})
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
			var rows []tui.TicketRow
			for i := range 6 {
				rows = append(rows, tui.TicketRow{Ref: fmt.Sprintf("#earlier-%d", i), Title: fmt.Sprintf("Earlier ticket %d", i), State: "planning", Priority: "P0"})
			}
			rows = append(rows, row, tui.TicketRow{Ref: "#2", Title: "Next ticket", State: "planning", Journal: []journal.Entry{{Kind: journal.Comment, Text: "Next history"}}})
			m := newModel(t, tui.Options{Width: width, Height: 20, Projects: []tui.Status{{Tickets: rows}}})
			for range 6 {
				m = press(m, "down")
			}
			board := m.View()
			if strings.Contains(plain(board), "Earlier ticket 0") {
				t.Fatal("board fixture did not scroll before opening detail")
			}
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
				view := plain(m.View())
				seen += view
				if strings.Contains(view, "last line 01") {
					break
				}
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
			for range 10 {
				m = press(m, "pgup")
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

func TestHistoryWrapsCyrillicAndKeepsIndentedMultilineAnswersAndChoices(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name          string
		width, height int
	}{
		{"wide", 160, 60},
		{"narrow", 90, 60},
		{"boundary", 100, 60},
		{"small width", 45, 60},
		{"short", 90, 9},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			entries := []journal.Entry{
				{Kind: journal.Comment, Text: "Начало записи\n" + strings.Repeat("Ж", 180) + "КОНЕЦСЛОВА\nОтдельная строка"},
				{Kind: journal.Question, ID: "q", Actor: "agent:planner-1", Text: "Как сохранить файлы?"},
				{Kind: journal.Answer, ID: "q", Actor: "human:owner", Text: "Сохранить файлы\nВторая строка ответа"},
				{Kind: journal.Decision, Decision: &journal.DecisionEntry{Problem: "Место хранения", Chosen: "A", Options: []journal.Option{{Letter: "A", Gist: "Локальные ссылки\nВторая строка выбора"}}}},
				{Kind: journal.Comment, Text: strings.Repeat("Длинный текст для переноса внутри окна. ", 15) + "Последнее слово"},
			}
			m := press(newModel(t, tui.Options{Width: tc.width, Height: tc.height, Projects: []tui.Status{{Tickets: []tui.TicketRow{{Ref: "#1", Title: "История работы", State: "planning", Journal: entries}}}}}), "enter")
			seen := ""
			for range 100 {
				view := plain(m.View())
				seen += view
				for _, line := range strings.Split(view, "\n") {
					if lipgloss.Width(line) > tc.width {
						t.Fatalf("line width = %d, want at most %d: %s", lipgloss.Width(line), tc.width, line)
					}
					for _, continuation := range []string{"Вторая строка ответа", "Вторая строка выбора"} {
						if strings.Contains(line, continuation) && !strings.Contains(line, "      │ "+continuation) {
							t.Errorf("nested continuation lost its indent: %q", line)
						}
					}
					if strings.Contains(line, "Отдельная строка") && strings.Contains(line, "КОНЕЦСЛОВА") {
						t.Error("explicit line break was lost")
					}
				}
				if strings.Contains(view, "Отдельная строка") {
					break
				}
				m = press(m, "down")
			}
			for _, want := range []string{"Начало записи", "КОНЕЦСЛОВА", "Отдельная строка", "Вторая строка ответа", "Вторая строка выбора", "Последнее слово"} {
				if !strings.Contains(seen, want) {
					t.Errorf("scroll cannot reach %q", want)
				}
			}
			if tc.height == 60 && strings.Count(plain(press(m, "pgup", "pgup", "pgup").View()), "Ж") != 180 {
				t.Error("history cuts the unbroken Cyrillic word")
			}
		})
	}
}

func TestInboxHistoryKeepsRepliesWithQuestionsAndFoldsCode(t *testing.T) {
	t.Parallel()
	row := tui.TicketRow{Ref: "#652", Title: "Units", State: "in_progress", Journal: []journal.Entry{
		{Kind: journal.Question, ID: "q", Text: "**Which unit?**", Actor: "agent:planner"},
		{Kind: journal.Note, Text: "Earlier note"},
		{Kind: journal.Answer, ID: "q", Text: "Use `mm`.\n\n```sh\n  echo sample\n```\nLast line", Actor: "human:alex"},
	}}
	m := newModel(t, tui.Options{Width: 120, Height: 44, Projects: []tui.Status{{Tickets: []tui.TicketRow{row}}}}).Inbox()
	view := plain(m.View())
	for _, want := range []string{"Question", "Answer", "Which unit?", "Use mm.", "Show more"} {
		if !strings.Contains(view, want) {
			t.Fatalf("missing %s in %s", want, view)
		}
	}
	if strings.Contains(view, "Last line") || strings.Contains(view, "**") || strings.Index(view, "Question") > strings.Index(view, "Answer") {
		t.Fatal(view)
	}
	m = press(m, "enter")
	view = plain(m.View())
	if !strings.Contains(view, "echo sample") || strings.Contains(view, "```") || !strings.Contains(view, "Last line") {
		t.Fatal(view)
	}
	m = press(press(press(m, "down"), "down"), " ")
	if strings.Contains(plain(m.View()), "Last line") {
		t.Fatal("answer did not collapse")
	}
}

func TestInboxHistoryWrapsLongCommandsAndSeparatesDays(t *testing.T) {
	t.Parallel()
	day := time.Date(2026, 12, 30, 1, 0, 0, 0, time.UTC)
	row := tui.TicketRow{Ref: "#650", Title: "Check", State: "in_progress", Journal: []journal.Entry{
		{Kind: journal.Note, At: day.Add(-time.Hour * 2), Text: "Earlier"},
		{Kind: journal.Note, At: day, Text: "### Evidence\n```sh\n" + strings.Repeat("x", 130) + "\n```"},
	}}
	m := newModel(t, tui.Options{Width: 160, Height: 45, Projects: []tui.Status{{Tickets: []tui.TicketRow{row}}}}).Inbox()
	view := plain(press(m, "enter").View())
	if !strings.Contains(view, "29 Dec") || !strings.Contains(view, "30 Dec") || strings.Contains(view, "###") || strings.Count(view, "x") != 130 || strings.Contains(view, strings.Repeat("x", 85)) {
		t.Fatalf("incorrect date or command layout:\n%s", view)
	}
}
