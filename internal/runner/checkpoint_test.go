package runner_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sbraznikov/istari/internal/core"
	"github.com/sbraznikov/istari/internal/exectest"
	"github.com/sbraznikov/istari/internal/pipeline"
	"github.com/sbraznikov/istari/internal/runner"
	"github.com/sbraznikov/istari/internal/store"
	"github.com/sbraznikov/istari/internal/tickets"
	"github.com/sbraznikov/istari/internal/tickets/github"
	"github.com/sbraznikov/istari/internal/tickets/journal"
)

// The repository's main branch: a test runner that runs every tests/*.sh,
// and the checks in .istari/pipeline.toml.
const pipelineFile = "[checks]\ntypecheck = \"true\"\ntest      = \"sh run-tests.sh\"\nverify_red = true\n"
const runTests = "#!/bin/sh\nfor t in tests/*.sh; do [ -f \"$t\" ] || continue; sh \"$t\" || exit 1; done\n"

type cpFixture struct {
	*wsFixture
	cp   *runner.Checkpoints
	ws   runner.Workspace
	run  runner.Run
	tk   core.Ticket
	head func() string
}

func newCheckpoints(t *testing.T) *cpFixture { return newCheckpointsWith(t, pipelineFile) }

func newCheckpointsWith(t *testing.T, pipelineToml string) *cpFixture {
	return newCheckpointsIn(t, pipelineToml, "serialize")
}

// newCheckpointsIn makes the checkpoints with the zones parameter.
func newCheckpointsIn(t *testing.T, pipelineToml, zones string) *cpFixture {
	t.Helper()
	f := newWorkspaces(t)
	seed := filepath.Join(f.root, "seed")
	write(t, filepath.Join(seed, ".istari", "pipeline.toml"), pipelineToml)
	write(t, filepath.Join(seed, "run-tests.sh"), runTests)
	write(t, filepath.Join(seed, "src.txt"), "old\n")
	gitIn(t, seed, "add", ".")
	gitIn(t, seed, "commit", "-q", "-m", "checks")
	gitIn(t, seed, "push", "-q", "origin", "main")
	tk := f.ticket(t, 21, "Add the feature")
	ws := runner.NewWorkspaces(f.store, runner.WorkspaceOptions{DataDir: f.data, Server: "file://" + filepath.Join(f.root, "remotes")})
	w, err := ws.Ensure(ctx, tk)
	if err != nil {
		t.Fatal(err)
	}
	cp := runner.NewCheckpoints(ws, journal.New(nil, f.store, nil), nil, zones)
	remote := filepath.Join(f.root, "remotes", "acme", "web.git")
	return &cpFixture{wsFixture: f, cp: cp, ws: w, tk: tk,
		run:  runner.Run{ID: "r_1", Ticket: tk.Ref, Role: "implementer", Profile: "implementer-1", Dir: w.Dir},
		head: func() string { return strings.TrimSpace(gitIn(t, remote, "rev-parse", w.Branch)) }}
}

func write(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	exectest.Write(t, path, body)
}

func TestCheckpointsSaveThreeImmutableContentsWithoutMovingTheBranchOrIndex(t *testing.T) {
	t.Parallel()
	f := newCheckpoints(t)
	head := gitIn(t, f.ws.Dir, "rev-parse", "HEAD")
	remote := gitIn(t, f.ws.Dir, "ls-remote", "origin", "refs/heads/"+f.ws.Branch)
	write(t, filepath.Join(f.ws.Dir, "src.txt"), "staged\n")
	gitIn(t, f.ws.Dir, "add", "src.txt")
	index := gitIn(t, f.ws.Dir, "write-tree")
	var snapshots []string
	for _, content := range []string{"first\n", "second\n", "third\n"} {
		write(t, filepath.Join(f.ws.Dir, "src.txt"), content)
		c := f.checkpoint(t, "Saved content; continue work")
		if len(c.Snapshot) != 40 || c.Content == "" || c.Reason == "" || c.Done != "Saved content" || c.Next != "continue work" || len(c.Checks) == 0 {
			t.Fatalf("checkpoint metadata = %+v, want complete snapshot metadata", c)
		}
		for _, previous := range snapshots {
			if previous == c.Snapshot {
				t.Fatalf("snapshot = %s, want a distinct ID", c.Snapshot)
			}
		}
		snapshots = append(snapshots, c.Snapshot)
		if got := gitIn(t, f.ws.Dir, "rev-parse", "HEAD"); got != head {
			t.Fatalf("HEAD = %s, want %s", got, head)
		}
		if got := gitIn(t, f.ws.Dir, "write-tree"); got != index {
			t.Fatalf("index = %s, want %s", got, index)
		}
		if got := gitIn(t, f.ws.Dir, "ls-remote", "origin", "refs/heads/"+f.ws.Branch); got != remote {
			t.Fatalf("remote = %s, want %s", got, remote)
		}
	}
	for i, want := range []string{"first", "second", "third"} {
		private := "refs/istari/recovery/" + f.ws.Branch + "/" + snapshots[i]
		if got := strings.TrimSpace(gitIn(t, f.ws.Dir, "rev-parse", private)); got != snapshots[i] {
			t.Fatalf("private ref = %s, want %s", got, snapshots[i])
		}
		if got := strings.TrimSpace(gitIn(t, f.ws.Dir, "show", snapshots[i]+":src.txt")); got != want {
			t.Fatalf("snapshot content = %q, want %q", got, want)
		}
	}
	ref, err := tickets.ParseRef(f.tk.Ref)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := journal.New(nil, f.store, nil).Stored(ctx, ref)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 3 {
		t.Fatalf("journal entries = %d, want 3", len(entries))
	}
	for i, entry := range entries {
		if entry.Checkpoint == nil || entry.Checkpoint.Snapshot != snapshots[i] || entry.Checkpoint.Content == "" || entry.Checkpoint.Reason == "" || entry.Checkpoint.Checks["test"] != "green" {
			t.Fatalf("journal entry = %+v, want complete metadata for %s", entry, snapshots[i])
		}
	}
}

func TestACheckpointWithoutConfiguredChecksKeepsResultsUnknown(t *testing.T) {
	t.Parallel()
	f := newCheckpointsWith(t, "[checks]\nverify_red = false\n")
	write(t, filepath.Join(f.ws.Dir, "src.txt"), "saved\n")
	c := f.checkpoint(t, "Saved unchecked content; add checks")
	if c.Checks["typecheck"] != "unknown" || c.Checks["test"] != "unknown" {
		t.Fatalf("checks = %v, want unknown typecheck and test results", c.Checks)
	}
	ref, err := tickets.ParseRef(f.tk.Ref)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := journal.New(nil, f.store, nil).Stored(ctx, ref)
	if err != nil {
		t.Fatal(err)
	}
	body, err := journal.Render(entries[0])
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(body, "Checks (run by istari): green") {
		t.Fatalf("journal = %s, want unknown checks", body)
	}
}

