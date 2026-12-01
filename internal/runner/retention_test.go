package runner_test

import (
	"os"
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
	f.fire(t, canceled.Ref, "cancel")                                           // T13
	f.reconcile(t)
	for _, tk := range []core.Ticket{done, canceled} {
		ws, err := f.ws.Get(ctx, tk.Ref)
		if err != nil || ws.State != runner.WorkspaceActive || !exists(ws.Dir) {
			t.Errorf("%s: workspace = %+v, %v, dir exists %v; want active and on disk", tk.Ref, ws, err, exists(ws.Dir))
		}
	}
}

// finish starts the tickets, gives them their worktrees and moves them to
// done (T11).
func (f *wsFixture) finish(t *testing.T, tks ...core.Ticket) {
	t.Helper()
	for _, tk := range tks {
		f.fire(t, tk.Ref, "accept", "start")
	}
	f.reconcile(t)
	for _, tk := range tks {
		f.fire(t, tk.Ref, "plan_accepted", "pr_ready", "review_passed", "merged")
	}
}

func (f *wsFixture) removeFinished(t *testing.T) int {
	t.Helper()
	all, err := f.tickets.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	n, err := f.ws.RemoveFinished(ctx, all)
	if err != nil {
		t.Fatalf("RemoveFinished: %v", err)
	}
	return n
}

func TestRemoveFinishedRemovesTheWorktreesOfTicketsThatFinishedMoreThanAfterAgo(t *testing.T) {
	t.Parallel()
	f, c := newRetainingWorkspaces(t, runner.WorkspaceRetention{After: 24 * time.Hour})
	old, dirty := f.ticket(t, 5, "Done long ago"), f.ticket(t, 7, "Done long ago, with a draft")
	f.finish(t, old, dirty) // at 2026-11-24 09:00
	if err := os.WriteFile(filepath.Join(f.dir(7), "draft.txt"), []byte("draft\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	c.now = c.now.Add(24 * time.Hour)
	recent := f.ticket(t, 6, "Done an hour ago")
	f.finish(t, recent) // at 2026-11-25 09:00
	c.now = c.now.Add(time.Hour)

	if n := f.removeFinished(t); n != 1 {
		t.Errorf("RemoveFinished = %d, want 1", n)
	}
	if exists(f.dir(5)) {
		t.Error("the worktree of #5, done 25h ago, is still there")
	}
	if !exists(f.dir(6)) {
		t.Error("the worktree of #6, done 1h ago, was removed")
	}
	if !exists(f.dir(7)) {
		t.Error("the worktree of #7, with uncommitted changes, was removed")
	}
}

func TestWithModeKeepNothingRemovesTheWorktree(t *testing.T) {
	t.Parallel()
	f, c := newRetainingWorkspaces(t, runner.WorkspaceRetention{Keep: true})
	tk := f.ticket(t, 5, "Kept forever")
	f.finish(t, tk)
	c.now = c.now.Add(1000 * time.Hour)
	f.reconcile(t)
	if n := f.removeFinished(t); n != 0 {
		t.Errorf("RemoveFinished = %d, want 0", n)
	}
	if !exists(f.dir(5)) {
		t.Error("mode keep: the worktree of a done ticket was removed")
	}
}

func (f *wsFixture) orphans(t *testing.T) []string {
	t.Helper()
	all, err := f.tickets.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	orphans, err := f.ws.Orphans(ctx, all)
	if err != nil {
		t.Fatalf("Orphans: %v", err)
	}
	var refs []string
	for _, o := range orphans {
		refs = append(refs, o.Ticket)
	}
	return refs
}

func TestAWorktreeThatRetentionKeepsIsNoOrphanUntilAfterHasGoneBy(t *testing.T) {
	t.Parallel()
	f, c := newRetainingWorkspaces(t, runner.WorkspaceRetention{After: 24 * time.Hour})
	f.finish(t, f.ticket(t, 5, "Done"))
	c.now = c.now.Add(time.Hour)
	if got := f.orphans(t); len(got) != 0 {
		t.Fatalf("1h after done: Orphans = %v, want none", got)
	}
	c.now = c.now.Add(24 * time.Hour) // the retention pass is late
	if got := f.orphans(t); len(got) != 1 || got[0] != "gh:acme/web#5" {
		t.Fatalf("25h after done: Orphans = %v, want #5", got)
	}
}

// clone makes a bare clone at <data_dir>/<kind>/<repo>.git whose last use
// (its FETCH_HEAD) was at used.
func (f *wsFixture) clone(t *testing.T, kind, repo string, used time.Time) string {
	t.Helper()
	dir := filepath.Join(f.data, kind, repo+".git")
	gitIn(t, f.root, "init", "-q", "--bare", dir)
	head := filepath.Join(dir, "FETCH_HEAD")
	if err := os.WriteFile(head, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(head, used, used); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestRemoveUnusedClonesRemovesOldClonesOfRepositoriesThatNoProjectNames(t *testing.T) {
	t.Parallel()
	f, c := newRetainingWorkspaces(t, runner.WorkspaceRetention{})
	f.fire(t, f.ticket(t, 5, "Active").Ref, "accept", "start")
	f.reconcile(t) // repos/acme/web.git, with the worktree of #5
	old, fresh := c.now.Add(-25*time.Hour), c.now.Add(-time.Hour)
	gone := []string{f.clone(t, "repos", "acme/old", old), f.clone(t, "push", "acme/old", old)}
	stay := []string{
		f.clone(t, "repos", "acme/api", old), // configured
		f.clone(t, "push", "acme/api", old),  // configured
		f.clone(t, "repos", "acme/fresh", fresh),
		filepath.Join(f.data, "repos", "acme", "web.git"), // not configured, but has a worktree
	}
	if err := os.Chtimes(filepath.Join(stay[3], "FETCH_HEAD"), old, old); err != nil {
		t.Fatal(err)
	}

	n, err := f.ws.RemoveUnusedClones(ctx, []string{"Acme/API"}, 24*time.Hour)
	if err != nil || n != 2 {
		t.Errorf("RemoveUnusedClones = %d, %v; want 2", n, err)
	}
	for _, dir := range gone {
		if exists(dir) {
			t.Errorf("%s is still there", dir)
		}
	}
	for _, dir := range stay {
		if !exists(dir) {
			t.Errorf("%s was removed", dir)
		}
	}
}

func TestWithModeKeepAFinishedWorktreeIsNoOrphan(t *testing.T) {
	t.Parallel()
	f, c := newRetainingWorkspaces(t, runner.WorkspaceRetention{Keep: true})
	f.finish(t, f.ticket(t, 5, "Done"))
	c.now = c.now.Add(1000 * time.Hour)
	if got := f.orphans(t); len(got) != 0 {
		t.Fatalf("mode keep: Orphans = %v, want none", got)
	}
}
