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

func TestCompletionKeepsOpenDetailAndExposesTheSelectedDoneCard(t *testing.T) {
	t.Parallel()
	m := newModel(t, tui.Options{Width: 80, Height: 30, Projects: []tui.Status{{Tickets: []tui.TicketRow{{Ref: "#1", Title: "Selected work", State: "in_progress"}, {Ref: "#2", Title: "Other work", State: "planning"}}}}, Poll: func() (tui.PollData, error) {
		return tui.PollData{Projects: []tui.Status{{Tickets: []tui.TicketRow{{Ref: "#1", Title: "Selected work", State: "done"}, {Ref: "#2", Title: "Other work", State: "planning"}}}}}, nil
	}})
	m = press(m, "j", "enter")
	next, _ := m.Update(tui.PollMsg{})
	if view := plain(next.View()); !strings.Contains(view, "Selected work") || strings.Contains(view, "Other work") {
		t.Fatalf("completion changed open detail:\n%s", view)
	}
	m = press(next.(tui.Model), "esc")
	if view := plain(m.View()); !strings.Contains(view, "> #1") {
		t.Errorf("completed selection is hidden:\n%s", view)
	}
}

func TestRetainedRunLogsCanBeSelectedWithoutAnActiveSlot(t *testing.T) {
	t.Parallel()
	var opened []string
	m := newModel(t, tui.Options{Width: 80, Height: 30, Projects: []tui.Status{{Tickets: []tui.TicketRow{{Ref: "#1", State: "done", Runs: []tui.TicketRun{{ID: "old"}, {ID: "recent"}}}}}}, RunLog: func(id string) ([]string, error) {
		opened = append(opened, id)
		return []string{"Retained transcript"}, nil
	}})
	press(m, "D", "enter", "R", "l", "esc", "]", "l")
	if strings.Join(opened, ",") != "old,recent" {
		t.Errorf("opened logs = %v, want old and recent", opened)
	}
}

func TestBlockedBoardIncludesKnownUnfinishedDependenciesWithoutRequestingAnAnswer(t *testing.T) {
	t.Parallel()
	m := newModel(t, tui.Options{Width: 180, Height: 30, Projects: []tui.Status{{Tickets: []tui.TicketRow{
		{Ref: "#1", Title: "Dependent work", State: "planning", Needs: []string{"#2"}},
		{Ref: "#2", Title: "Dependency work", State: "in_progress"},
		{Ref: "#3", Title: "Available work", State: "planning", Needs: []string{"#4"}},
		{Ref: "#4", Title: "Completed dependency", State: "done"},
		{Ref: "#5", Title: "Soft dependency work", State: "planning", Needs: []string{"#2"}, Soft: []string{"#2"}},
	}}}})
	view := plain(press(m, "f", "f", "f").View())
	for _, want := range []string{"1 blocked", "Needs you 0", "Dependent work"} {
		if !strings.Contains(view, want) {
			t.Errorf("blocked board omits %q:\n%s", want, view)
		}
	}
	if strings.Contains(view, "Available work") || strings.Contains(view, "Dependency work") || strings.Contains(view, "Soft dependency work") {
		t.Errorf("blocked board includes unblocked tickets:\n%s", view)
	}
}

func TestSelectedBoardCardHasSurfaceFillAndLongTitlesFitTheTerminal(t *testing.T) {
	t.Parallel()
	m := newModel(t, tui.Options{Profile: tui.ProfileTrueColor, Width: 60, Height: 20, Projects: []tui.Status{{Tickets: []tui.TicketRow{
		{Ref: "#1", Title: strings.Repeat("Long title ", 20), State: "planning"},
		{Ref: "#2", Title: "Next ticket", State: "planning"},
	}}}})
	for _, key := range []string{"", "j"} {
		m = press(m, key)
		found := false
		for _, line := range strings.Split(m.View(), "\n") {
			if strings.Contains(plain(line), "> ") {
				found = true
				if !strings.Contains(line, "48;2;38;43;54") {
					t.Errorf("selected card has no surface fill: %q", line)
				}
			}
			if len([]rune(plain(line))) > 60 {
				t.Errorf("line exceeds terminal width: %q", plain(line))
			}
		}
		if !found {
			t.Fatal("board has no selection mark")
		}
	}
}

func TestBoardDetailShowsTheRecordedPlan(t *testing.T) {
	t.Parallel()
	m := newModel(t, tui.Options{Width: 80, Height: 60, Projects: []tui.Status{{Tickets: []tui.TicketRow{
		{Ref: "#1", Title: "Planned work", State: "planning", Journal: []journal.Entry{
			{Kind: journal.Plan, Plan: &journal.PlanEntry{Summary: "Replace the ticket screens", Slices: []string{"Add the board", "Add ticket detail"}, Seams: []string{"Public Model Update and View"}}},
		}},
	}}}})
	view := plain(press(m, "enter").View())
	for _, want := range []string{"Replace the ticket screens", "Add the board", "Add ticket detail", "Public Model Update and View"} {
		if !strings.Contains(view, want) {
			t.Errorf("detail omits plan content %q:\n%s", want, view)
		}
	}
}

