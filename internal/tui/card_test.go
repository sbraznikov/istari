package tui_test

import (
	"strings"
	"testing"
	"time"

	"github.com/sbraznikov/istari/internal/tui"
)

func TestBoardShowsTheAgentOnceAndTheOperationBelowIt(t *testing.T) {
	t.Parallel()
	for _, operation := range []string{"checkpoint checks", ""} {
		row := tui.TicketRow{Ref: "gh:acme/service#24", Title: "Publish the release", Priority: "P2", State: "in_progress", Age: 17 * time.Minute, Waiting: "agent: implementer-2 (implement)"}
		run := &tui.SlotRun{Ref: row.Ref, Stage: "implement", Detail: operation}
		m := newModel(t, tui.Options{Width: 162, Height: 52, Projects: []tui.Status{{Tickets: []tui.TicketRow{row}}}, Agents: tui.AgentsData{Slots: []tui.Slot{{Profile: "implementer-2", Run: run}}}})
		view := plain(m.View())
		if strings.Count(view, "implementer-2") != 1 || !strings.Contains(view, "● 17m · implementer-2") || strings.Contains(view, "implementer-2 ·") {
			t.Errorf("wrong active status:\n%s", strings.Join(lines(m)[:9], "\n"))
		}
		if operation != "" && !strings.Contains(lineOf(t, view, operation), "│ checkpoint checks") {
			t.Error("operation is not on its own line")
		}
	}
}

func TestBoardPreviewsTheQuestionAndKeepsTheFullReportInDetail(t *testing.T) {
	t.Parallel()
	report := "Checkpoint 61d833f79cd8: checks green. Tests passed. Повторить запуск? Варианты A и B."
	row := tui.TicketRow{Ref: "#104", State: "in_progress", Hold: "needs_input", Waiting: "hold: needs_input (" + report + ")"}
	item := tui.WaitingItem{Kind: tui.WaitingQuestion, Ticket: row.Ref, Question: "q1", Text: report, Age: 5 * time.Minute}
	m := newModel(t, tui.Options{Width: 162, Height: 52, Projects: []tui.Status{{Tickets: []tui.TicketRow{row}, Waiting: []tui.WaitingItem{item}}}})
	view := plain(m.View())
	if strings.Contains(view, "61d833") || !strings.Contains(view, "? Повторить запуск? · 5m") {
		t.Error("board must show the question and its age without the checkpoint report")
	}
	detail := plain(press(m, "enter").View())
	if !strings.Contains(detail, "61d833") || !strings.Contains(detail, "Варианты A и B.") {
		t.Error("detail lost the full request")
	}
}

func TestBoardShowsTheRunningCheckOnceOnNarrowCards(t *testing.T) {
	t.Parallel()
	row := tui.TicketRow{Ref: "#1", State: "in_progress", Waiting: "checkpoint: test running 1m"}
	run := &tui.SlotRun{Ref: row.Ref, Stage: "implement", Detail: "checkpoint: test running"}
	for _, width := range []int{80, 162} {
		m := newModel(t, tui.Options{Width: width, Height: 30, Projects: []tui.Status{{Tickets: []tui.TicketRow{row}}}, Agents: tui.AgentsData{Slots: []tui.Slot{{Profile: "implementer-2", Run: run}}}})
		view := plain(m.View())
		if strings.Count(view, "checkpoint:") != 1 || !strings.Contains(view, "implementer-2") {
			t.Errorf("width %d: show the agent and one check", width)
		}
		if width == 162 && !strings.Contains(view, "test running 1m") {
			t.Error("missing check time")
		}
	}
}
