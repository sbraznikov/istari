package runner

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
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

// RemoveUnusedClones is the retention pass of the clones (spec section 12,
// retention.repos with mode delete): it removes each clone in
// <data_dir>/repos and <data_dir>/push of a repository that configured does
// not name and that was not used for more than after, and returns the number
// it removed. The last use is the time of the clone's FETCH_HEAD, which each
// clone, fetch and push writes; without one, the time of the clone's
// directory. A clone that still has worktrees stays.
func (w *Workspaces) RemoveUnusedClones(ctx context.Context, configured []string, after time.Duration) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	named := map[string]bool{}
	for _, repo := range configured {
		named[strings.ToLower(repo)] = true
	}
	now := w.opts.Clock()
	removed := 0
	var errs []error
	for _, kind := range []string{"repos", "push"} {
		root := filepath.Join(w.opts.DataDir, kind)
		dirs, err := filepath.Glob(filepath.Join(root, "*", "*.git"))
		if err != nil {
			return removed, err
		}
		for _, dir := range dirs {
			rel, err := filepath.Rel(root, dir)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			repo := strings.TrimSuffix(filepath.ToSlash(rel), ".git")
			if named[strings.ToLower(repo)] || now.Sub(lastUsed(dir)) <= after {
				continue
			}
			busy, err := hasWorktrees(ctx, dir)
			if err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", dir, err))
				continue
			}
			if busy {
				continue
			}
			// Recovery refs have no expiry (spec section 12). A missing
			// worktree does not make the owning clone expendable.
			recovery, err := gitOut(ctx, dir, "for-each-ref", "--format=%(refname)", "refs/istari/recovery/")
			if err != nil {
				errs = append(errs, err)
				continue
			}
			if recovery != "" {
				continue
			}
			if err := os.RemoveAll(dir); err != nil {
				errs = append(errs, err)
				continue
			}
			removed++
			os.Remove(filepath.Dir(dir)) //nolint:errcheck // the owner's directory goes only when it is empty
		}
	}
	return removed, errors.Join(errs...)
}

// lastUsed returns when the clone in dir was last cloned, fetched or pushed
// through: the time of its FETCH_HEAD, else of dir itself.
func lastUsed(dir string) time.Time {
	for _, path := range []string{filepath.Join(dir, "FETCH_HEAD"), dir} {
		if fi, err := os.Stat(path); err == nil {
			return fi.ModTime()
		}
	}
	return time.Time{}
}

// hasWorktrees tells whether the clone in dir has worktrees that still exist.
func hasWorktrees(ctx context.Context, dir string) (bool, error) {
	if _, err := gitOut(ctx, dir, "worktree", "prune"); err != nil {
		return false, err
	}
	entries, err := os.ReadDir(filepath.Join(dir, "worktrees"))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return len(entries) > 0, err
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