func TestNarrowBoardHeaderKeepsProjectAndRequiredCounts(t *testing.T) {
	t.Parallel()
	m := newModel(t, tui.Options{Width: 80, Height: 20, Agents: tui.AgentsData{Slots: make([]tui.Slot, 4)}, Projects: []tui.Status{{Project: "billing", Running: 1, DoneToday: 2, Tickets: []tui.TicketRow{{Ref: "#1", State: "planning", Hold: "needs_input"}}, Waiting: []tui.WaitingItem{{Ticket: "#1", Kind: tui.WaitingQuestion, Text: "Which target?"}}}}})
	header := strings.Split(plain(m.View()), "\n")[0]
	for _, want := range []string{"billing", "1/4 slots", "1 blocked", "Needs you 1", "2 done today"} {
		if !strings.Contains(header, want) {
			t.Errorf("narrow header omits %q: %s", want, header)
		}
	}
}

func TestNeedsYouShortcutReplacesThePausedFilter(t *testing.T) {
	t.Parallel()
	m := newModel(t, tui.Options{Width: 180, Height: 30, Projects: []tui.Status{{Tickets: []tui.TicketRow{
		{Ref: "#1", Title: "Paused work", State: "in_progress", Hold: "paused"},
		{Ref: "#2", Title: "Question work", State: "new"},
	}, Waiting: []tui.WaitingItem{{Ticket: "#2", Kind: tui.WaitingQuestion, Text: "Which target?"}}}}})
	view := plain(press(m, "f", "f", "f", "f", "n").View())
	if !strings.Contains(view, "Question work") || strings.Contains(view, "Paused work") || !strings.Contains(view, "filter Needs You") {
		t.Errorf("Needs You does not replace the previous filter:\n%s", view)
	}
}

func TestWideBoardPlacesStagesBesideEachOtherAndMouseOpensTheClickedColumn(t *testing.T) {
	t.Parallel()
	m := newModel(t, tui.Options{Width: 260, Height: 30, Projects: []tui.Status{{Tickets: []tui.TicketRow{
		{Ref: "#1", Title: "Implementation work", State: "in_progress"},
		{Ref: "#2", Title: "Planning work", State: "planning"},
	}}}})
	heading := strings.Split(plain(m.View()), "\n")[1]
	for _, want := range []string{"Planning", "Implementation", "Review", "Delivery"} {
		if !strings.Contains(heading, want) {
			t.Errorf("wide heading omits %q: %s", want, heading)
		}
	}
	next, _ := m.Update(tea.MouseMsg{X: 10, Y: 2, Button: tea.MouseButtonLeft, Action: tea.MouseActionRelease})
	if view := plain(next.View()); !strings.Contains(view, "WORK STATE") || !strings.Contains(view, "Planning work") {
		t.Errorf("mouse did not open the Planning column:\n%s", view)
	}
}

func TestBoardDiffShortcutOpensPullRequestFilesAndIgnoresDirectDelivery(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"pull_request", "direct"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			var opened []string
			row := tui.TicketRow{Ref: "#1", Title: "Delivery", State: "awaiting_approval", DeliveryMode: mode}
			row.WorkState.PR = "https://github.com/acme/service/pull/42"
			m := newModel(t, tui.Options{Width: 80, Height: 30, Projects: []tui.Status{{Tickets: []tui.TicketRow{row}}}, OpenURL: func(url string) error {
				opened = append(opened, url)
				return nil
			}})
			press(m, "enter", "d")
			if mode == "direct" {
				if len(opened) != 0 {
					t.Errorf("direct delivery opens PR files: %v", opened)
				}
			} else if len(opened) != 1 || opened[0] != "https://github.com/acme/service/pull/42/files" {
				t.Errorf("diff URLs = %v, want PR files", opened)
			}
		})
	}
}

func TestBoardDetailCanCollapseJournalAndExpandPreviousAnswers(t *testing.T) {
	t.Parallel()
	m := newModel(t, tui.Options{Width: 80, Height: 60, Projects: []tui.Status{{Tickets: []tui.TicketRow{
		{Ref: "#1", Title: "Answered work", State: "planning", Journal: []journal.Entry{
			{Kind: journal.Question, ID: "q1", Text: "Which target?"},
			{Kind: journal.Answer, ID: "q1", Text: "Use the release branch", Actor: "human:alex"},
		}},
	}}}})
	m = press(m, "enter", "J")
	if view := plain(m.View()); strings.Contains(view, "Use the release branch") {
		t.Fatalf("collapsed journal still shows its answer:\n%s", view)
	}
	m = press(m, "A")
	if view := plain(m.View()); !strings.Contains(view, "PREVIOUS ANSWERS") || !strings.Contains(view, "Use the release branch") {
		t.Errorf("expanded previous answers omit the recorded answer:\n%s", view)
	}
}

func TestBoardDetailShowsCheckpointEvidenceAndReviewFindings(t *testing.T) {
	t.Parallel()
	m := newModel(t, tui.Options{Width: 80, Height: 70, Projects: []tui.Status{{Tickets: []tui.TicketRow{
		{Ref: "#1", Title: "Reviewed work", State: "in_review", Journal: []journal.Entry{
			{Kind: journal.Checkpoint, Checkpoint: &journal.CheckpointEntry{Done: "Add the board", Commit: "abcdef1234567890", Files: []string{"internal/tui/board.go"}, Checks: map[string]string{"typecheck": "green", "test": "red"}}},
			{Kind: journal.Review, Review: &journal.ReviewEntry{Verdict: "rework", Summary: "Keep the selected card visible", Findings: []string{"Restore focus after refresh"}}},
		}},
	}}}})
	view := plain(press(m, "enter").View())
	for _, want := range []string{"abcdef1234567890", "internal/tui/board.go", "test: red", "typecheck: green", "Keep the selected card visible", "Restore focus after refresh"} {
		if !strings.Contains(view, want) {
			t.Errorf("detail omits evidence %q:\n%s", want, view)
		}
	}
}