func TestABoundedCheckpointSavesLocallyWithoutMovingHEAD(t *testing.T) {
	t.Parallel()
	f := newCheckpoints(t)
	head := gitIn(t, f.ws.Dir, "rev-parse", "HEAD")
	write(t, filepath.Join(f.ws.Dir, "src.txt"), "bounded\n")
	e, err := f.cp.MakeWithin(ctx, time.Minute, make(chan time.Time), f.run, "Saved bounded work; continue")
	if err != nil {
		t.Fatal(err)
	}
	if e.Checkpoint.Snapshot == "" {
		t.Fatal("bounded checkpoint has no snapshot")
	}
	if got := gitIn(t, f.ws.Dir, "rev-parse", "HEAD"); got != head {
		t.Fatalf("HEAD = %s, want %s", got, head)
	}
}

func TestEnsureRestoresLocalSnapshotAfterWorktreeLoss(t *testing.T) {
	t.Parallel()
	f := newCheckpoints(t)
	write(t, filepath.Join(f.ws.Dir, "src.txt"), "recovered\n")
	write(t, filepath.Join(f.ws.Dir, "new.txt"), "new content\n")
	if err := os.Remove(filepath.Join(f.ws.Dir, "run-tests.sh")); err != nil {
		t.Fatal(err)
	}
	saved := f.checkpoint(t, "Saved recovery; continue here")
	if err := os.RemoveAll(f.ws.Dir); err != nil {
		t.Fatal(err)
	}
	workspaces := runner.NewWorkspaces(f.store, runner.WorkspaceOptions{DataDir: f.data, Server: "file://" + filepath.Join(f.root, "remotes")})
	w, err := workspaces.Ensure(ctx, f.tk)
	if err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]string{"src.txt": "recovered\n", "new.txt": "new content\n"} {
		got, err := os.ReadFile(filepath.Join(w.Dir, path))
		if err != nil || string(got) != want {
			t.Fatalf("restored %s = %q, %v, want %q", path, got, err, want)
		}
	}
	if _, err := os.Stat(filepath.Join(w.Dir, "run-tests.sh")); !os.IsNotExist(err) {
		t.Fatalf("deleted file restored: %v", err)
	}
	if got := strings.TrimSpace(gitIn(t, w.Dir, "show", saved.Snapshot+":new.txt")); got != "new content" {
		t.Fatalf("snapshot content = %q, want new content", got)
	}
}

func TestWorktreeLossPreservesACommitNewerThanTheSnapshot(t *testing.T) {
	t.Parallel()
	f := newCheckpoints(t)
	write(t, filepath.Join(f.ws.Dir, "src.txt"), "saved\n")
	saved := f.checkpoint(t, "Saved; continue")
	write(t, filepath.Join(f.ws.Dir, "src.txt"), "delivered\n")
	gitIn(t, f.ws.Dir, "add", "-A")
	gitIn(t, f.ws.Dir, "commit", "-qm", "deliver newer content")
	if err := os.RemoveAll(f.ws.Dir); err != nil {
		t.Fatal(err)
	}
	w := runner.NewWorkspaces(f.store, runner.WorkspaceOptions{DataDir: f.data, Server: "file://" + filepath.Join(f.root, "remotes")})
	for range 2 {
		ws, err := w.Ensure(ctx, f.tk)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := os.ReadFile(filepath.Join(ws.Dir, "src.txt")); err != nil || string(got) != "delivered\n" {
			t.Fatalf("restored content = %q, %v, want delivered", got, err)
		}
		if got := gitIn(t, ws.Dir, "status", "--porcelain"); got != "" {
			t.Fatalf("status = %q, want clean delivery", got)
		}
		if got := strings.TrimSpace(gitIn(t, ws.Dir, "show", saved.Snapshot+":src.txt")); got != "saved" {
			t.Fatalf("snapshot = %q, want saved", got)
		}
	}
}

func TestCloneCleanupKeepsLocalRecoveryAfterWorktreeLoss(t *testing.T) {
	t.Parallel()
	f := newCheckpoints(t)
	write(t, filepath.Join(f.ws.Dir, "src.txt"), "keep this recovery\n")
	saved := f.checkpoint(t, "Saved recovery; continue")
	if err := os.RemoveAll(f.ws.Dir); err != nil {
		t.Fatal(err)
	}
	w := runner.NewWorkspaces(f.store, runner.WorkspaceOptions{DataDir: f.data, Clock: func() time.Time { return time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC) }})
	if _, err := w.Prune(ctx, []core.Ticket{f.tk}); err != nil {
		t.Fatal(err)
	}
	if _, err := w.RemoveFinished(ctx, []core.Ticket{f.tk}); err != nil {
		t.Fatal(err)
	}
	n, err := w.RemoveUnusedClones(ctx, nil, time.Hour)
	if err != nil || n != 0 {
		t.Fatalf("clone cleanup = %d, %v, want retained clone", n, err)
	}
	clone := filepath.Join(f.data, "repos", "acme", "web.git")
	if got := strings.TrimSpace(gitIn(t, clone, "show", saved.Snapshot+":src.txt")); got != "keep this recovery" {
		t.Fatalf("retained content = %q, want saved content", got)
	}
}

func TestEnsureRebuildsTheJournalFromCompleteLocalSnapshots(t *testing.T) {
	t.Parallel()
	f := newCheckpoints(t)
	write(t, filepath.Join(f.ws.Dir, "src.txt"), "durable\n")
	saved := f.checkpoint(t, "Saved durable work; resume this work")
	fresh, err := store.Open(filepath.Join(t.TempDir(), "fresh.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := fresh.Close(); err != nil {
			t.Error(err)
		}
	})
	w := runner.NewWorkspaces(fresh, runner.WorkspaceOptions{DataDir: f.data, Server: "file://" + filepath.Join(f.root, "remotes")})
	for range 2 {
		if _, err := w.Ensure(ctx, f.tk); err != nil {
			t.Fatal(err)
		}
	}
	ref, err := tickets.ParseRef(f.tk.Ref)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := journal.New(nil, fresh, nil).Stored(ctx, ref)
	if err != nil || len(entries) != 1 {
		t.Fatalf("recovered journal = %v, %v, want one entry", entries, err)
	}
	if cp := entries[0].Checkpoint; cp == nil || cp.Snapshot != saved.Snapshot || cp.Next != "resume this work" {
		t.Fatalf("recovered checkpoint = %+v, want complete metadata", cp)
	}
}

func TestASaveInterruptedAtRefPersistenceCanBeRetried(t *testing.T) {
	t.Parallel()
	f := newCheckpoints(t)
	write(t, filepath.Join(f.ws.Dir, "src.txt"), "retry content\n")
	clone := filepath.Join(f.data, "repos", "acme", "web.git")
	blocker := filepath.Join(clone, "refs", "istari", "recovery")
	write(t, blocker, "ref publication unavailable\n")
	if _, err := f.cp.Make(ctx, f.run, "Interrupted save; retry"); err == nil {
		t.Fatal("save succeeded with unavailable ref storage")
	}
	ref, err := tickets.ParseRef(f.tk.Ref)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := journal.New(nil, f.store, nil).Stored(ctx, ref)
	if err != nil || len(entries) != 0 {
		t.Fatalf("journal = %v, %v, want no partial save", entries, err)
	}
	if err := os.Remove(blocker); err != nil {
		t.Fatal(err)
	}
	workspaces := runner.NewWorkspaces(f.store, runner.WorkspaceOptions{DataDir: f.data, Server: "file://" + filepath.Join(f.root, "remotes")})
	cp := runner.NewCheckpoints(workspaces, journal.New(nil, f.store, nil), nil, "serialize")
	e, err := cp.Make(ctx, f.run, "Retried save; continue")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(gitIn(t, clone, "show", e.Checkpoint.Snapshot+":src.txt")); got != "retry content" {
		t.Fatalf("retry content = %q, want retry content", got)
	}
}

