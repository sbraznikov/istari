package runner

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/sbraznikov/istari/internal/core"
	"github.com/sbraznikov/istari/internal/store"
)

// RemoveFinished is the retention pass of the worktrees (spec section 12,
// retention.workspaces): it removes the worktree of each done or canceled
// ticket of all that finished more than After ago, and returns the number it
// removed. A worktree with unsaved work is kept, as at any removal, and is not
// counted. With mode keep, or with After 0 (Reconcile removes at once), it
// removes nothing.
func (w *Workspaces) RemoveFinished(ctx context.Context, all []core.Ticket) (int, error) {
	rule := w.opts.Retention
	if rule.Keep || rule.After == 0 {
		return 0, nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	removed := 0
	var errs []error
	for _, tk := range all {
		if tk.State != core.TicketDone && tk.State != core.TicketCanceled {
			continue
		}
		ws, err := w.get(ctx, tk.Ref)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", tk.Ref, err))
			continue
		}
		if ws.Ticket == "" || ws.State == WorkspaceRemoved {
			continue
		}
		due, err := w.retentionOver(ctx, tk.Ref)
		if err == nil && due {
			ws, err = w.remove(ctx, tk.Ref, false)
			if err == nil && ws.State == WorkspaceRemoved {
				removed++
			}
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", tk.Ref, err))
		}
	}
	return removed, errors.Join(errs...)
}

// retained tells whether retention keeps the worktree of the done or canceled
// ticket for now: with mode keep always, else until After has gone by.
func (w *Workspaces) retained(ctx context.Context, ref string) (bool, error) {
	rule := w.opts.Retention
	if rule.Keep {
		return true, nil
	}
	if rule.After == 0 {
		return false, nil
	}
	over, err := w.retentionOver(ctx, ref)
	return !over, err
}

// retentionOver tells whether the done or canceled ticket finished more than
// After ago. The finish time is the time of its last ticket.transitioned
// event: a sync can change the ticket's Updated after it finished.
func (w *Workspaces) retentionOver(ctx context.Context, ref string) (bool, error) {
	finished, err := w.finished(ctx, ref)
	if err != nil {
		return false, err
	}
	return w.opts.Clock().Sub(finished) > w.opts.Retention.After, nil
}

// finished returns the time of the ticket's last ticket.transitioned event.
func (w *Workspaces) finished(ctx context.Context, ref string) (time.Time, error) {
	events, err := w.store.Read(ctx, "", store.Filter{Ticket: ref, TypePrefix: core.EventTicketTransitioned}, 0)
	if err != nil || len(events) == 0 {
		return time.Time{}, err
	}
	return events[len(events)-1].At, nil
}