func TestBoardPendingQuestionKeepsMarkdownHighlightingWithoutColor(t *testing.T) {
	t.Parallel()
	m := newModel(t, tui.Options{Profile: tui.ProfileNoColor, Width: 80, Height: 40, Projects: []tui.Status{{Tickets: []tui.TicketRow{
		{Ref: "#1", Title: "Question", State: "planning"},
	}, Waiting: []tui.WaitingItem{{Ticket: "#1", Kind: tui.WaitingQuestion, Text: "# Choose the scope\n\nUse `tenant`?"}}}}})
	view := press(m, "enter").View()
	if !regexp.MustCompile("\x1b\\[[0-9;]*1[0-9;]*m# Choose the scope").MatchString(view) || !strings.Contains(plain(view), "Use `tenant`?") {
		t.Errorf("pending question lost Markdown text or heading emphasis:\n%s", view)
	}
}

func TestBoardDetailReportsUnavailableTicketContent(t *testing.T) {
	t.Parallel()
	m := newModel(t, tui.Options{Width: 80, Height: 60, Projects: []tui.Status{{Tickets: []tui.TicketRow{
		{Ref: "#1", Title: "Ticket content", State: "planning", URL: "https://github.com/acme/service/issues/1"},
	}}}})
	view := plain(press(m, "enter").View())
	for _, want := range []string{"Description unavailable", "Acceptance criteria unavailable", "https://github.com/acme/service/issues/1", "Next step        unknown"} {
		if !strings.Contains(view, want) {
			t.Errorf("detail omits %q:\n%s", want, view)
		}
	}
}

func TestBoardDetailShowsElapsedTimeForTheRecordedRun(t *testing.T) {
	t.Parallel()
	m := newModel(t, tui.Options{Width: 80, Height: 40,
		Clock:    func() time.Time { return time.Date(2026, 12, 27, 12, 5, 0, 0, time.UTC) },
		Projects: []tui.Status{{Tickets: []tui.TicketRow{{Ref: "#1", Title: "Active work", State: "in_progress"}}}},
		Agents:   tui.AgentsData{Slots: []tui.Slot{{Run: &tui.SlotRun{Ref: "#1", Started: time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)}}}},
	})
	if view := plain(press(m, "enter").View()); !strings.Contains(view, "Elapsed 5m") {
		t.Fatalf("detail omits recorded run elapsed time:\n%s", view)
	}
}

func TestBoardNavigationSkipsCompletedTicketsOutsideTheRecentWindow(t *testing.T) {
	t.Parallel()
	m := newModel(t, tui.Options{Width: 80, Height: 40, Projects: []tui.Status{{Tickets: []tui.TicketRow{
		{Ref: "#1", Title: "Available work", State: "planning"},
		{Ref: "#2", Title: "Old completed work", State: "done", Completed: time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)},
	}}}})
	view := plain(press(m, "D", "j", "enter").View())
	if strings.Contains(view, "Old completed work") || !strings.Contains(view, "Available work") {
		t.Fatalf("navigation opened a hidden history card:\n%s", view)
	}
	view = plain(press(m, "H", "j", "enter").View())
	if !strings.Contains(view, "Old completed work") {
		t.Fatalf("history cannot open the completed card:\n%s", view)
	}
}

func TestBoardDetailPageScrollReachesTheJournal(t *testing.T) {
	t.Parallel()
	m := newModel(t, tui.Options{Width: 80, Height: 12, Projects: []tui.Status{{Tickets: []tui.TicketRow{
		{Ref: "#1", Title: "Long detail", State: "planning"},
	}}}})
	m = press(m, "enter", "pgdown", "pgdown", "pgdown")
	if view := plain(m.View()); !strings.Contains(view, "JOURNAL") {
		t.Errorf("page scrolling does not reach the journal:\n%s", view)
	}
}

func TestBoardNavigationFollowsStageOrderBeforePriority(t *testing.T) {
	t.Parallel()
	m := newModel(t, tui.Options{Width: 80, Height: 30, Projects: []tui.Status{{Tickets: []tui.TicketRow{
		{Ref: "#1", Title: "Ready ticket", State: "planning", Priority: "P3"},
		{Ref: "#2", Title: "Review ticket", State: "in_review", Priority: "P0"},
	}}}})
	view := plain(press(m, "enter").View())
	if !strings.Contains(view, "Ready ticket") || strings.Contains(view, "Review ticket") {
		t.Fatalf("first card detail =\n%s, want Ready ticket", view)
	}
	view = plain(press(m, "j", "enter").View())
	if !strings.Contains(view, "Review ticket") || strings.Contains(view, "Ready ticket") {
		t.Errorf("next card detail =\n%s, want Review ticket", view)
	}
}

func TestBoardChildDetailLinksItsParent(t *testing.T) {
	t.Parallel()
	m := newModel(t, tui.Options{Width: 80, Height: 30, Projects: []tui.Status{{Tickets: []tui.TicketRow{
		{Ref: "#1", Title: "Parent", State: "in_progress", Children: []string{"#2"}},
		{Ref: "#2", Title: "Child", State: "planning"},
	}}}})
	view := plain(press(m, "enter").View())
	if !strings.Contains(view, "parent #1") {
		t.Errorf("child detail has no parent link:\n%s", view)
	}
}

func TestBoardShowsTheRecordedQueueReasonWithoutAnAgent(t *testing.T) {
	t.Parallel()
	m := newModel(t, tui.Options{Width: 80, Height: 30, Projects: []tui.Status{{Tickets: []tui.TicketRow{
		{Ref: "#1", Title: "Queued work", State: "planning", Waiting: "plan: queued"},
	}}}})
	for _, view := range []string{plain(m.View()), plain(press(m, "enter").View())} {
		if !strings.Contains(view, "plan: queued") {
			t.Errorf("queue reason is absent:\n%s", view)
		}
	}
}