func TestRecoveryPreservesNewerEditsAndNamesConflictingPaths(t *testing.T) {
	t.Parallel()
	f := newCheckpoints(t)
	write(t, filepath.Join(f.ws.Dir, "new.txt"), "saved new file\n")
	saved := f.checkpoint(t, "Saved work; continue")
	write(t, filepath.Join(f.ws.Dir, "new.txt"), "newer untracked file\n")
	write(t, filepath.Join(f.ws.Dir, "src.txt"), "newer tracked file\n")
	w := runner.NewWorkspaces(f.store, runner.WorkspaceOptions{DataDir: f.data, Server: "file://" + filepath.Join(f.root, "remotes")})
	for range 2 {
		recovered, err := w.Ensure(ctx, f.tk)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(recovered.Reason, "new.txt") || !strings.Contains(recovered.Reason, "src.txt") {
			t.Fatalf("recovery reason = %q, want both conflicting paths", recovered.Reason)
		}
	}
	for path, want := range map[string]string{"new.txt": "newer untracked file\n", "src.txt": "newer tracked file\n"} {
		got, err := os.ReadFile(filepath.Join(f.ws.Dir, path))
		if err != nil || string(got) != want {
			t.Fatalf("preserved %s = %q, %v, want %q", path, got, err, want)
		}
	}
	if got := strings.TrimSpace(gitIn(t, f.ws.Dir, "show", saved.Snapshot+":new.txt")); got != "saved new file" {
		t.Fatalf("original snapshot = %q, want saved new file", got)
	}
}

func TestACompleteSaveSurvivesInterruptedJournalPublication(t *testing.T) {
	t.Parallel()
	f := newCheckpoints(t)
	unavailable := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(unavailable.Close)
	adapter := github.New(github.Options{BaseURL: unavailable.URL, Token: "test-token"})
	workspaces := runner.NewWorkspaces(f.store, runner.WorkspaceOptions{DataDir: f.data, Server: "file://" + filepath.Join(f.root, "remotes")})
	cp := runner.NewCheckpoints(workspaces, journal.New(adapter, f.store, nil), nil, "serialize")
	write(t, filepath.Join(f.ws.Dir, "src.txt"), "complete before publication\n")
	if _, err := cp.Make(ctx, f.run, "Complete save; publish journal later"); err == nil {
		t.Fatal("save succeeded while journal publication was unavailable")
	}
	ids := strings.Fields(gitIn(t, f.ws.Dir, "for-each-ref", "--format=%(objectname)", "refs/istari/recovery/"+f.ws.Branch+"/"))
	if len(ids) != 1 {
		t.Fatalf("complete recovery points = %v, want one", ids)
	}
	if err := os.RemoveAll(f.ws.Dir); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := workspaces.Ensure(ctx, f.tk); err != nil {
			t.Fatal(err)
		}
	}
	ref, err := tickets.ParseRef(f.tk.Ref)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := journal.New(nil, f.store, nil).Stored(ctx, ref)
	if err != nil || len(entries) != 1 || entries[0].Checkpoint.Snapshot != ids[0] || entries[0].Checkpoint.Next != "publish journal later" {
		t.Fatalf("recovered journal = %v, %v, want the complete save once", entries, err)
	}
	if got, err := os.ReadFile(filepath.Join(f.ws.Dir, "src.txt")); err != nil || string(got) != "complete before publication\n" {
		t.Fatalf("recovered content = %q, %v", got, err)
	}
}

func TestAnInterruptedSaveBeforePersistenceKeepsTheLastCompleteRecoveryPoint(t *testing.T) {
	t.Parallel()
	f := newCheckpoints(t)
	write(t, filepath.Join(f.ws.Dir, "src.txt"), "complete\n")
	saved := f.checkpoint(t, "Complete; next")
	write(t, filepath.Join(f.ws.Dir, "src.txt"), "incomplete\n")
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := f.cp.Make(canceled, f.run, "Incomplete; retry"); err == nil {
		t.Fatal("canceled save succeeded")
	}
	ids := strings.Fields(gitIn(t, f.ws.Dir, "for-each-ref", "--format=%(objectname)", "refs/istari/recovery/"+f.ws.Branch+"/"))
	if len(ids) != 1 || ids[0] != saved.Snapshot {
		t.Fatalf("recovery points = %v, want only %s", ids, saved.Snapshot)
	}
}

func TestLegacyCheckpointCommitsRemainRecoveryPoints(t *testing.T) {
	t.Parallel()
	f := newCheckpoints(t)
	write(t, filepath.Join(f.ws.Dir, "src.txt"), "legacy modified\n")
	write(t, filepath.Join(f.ws.Dir, "new.txt"), "legacy new\n")
	if err := os.Remove(filepath.Join(f.ws.Dir, "run-tests.sh")); err != nil {
		t.Fatal(err)
	}
	gitIn(t, f.ws.Dir, "add", "-A")
	gitIn(t, f.ws.Dir, "commit", "-q", "-m", "legacy checkpoint")
	gitIn(t, f.ws.Dir, "push", "-q", "origin", f.ws.Branch)
	id := strings.TrimSpace(gitIn(t, f.ws.Dir, "rev-parse", "HEAD"))
	ref, err := tickets.ParseRef(f.tk.Ref)
	if err != nil {
		t.Fatal(err)
	}
	j := journal.New(nil, f.store, nil)
	if err := j.Append(ctx, ref, journal.Entry{Kind: journal.Checkpoint, Actor: "agent:old-implementer", Checkpoint: &journal.CheckpointEntry{Done: "Legacy save", Next: "Continue legacy work", Commit: id[:12], Branch: f.ws.Branch}}); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(f.ws.Dir); err != nil {
		t.Fatal(err)
	}
	w := runner.NewWorkspaces(f.store, runner.WorkspaceOptions{DataDir: f.data, Server: "file://" + filepath.Join(f.root, "remotes")})
	ws, err := w.Ensure(ctx, f.tk)
	if err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]string{"src.txt": "legacy modified\n", "new.txt": "legacy new\n"} {
		got, err := os.ReadFile(filepath.Join(ws.Dir, path))
		if err != nil || string(got) != want {
			t.Fatalf("legacy %s = %q, %v, want %q", path, got, err, want)
		}
	}
	if _, err := os.Stat(filepath.Join(ws.Dir, "run-tests.sh")); !os.IsNotExist(err) {
		t.Fatalf("legacy deletion was lost: %v", err)
	}
	entries, err := j.Stored(ctx, ref)
	if err != nil || journal.Summarize(entries).Next != "Continue legacy work" {
		t.Fatalf("legacy journal = %v, %v", entries, err)
	}
}

