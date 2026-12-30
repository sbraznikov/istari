package tui_test

import (
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/sbraznikov/istari/internal/tui"
)

func TestInboxShowsQuestionsFirstAndFindsTicketsAcrossProjects(t *testing.T) {
	t.Parallel()
	ref := "gh:org/n1#124"
	var m tea.Model = tui.New(tui.Options{Width: 100, Height: 26, Profile: tui.ProfileNoColor, Projects: []tui.Status{
		{Project: "Mandos", Tickets: []tui.TicketRow{{Ref: "gh:org/m#78", Title: "Import events", State: "in_progress"}}},
		{Project: "N1", Tickets: []tui.TicketRow{{Ref: ref, Title: "Report units", State: "planning"}}, Waiting: []tui.WaitingItem{{Ticket: ref, Question: "units", Text: "Which unit?"}}},
	}}).Inbox()
	check := func(s string) {
		t.Helper()
		if !strings.Contains(m.View(), s) {
			t.Fatalf("missing %q in %s", s, m.View())
		}
	}
	press := func(key tea.KeyType) { t.Helper(); m, _ = m.Update(tea.KeyMsg{Type: key}) }
	check("Which unit?")
	check("Import events")
	m, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("a")})
	check("Which unit?")
	press(tea.KeyEsc)
	press(tea.KeyCtrlK)
	m, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("import")})
	press(tea.KeyEnter)
	press(tea.KeyEnter)
	check("Import events")
	if strings.Contains(m.View(), "Report units") {
		t.Fatal("list still visible")
	}
	press(tea.KeyEsc)
	check("Report units")
	for _, w := range []int{32, 68, 100, 160} {
		m, _ = m.Update(tea.WindowSizeMsg{Width: w, Height: 22})
		lines := strings.Split(m.View(), "\n")
		if len(lines) != 22 {
			t.Fatalf("height = %d, want 22", len(lines))
		}
		for _, l := range lines {
			if lipgloss.Width(l) != w {
				t.Fatalf("width = %d, want %d: %q", lipgloss.Width(l), w, l)
			}
		}
	}
}

func TestInboxMouseSelectsTheProjectAndTheAnswerEditor(t *testing.T) {
	t.Parallel()
	ref := "gh:org/n1#124"
	var m tea.Model = tui.New(tui.Options{Width: 100, Height: 28, Profile: tui.ProfileNoColor, Projects: []tui.Status{
		{Project: "Mandos", Tickets: []tui.TicketRow{{Ref: "gh:org/m#78", Title: "Import events", State: "in_progress"}}},
		{Project: "N1", Tickets: []tui.TicketRow{{Ref: ref, Title: "Report units", State: "planning"}}, Waiting: []tui.WaitingItem{{Ticket: ref, Question: "units", Text: "Which unit?"}}},
	}}).Inbox()
	click := func(label string) {
		t.Helper()
		for y, line := range strings.Split(m.View(), "\n") {
			if i := strings.Index(line, label); i >= 0 {
				m, _ = m.Update(tea.MouseMsg{Button: tea.MouseButtonLeft, Action: tea.MouseActionRelease, X: lipgloss.Width(line[:i]), Y: y})
				return
			}
		}
		t.Fatalf("missing %s", label)
	}
	click("N1")
	if strings.Contains(m.View(), "Import events") {
		t.Fatal("project filter includes another project")
	}
	click("[H]")
	if !strings.Contains(m.View(), "collapse") {
		t.Fatal("history is closed")
	}
	click("[A]")
	if !strings.Contains(m.View(), "ANSWER") {
		t.Fatal("answer editor is closed")
	}
}

func TestInboxRefreshKeepsTheTicketSelectedDuringTheRequest(t *testing.T) {
	t.Parallel()
	first := tui.TicketRow{Ref: "gh:org/a#1", Title: "First", State: "planning"}
	second := tui.TicketRow{Ref: "gh:org/a#2", Title: "Second", State: "in_progress"}
	called := false
	m := tui.New(tui.Options{Width: 95, Height: 23, Profile: tui.ProfileNoColor, Projects: []tui.Status{{Project: "a", Tickets: []tui.TicketRow{first, second}}}, Poll: func() (tui.PollData, error) {
		called = true
		second.Title = "Updated"
		return tui.PollData{Projects: []tui.Status{{Project: "a", Tickets: []tui.TicketRow{second, first}, Waiting: []tui.WaitingItem{{Ticket: second.Ref, Question: "q", Text: "Which variant?"}}}}}, nil
	}}).Inbox()
	next, cmd := m.Update(tui.PollMsg{})
	if called || cmd == nil {
		t.Fatal("refresh must run outside the input loop")
	}
	next, _ = next.Update(tea.KeyMsg{Type: tea.KeyDown})
	next, _ = next.Update(cmd())
	if !strings.Contains(next.View(), "Which variant?") {
		t.Fatalf("lost the selected ticket: %s", next.View())
	}
}