func TestBoardSortUsesLastActivityInsteadOfSpend(t *testing.T) {
	t.Parallel()
	m := newModel(t, tui.Options{Width: 80, Height: 30, Projects: []tui.Status{{Tickets: []tui.TicketRow{
		{Ref: "#1", Title: "Old expensive work", State: "planning", Spent: 50},
		{Ref: "#2", Title: "Recent work", State: "planning", Updated: time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)},
	}}}})
	view := plain(press(m, "s", "s").View())
	if strings.Index(view, "Recent work") > strings.Index(view, "Old expensive work") {
		t.Errorf("last activity sort puts old work first:\n%s", view)
	}
}

func TestBoardDetailShowsRecordedActivityAndFamily(t *testing.T) {
	t.Parallel()
	m := newModel(t, tui.Options{Width: 80, Height: 50, Projects: []tui.Status{{Tickets: []tui.TicketRow{
		{Ref: "#1", Title: "Parent", State: "in_progress", Children: []string{"#2", "#3"}, CompletedChildren: 1},
	}}}, Agents: tui.AgentsData{Slots: []tui.Slot{{Profile: "implementer-1", Run: &tui.SlotRun{Ref: "#1", Stage: "implement", Detail: "saving checkpoint"}}}}})
	view := plain(press(m, "enter").View())
	for _, want := range []string{"saving checkpoint", "implementer-1", "1/2 children", "#2", "Last activity", "unknown"} {
		if !strings.Contains(view, want) {
			t.Errorf("detail has no %q:\n%s", want, view)
		}
	}
}

func TestBoardHelpShowsTheBoardControls(t *testing.T) {
	t.Parallel()
	m := newModel(t, tui.Options{Width: 180, Height: 100})
	view := plain(press(m, "?").View())
	for _, want := range []string{"Needs You", "History", "stop active run", "hjkl", "sort"} {
		if !strings.Contains(view, want) {
			t.Errorf("help has no %q", want)
		}
	}
	if strings.Contains(view, "switch tab") {
		t.Error("help still lists tab navigation")
	}
}

func TestBoardRefreshKeepsTheOpenTicketWhenItsStageChanges(t *testing.T) {
	t.Parallel()
	m := newModel(t, tui.Options{Width: 120, Height: 30, Projects: []tui.Status{{Tickets: []tui.TicketRow{
		{Ref: "#1", Title: "First ticket", State: "planning"},
		{Ref: "#2", Title: "Selected ticket", State: "planning"},
	}}}, Poll: func() (tui.PollData, error) {
		return tui.PollData{Projects: []tui.Status{{Tickets: []tui.TicketRow{
			{Ref: "#2", Title: "Selected ticket", State: "in_review", Priority: "P0"},
			{Ref: "#1", Title: "First ticket", State: "planning"},
		}}}}, nil
	}})
	m = press(m, "j", "enter")
	next, _ := m.Update(tui.PollMsg{})
	view := plain(next.View())
	for _, want := range []string{"Planning (", "WORK STATE", "Selected ticket"} {
		if !strings.Contains(view, want) {
			t.Errorf("wide detail has no %q:\n%s", want, view)
		}
	}
	model := next.(tui.Model)
	model = press(model, "esc", "enter")
	narrow, _ := model.Update(tea.WindowSizeMsg{Width: 80, Height: 30})
	if view := plain(narrow.View()); !strings.Contains(view, "Selected ticket") || strings.Contains(view, "First ticket") {
		t.Errorf("refresh selected another ticket:\n%s", view)
	}
}

func TestTheBoardKeepsEveryTicketInItsStage(t *testing.T) {
	t.Parallel()
	m := newModel(t, tui.Options{Width: 180, Height: 40, Profile: tui.ProfileNoColor, Projects: []tui.Status{{Project: "service", Tickets: []tui.TicketRow{
		{Ref: "#1", Title: "Unstarted", State: "new"},
		{Ref: "#2", Title: "Available", State: "ready"},
		{Ref: "#3", Title: "Held plan", State: "planning", Hold: "needs_input"},
		{Ref: "#4", Title: "Code", State: "in_progress"},
		{Ref: "#5", Title: "Check", State: "in_review"},
		{Ref: "#6", Title: "Publish", State: "awaiting_approval"},
		{Ref: "#7", Title: "Finished", State: "done"},
		{Ref: "#8", Title: "Stopped", State: "canceled"},
	}}}})
	view := plain(m.View())
	for _, want := range []string{"Planning (1)", "Implementation (1)", "Review (1)", "Delivery (1)", "Done (1)", "Held plan", "needs_input"} {
		if !strings.Contains(view, want) {
			t.Errorf("board has no %q:\n%s", want, view)
		}
	}
	for _, hidden := range []string{"Unstarted", "Available", "Finished", "Stopped"} {
		if strings.Contains(view, hidden) {
			t.Errorf("collapsed board shows %q", hidden)
		}
	}
	view = plain(press(m, "H").View())
	if !strings.Contains(view, "Stopped") || !strings.Contains(view, "Finished") {
		t.Errorf("history omits finished tickets:\n%s", view)
	}
	empty := newModel(t, tui.Options{Width: 180, Height: 40, Projects: []tui.Status{{Project: "empty"}}})
	if view := plain(empty.View()); !strings.Contains(view, "Planning (0)") {
		t.Errorf("empty column is absent:\n%s", view)
	}
}

