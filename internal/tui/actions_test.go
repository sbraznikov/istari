package tui_test

import (
	"errors"
	"strings"
	"testing"
	"testing/synctest"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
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

func TestFailedActionsKeepTheTargetAndPermitRetry(t *testing.T) {
	t.Parallel()
	for _, key := range []string{"s", "p"} {
		t.Run(key, func(t *testing.T) {
			t.Parallel()
			calls := 0
			m := actionsModel(t, busyRun(), tui.Options{Decide: func(tui.Decision) ([]tui.Status, error) {
				calls++
				return nil, errors.New("request refused: retry the action")
			}})
			m = press(m, key, "y")
			if got := footerOf(m); !strings.Contains(got, "request refused") || strings.Contains(got, "accepted") {
				t.Errorf("refused footer = %q, want refusal", got)
			}
			m = press(m, key, "y")
			if calls != 2 || !strings.Contains(plain(m.View()), "service#211") {
				t.Errorf("retry calls = %d, want 2 with selected service#211", calls)
			}
		})
	}
}

func TestAnAcceptedPauseWithAFailedRefreshStillShowsSuccess(t *testing.T) {
	t.Parallel()
	m := actionsModel(t, busyRun(), tui.Options{Decide: func(tui.Decision) ([]tui.Status, error) {
		return nil, &tui.DecisionRefreshError{Err: errors.New("connection lost")}
	}})
	m = press(m, "p", "y")
	got := plain(m.View())
	if !strings.Contains(got, "paused service#211") || !strings.Contains(got, "connection lost") {
		t.Errorf("accepted pause view = %s, want paused service#211 and refresh error", got)
	}
}

func TestStopCheckpointFeedbackFitsNormalAndNarrowPreviews(t *testing.T) {
	t.Parallel()
	for _, width := range []int{160, 90} {
		data := busyRun()
		data.Slots[0].Run.StopCheckpoint = "checks passed"
		m := actionsModel(t, data, tui.Options{
			Decide: func(tui.Decision) ([]tui.Status, error) { return nil, nil },
			Poll:   func() (tui.PollData, error) { return tui.PollData{Agents: data}, nil },
		})
		m = press(m, "s", "y")
		m = updateWithCommand(m, tui.PollMsg{}).(tui.Model)
		next, _ := m.Update(tea.WindowSizeMsg{Width: width, Height: 24})
		m = next.(tui.Model)
		for _, preview := range []bool{false, true} {
			if preview {
				next, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
				m = next.(tui.Model)
			}
			footer := footerOf(m)
			for _, want := range []string{"stopping r_5e1", "service#211", "checks passed", "help"} {
				if !strings.Contains(footer, want) {
					t.Errorf("width %d preview %v footer = %q, want %q", width, preview, footer, want)
				}
			}
			for _, line := range strings.Split(m.View(), "\n") {
				if got := lipgloss.Width(line); got > width {
					t.Errorf("line width = %d, want at most %d: %s", got, width, plain(line))
				}
			}
		}
	}
}

func TestAnOldPollCannotReplaceAnAcceptedPause(t *testing.T) {
	t.Parallel()
	old := []tui.Status{{Project: "service", Tickets: []tui.TicketRow{{Ref: "gh:acme/service#211"}}}}
	paused := []tui.Status{{Project: "service", Tickets: []tui.TicketRow{{Ref: "gh:acme/service#211", Hold: "paused"}}}}
	m := actionsModel(t, busyRun(), tui.Options{
		Projects: old,
		Poll:     func() (tui.PollData, error) { return tui.PollData{Projects: old}, nil },
		Decide:   func(tui.Decision) ([]tui.Status, error) { return paused, nil },
	})
	next, poll := m.Update(tui.PollMsg{})
	m = press(next.(tui.Model), "p", "y")
	next, _ = m.Update(poll())
	m = press(next.(tui.Model), "2", "p")
	if got := footerOf(m); !strings.Contains(got, "unpause service#211") {
		t.Errorf("confirmation after stale poll = %q, want unpause service#211", got)
	}
}

func TestAcceptedStopNeedsExplicitRunEndAndRetainsCheckpointFeedback(t *testing.T) {
	t.Parallel()
	data := tui.PollData{Agents: busyRun()}
	m := actionsModel(t, busyRun(), tui.Options{
		Decide: func(tui.Decision) ([]tui.Status, error) { return nil, nil },
		Poll:   func() (tui.PollData, error) { return data, nil },
	})
	m = press(m, "s", "y")
	for _, checkpoint := range []string{"", "checks passed"} {
		data.Agents.Slots[0].Run.StopCheckpoint = checkpoint
		m = updateWithCommand(m, tui.PollMsg{}).(tui.Model)
		got := footerOf(m)
		if !strings.Contains(got, "stopping r_5e1") || !strings.Contains(got, checkpoint) {
			t.Errorf("footer = %q, want stopping r_5e1 and %q", got, checkpoint)
		}
	}
	data = tui.PollData{}
	m = updateWithCommand(m, tui.PollMsg{}).(tui.Model)
	if got := footerOf(m); !strings.Contains(got, "stopping r_5e1") {
		t.Errorf("missing run footer = %q, want stopping r_5e1", got)
	}
	data.EndedRuns = []string{"r_5e1"}
	m = updateWithCommand(m, tui.PollMsg{}).(tui.Model)
	if got := footerOf(m); !strings.Contains(got, "stopped r_5e1") {
		t.Errorf("ended run footer = %q, want stopped r_5e1", got)
	}
}

func TestPauseAndResumeShowTheTicketAndKeepTheRunActive(t *testing.T) {
	t.Parallel()
	for _, tab := range []string{"1", "2"} {
		for _, hold := range []string{"", "paused"} {
			t.Run(tab+hold, func(t *testing.T) {
				t.Parallel()
				data := busyRun()
				data.Slots[0].Run.Hold = hold
				m := actionsModel(t, data, tui.Options{
					Projects: []tui.Status{{Project: "service", Tickets: []tui.TicketRow{{Ref: "gh:acme/service#211", Hold: hold}}}},
					Decide:   func(tui.Decision) ([]tui.Status, error) { return nil, nil },
				})
				m = press(m, tab, "p")
				next, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("y")})
				m = next.(tui.Model)
				want, done := "pause", "paused"
				if hold != "" {
					want, done = "resume", "resumed"
				}
				if got := footerOf(m); !strings.Contains(got, want) || !strings.Contains(got, "service#211") {
					t.Errorf("pending footer = %q, want %s and service#211", got, want)
				}
				next, _ = m.Update(cmd())
				m = next.(tui.Model)
				if got := footerOf(m); !strings.Contains(got, done) || !strings.Contains(got, "service#211") {
					t.Errorf("accepted footer = %q, want %s and service#211", got, done)
				}
				if got := plain(press(m, "1").View()); !strings.Contains(got, "implementer-1") || strings.Contains(got, "stopped") {
					t.Errorf("active run view = %s, want active implementer-1", got)
				}
			})
		}
	}
}