func TestACheckpointCanCaptureADeletedTestFile(t *testing.T) {
	t.Parallel()
	f := newCheckpoints(t)
	f.slice(t, "first")
	first := f.checkpoint(t, "Saved first test; remove it")
	if err := os.Remove(filepath.Join(f.ws.Dir, "tests", "first.sh")); err != nil {
		t.Fatal(err)
	}
	saved := f.checkpoint(t, "Removed first test; continue")
	if got := gitIn(t, f.ws.Dir, "ls-tree", "--name-only", saved.Snapshot, "tests/first.sh"); got != "" {
		t.Fatalf("deleted test in snapshot = %q, want absent", got)
	}
	if got := gitIn(t, f.ws.Dir, "ls-tree", "--name-only", first.Snapshot, "tests/first.sh"); strings.TrimSpace(got) != "tests/first.sh" {
		t.Fatalf("original test = %q, want immutable original content", got)
	}
}

func TestLegacyRecoveryReportsNewerLocalEdits(t *testing.T) {
	t.Parallel()
	f := newCheckpoints(t)
	ref, err := tickets.ParseRef(f.tk.Ref)
	if err != nil {
		t.Fatal(err)
	}
	head := strings.TrimSpace(gitIn(t, f.ws.Dir, "rev-parse", "HEAD"))
	if err := journal.New(nil, f.store, nil).Append(ctx, ref, journal.Entry{Kind: journal.Checkpoint, Actor: "agent:old-implementer", Checkpoint: &journal.CheckpointEntry{Done: "Legacy save", Commit: head, Branch: f.ws.Branch}}); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(f.ws.Dir, "src.txt"), "newer legacy edit\n")
	w := runner.NewWorkspaces(f.store, runner.WorkspaceOptions{DataDir: f.data, Server: "file://" + filepath.Join(f.root, "remotes")})
	ws, err := w.Ensure(ctx, f.tk)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(ws.Reason, "src.txt") {
		t.Fatalf("legacy recovery reason = %q, want src.txt", ws.Reason)
	}
}

func (f *cpFixture) checkpoint(t *testing.T, message string) *journal.CheckpointEntry {
	t.Helper()
	e, err := f.cp.Make(ctx, f.run, message)
	if err != nil {
		t.Fatalf("checkpoint: %v", err)
	}
	return e.Checkpoint
}

func TestACheckpointRecordsConfiguredChecksAndChangedFiles(t *testing.T) {
	t.Parallel()
	f := newCheckpoints(t)
	write(t, filepath.Join(f.ws.Dir, "src.txt"), "feature\n")
	write(t, filepath.Join(f.ws.Dir, "tests", "feature.sh"), "grep -q feature src.txt\n")
	c := f.checkpoint(t, "The feature works; next the docs")
	if c.Done != "The feature works" || c.Next != "next the docs" {
		t.Fatalf("done %q next %q", c.Done, c.Next)
	}
	if c.Red || c.Checks["test"] != "green" || c.Checks["typecheck"] != "green" {
		t.Fatalf("checks = %v red %v, want green", c.Checks, c.Red)
	}
	if strings.Join(c.Files, " ") != "src.txt tests/feature.sh" {
		t.Fatalf("files = %v", c.Files)
	}
}

func TestFailingTestsMakeTheCheckpointRedWhateverTheAgentSays(t *testing.T) {
	t.Parallel()
	f := newCheckpoints(t)
	write(t, filepath.Join(f.ws.Dir, "tests", "feature.sh"), "grep -q feature src.txt || { echo MISSING FEATURE; exit 1; }\n")
	c := f.checkpoint(t, "All tests are green")
	if !c.Red || c.Checks["test"] != "red" {
		t.Fatalf("checks = %v red %v, want red", c.Checks, c.Red)
	}
	if !strings.Contains(c.Failures["test"], "MISSING FEATURE") {
		t.Fatalf("failures = %v, want the test's output", c.Failures)
	}
}

func TestANewTestThatPassesOnThePreviousCodeDoesNotCount(t *testing.T) {
	t.Parallel()
	f := newCheckpoints(t)
	write(t, filepath.Join(f.ws.Dir, "tests", "always.sh"), "true\n")
	c := f.checkpoint(t, "Added a test")
	if notes := strings.Join(c.Notes, " "); !strings.Contains(notes, "not counted") || !strings.Contains(notes, "tests/always.sh") || !c.Red {
		t.Fatalf("notes = %v red %v, want the slice not counted and the checkpoint red", c.Notes, c.Red)
	}
}

func TestASliceWithoutATestChangeIsFlagged(t *testing.T) {
	t.Parallel()
	f := newCheckpoints(t)
	write(t, filepath.Join(f.ws.Dir, "src.txt"), "feature\n")
	if c := f.checkpoint(t, "Changed code only"); !strings.Contains(strings.Join(c.Notes, " "), "no test") {
		t.Fatalf("notes = %v, want the slice flagged", c.Notes)
	}
}

func TestACheckpointDoesNotMergeMainAfterAMergeNote(t *testing.T) {
	t.Parallel()
	f := newCheckpoints(t)
	f.moveMain(t, map[string]string{"src.txt": "main changed\n"})
	f.mergedNote(t)
	write(t, filepath.Join(f.ws.Dir, "src.txt"), "saved local content\n")
	head := gitIn(t, f.ws.Dir, "rev-parse", "HEAD")
	c := f.checkpoint(t, "Saved conflicting work; resolve main later")
	if got := gitIn(t, f.ws.Dir, "rev-parse", "HEAD"); got != head {
		t.Fatalf("HEAD = %s, want unchanged %s", got, head)
	}
	if got := strings.TrimSpace(gitIn(t, f.ws.Dir, "show", c.Snapshot+":src.txt")); got != "saved local content" {
		t.Fatalf("saved content = %q", got)
	}
}

func TestCheckCommandsComeOnlyFromTheMainBranch(t *testing.T) {
	t.Parallel()
	f := newCheckpoints(t)
	write(t, filepath.Join(f.ws.Dir, "tests", "feature.sh"), "grep -q feature src.txt\n")
	// The ticket's branch makes its tests always pass: that does not count.
	write(t, filepath.Join(f.ws.Dir, ".istari", "pipeline.toml"), "[checks]\ntypecheck = \"true\"\ntest = \"true\"\n")
	if c := f.checkpoint(t, "Green now"); !c.Red {
		t.Fatalf("checks = %v: the branch's own check command was used", c.Checks)
	}
}

func TestAfterACrashOnlyWorkAfterTheLastCheckpointIsLost(t *testing.T) {
	t.Parallel()
	f := newCheckpoints(t)
	write(t, filepath.Join(f.ws.Dir, "src.txt"), "feature\n")
	write(t, filepath.Join(f.ws.Dir, "tests", "feature.sh"), "grep -q feature src.txt\n")
	f.checkpoint(t, "Saved")
	write(t, filepath.Join(f.ws.Dir, "later.txt"), "not saved\n")
	if err := os.RemoveAll(f.ws.Dir); err != nil { // the machine dies
		t.Fatal(err)
	}
	clone := filepath.Join(f.data, "repos", "acme", "web.git")
	gitIn(t, clone, "worktree", "prune")
	gitIn(t, clone, "branch", "-D", f.ws.Branch)
	w, err := runner.NewWorkspaces(f.store, runner.WorkspaceOptions{DataDir: f.data, Server: "file://" + filepath.Join(f.root, "remotes")}).Ensure(ctx, f.tk)
	if err != nil {
		t.Fatal(err)
	}
	if !exists(filepath.Join(w.Dir, "tests", "feature.sh")) || exists(filepath.Join(w.Dir, "later.txt")) {
		t.Fatal("want the checkpointed work back and nothing after it")
	}
}