func TestNeedsYouCountsTicketsOnceAndShowsCollapsedCards(t *testing.T) {
	t.Parallel()
	m := newModel(t, tui.Options{Width: 180, Height: 40, Projects: []tui.Status{{Project: "service", Tickets: []tui.TicketRow{
		{Ref: "#1", Title: "Two questions", State: "new", Hold: "needs_input"},
		{Ref: "#2", Title: "Manual pause", State: "planning", Hold: "paused"},
		{Ref: "#3", Title: "Dependency", State: "ready", Hold: "waiting_dependency"},
	}, Waiting: []tui.WaitingItem{
		{Ticket: "#1", Kind: tui.WaitingQuestion, Text: "First question"},
		{Ticket: "#1", Kind: tui.WaitingQuestion, Text: "Second question"},
		{Ticket: "#2", Kind: tui.WaitingHold, Hold: "paused"},
	}}}})
	if view := plain(m.View()); !strings.Contains(view, "Needs you 1") {
		t.Errorf("unique ticket count absent:\n%s", view)
	}
	view := plain(press(m, "n").View())
	for _, want := range []string{"Two questions", "First question", "Second question"} {
		if !strings.Contains(view, want) {
			t.Errorf("Needs You omits %q:\n%s", want, view)
		}
	}
	if strings.Contains(view, "Manual pause") || strings.Contains(view, "Dependency") {
		t.Errorf("Needs You requests a pause or dependency answer:\n%s", view)
	}
}

func TestBoardSearchAndFiltersStayWithinTheSelectedProject(t *testing.T) {
	t.Parallel()
	m := newModel(t, tui.Options{Width: 180, Height: 40, Projects: []tui.Status{
		{Project: "first", Tickets: []tui.TicketRow{
			{Ref: "#1", Title: "Paused work", State: "planning", Hold: "paused"},
			{Ref: "#2", Title: "Blocked work", State: "planning", Hold: "waiting_dependency"},
		}},
		{Project: "second", Tickets: []tui.TicketRow{{Ref: "#3", Title: "Other work", State: "planning"}}},
	}})
	view := plain(press(m, "f", "f", "f").View())
	if !strings.Contains(view, "Blocked work") || strings.Contains(view, "Paused work") {
		t.Errorf("Blocked filter =\n%s", view)
	}
	view = plain(press(m, "P", "/", "Other", "enter").View())
	if !strings.Contains(view, "Other work") || strings.Contains(view, "Paused work") {
		t.Errorf("project search =\n%s", view)
	}
}

func TestBoardEnterOpensDetailAndEscapeReturnsToTheCard(t *testing.T) {
	t.Parallel()
	m := newModel(t, tui.Options{Width: 80, Height: 30, Projects: []tui.Status{{Tickets: []tui.TicketRow{
		{Ref: "#1", Title: "Selected ticket", State: "planning"},
	}}}})
	before := m.View()
	view := plain(press(m, "enter").View())
	if !strings.Contains(view, "WORK STATE") || strings.Contains(view, "Planning (") {
		t.Errorf("Enter did not open narrow detail:\n%s", view)
	}
	if got := press(m, "enter", "esc").View(); got != before {
		t.Errorf("Escape did not restore the board:\n%s", plain(got))
	}
}

func TestMouseAndEnterOpenTheSameBoardCard(t *testing.T) {
	t.Parallel()
	m := newModel(t, tui.Options{Width: 80, Height: 30, Projects: []tui.Status{{Tickets: []tui.TicketRow{
		{Ref: "#1", Title: "Selected ticket", State: "planning"},
	}}}})
	clicked, _ := m.Update(tea.MouseMsg{X: 4, Y: 2, Button: tea.MouseButtonLeft, Action: tea.MouseActionRelease})
	if got, want := clicked.View(), press(m, "enter").View(); got != want {
		t.Errorf("mouse detail differs from Enter:\n%s", plain(got))
	}
}

func TestBoardDetailAnswersTheSelectedTicketsQuestion(t *testing.T) {
	t.Parallel()
	var decisions []tui.Decision
	m := newModel(t, tui.Options{Width: 80, Height: 30, Projects: []tui.Status{{Tickets: []tui.TicketRow{
		{Ref: "#1", Title: "Question ticket", State: "planning"},
	}, Waiting: []tui.WaitingItem{{Ticket: "#1", Question: "q1", Text: "Which target?", Kind: tui.WaitingQuestion}}}}, Decide: func(d tui.Decision) ([]tui.Status, error) {
		decisions = append(decisions, d)
		return nil, nil
	}})
	m = press(m, "enter")
	if view := plain(m.View()); !strings.Contains(view, "Which target?") {
		t.Errorf("detail omits the pending question:\n%s", view)
	}
	m = press(m, "a", "stable", "enter")
	next, command := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("y")})
	if command != nil {
		next.Update(command())
	}
	if len(decisions) != 1 || decisions[0].Item.Question != "q1" || decisions[0].Text != "stable" {
		t.Errorf("answer decisions = %+v, want q1 answered with stable", decisions)
	}
}

