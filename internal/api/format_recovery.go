package api

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/sbraznikov/istari/internal/core"
	"github.com/sbraznikov/istari/internal/runner"
	"github.com/sbraznikov/istari/internal/tickets"
	"github.com/sbraznikov/istari/internal/tickets/journal"
)

func (s *Server) recoverFormat(ctx context.Context, tk core.Ticket) error {
	if tk.Hold != "needs_input" || tk.State != core.TicketInProgress || s.saves == nil {
		return nil
	}
	ref, err := tickets.ParseRef(tk.Ref)
	if err != nil {
		return err
	}
	entries, err := s.journal.Stored(ctx, ref)
	if err != nil {
		return err
	}
	answered := map[string]bool{}
	for _, e := range entries {
		if e.Kind == journal.Answer {
			answered[e.ID] = true
		}
	}
	var q journal.Entry
	var cp *journal.CheckpointEntry
	for _, e := range entries {
		if e.Checkpoint != nil {
			cp = e.Checkpoint
		}
		if e.Kind == journal.Question && e.Route == "format" && !answered[e.ID] {
			q = e
			break
		}
	}
	if q.ID == "" {
		return nil
	}
	paused, err := s.tasks.DispatchPaused(ctx, tk.Project)
	if err != nil || paused {
		return err
	}
	tasks, err := s.tasks.List(ctx)
	if err != nil {
		return err
	}
	for _, task := range tasks {
		if task.Ticket == tk.Ref && task.State == core.TaskClaimed {
			return nil
		}
	}
	runs, err := s.runs.List(ctx)
	if err != nil {
		return err
	}
	for _, run := range runs {
		if run.Ticket == tk.Ref && run.State == runner.RunRunning {
			return nil
		}
	}
	for _, need := range tk.Needs {
		if slices.Contains(tk.Soft, need) {
			continue
		}
		dep, err := s.tickets.Get(ctx, need)
		if err != nil || dep.State != core.TicketDone {
			return err
		}
	}
	key := "format-" + q.ID
	if cp != nil && cp.Content != "" {
		key = "format-" + cp.Content
	}
	for _, e := range entries {
		if e.Kind == journal.Note && e.ID == key {
			return nil
		}
	}
	p, err := s.engine.Load(ctx, ref.Repo)
	if err != nil {
		return err
	}
	check, ok := p.Checks.Get("format")
	ws, err := s.spaces.Get(ctx, tk.Ref)
	if err != nil || !ok || !check.RunsAt("checkpoint") || check.Run != `test -z "$(gofmt -l .)"` || !p.Requests.GoFormat || cp == nil || cp.Snapshot == "" {
		return nil
	}
	current, err := s.tickets.Get(ctx, tk.Ref)
	if err != nil || current.Hold != "needs_input" || current.State != core.TicketInProgress {
		return err
	}
	note := journal.Entry{Actor: "system", Kind: journal.Note, ID: key, Text: "Format recovery started for " + cp.Snapshot + " after failed format check " + q.ID}
	if err := s.journal.Append(ctx, ref, note); err != nil {
		return err
	}
	limited, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	saved, err := s.saves.RepairFormat(limited, ws, cp)
	if err != nil || saved.Checkpoint == nil || saved.Checkpoint.Checks["format"] != "green" {
		note.ID += "-failed"
		note.Text = fmt.Sprintf("Format recovery failed for %s at %s. Inspect the worktree and run the format check. %v", tk.Ref, cp.Snapshot, err)
		return s.journal.Append(ctx, ref, note)
	}
	if err := s.journal.Append(ctx, ref, saved); err != nil {
		return err
	}
	_, err = s.journal.Answer(ctx, s.tickets, ref, journal.Reply{Actor: "system", Question: q.ID, Text: "gofmt verified for " + saved.Checkpoint.Snapshot + ". Continue with all required checks.", FormatRecovery: true})
	return err
}