// mergedNote notes in the ticket's journal that a merge into main changed
// its change zone, as the engine does after a merge (spec 4.9).
func (f *cpFixture) mergedNote(t *testing.T) {
	t.Helper()
	r, err := tickets.ParseRef(f.tk.Ref)
	if err != nil {
		t.Fatal(err)
	}
	note := journal.Entry{Kind: journal.Note, Actor: "system",
		Text: pipeline.MergedNotePrefix + "gh:acme/web#9 was merged with the commits 1111111 Add main.txt"}
	if err := journal.New(nil, f.store, nil).Append(ctx, r, note); err != nil {
		t.Fatal(err)
	}
}

func TestACheckpointCanSaveNewRecoveryMetadataForUnchangedContent(t *testing.T) {
	t.Parallel()
	f := newCheckpoints(t)
	write(t, filepath.Join(f.ws.Dir, "src.txt"), "feature\n")
	first := f.checkpoint(t, "First; next")
	second := f.checkpoint(t, "Same content; different next work")
	if first.Content != second.Content || first.Snapshot == second.Snapshot || second.Next != "different next work" {
		t.Fatalf("repeated save = %+v, want unchanged content and new metadata", second)
	}
}

func TestTestDataAloneIsNoTestChange(t *testing.T) {
	t.Parallel()
	f := newCheckpoints(t)
	write(t, filepath.Join(f.ws.Dir, "testdata", "input.txt"), "data\n")
	if c := f.checkpoint(t, "Fixtures"); !strings.Contains(strings.Join(c.Notes, " "), "no test change") {
		t.Fatalf("notes = %v, want the slice flagged", c.Notes)
	}
}

func TestChecksRunWithoutTheDaemonsSecrets(t *testing.T) {
	// Not parallel: sets the process environment's GITHUB_TOKEN and ISTARI_TOKEN.
	t.Setenv("GITHUB_TOKEN", "daemon-secret")
	t.Setenv("ISTARI_TOKEN", "run-secret")
	f := newCheckpointsWith(t, "[checks]\ntypecheck = \"env > env.out; test -z \\\"$GITHUB_TOKEN$ISTARI_TOKEN\\\"\"\ntest = \"true\"\n")
	write(t, filepath.Join(f.ws.Dir, "tests", "x.sh"), "true\n")
	if c := f.checkpoint(t, "Env"); c.Checks["typecheck"] != "green" {
		out, _ := os.ReadFile(filepath.Join(f.ws.Dir, "env.out"))
		t.Fatalf("a check saw the daemon's secrets:\n%s", out)
	}
}

func TestAnUnknownPreviousResultChecksTheWholeSuiteBaseline(t *testing.T) {
	t.Parallel()
	f := newCheckpoints(t)
	write(t, filepath.Join(f.ws.Dir, "tests", "broken.sh"), "exit 1\n")
	gitIn(t, f.ws.Dir, "add", "-A")
	gitIn(t, f.ws.Dir, "commit", "-qm", "unchecked baseline")
	head := strings.TrimSpace(gitIn(t, f.ws.Dir, "rev-parse", "HEAD"))
	ref, err := tickets.ParseRef(f.tk.Ref)
	if err != nil {
		t.Fatal(err)
	}
	if err := journal.New(nil, f.store, nil).Append(ctx, ref, journal.Entry{Kind: journal.Checkpoint, Actor: "agent:previous", Checkpoint: &journal.CheckpointEntry{Done: "Unchecked baseline", Commit: head, Checks: map[string]string{"test": "unknown"}}}); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(f.ws.Dir, "tests", "new.sh"), "true\n")
	c := f.checkpoint(t, "New test; continue")
	if c.Checks["verify_red"] == "green" || !strings.Contains(strings.Join(c.Notes, " "), "cannot be judged") {
		t.Fatalf("checks = %v, notes = %v, want baseline unavailable", c.Checks, c.Notes)
	}
}

func TestARedPreviousCheckpointCannotJudgeRedFirst(t *testing.T) {
	t.Parallel()
	f := newCheckpoints(t)
	write(t, filepath.Join(f.ws.Dir, "tests", "broken.sh"), "exit 1\n")
	f.checkpoint(t, "Broken on purpose") // red
	if err := os.Remove(filepath.Join(f.ws.Dir, "tests", "broken.sh")); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(f.ws.Dir, "tests", "always.sh"), "true\n")
	c := f.checkpoint(t, "A vacuous test")
	if notes := strings.Join(c.Notes, " "); !strings.Contains(notes, "cannot be judged") {
		t.Fatalf("notes = %v, want verify_red reported as not judged", c.Notes)
	}
}

// newLoggedCheckpoints makes a fixture whose test command writes the
// directory of each of its runs to a log outside the repository, as one
// line, and "left <dir>" when it finds the file "leftover" that it leaves
// behind in every run.
func newLoggedCheckpoints(t *testing.T) (*cpFixture, func() []string) {
	t.Helper()
	log := filepath.Join(t.TempDir(), "runs.log")
	test := "pwd -P >> " + log + "; test -e leftover && echo left $(pwd -P) >> " + log + "; touch leftover; sh run-tests.sh"
	f := newCheckpointsWith(t, "[checks]\ntypecheck = \"true\"\ntest = \""+test+"\"\nverify_red = true\n")
	runs := func() []string {
		data, _ := os.ReadFile(log)
		if err := os.Remove(log); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		return strings.Split(strings.TrimSpace(string(data)), "\n")
	}
	return f, runs
}

// elsewhere returns the runs that were not in the ticket's worktree.
func (f *cpFixture) elsewhere(t *testing.T, runs []string) []string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(f.ws.Dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, r := range runs {
		if r != dir && r != "left "+dir {
			out = append(out, r)
		}
	}
	return out
}

// slice writes a code change and a test that fails without it.
func (f *cpFixture) slice(t *testing.T, name string) {
	t.Helper()
	write(t, filepath.Join(f.ws.Dir, name+".txt"), name+"\n")
	write(t, filepath.Join(f.ws.Dir, "tests", name+".sh"), "test -f "+name+".txt\n")
}

func TestAGreenPreviousCheckpointIsNotRunAgainWithoutTheNewTests(t *testing.T) {
	t.Parallel()
	f, runs := newLoggedCheckpoints(t)
	f.slice(t, "first")
	if c := f.checkpoint(t, "First slice"); c.Checks["test"] != "green" || c.Checks["verify_red"] != "green" {
		t.Fatalf("checks = %v, want green", c.Checks)
	}
	runs()
	f.slice(t, "second")
	c := f.checkpoint(t, "Second slice")
	if c.Checks["verify_red"] != "green" {
		t.Fatalf("checks = %v notes %v, want verify_red green", c.Checks, c.Notes)
	}
	if got := f.elsewhere(t, runs()[1:]); len(got) != 1 {
		t.Fatalf("the test command ran %d times on the previous code (%v), want once", len(got), got)
	}
}