func TestPauseShowsPendingFeedbackBeforeTheAPICompletes(t *testing.T) {
	t.Parallel()
	called := false
	m := newModel(t, tui.Options{Width: 100, Height: 30, Projects: []tui.Status{{Tickets: []tui.TicketRow{{Ref: "#1", Title: "Work", State: "planning"}}}}, Decide: func(tui.Decision) ([]tui.Status, error) {
		called = true
		return nil, nil
	}})
	m = press(m, "enter", "p")
	next, command := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("y")})
	if called || command == nil || !strings.Contains(plain(next.View()), "pending") {
		t.Fatalf("pause has no pending feedback before API call: called=%v command=%v", called, command != nil)
	}
	next, _ = next.Update(command())
	if !called || !strings.Contains(plain(next.View()), "completed") {
		t.Errorf("pause result has no completed feedback:\n%s", plain(next.View()))
	}
}

func TestBoardStopTargetsTheSelectedTicketsRun(t *testing.T) {
	t.Parallel()
	var got tui.Decision
	m := newModel(t, tui.Options{Width: 100, Height: 30, Projects: []tui.Status{{Tickets: []tui.TicketRow{{Ref: "#1", Title: "Work", State: "planning"}}}}, Agents: tui.AgentsData{Slots: []tui.Slot{{Run: &tui.SlotRun{ID: "run-1", Ref: "#1"}}}}, Decide: func(d tui.Decision) ([]tui.Status, error) {
		got = d
		return nil, nil
	}})
	m = press(m, "enter", "S")
	next, command := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("y")})
	if command == nil {
		t.Fatal("stop has no command after confirmation")
	}
	next.Update(command())
	if got.Action != tui.DecisionStop || got.Run != "run-1" || got.Item.Ticket != "#1" {
		t.Errorf("stop decision = %+v, want run-1 on #1", got)
	}
}

func TestBoardHeaderShowsProjectSlotsBlockedAndCompletedTickets(t *testing.T) {
	t.Parallel()
	m := newModel(t, tui.Options{Width: 180, Height: 30, Agents: tui.AgentsData{Slots: []tui.Slot{{Profile: "implementer-1"}, {Profile: "implementer-2"}}}, Projects: []tui.Status{{Project: "service", Running: 1, DoneToday: 2, Tickets: []tui.TicketRow{
		{Ref: "#1", Title: "Blocked", State: "planning", Hold: "waiting_dependency"},
		{Ref: "#2", Title: "Paused", State: "planning", Hold: "paused"},
	}}}})
	for _, want := range []string{"service", "1/2 slots", "1 blocked", "2 done today"} {
		if view := plain(m.View()); !strings.Contains(view, want) {
			t.Errorf("header has no %q:\n%s", want, view)
		}
	}
}

func TestBoardScrollKeepsTheSelectedCardVisible(t *testing.T) {
	t.Parallel()
	var rows []tui.TicketRow
	for i := range 20 {
		rows = append(rows, tui.TicketRow{Ref: fmt.Sprintf("#%02d", i), Title: fmt.Sprintf("Ticket %02d", i), State: "planning"})
	}
	m := newModel(t, tui.Options{Width: 80, Height: 10, Projects: []tui.Status{{Tickets: rows}}})
	for range 19 {
		m = press(m, "j")
	}
	if view := plain(m.View()); !strings.Contains(view, "> #19") {
		t.Errorf("selected card is outside the viewport:\n%s", view)
	}
}

func TestPausedBoardTicketKeepsItsActiveRunAndFullLog(t *testing.T) {
	t.Parallel()
	var opened string
	m := newModel(t, tui.Options{Width: 80, Height: 30, Projects: []tui.Status{{Tickets: []tui.TicketRow{{Ref: "#1", Title: "Paused work", State: "in_progress", Hold: "paused"}}}}, Agents: tui.AgentsData{Slots: []tui.Slot{{Profile: "implementer-1", Run: &tui.SlotRun{ID: "run-1", Ref: "#1", Stage: "implement", Detail: "saving checkpoint"}}}}, RunLog: func(run string) ([]string, error) {
		opened = run
		return []string{"Full transcript"}, nil
	}})
	for _, want := range []string{"paused", "implementer-1", "saving checkpoint"} {
		if view := plain(m.View()); !strings.Contains(view, want) {
			t.Errorf("board omits %q:\n%s", want, view)
		}
	}
	m = press(m, "enter", "l")
	if view := plain(m.View()); opened != "run-1" || !strings.Contains(view, "Full transcript") {
		t.Errorf("full log = %q:\n%s", opened, view)
	}
}

func TestBoardOmitsUnstartedStagesAndKeepsQuestionsAccessible(t *testing.T) {
	t.Parallel()
	for _, width := range []int{90, 260} {
		t.Run(fmt.Sprint(width), func(t *testing.T) {
			t.Parallel()
			m := newModel(t, tui.Options{Width: width, Height: 30, Projects: []tui.Status{{Tickets: []tui.TicketRow{
				{Ref: "#1", State: "new", Title: "Unstarted"},
				{Ref: "#2", State: "ready", Title: "Queued"},
			}, Waiting: []tui.WaitingItem{{Ticket: "#2", Kind: tui.WaitingQuestion, Text: "Which target?"}}}}})
			for _, key := range []string{"B", "H", "n"} {
				view := plain(press(m, key).View())
				if strings.Contains(view, "Backlog (") || strings.Contains(view, "Ready (") || strings.Contains(view, "Unstarted") || strings.Contains(view, "Queued") != (key == "n") {
					t.Errorf("unexpected stages after %s", key)
				}
			}
			if !strings.Contains(plain(press(m, "n", "enter").View()), "Which target?") {
				t.Error("question is inaccessible")
			}
		})
	}
}

