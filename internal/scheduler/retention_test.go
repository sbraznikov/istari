package scheduler_test

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sbraznikov/istari/internal/api"
	"github.com/sbraznikov/istari/internal/config"
	"github.com/sbraznikov/istari/internal/core"
	"github.com/sbraznikov/istari/internal/runner"
	"github.com/sbraznikov/istari/internal/store"
	"github.com/sbraznikov/istari/internal/tickets"
	"github.com/sbraznikov/istari/internal/tickets/github/githubtest"
	"github.com/sbraznikov/istari/internal/vcs"
)

// gitIn runs git in dir with a clean configuration and returns its output.
func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}

// branchesFixture is a stepped daemon with [retention] branches set to
// delete after 30 days, and the bare remote acme/web.git it removes from.
type branchesFixture struct {
	remote string // the bare repository acme/web.git
	server string // the git server of the daemon's workspaces
	data   string // the daemon's data directory
	clock  *clock
	store  *store.SQLite
	srv    *api.Server
}

// newBranchesFixture makes the remote with main and the given branches, each
// on the one commit of main. client is the daemon's VCS; nil means none.
func newBranchesFixture(t *testing.T, client *vcs.Client, branches ...string) *branchesFixture {
	t.Helper()
	return newBranchesFixtureWithEvents(t, client, config.DefaultRetention().Events, branches...)
}