func TestTheVerifyRedWorktreeIsRemovedWithTheTicketsWorktree(t *testing.T) {
	t.Parallel()
	f := newCheckpoints(t)
	f.slice(t, "first")
	f.checkpoint(t, "First slice")
	// Final delivery makes this worktree safe to remove.
	gitIn(t, f.ws.Dir, "add", "-A")
	gitIn(t, f.ws.Dir, "commit", "-q", "-m", "deliver")
	gitIn(t, f.ws.Dir, "push", "-q", "origin", f.ws.Branch)
	clone := filepath.Join(f.data, "repos", "acme", "web.git")
	worktrees := func() []string {
		var out []string
		for _, line := range strings.Split(gitIn(t, clone, "worktree", "list", "--porcelain"), "\n") {
			if dir, ok := strings.CutPrefix(line, "worktree "); ok {
				out = append(out, dir)
			}
		}
		return out
	}
	before := worktrees()
	if len(before) != 3 {
		t.Fatalf("worktrees after a checkpoint = %v, want the clone, the ticket's and verify_red's", before)
	}
	ws := runner.NewWorkspaces(f.store, runner.WorkspaceOptions{DataDir: f.data, Server: "file://" + filepath.Join(f.root, "remotes")})
	if got, err := ws.Remove(ctx, f.tk); err != nil || got.State != runner.WorkspaceRemoved {
		t.Fatalf("Remove = %+v, %v", got, err)
	}
	if after := worktrees(); len(after) != 1 {
		t.Fatalf("worktrees after removal = %v, want only the clone", after)
	}
	for _, dir := range before[1:] {
		if exists(dir) {
			t.Fatalf("%s is still there", dir)
		}
	}
}

func TestVerifyRedRunsInOneCleanWorktreeOfTheTicketNextToItsOwn(t *testing.T) {
	t.Parallel()
	f, runs := newLoggedCheckpoints(t)
	// An ignored file is left behind too: only a full clean removes it.
	write(t, filepath.Join(f.ws.Dir, ".gitignore"), "leftover\n")
	f.slice(t, "first")
	f.checkpoint(t, "First slice")
	first := f.elsewhere(t, runs()[1:])
	// The first slice of a branch has no recorded result: the previous code
	// runs as it is, then with the new tests.
	if len(first) < 2 || first[0] != first[1] {
		t.Fatalf("first checkpoint ran on the previous code in %v, want twice in one directory", first)
	}
	red := first[0]
	ticketDir, _ := filepath.EvalSymlinks(f.ws.Dir)
	if filepath.Dir(red) != filepath.Dir(ticketDir) {
		t.Fatalf("verify_red ran in %s, want next to the ticket's worktree %s", red, ticketDir)
	}
	f.slice(t, "second")
	f.checkpoint(t, "Second slice")
	if second := f.elsewhere(t, runs()[1:]); strings.Join(second, " ") != red {
		t.Fatalf("second checkpoint ran on the previous code as %v, want once in %s and nothing left over", second, red)
	}
}

func TestAProjectsOwnCheckRunsAtACheckpointByItsName(t *testing.T) {
	t.Parallel()
	f := newCheckpointsWith(t, "[checks]\ntypecheck = \"true\"\ntest = \"sh run-tests.sh\"\nformat = \"! grep -l '  $' *.txt\"\nlint = \"true\"\n")
	f.slice(t, "tidy")
	if c := f.checkpoint(t, "Formatted"); c.Red || c.Checks["format"] != "green" || c.Checks["lint"] != "green" {
		t.Fatalf("checks = %v red %v, want format and lint green", c.Checks, c.Red)
	}
	write(t, filepath.Join(f.ws.Dir, "messy.txt"), "trailing  \n")
	c := f.checkpoint(t, "Messy")
	if !c.Red || c.Checks["format"] != "red" || c.Checks["lint"] != "skipped" {
		t.Fatalf("checks = %v red %v, want format red", c.Checks, c.Red)
	}
	if !strings.Contains(c.Failures["format"], "messy.txt") {
		t.Fatalf("failures = %v, want the format check's output", c.Failures)
	}
}

func TestACheckAtPRDoesNotRunAtACheckpoint(t *testing.T) {
	t.Parallel()
	marker := filepath.Join(t.TempDir(), "ran")
	f := newCheckpointsWith(t, "[checks]\ntypecheck = \"true\"\ntest = \"sh run-tests.sh\"\ntidy = { run = \"touch "+marker+"; exit 1\", at = [\"pr\"] }\n")
	f.slice(t, "first")
	if c := f.checkpoint(t, "First"); c.Red || c.Checks["tidy"] != "" || exists(marker) {
		t.Fatalf("checks = %v red %v ran %v, want tidy left for the pull request", c.Checks, c.Red, exists(marker))
	}
}

func TestTestFilesDecideWhatCountsAsATest(t *testing.T) {
	t.Parallel()
	const checks = `[checks]
typecheck = "true"
test = "for t in $(find . -name '*.check.ts'); do sh $t || exit 1; done"
test_files = ["**/*.check.ts"]
`
	f := newCheckpointsWith(t, checks)
	write(t, filepath.Join(f.ws.Dir, "feature.txt"), "feature\n")
	write(t, filepath.Join(f.ws.Dir, "src", "a.check.ts"), "test -f feature.txt\n")
	write(t, filepath.Join(f.ws.Dir, "tests", "helper.sh"), "true\n") // no test by test_files
	c := f.checkpoint(t, "A check.ts test")
	if notes := strings.Join(c.Notes, " "); strings.Contains(notes, "no test change") || c.Checks["verify_red"] != "green" {
		t.Fatalf("checks = %v notes %v, want a.check.ts counted and verify_red green", c.Checks, c.Notes)
	}
	write(t, filepath.Join(f.ws.Dir, "src", "b.check.ts"), "true\n")
	c = f.checkpoint(t, "A vacuous check.ts test")
	if notes := strings.Join(c.Notes, " "); !strings.Contains(notes, "not counted") || !strings.Contains(notes, "src/b.check.ts") {
		t.Fatalf("notes = %v, want verify_red to have run b.check.ts on the previous code", c.Notes)
	}
	write(t, filepath.Join(f.ws.Dir, "tests", "other.sh"), "true\n")
	if c := f.checkpoint(t, "Not a test here"); !strings.Contains(strings.Join(c.Notes, " "), "no test change") {
		t.Fatalf("notes = %v, want tests/other.sh not counted as a test", c.Notes)
	}

	plain := newCheckpointsWith(t, "[checks]\ntypecheck = \"true\"\ntest = \"true\"\nverify_red = false\n")
	write(t, filepath.Join(plain.ws.Dir, "foo_test.go"), "package foo\n")
	if c := plain.checkpoint(t, "A Go test"); strings.Contains(strings.Join(c.Notes, " "), "no test change") {
		t.Fatalf("notes = %v, want foo_test.go counted without test_files", c.Notes)
	}
}

