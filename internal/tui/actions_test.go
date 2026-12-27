package tui_test

import (
	"strings"
	"testing"
	"testing/synctest"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/sbraznikov/istari/internal/tui"
)

func TestPendingStopAndPollKeepTheTerminalResponsive(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		defer close(release)
		writes, reads := 0, 0
		m := actionsModel(t, busyRun(), tui.Options{
			Decide: func(tui.Decision) ([]tui.Status, error) {
				writes++
				<-release
				return nil, nil
			},
			Poll: func() (tui.PollData, error) {
				reads++
				<-release
				return tui.PollData{}, nil
			},
		})
		m = press(m, "s")
		next, command := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("y")})
		m = next.(tui.Model)
		if command == nil {
			t.Fatal("confirmation returned no command")
		}
		go command()
		next, poll := m.Update(tui.PollMsg{})
		m = next.(tui.Model)
		if poll == nil {
			t.Fatal("poll returned no command")
		}
		go poll()
		synctest.Wait()
		for _, key := range []string{"y", "s", "y", "2", "1"} {
			next, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(key)})
			m = next.(tui.Model)
			if cmd != nil {
				t.Fatalf("key %s returned a duplicate command", key)
			}
		}
		next, _ = m.Update(tea.WindowSizeMsg{Width: 90, Height: 24})
		m = next.(tui.Model)
		if got := plain(m.View()); !strings.Contains(got, "stop") || !strings.Contains(got, "r_5e1") {
			t.Errorf("pending view = %s, want stop and r_5e1", got)
		}
		if _, cmd := m.Update(tui.PollMsg{}); cmd != nil {
			t.Fatal("overlapping poll returned a command")
		}
		if writes != 1 || reads != 1 {
			t.Errorf("requests = %d writes, %d reads, want 1 each", writes, reads)
		}
	})
}