// newBranchesFixtureWithEvents is newBranchesFixture with the [retention]
// events table set to events.
func newBranchesFixtureWithEvents(t *testing.T, client *vcs.Client, events config.RetentionRule, branches ...string) *branchesFixture {
	t.Helper()
	root := t.TempDir()
	remote := filepath.Join(root, "remotes", "acme", "web.git")
	gitIn(t, root, "init", "-q", "--bare", "-b", "main", remote)
	seed := filepath.Join(root, "seed")
	gitIn(t, root, "clone", "-q", remote, seed)
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("web\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, seed, "add", ".")
	gitIn(t, seed, "commit", "-q", "-m", "initial")
	for _, b := range append([]string{"main"}, branches...) {
		gitIn(t, seed, "push", "-q", "origin", "HEAD:refs/heads/"+b)
	}
	s, err := store.Open(filepath.Join(t.TempDir(), "istari.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	c := newClock()
	retention := config.DefaultRetention()
	retention.Events = events
	retention.Branches = config.RetentionRule{Mode: config.RetentionDelete, After: "30d"}
	f := &branchesFixture{remote: remote, server: "file://" + filepath.Join(root, "remotes"), data: filepath.Join(root, "data"), clock: c, store: s}
	f.srv = api.NewServer(s, api.ServerOptions{
		Clock:      c.Now,
		Stepped:    true,
		Repos:      []tickets.SyncRepo{{Repo: "acme/web", Project: "web"}},
		Workspaces: runner.WorkspaceOptions{DataDir: f.data, Server: f.server},
		Retention:  &retention,
		VCS:        client,
	})
	return f
}

// finish records ticket n of acme/web in state now, done or canceled.
func (f *branchesFixture) finish(t *testing.T, n int, state core.TicketState) {
	t.Helper()
	ref := "gh:acme/web#" + strconv.Itoa(n)
	if _, err := f.srv.Tickets().Recover(ctx, "human:alex", core.NewTicket{Ref: ref, Project: "web"}, state, ""); err != nil {
		t.Fatal(err)
	}
}

// remoteBranches returns the branches the bare remote has.
func (f *branchesFixture) remoteBranches(t *testing.T) []string {
	t.Helper()
	out := gitIn(t, f.remote, "for-each-ref", "--format=%(refname:lstrip=2)", "refs/heads/")
	return strings.Fields(out)
}

// step runs one pass of the scheduler loop.
func (f *branchesFixture) step(t *testing.T) {
	t.Helper()
	if err := f.srv.Step(ctx, api.LoopScheduler); err != nil {
		t.Fatal(err)
	}
}

// removedBranches returns the branches count of each retention.passed event.
func (f *branchesFixture) removedBranches(t *testing.T) []int {
	t.Helper()
	events, err := f.store.Read(ctx, "", store.Filter{TypePrefix: api.EventRetentionPassed}, 0)
	if err != nil {
		t.Fatal(err)
	}
	var counts []int
	for _, e := range events {
		var p struct {
			Tables []retentionTable `json:"tables"`
		}
		if err := json.Unmarshal(e.Payload, &p); err != nil {
			t.Fatal(err)
		}
		for _, table := range p.Tables {
			if table.Table == "branches" {
				counts = append(counts, table.Removed)
			}
		}
	}
	return counts
}

func TestTheRetentionPassRemovesTheBranchesOfTicketsThatFinishedBeforeAfter(t *testing.T) {
	t.Parallel()
	f := newBranchesFixture(t, nil, "feature/x", "istari/1/a", "istari/2/b", "istari/3/c", "istari/9/z")
	f.finish(t, 1, core.TicketDone) // 31 days before the pass
	f.clock.Advance(21 * 24 * time.Hour)
	f.finish(t, 2, core.TicketCanceled) // 10 days before the pass
	open, err := f.srv.Tickets().Create(ctx, "human:alex", "gh:acme/web#3", "web")
	if err != nil {
		t.Fatal(err)
	}
	f.clock.Advance(10 * 24 * time.Hour)
	// The worktree of the open ticket makes istari's clone, with a
	// remote-tracking ref of each branch.
	spaces := runner.NewWorkspaces(f.store, runner.WorkspaceOptions{DataDir: f.data, Server: f.server, Clock: f.clock.Now})
	if _, err := spaces.Ensure(ctx, open); err != nil {
		t.Fatal(err)
	}

	f.step(t)

	want := []string{"feature/x", "istari/2/b", "istari/3/c", "istari/9/z", "main"}
	if got := f.remoteBranches(t); !slices.Equal(got, want) {
		t.Errorf("remote branches after the first pass = %v, want %v", got, want)
	}
	clone := filepath.Join(f.data, "repos", "acme", "web.git")
	tracking := strings.Fields(gitIn(t, clone, "for-each-ref", "--format=%(refname:lstrip=3)", "refs/remotes/origin/"))
	if !slices.Equal(tracking, want) {
		t.Errorf("remote-tracking refs of the clone after the first pass = %v, want %v", tracking, want)
	}

	f.clock.Advance(21 * 24 * time.Hour) // ticket 2 finished 31 days ago
	f.step(t)

	want = []string{"feature/x", "istari/3/c", "istari/9/z", "main"}
	if got := f.remoteBranches(t); !slices.Equal(got, want) {
		t.Errorf("remote branches after the second pass = %v, want %v", got, want)
	}
	if got := f.removedBranches(t); !slices.Equal(got, []int{1, 1}) {
		t.Errorf("branches removed by each retention.passed = %v, want [1 1]", got)
	}
}

func TestTheRetentionPassKeepsTheBranchOfAPullRequestThatIsNotClosed(t *testing.T) {
	t.Parallel()
	gh := githubtest.New(t)
	client := vcs.NewClient(gh.URL, vcs.StaticToken(gh.Token))
	f := newBranchesFixture(t, client, "istari/1/a")
	pr := gh.SeedPull("istari/1/a", "Add a cache")
	f.finish(t, 1, core.TicketDone)
	watcher := vcs.NewWatcher(client, f.store, vcs.WatcherOptions{Clock: f.clock.Now})
	if err := watcher.Track(ctx, "gh:acme/web#1", "acme/web", vcs.Opened{Number: pr}); err != nil {
		t.Fatal(err)
	}
	f.clock.Advance(31 * 24 * time.Hour)

	f.step(t)

	want := []string{"istari/1/a", "main"}
	if got := f.remoteBranches(t); !slices.Equal(got, want) {
		t.Errorf("remote branches while the pull request is open = %v, want %v", got, want)
	}

	gh.HumanClose(pr, "alex", "not_planned")
	if err := f.srv.Step(ctx, api.LoopWatch); err != nil {
		t.Fatal(err)
	}
	f.clock.Advance(time.Hour)
	f.step(t)

	want = []string{"main"}
	if got := f.remoteBranches(t); !slices.Equal(got, want) {
		t.Errorf("remote branches after the pull request closed = %v, want %v", got, want)
	}
	if got := f.removedBranches(t); !slices.Equal(got, []int{0, 1}) {
		t.Errorf("branches removed by each retention.passed = %v, want [0 1]", got)
	}
}

func TestTheRetentionPassRemovesTheBranchAfterTheEventsRemovalRemovedTheFinish(t *testing.T) {
	t.Parallel()
	f := newBranchesFixtureWithEvents(t, nil, config.RetentionRule{Mode: config.RetentionDelete, After: "7d"}, "istari/1/a")
	f.finish(t, 1, core.TicketDone)
	// A task event of the ticket after its finish is the last event of the
	// ticket: the events removal keeps it and removes the finish.
	if _, err := f.srv.Tasks().Create(ctx, "system", core.NewTask{ID: "t_1", Ticket: "gh:acme/web#1", Role: "implementer"}); err != nil {
		t.Fatal(err)
	}
	if err := f.srv.Tasks().Cancel(ctx, "human:alex", "t_1"); err != nil {
		t.Fatal(err)
	}
	f.clock.Advance(8 * 24 * time.Hour)
	f.step(t)
	f.clock.Advance(23 * 24 * time.Hour) // ticket 1 finished 31 days ago
	f.step(t)

	want := []string{"main"}
	if got := f.remoteBranches(t); !slices.Equal(got, want) {
		t.Errorf("remote branches after the events removal = %v, want %v", got, want)
	}
	// The events removal also removed the retention.passed of the first pass.
	if got := f.removedBranches(t); !slices.Equal(got, []int{1}) {
		t.Errorf("branches removed by each retention.passed = %v, want [1]", got)
	}
}

// retentionDaemon is a stepped daemon whose [retention] events table is
// events, with two tickets and one task seeded at the start of its clock.
// seeded holds the five seeded events in log order:
//
//	0 ticket.transitioned gh:acme/web#1 (create)
//	1 ticket.transitioned gh:acme/web#1 (priority)
//	2 task.created        gh:acme/web#1 t_1
//	3 ticket.transitioned gh:acme/web#2 (create): the last of #2
//	4 task.canceled       gh:acme/web#1 t_1: the last of #1 and of t_1
type retentionDaemon struct {
	clock  *clock
	store  *store.SQLite
	srv    *api.Server
	seeded []store.Event
}

func startRetention(t *testing.T, events config.RetentionRule) retentionDaemon {
	t.Helper()
	c := newClock()
	s, err := store.Open(filepath.Join(t.TempDir(), "istari.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	retention := config.DefaultRetention()
	retention.Events = events
	srv := api.NewServer(s, api.ServerOptions{Clock: c.Now, Stepped: true, Retention: &retention})
	first, second := "gh:acme/web#1", "gh:acme/web#2"
	if _, err := srv.Tickets().Create(ctx, "human:alex", first, "web"); err != nil {
		t.Fatal(err)
	}
	if _, err := srv.Tickets().SetPriority(ctx, "human:alex", first, "P1"); err != nil {
		t.Fatal(err)
	}
	if _, err := srv.Tasks().Create(ctx, "system", core.NewTask{ID: "t_1", Ticket: first, Role: "implementer"}); err != nil {
		t.Fatal(err)
	}
	if _, err := srv.Tickets().Create(ctx, "human:alex", second, "web"); err != nil {
		t.Fatal(err)
	}
	if err := srv.Tasks().Cancel(ctx, "human:alex", "t_1"); err != nil {
		t.Fatal(err)
	}
	seeded, err := s.Read(ctx, "", store.Filter{}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(seeded) != 5 {
		t.Fatalf("seeded %d events, want 5: %+v", len(seeded), seeded)
	}
	return retentionDaemon{clock: c, store: s, srv: srv, seeded: seeded}
}

// pass advances the clock by after and steps the scheduler loop once; the
// retention pass runs at the first step.
func (d retentionDaemon) pass(t *testing.T, after time.Duration) {
	t.Helper()
	d.clock.Advance(after)
	if err := d.srv.Step(ctx, api.LoopScheduler); err != nil {
		t.Fatal(err)
	}
}

// eventsRemoved returns the removed count of the events table in the
// retention.passed event.
func eventsRemoved(t *testing.T, passed store.Event) int {
	t.Helper()
	if passed.Type != api.EventRetentionPassed {
		t.Fatalf("event %s, want %s", passed.Type, api.EventRetentionPassed)
	}
	var payload struct {
		Tables []retentionTable `json:"tables"`
	}
	if err := json.Unmarshal(passed.Payload, &payload); err != nil {
		t.Fatal(err)
	}
	for _, table := range payload.Tables {
		if table.Table == "events" {
			return table.Removed
		}
	}
	t.Fatalf("retention.passed has no events table: %s", passed.Payload)
	return 0
}

func cursors(events []store.Event) []store.Cursor {
	out := make([]store.Cursor, len(events))
	for i, e := range events {
		out[i] = e.Cursor
	}
	return out
}

func TestTheRetentionPassDeletesOldEventsButKeepsTheLastOfEachTicketAndTask(t *testing.T) {
	t.Parallel()
	d := startRetention(t, config.RetentionRule{Mode: config.RetentionDelete, After: "1h"})

	d.pass(t, 2*time.Hour) // the seeded events are two hours old: older than after

	all, err := d.store.Read(ctx, "", store.Filter{}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 3 {
		t.Fatalf("log after the pass = %+v, want the last of #2, the last of #1 and t_1, and retention.passed", all)
	}
	if want := []store.Cursor{d.seeded[3].Cursor, d.seeded[4].Cursor}; !slices.Equal(cursors(all[:2]), want) {
		t.Errorf("kept events = %v, want %v", cursors(all[:2]), want)
	}
	if got := eventsRemoved(t, all[2]); got != 3 {
		t.Errorf("retention.passed events removed = %d, want 3", got)
	}
	for _, ref := range []string{"gh:acme/web#1", "gh:acme/web#2"} {
		if _, err := d.srv.Tickets().Get(ctx, ref); err != nil {
			t.Errorf("ticket %s after the pass: %v", ref, err)
		}
	}
	if _, err := d.srv.Tasks().Get(ctx, "t_1"); err != nil {
		t.Errorf("task t_1 after the pass: %v", err)
	}
}

func TestASubscriberContinuesFromItsStoredCursorAfterTheRetentionPass(t *testing.T) {
	t.Parallel()
	d := startRetention(t, config.RetentionRule{Mode: config.RetentionDelete, After: "1h"})
	stored := d.seeded[1].Cursor // the subscriber has read up to the priority event

	d.pass(t, 2*time.Hour) // the pass removes the stored cursor's event

	got, err := d.store.Read(ctx, stored, store.Filter{}, 0)
	if err != nil {
		t.Fatalf("Read after the stored cursor %s: %v", stored, err)
	}
	if len(got) != 3 || got[0].Cursor != d.seeded[3].Cursor || got[1].Cursor != d.seeded[4].Cursor ||
		got[2].Type != api.EventRetentionPassed {
		t.Errorf("events after the stored cursor = %+v, want the last of #2, the last of #1 and t_1, then retention.passed", got)
	}
}
