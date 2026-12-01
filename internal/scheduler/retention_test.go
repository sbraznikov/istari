package scheduler_test

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/sbraznikov/istari/internal/api"
	"github.com/sbraznikov/istari/internal/config"
	"github.com/sbraznikov/istari/internal/runner"
	"github.com/sbraznikov/istari/internal/store"
	"github.com/sbraznikov/istari/internal/tickets"
)

// retentionDaemon is a stepped daemon with worktrees of acme/web, served
// from a local bare repository, and the [retention] of the test.
type retentionDaemon struct {
	store *store.SQLite
	srv   *api.Server
	clock *clock
	data  string
}

func git(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func startRetentionDaemon(t *testing.T, retention config.Retention) *retentionDaemon {
	t.Helper()
	root := t.TempDir()
	remote := filepath.Join(root, "remotes", "acme", "web.git")
	git(t, root, "init", "-q", "--bare", "-b", "main", remote)
	seed := filepath.Join(root, "seed")
	git(t, root, "clone", "-q", remote, seed)
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("web\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, seed, "add", ".")
	git(t, seed, "commit", "-q", "-m", "initial")
	git(t, seed, "push", "-q", "origin", "main")
	s, err := store.Open(filepath.Join(root, "istari.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	c := newClock()
	data := filepath.Join(root, "data")
	srv := api.NewServer(s, api.ServerOptions{
		Clock:     c.Now,
		Stepped:   true,
		Retention: &retention,
		Repos:     []tickets.SyncRepo{{Repo: "acme/web", Project: "web"}},
		Workspaces: runner.WorkspaceOptions{
			DataDir: data,
			Remote:  func(repo string) string { return "file://" + filepath.Join(root, "remotes", repo+".git") },
		},
	})
	return &retentionDaemon{store: s, srv: srv, clock: c, data: data}
}

func (d *retentionDaemon) step(t *testing.T, loop string) {
	t.Helper()
	if err := d.srv.Step(ctx, loop); err != nil {
		t.Fatalf("step %s: %v", loop, err)
	}
}

func (d *retentionDaemon) fire(t *testing.T, ref string, triggers ...string) {
	t.Helper()
	for _, tr := range triggers {
		if _, err := d.srv.Tickets().Fire(ctx, "system", ref, tr); err != nil {
			t.Fatalf("%s %s: %v", ref, tr, err)
		}
	}
}

// finish gives ticket #5 its worktree and moves it to done (T11).
func (d *retentionDaemon) finish(t *testing.T) string {
	t.Helper()
	ref := "gh:acme/web#5"
	if _, err := d.srv.Tickets().Create(ctx, "human:alex", ref, "web"); err != nil {
		t.Fatal(err)
	}
	d.fire(t, ref, "accept", "start")
	d.step(t, api.LoopPipeline)
	if !exists(d.worktree()) {
		t.Fatal("T3 did not create the worktree")
	}
	d.fire(t, ref, "plan_accepted", "pr_ready", "review_passed", "merged")
	return ref
}

func (d *retentionDaemon) worktree() string {
	return filepath.Join(d.data, "workspaces", "web", "web", "5")
}

// lastPass returns the tables of the last retention.passed event.
func (d *retentionDaemon) lastPass(t *testing.T) []retentionTable {
	t.Helper()
	events, err := d.store.Read(ctx, "", store.Filter{TypePrefix: api.EventRetentionPassed}, 0)
	if err != nil || len(events) == 0 {
		t.Fatalf("retention.passed events = %d, %v; want one at least", len(events), err)
	}
	var payload struct {
		Tables []retentionTable `json:"tables"`
	}
	if err := json.Unmarshal(events[len(events)-1].Payload, &payload); err != nil {
		t.Fatal(err)
	}
	return payload.Tables
}

func removedOf(tables []retentionTable, name string) int {
	i := slices.IndexFunc(tables, func(r retentionTable) bool { return r.Table == name })
	if i < 0 {
		return -1
	}
	return tables[i].Removed
}

func exists(path string) bool { _, err := os.Stat(path); return err == nil }

func TestTheRetentionPassRemovesAWorktreeAfterItsTimeAndUnusedClones(t *testing.T) {
	t.Parallel()
	retention := config.DefaultRetention()
	retention.Workspaces = config.RetentionRule{Mode: config.RetentionDelete, After: "2h"}
	retention.Repos = config.RetentionRule{Mode: config.RetentionDelete, After: "24h"}
	d := startRetentionDaemon(t, retention)
	d.finish(t) // done at t0
	d.step(t, api.LoopPipeline)
	if !exists(d.worktree()) {
		t.Fatal("with after 2h, the worktree was removed at done")
	}

	d.clock.Advance(time.Hour)
	d.step(t, api.LoopScheduler) // t0+1h
	if !exists(d.worktree()) {
		t.Fatal("at t0+1h the worktree was removed; after is 2h")
	}
	if got := removedOf(d.lastPass(t), "workspaces"); got != 0 {
		t.Errorf("at t0+1h retention.passed workspaces removed %d, want 0", got)
	}

	// Clones of acme/old, which no project names, last used 25h before t0+3h.
	old := d.clock.Now().Add(-23 * time.Hour)
	var unused []string
	for _, kind := range []string{"repos", "push"} {
		dir := filepath.Join(d.data, kind, "acme", "old.git")
		git(t, t.TempDir(), "init", "-q", "--bare", dir)
		head := filepath.Join(dir, "FETCH_HEAD")
		if err := os.WriteFile(head, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(head, old, old); err != nil {
			t.Fatal(err)
		}
		unused = append(unused, dir)
	}

	d.clock.Advance(2 * time.Hour)
	d.step(t, api.LoopScheduler) // t0+3h
	if exists(d.worktree()) {
		t.Error("at t0+3h the worktree is still there; after is 2h")
	}
	for _, dir := range unused {
		if exists(dir) {
			t.Errorf("the unused clone %s is still there", dir)
		}
	}
	if web := filepath.Join(d.data, "repos", "acme", "web.git"); !exists(web) {
		t.Error("the clone of the configured acme/web was removed")
	}
	tables := d.lastPass(t)
	if got := removedOf(tables, "workspaces"); got != 1 {
		t.Errorf("at t0+3h retention.passed workspaces removed %d, want 1", got)
	}
	if got := removedOf(tables, "repos"); got != 2 {
		t.Errorf("at t0+3h retention.passed repos removed %d, want 2", got)
	}
}

func TestWithTheDefaultRetentionTheWorktreeGoesAtOnceAtDone(t *testing.T) {
	t.Parallel()
	d := startRetentionDaemon(t, config.DefaultRetention())
	d.finish(t)
	d.step(t, api.LoopPipeline)
	if exists(d.worktree()) {
		t.Fatal("with the default retention, the worktree is still there after done")
	}
	d.step(t, api.LoopScheduler)
	want := []retentionTable{
		{"events", "keep", 0},
		{"transcripts", "keep", 0},
		{"daemon_log", "keep", 0},
		{"workspaces", "delete", 0},
		{"repos", "keep", 0},
		{"branches", "keep", 0},
	}
	if got := d.lastPass(t); !slices.Equal(got, want) {
		t.Errorf("retention.passed tables = %+v, want %+v", got, want)
	}
}