func TestTicketDetailOverlaysTheBoardAndFormatsTheDescription(t *testing.T) {
	t.Parallel()
	m := newModel(t, tui.Options{Width: 260, Height: 40, Projects: []tui.Status{{Tickets: []tui.TicketRow{{Ref: "#1", State: "planning", Title: "Selected"}}}}, TicketContent: func(string) (string, error) { return "## Context\n- [x] Read the file\n- [ ] Check the result", nil }})
	before := lines(m)
	opened := press(m, "enter")
	view := plain(opened.View())
	if lines(opened)[1] != before[1] || !strings.Contains(view, "╭─ #1") || !strings.Contains(view, strings.Repeat("─", 190)) {
		t.Error("detail must cover the center of the board and leave its headings in place")
	}
	if strings.Contains(view, "## Context") || !strings.Contains(view, "☑ Read the file") || !strings.Contains(view, "☐ Check the result") {
		t.Error("description must format headings and checklists")
	}
	if press(opened, "esc").View() != m.View() {
		t.Error("Escape changed the board")
	}
}
func TestBoardKeepsMultilineQuestionsInsideTheCard(t *testing.T) {
	t.Parallel()
	for _, width := range []int{80, 240, 300} {
		t.Run(fmt.Sprint(width), func(t *testing.T) {
			t.Parallel()
			m := newModel(t, tui.Options{Width: width, Height: 30, Projects: []tui.Status{{
				Tickets: []tui.TicketRow{{Ref: "#1", State: "planning", Title: "Scope"}},
				Waiting: []tui.WaitingItem{{Ticket: "#1", Kind: tui.WaitingQuestion, Age: 22 * time.Hour,
					Text: "Choose the target for this change in the repository?\r\nSecond line\n" + strings.Repeat("More text\n", 50)}},
			}}})
			if got := len(lines(m)); got != 30 {
				t.Errorf("board height = %d, want 30", got)
			}
			view := plain(m.View())
			if !strings.Contains(view, "? Choose") || !strings.Contains(view, "… · 22h") || strings.Contains(view, "Second line") {
				t.Error("board question must show a short summary and its age")
			}
			if !strings.Contains(plain(press(m, "enter").View()), "Second line") {
				t.Error("ticket detail lost the second line")
			}
		})
	}
}

func TestBoardKeepsTicketFieldsOnTheirOwnLines(t *testing.T) {
	t.Parallel()
	m := newModel(t, tui.Options{Width: 240, Height: 30, Projects: []tui.Status{{
		Tickets: []tui.TicketRow{{Ref: "#1", State: "planning", Title: "Scope\nMore", Waiting: "Blocked\nReason"}},
	}}})
	if got := len(lines(m)); got != 30 {
		t.Errorf("board height = %d, want 30", got)
	}
}

func TestBoardFramesCardsAndShowsEachHoldOnce(t *testing.T) {
	t.Parallel()
	m := newModel(t, tui.Options{Width: 100, Height: 30, Projects: []tui.Status{{Tickets: []tui.TicketRow{
		{Ref: "#1", State: "planning", Hold: "waiting_dependency", Waiting: "hold: waiting_dependency (#12, #14)"},
		{Ref: "#2", State: "planning", Hold: "paused", Waiting: "hold: paused"},
	}}}})
	view := plain(m.View())
	if !strings.Contains(view, "│ > #1") || !strings.Contains(view, "◐ Needs #12, #14") || strings.Count(view, "paused") != 1 || strings.Contains(view, "hold: ") {
		t.Errorf("unexpected card borders or blockers:\n%s", view)
	}
}

func TestWorkStateLinesStayInsideTicketDetail(t *testing.T) {
	t.Parallel()
	for _, width := range []int{80, 300} {
		t.Run(fmt.Sprint(width), func(t *testing.T) {
			t.Parallel()
			row := tui.TicketRow{Ref: "#1", State: "planning", Title: "Plan"}
			row.WorkState.Next = "First step\nSecond step\n" + strings.Repeat("Long text ", 35) + "last step"
			row.WorkState.OpenQuestions = []string{"Choose a branch\nor a tag?"}
			m := newModel(t, tui.Options{Width: width, Height: 45, Projects: []tui.Status{{Tickets: []tui.TicketRow{row}}}})
			detail := lines(press(m, "enter"))
			if len(detail) != 45 {
				t.Errorf("frame height = %d, want 45", len(detail))
			}
			for _, want := range []string{"Second step", "last step", "or a tag?"} {
				found := false
				for _, line := range detail {
					if strings.Contains(line, want) && strings.Count(line, "│") >= 2 {
						found = true
					}
				}
				if !found {
					t.Errorf("detail omits %q inside the frame", want)
				}
			}
		})
	}
}

func TestBoardShowsTheInputQuestionOnceAndKeepsTheFallback(t *testing.T) {
	t.Parallel()
	row := tui.TicketRow{Ref: "#1", State: "planning", Hold: "needs_input", Waiting: "hold: needs_input (Which branch?)"}
	for _, items := range [][]tui.WaitingItem{nil, {{Ticket: "#1", Kind: tui.WaitingQuestion, Text: "Which branch?\nChoose one.", Age: 2 * time.Hour}}} {
		m := newModel(t, tui.Options{Width: 260, Height: 30, Projects: []tui.Status{{Tickets: []tui.TicketRow{row}, Waiting: items}}})
		view := plain(m.View())
		if got := strings.Count(view, "Which branch?"); got != 1 {
			t.Errorf("question count = %d, want 1", got)
		}
		if got := strings.Count(view, "needs_input"); got != 1 {
			t.Errorf("hold count = %d, want 1", got)
		}
		if len(items) > 0 && !strings.Contains(view, "· 2h") {
			t.Error("question age is missing")
		}
	}
}

