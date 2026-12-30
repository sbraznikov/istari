package main_test

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/sbraznikov/istari/internal/api"
	"github.com/sbraznikov/istari/internal/cli"
	"github.com/sbraznikov/istari/internal/tui"
)

func TestAnOpenTopShowsConnectionLossAndReadsTheRestartedDaemon(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                string
		outage, replacement bool
	}{
		{"observed outage", true, false},
		{"restart between polls", false, false},
		{"replacement store", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			topReconnect(t, tc.outage, tc.replacement)
		})
	}
}

func topReconnect(t *testing.T, outage, replacement bool) {
	t.Helper()
	dataDir := newDataDir(t)
	config := writeDaemonConfig(t, dataDir, "[[project]]", `name = "web"`, `repo = "acme/web"`)
	d := startSteppedDaemon(t, dataDir, config)
	createTicket(t, d, "gh:acme/web#1")
	d.call(t, "ticket.hold", map[string]any{"actor": "system", "ref": "gh:acme/web#1", "reason": "paused"}, nil)
	// This outer limit also lets the test report a poll without a time limit.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	m, err := cli.TopModel(ctx, &cli.Options{Config: config}, "", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	next, _ := m.Update(tea.WindowSizeMsg{Width: 160, Height: 36})
	m = pressKeys(next.(tui.Model), "n")
	before := time.Now().UTC().Truncate(time.Second)
	next, _ = m.Update(tui.PollMsg{})
	m = next.(tui.Model)
	after := time.Now().UTC().Truncate(time.Second)
	if outage {
		// A stopped process keeps the socket open but cannot answer a poll.
		if err := d.cmd.Process.Signal(syscall.SIGSTOP); err != nil {
			t.Fatal(err)
		}
		started := time.Now()
		next, _ = m.Update(tui.PollMsg{})
		m = next.(tui.Model)
		if elapsed := time.Since(started); elapsed >= 10*time.Second {
			t.Fatalf("connection loss took %s, want less than 10s", elapsed)
		}
		header := strings.Split(view(m), "\n")[0]
		if !strings.Contains(header, "daemon not available") {
			t.Fatalf("header = %q, want daemon not available", header)
		}
		var lastData bool
		for at := before; !at.After(after); at = at.Add(time.Second) {
			lastData = lastData || strings.Contains(header, at.Format("15:04:05"))
		}
		if !lastData {
			t.Errorf("header = %q, want the time of the last successful poll", header)
		}
	}
	if err := d.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	d.wait() //nolint:errcheck // the test killed the stopped process
	if replacement {
		for _, suffix := range []string{"", "-wal", "-shm"} {
			if err := os.Remove(filepath.Join(dataDir, api.DatabaseName) + suffix); err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Fatal(err)
			}
		}
	}
	if outage {
		next, _ = m.Update(tui.PollMsg{})
		m = next.(tui.Model)
		if header := strings.Split(view(m), "\n")[0]; !strings.Contains(header, "daemon not available") {
			t.Errorf("header after daemon exit = %q, want daemon not available", header)
		}
	}
	d = startSteppedDaemon(t, dataDir, config)
	createTicket(t, d, "gh:acme/web#2")
	d.call(t, "ticket.hold", map[string]any{"actor": "system", "ref": "gh:acme/web#2", "reason": "budget_exceeded"}, nil)
	next, _ = m.Update(tui.PollMsg{})
	m = next.(tui.Model)
	header := strings.Split(view(m), "\n")[0]
	if strings.Contains(header, "daemon not available") || !strings.Contains(header, "1 blocked") || !strings.Contains(header, "Needs you 1") {
		t.Errorf("header after restart = %q, want one blocked ticket, one Needs You ticket and no connection failure", header)
	}
	if got := view(m); !strings.Contains(got, "web#2") {
		t.Errorf("Decisions after restart =\n%s\nwant web#2", got)
	}
	if replacement {
		m = pressKeys(m, "n", "/", "web#1", "enter")
		if got := view(m); !strings.Contains(got, "Search results (0)") {
			t.Errorf("replacement frame retains old ticket: %s", got)
		}
	}
}