func TestACheckpointRunsTheSlicesTestsThroughDirsAndFiles(t *testing.T) {
	t.Parallel()
	log := filepath.Join(t.TempDir(), "runs.log")
	checks := `[checks]
typecheck = "true"
test = "echo test {dirs} >> ` + log + `; for d in {dirs}; do for t in $d/*_test.sh; do sh $t || exit 1; done; done"
names = "echo names {files} >> ` + log + `"
`
	runs := func() []string {
		data, _ := os.ReadFile(log)
		if err := os.Remove(log); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		return strings.Split(strings.TrimSpace(string(data)), "\n")
	}
	f := newCheckpointsWith(t, checks)
	write(t, filepath.Join(f.ws.Dir, "feature.txt"), "feature\n")
	write(t, filepath.Join(f.ws.Dir, "sub", "feature_test.sh"), "test -f feature.txt\n")
	c := f.checkpoint(t, "A test in sub")
	if c.Red || c.Checks["test"] != "green" || c.Checks["names"] != "green" || c.Checks["verify_red"] != "green" {
		t.Fatalf("checks = %v notes %v, want green", c.Checks, c.Notes)
	}
	// In the worktree: test and names; then verify_red runs the same filled
	// test command on the previous checkpoint's code.
	if got, want := strings.Join(runs(), "|"), "test ./sub|names sub/feature_test.sh|test ./sub"; got != want {
		t.Fatalf("runs = %s, want %s", got, want)
	}
	if notes := strings.Join(c.Notes, " "); strings.Contains(notes, "whole test command") {
		t.Fatalf("notes = %v: red first was judged on the new tests alone", c.Notes)
	}

	write(t, filepath.Join(f.ws.Dir, "feature.txt"), "more\n")
	c = f.checkpoint(t, "Code only")
	if got := runs(); len(got) != 1 || got[0] != "" {
		t.Fatalf("runs = %v, want no check with the slice's tests run", got)
	}
	notes := strings.Join(c.Notes, " ")
	if result := c.Checks["test"]; result != "skipped" || !strings.Contains(notes, "test: skipped") || !strings.Contains(notes, "names: skipped") {
		t.Fatalf("checks = %v notes %v, want test and names not run and noted", c.Checks, c.Notes)
	}
}

func TestRedFirstJudgedOnTheWholeTestCommandIsNoted(t *testing.T) {
	t.Parallel()
	f := newCheckpoints(t)
	f.slice(t, "first")
	c := f.checkpoint(t, "First slice")
	if c.Checks["verify_red"] != "green" {
		t.Fatalf("checks = %v, want verify_red green", c.Checks)
	}
	if notes := strings.Join(c.Notes, " "); !strings.Contains(notes, "judged on the whole test command") {
		t.Fatalf("notes = %v, want red first noted as judged on the whole test command", c.Notes)
	}
}

// plan records a plan with the change zone in the ticket's journal.
func (f *cpFixture) plan(t *testing.T, zone ...string) {
	t.Helper()
	e := journal.Entry{Kind: journal.Plan, Actor: "agent:planner-1", Plan: &journal.PlanEntry{Summary: "the plan", Zone: zone}}
	ref, err := tickets.ParseRef(f.tk.Ref)
	if err != nil {
		t.Fatal(err)
	}
	if err := journal.New(nil, f.store, nil).Append(ctx, ref, e); err != nil {
		t.Fatal(err)
	}
}

func TestACheckpointExtendsTheZoneByTheChangedFilesOutsideIt(t *testing.T) {
	t.Parallel()
	f := newCheckpoints(t)
	f.plan(t, "a.txt")
	write(t, filepath.Join(f.ws.Dir, "a.txt"), "a\n")
	write(t, filepath.Join(f.ws.Dir, "b.txt"), "b\n")
	if c := f.checkpoint(t, "First"); strings.Join(c.Zone, " ") != "b.txt" {
		t.Fatalf("zone = %v, want [b.txt]", c.Zone)
	}
	write(t, filepath.Join(f.ws.Dir, "b.txt"), "b again\n")
	write(t, filepath.Join(f.ws.Dir, "c.txt"), "c\n")
	if c := f.checkpoint(t, "Second"); strings.Join(c.Zone, " ") != "c.txt" {
		t.Fatalf("zone = %v, want only the new path [c.txt]", c.Zone)
	}
	f.plan(t, "a.txt") // a new plan drops the extensions before it
	write(t, filepath.Join(f.ws.Dir, "d.txt"), "d\n")
	if c := f.checkpoint(t, "Third"); strings.Join(c.Zone, " ") != "b.txt c.txt d.txt" {
		t.Fatalf("zone = %v, want every file the branch changes against main outside the new plan's zone", c.Zone)
	}
}

func TestACheckpointExtendsNoZoneInOffModeOrWithoutAPlan(t *testing.T) {
	t.Parallel()
	off := newCheckpointsIn(t, pipelineFile, "off")
	off.plan(t, "a.txt")
	write(t, filepath.Join(off.ws.Dir, "b.txt"), "b\n")
	if c := off.checkpoint(t, "Off"); c.Zone != nil {
		t.Fatalf("off mode: zone = %v, want none", c.Zone)
	}
	unplanned := newCheckpoints(t)
	write(t, filepath.Join(unplanned.ws.Dir, "b.txt"), "b\n")
	if c := unplanned.checkpoint(t, "Unplanned"); c.Zone != nil {
		t.Fatalf("without a plan: zone = %v, want none, as there is no declared zone", c.Zone)
	}
}

// checkEvents returns the check.* events in the log, one line each: the
// type, the check, the moment and, at the end, the result. It fails when an
// event is not of run and ticket, or when an end carries no took.
func (f *cpFixture) checkEvents(t *testing.T, run string) string {
	t.Helper()
	var got []string
	for _, e := range f.events(t, "check.") {
		var p struct {
			Check, Moment, Result string
			Took                  *float64
		}
		if err := json.Unmarshal(e.Payload, &p); err != nil {
			t.Fatal(err)
		}
		if e.Run != run || e.Ticket != f.tk.Ref {
			t.Fatalf("event %s: run %q ticket %q, want %q %q", e.Type, e.Run, e.Ticket, run, f.tk.Ref)
		}
		line := e.Type + " " + p.Check + " " + p.Moment
		if e.Type == "check.ended" {
			if p.Took == nil || *p.Took < 0 {
				t.Fatalf("%s %s carries no took: %s", e.Type, p.Check, e.Payload)
			}
			line += " " + p.Result
		}
		got = append(got, line)
	}
	return strings.Join(got, ", ")
}

func TestACheckpointRecordsTheStartAndTheEndOfEachCheckInOrder(t *testing.T) {
	t.Parallel()
	f := newCheckpointsWith(t, "[checks]\ntypecheck = \"true\"\ntest = \"exit 1\"\nverify_red = false\n")
	write(t, filepath.Join(f.ws.Dir, "src.txt"), "feature\n")
	f.checkpoint(t, "Two checks")
	want := "check.started typecheck checkpoint, check.ended typecheck checkpoint green, check.started test checkpoint, check.ended test checkpoint red"
	if got := f.checkEvents(t, "r_1"); got != want {
		t.Fatalf("check events = %q, want %q", got, want)
	}
}

func TestTheRunOfTheNewTestsOnThePreviousCodeIsTheCheckVerifyRed(t *testing.T) {
	t.Parallel()
	f := newCheckpointsWith(t, pipelineFile)
	f.slice(t, "first")
	f.checkpoint(t, "First slice")
	want := "check.started typecheck checkpoint, check.ended typecheck checkpoint green, check.started test checkpoint, check.ended test checkpoint green, check.started verify_red checkpoint, check.ended verify_red checkpoint green"
	if got := f.checkEvents(t, "r_1"); got != want {
		t.Fatalf("check events = %q, want %q", got, want)
	}
}