func TestBoardSeparatesCompleteCardsAndOpensTheClickedTitle(t *testing.T) {
	t.Parallel()
	for _, width := range []int{100, 300} {
		t.Run(fmt.Sprint(width), func(t *testing.T) {
			t.Parallel()
			m := newModel(t, tui.Options{Width: width, Height: 35, Projects: []tui.Status{{Tickets: []tui.TicketRow{
				{Ref: "#1", State: "planning", Title: "First change", Hold: "paused"},
				{Ref: "#2", State: "planning", Title: "Second change", Hold: "needs_input"},
			}}}})
			frame := lines(m)
			first, second := lineWith(frame, "First change"), lineWith(frame, "Second change")
			if first < 3 || second < first+6 || !strings.Contains(frame[first-1], "#1 P2") || !strings.Contains(frame[first-2], "╭────") || !strings.Contains(frame[second-4], "────╯") || strings.Contains(frame[second-3], "─") {
				t.Fatal("want separate closed cards with a blank row and a title below the reference")
			}
			for _, y := range []int{second - 2, second, second + 1, second + 2} {
				next, _ := m.Update(tea.MouseMsg{X: 10, Y: y, Button: tea.MouseButtonLeft, Action: tea.MouseActionRelease})
				if !strings.Contains(plain(next.View()), "╭─ #2 ") {
					t.Errorf("click at row %d did not open ticket 2", y)
				}
			}
		})
	}
}

func TestBoardKeepsSelectionOnTheLastMatchingCardAfterFiltering(t *testing.T) {
	t.Parallel()
	m := newModel(t, tui.Options{Width: 260, Height: 30, Projects: []tui.Status{{Tickets: []tui.TicketRow{
		{Ref: "#1", State: "planning"}, {Ref: "#2", State: "planning"}, {Ref: "#3", State: "planning", Hold: "paused"},
	}}}})
	m = press(m, "j", "j", "f", "f", "f", "f")
	if !strings.Contains(plain(m.View()), "> #3") {
		t.Error("the paused filter lost the selection mark")
	}
}

func TestTabCyclesThroughVisibleBoardColumns(t *testing.T) {
	t.Parallel()
	for _, width := range []int{90, 260} {
		t.Run(fmt.Sprint(width), func(t *testing.T) {
			t.Parallel()
			m := newModel(t, tui.Options{Width: width, Height: 30, Projects: []tui.Status{{Tickets: []tui.TicketRow{
				{Ref: "#1", State: "planning", Hold: "paused"},
				{Ref: "#2", State: "planning", Hold: "paused"},
				{Ref: "#3", State: "in_review"},
				{Ref: "#4", State: "done"},
			}}}})
			m = press(m, "j")
			for _, step := range []struct {
				key  tea.KeyType
				want string
			}{{tea.KeyTab, "#3"}, {tea.KeyTab, "#1"}, {tea.KeyShiftTab, "#3"}} {
				next, _ := m.Update(tea.KeyMsg{Type: step.key})
				m = next.(tui.Model)
				if !strings.Contains(plain(m.View()), "> "+step.want+" ") {
					t.Fatalf("after %v want selection on %s", step.key, step.want)
				}
			}
			m = press(m, "enter")
			detail, _ := m.Update(tea.KeyMsg{Type: tea.KeyTab})
			if detail.View() != m.View() {
				t.Error("Tab changed the open ticket")
			}
			m = press(m, "esc", "f", "f", "f", "f", "j")
			next, _ := m.Update(tea.KeyMsg{Type: tea.KeyTab})
			if !strings.Contains(plain(next.View()), "> #2 ") {
				t.Error("Tab moved within the only visible column")
			}
		})
	}
}

func TestRunningTicketsLeadEachStageAndRefreshPreservesSelection(t *testing.T) {
	t.Parallel()
	projects := []tui.Status{{Tickets: []tui.TicketRow{
		{Ref: "#1", State: "planning", Priority: "P0", Waiting: "plan: queued", Age: 4 * time.Hour},
		{Ref: "#2", State: "planning", Priority: "P3", Age: 3 * time.Hour, Updated: time.Unix(100, 0)},
		{Ref: "#3", State: "planning", Priority: "P2", Age: 2 * time.Hour},
		{Ref: "#4", State: "in_review", Priority: "P0"},
		{Ref: "#5", State: "in_review", Priority: "P3"},
	}}}
	agents := tui.AgentsData{Slots: []tui.Slot{{Run: &tui.SlotRun{Ref: "#2"}}, {Run: &tui.SlotRun{Ref: "#3"}}, {Run: &tui.SlotRun{Ref: "#5"}}}}
	m := newModel(t, tui.Options{Width: 100, Height: 60, Projects: projects, Poll: func() (tui.PollData, error) { return tui.PollData{Projects: projects, Agents: agents}, nil }})
	next, _ := m.Update(tui.PollMsg{})
	m = next.(tui.Model)
	if !strings.Contains(plain(m.View()), "> #1 ") {
		t.Error("a new run changed the selected ticket")
	}
	for _, want := range []string{"#3 #2 #1 #5 #4", "#2 #3 #1 #5 #4", "#2 #3 #1 #5 #4"} {
		var refs []string
		for _, match := range regexp.MustCompile(`(#[0-9]+) P[0-3]`).FindAllStringSubmatch(plain(m.View()), -1) {
			refs = append(refs, match[1])
		}
		if got := strings.Join(refs, " "); got != want {
			t.Errorf("card order = %q, want %q", got, want)
		}
		m = press(m, "s")
	}
}
