package tui_test

import (
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/sbraznikov/istari/internal/tui"
)

func TestResizeKeepsAllBoardStagesAndTheSelectedTicket(t *testing.T) {
	t.Parallel()
	m := newModel(t, tui.Options{Width: 300, Height: 30, Projects: []tui.Status{{Tickets: []tui.TicketRow{
		{Ref: "gh:acme/long-repository#123", Title: "Plan the release", State: "planning"},
		{Ref: "#2", Title: "Build the CLI", State: "in_progress"},
		{Ref: "#3", Title: "Check the build", State: "in_review"},
	}}}})
	m = press(m, "j")
	for _, w := range []int{300, 239, 160, 120, 100, 80, 60, 40, 80, 300} {
		next, _ := m.Update(tea.WindowSizeMsg{Width: w, Height: 30})
		m = next.(tui.Model)
		frame := lines(m)
		for _, label := range []string{"Plan", "Impl", "Rev", "Del"} {
			if !strings.Contains(frame[1], label) {
				t.Errorf("width %d: heading %q lacks %s", w, frame[1], label)
			}
		}
		for _, line := range frame {
			if got := lipgloss.Width(line); got > w {
				t.Fatalf("frame line width = %d, want at most %d: %s", got, w, line)
			}
		}
		if !strings.Contains(plain(m.View()), "> #2") {
			t.Errorf("at width %d selection is missing", w)
		}
		if !strings.Contains(plain(m.View()), "#123") {
			t.Errorf("at width %d ticket number is missing", w)
		}
		clicked, _ := m.Update(tea.MouseMsg{X: w * 5 / 8, Y: 3, Button: tea.MouseButtonLeft, Action: tea.MouseActionRelease})
		if !strings.Contains(plain(clicked.View()), "╭─ #3 ") {
			t.Errorf("at width %d mouse missed Review", w)
		}
	}
}
