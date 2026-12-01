package api_test

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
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

// retentionFixture is a stepped daemon with a controlled clock, the fake
// GitHub and a local bare repository as the git remote of acme/web.
type retentionFixture struct {
	srv     *api.Server
	store   store.Store
	tickets *core.Tickets
	gh      *githubtest.Server
	vcs     *vcs.Client
	root    string
	clone   string

	mu  sync.Mutex
	now time.Time
}

func newRetentionFixture(t *testing.T, branches config.RetentionRule) *retentionFixture {
	t.Helper()
	f := &retentionFixture{root: t.TempDir(), now: time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)}
	remote := filepath.Join(f.root, "remotes", githubtest.Repo+".git")
	gitRun(t, f.root, "init", "-q", "--bare", "-b", "main", remote)
	seed := filepath.Join(f.root, "seed")
	gitRun(t, f.root, "clone", "-q", remote, seed)
	gitRun(t, seed, "commit", "-q", "--allow-empty", "-m", "initial")
	gitRun(t, seed, "push", "-q", "origin", "main")
	s, err := store.Open(filepath.Join(t.TempDir(), "istari.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	f.store = s
	f.gh = githubtest.New(t)
	f.vcs = vcs.NewClient(f.gh.URL, vcs.StaticToken(f.gh.Token))
	data := filepath.Join(f.root, "data")
	f.clone = filepath.Join(data, "repos", githubtest.Repo+".git")
	retention := config.DefaultRetention()
	retention.Branches = branches
	remoteOf := func(repo string) string { return "file://" + filepath.Join(f.root, "remotes", repo+".git") }
	f.srv = api.NewServer(s, api.ServerOptions{
		Clock:      f.clock,
		Stepped:    true,
		Repos:      []tickets.SyncRepo{{Repo: githubtest.Repo, Project: "web"}},
		Workspaces: runner.WorkspaceOptions{DataDir: data, Remote: remoteOf},
		VCS:        f.vcs,
		Retention:  &retention,
	})
	f.tickets = core.NewTickets(s, core.TicketOptions{Clock: f.clock})
	return f
}

func (f *retentionFixture) clock() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.now
}

func (f *retentionFixture) advance(d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.now = f.now.Add(d)
}

// started makes ticket n in progress with its branch istari/<n>/t<n> on the
// remote, and steps the pipeline, which gives it its worktree.
func (f *retentionFixture) started(t *testing.T, n int) string {
	t.Helper()
	ref := "gh:" + githubtest.Repo + "#" + strconv.Itoa(n)
	if _, err := f.tickets.CreateWith(context.Background(), "human:alex", core.NewTicket{Ref: ref, Project: "web", Title: "T" + strconv.Itoa(n)}); err != nil {
		t.Fatal(err)
	}
	gitRun(t, filepath.Join(f.root, "seed"), "push", "-q", "origin", "HEAD:refs/heads/"+branchOf(n))
	f.fire(t, ref, "accept", "start")
	f.step(t, api.LoopPipeline)
	return ref
}

func branchOf(n int) string { return "istari/" + strconv.Itoa(n) + "/t" + strconv.Itoa(n) }

func (f *retentionFixture) fire(t *testing.T, ref string, triggers ...string) {
	t.Helper()
	for _, tr := range triggers {
		if _, err := f.tickets.Fire(context.Background(), "system", ref, tr); err != nil {
			t.Fatalf("%s %s: %v", ref, tr, err)
		}
	}
}

// done ends the ticket merged (T11) and steps the pipeline, which removes
// its worktree.
func (f *retentionFixture) done(t *testing.T, ref string) {
	t.Helper()
	f.fire(t, ref, "plan_accepted", "pr_ready", "review_passed", "merged")
	f.step(t, api.LoopPipeline)
}

func (f *retentionFixture) step(t *testing.T, loop string) {
	t.Helper()
	if err := f.srv.Step(context.Background(), loop); err != nil {
		t.Fatalf("step %s: %v", loop, err)
	}
}

// tracking returns the branches the clone has a remote-tracking ref of.
func (f *retentionFixture) tracking(t *testing.T) []string {
	t.Helper()
	var out []string
	for line := range strings.Lines(gitRun(t, f.clone, "for-each-ref", "--format=%(refname)", "refs/remotes/origin/")) {
		out = append(out, strings.TrimPrefix(strings.TrimSpace(line), "refs/remotes/origin/"))
	}
	return out
}

// removed returns the number of removed branches of each retention.passed.
func (f *retentionFixture) removed(t *testing.T) []int {
	t.Helper()
	events, err := f.store.Read(context.Background(), "", store.Filter{TypePrefix: api.EventRetentionPassed}, 0)
	if err != nil {
		t.Fatal(err)
	}
	var out []int
	for _, e := range events {
		var p struct {
			Tables []struct {
				Table   string `json:"table"`
				Removed int    `json:"removed"`
			} `json:"tables"`
		}
		if err := json.Unmarshal(e.Payload, &p); err != nil {
			t.Fatal(err)
		}
		for _, table := range p.Tables {
			if table.Table == "branches" {
				out = append(out, table.Removed)
			}
		}
	}
	return out
}

func gitRun(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}

var deleteAfterADay = config.RetentionRule{Mode: config.RetentionDelete, After: "24h"}

func TestTheRetentionPassRemovesOnlyTheBranchesOfTicketsThatEndedBeforeAfter(t *testing.T) {
	t.Parallel()
	f := newRetentionFixture(t, deleteAfterADay)
	one, two, three := f.started(t, 1), f.started(t, 2), f.started(t, 3)
	f.done(t, one)
	f.done(t, two)
	f.advance(20 * time.Hour)
	f.done(t, three)
	f.advance(5 * time.Hour) // one and two ended 25h ago, three 5h ago

	f.step(t, api.LoopScheduler)
	if got, want := f.gh.DeletedBranches(), []string{branchOf(1), branchOf(2)}; !slices.Equal(got, want) {
		t.Fatalf("deleted on GitHub = %v, want %v", got, want)
	}
	if got, want := f.tracking(t), []string{branchOf(3), "main"}; !slices.Equal(got, want) {
		t.Fatalf("the clone tracks %v, want %v", got, want)
	}

	f.advance(20 * time.Hour) // three ended 25h ago
	f.step(t, api.LoopScheduler)
	if got, want := f.gh.DeletedBranches(), []string{branchOf(1), branchOf(2), branchOf(3)}; !slices.Equal(got, want) {
		t.Fatalf("deleted on GitHub after the second pass = %v, want %v, each once", got, want)
	}
	if got, want := f.tracking(t), []string{"main"}; !slices.Equal(got, want) {
		t.Fatalf("the clone tracks %v, want %v", got, want)
	}
	if got, want := f.removed(t), []int{2, 1}; !slices.Equal(got, want) {
		t.Fatalf("retention.passed removed branches = %v, want %v", got, want)
	}
}
