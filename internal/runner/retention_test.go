package runner_test

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/sbraznikov/istari/internal/core"
	"github.com/sbraznikov/istari/internal/runner"
)

// retentionClock is a clock the test moves.
type retentionClock struct{ now time.Time }

func (c *retentionClock) Now() time.Time { return c.now }

// newRetainingWorkspaces is newWorkspaces with the retention rule of the
// worktrees and a clock that the test moves, for the workspaces and the
// tickets both.
func newRetainingWorkspaces(t *testing.T, rule runner.WorkspaceRetention) (*wsFixture, *retentionClock) {
	t.Helper()
	f := newWorkspaces(t)
	c := &retentionClock{now: time.Date(2026, 11, 24, 9, 0, 0, 0, time.UTC)}
	f.tickets = core.NewTickets(f.store, core.TicketOptions{Clock: c.Now})
	f.ws = runner.NewWorkspaces(f.store, runner.WorkspaceOptions{
		DataDir:   f.data,
		Remote:    func(repo string) string { return "file://" + filepath.Join(f.root, "remotes", repo+".git") },
		Clock:     c.Now,
		Retention: rule,
	})
	return f, c
}

func TestWithAnAfterReconcileKeepsTheWorktreeOfADoneAndOfACanceledTicket(t *testing.T) {
	t.Parallel()
	f, _ := newRetainingWorkspaces(t, runner.WorkspaceRetention{After: 24 * time.Hour})
	done, canceled := f.ticket(t, 5, "Done"), f.ticket(t, 8, "Canceled")
	f.fire(t, done.Ref, "accept", "start")
	f.fire(t, canceled.Ref, "accept", "start")
	f.reconcile(t)
	f.fire(t, done.Ref, "plan_accepted", "pr_ready", "review_passed", "merged") // … T11
	f.fire(t, canceled.Ref, "cancel")                                            // T13
	f.reconcile(t)
	for _, tk := range []core.Ticket{done, canceled} {
		ws, err := f.ws.Get(ctx, tk.Ref)
		if err != nil || ws.State != runner.WorkspaceActive || !exists(ws.Dir) {
			t.Errorf("%s: workspace = %+v, %v, dir exists %v; want active and on disk", tk.Ref, ws, err, exists(ws.Dir))
		}
	}
}
