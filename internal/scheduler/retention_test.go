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