func TestFormatRecoveryUsesOnlyTheFailedSnapshot(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"format", "newer", "symlink"} {
		t.Run(mode, func(t *testing.T) {
			f := newCheckpointsWith(t, `[checks.format]
run = 'test -z "$(gofmt -l .)"'
at = ["checkpoint"]
`)
			path := filepath.Join(f.ws.Dir, "example.go")
			write(t, path, "package example\nfunc  example( ){}\n")
			cp := f.checkpoint(t, "partial; run tests")
			if mode == "newer" {
				write(t, path, "package newer\n")
			}
			if mode == "symlink" {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink("src.txt", path); err != nil {
					t.Fatal(err)
				}
			}
			entry, err := f.cp.RepairFormat(ctx, f.ws, cp)
			if mode != "format" {
				if err == nil {
					t.Fatal("accepted changed work")
				}
				return
			}
			if err != nil || entry.Checkpoint.Checks["format"] != "green" {
				t.Fatalf("repair %v %+v", err, entry)
			}
			if _, err := f.cp.RepairFormat(ctx, f.ws, cp); err == nil {
				t.Fatal("repeated stale repair")
			}
		})
	}
}

func TestOnlyTestChangesCanUseTheTestCorrectionMode(t *testing.T) {
	t.Parallel()
	f := newCheckpoints(t)
	write(t, filepath.Join(f.ws.Dir, "tests", "a.sh"), "true\n")
	if c := f.checkpoint(t, "Ordinary change"); !c.Red {
		t.Fatal("passing baseline counted as a behavior change")
	}
	if c := f.checkpoint(t, "test-only: correct the test"); c.Red || c.Checks["test"] != "green" || c.Checks["verify_red"] != "skipped" {
		t.Fatalf("test correction = %+v", c)
	}
	write(t, filepath.Join(f.ws.Dir, "src.txt"), "new\n")
	write(t, filepath.Join(f.ws.Dir, "tests", "a.sh"), "true\ntrue\n")
	if c := f.checkpoint(t, "test-only: mixed"); !c.Red {
		t.Fatal("mixed change accepted")
	}
}

func TestOptimizationRequiresPreservationAndLowerCost(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, source, test string
		red                bool
	}{
		{"faster", "x", "true", false}, {"slower", "longer", "true", true}, {"different", "x", "grep -q x src.txt", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newCheckpointsWith(t, pipelineFile+"measure_size = {run = \"wc -c < src.txt\", at = []}\n")
			write(t, filepath.Join(f.ws.Dir, "src.txt"), tc.source+"\n")
			write(t, filepath.Join(f.ws.Dir, "tests", "a.sh"), tc.test+"\n")
			c := f.checkpoint(t, "optimization:size Reduce size")
			if c.Red != tc.red || (!tc.red && c.Checks["optimization"] != "green") {
				t.Fatalf("measurement = %+v", c)
			}
		})
	}
}

func TestCheckpointUsesAnIndependentPopulatedIndex(t *testing.T) {
	t.Parallel()
	f := newCheckpointsWith(t, "[checks]\nlint = \"git ls-files --error-unmatch src.txt && git diff --quiet HEAD -- && git diff --cached --quiet HEAD --\"\n")
	write(t, filepath.Join(f.ws.Dir, "src.txt"), "updated")
	if cp := f.checkpoint(t, "save"); cp.Checks["lint"] != "green" {
		t.Fatalf("snapshot index: %v", cp.Failures)
	}
}
func TestFailedCheckpointPreservesDiagnosticsAndRejectsAnIdenticalRetry(t *testing.T) {
	t.Parallel()
	f := newCheckpointsWith(t, "[checks]\nlint = \"echo FIRST; printf '%03000d' 1; echo LAST; exit 1\"\n")
	cp := f.checkpoint(t, "save")
	reason := cp.Failures["lint"]
	if !strings.Contains(reason, "FIRST") || !strings.Contains(reason, "LAST") {
		t.Fatalf("lost diagnosis: %.40s", reason)
	}
	files, err := filepath.Glob(filepath.Join(f.data, "check-logs", "*.log"))
	if err != nil || len(files) != 1 {
		t.Fatalf("logs %v: %v", files, err)
	}
	raw, err := os.ReadFile(files[0])
	if err != nil || len(raw) < 3000 {
		t.Fatalf("log size %d: %v", len(raw), err)
	}
	if _, err := f.cp.Make(ctx, f.run, "retry"); err == nil {
		t.Fatal("repeated identical red check")
	}
	write(t, filepath.Join(f.ws.Dir, "src.txt"), "changed")
	f.checkpoint(t, "new tree")
}

func TestMissingCheckToolIsAnInfrastructureFailure(t *testing.T) {
	t.Parallel()
	f := newCheckpointsWith(t, "[checks]\nlint = \"istari-absent-tool-123\"\n")
	cp := f.checkpoint(t, "save")
	if !cp.Red || !strings.Contains(cp.Failures["lint"], "infrastructure") {
		t.Fatalf("wrong diagnosis: %v", cp.Failures)
	}
}

func TestMutationDuringChecksCannotBecomeRecoveryContent(t *testing.T) {
	t.Parallel()
	link := filepath.Join(t.TempDir(), "source")
	f := newCheckpointsWith(t, "[checks]\nlint = \"echo restored > '"+link+"/src.txt'\"\nmutations = { run = \"true\", at = [\"delivery\"] }\n")
	if err := os.Symlink(f.ws.Dir, link); err != nil {
		t.Fatal(err)
	}
	if _, err := f.cp.Make(ctx, f.run, "temporary fixture"); err == nil || !strings.Contains(err.Error(), "changed during") {
		t.Fatalf("saved transient content: %v", err)
	}
}

func TestExpectedRedIsNotDeliveryEvidence(t *testing.T) {
	t.Parallel()
	f := newCheckpointsWith(t, "[checks]\ntest = 'exit 1'\n")
	write(t, filepath.Join(f.ws.Dir, "tests/test.sh"), "exit 1")
	cp := f.checkpoint(t, "red: reproduce issue; implement")
	if !cp.Red || !cp.ExpectedRed {
		t.Fatalf("expected a red TDD checkpoint: %+v", cp)
	}
}

func TestConcurrentCheckpointRefusesADuplicateBeforeRunningChecks(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	started := filepath.Join(dir, "started")
	finish := filepath.Join(dir, "finish")
	f := newCheckpointsWith(t, "[checks]\nlint = \"touch '"+started+"'; while [ ! -f '"+finish+"' ]; do sleep 0.1; done\"\n")
	done := make(chan error, 1)
	go func() { _, err := f.cp.Make(ctx, f.run, "first"); done <- err }()
	defer func() {
		write(t, finish, "")
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	deadline := time.After(20 * time.Second)
	for {
		if _, err := os.Stat(started); err == nil {
			break
		}
		select {
		case <-deadline:
			t.Fatal("first check did not start")
		case <-time.After(20 * time.Millisecond):
		}
	}
	limited, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	if _, err := f.cp.Make(limited, f.run, "second"); err == nil || !strings.Contains(err.Error(), "already running") {
		t.Fatalf("duplicate: %v", err)
	}
}
