package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/sbraznikov/istari/internal/pipeline"
	"github.com/sbraznikov/istari/internal/tickets"
	"github.com/sbraznikov/istari/internal/tickets/journal"
)

// saveSnapshot captures content with a separate index (spec sections 4.6 and 7.2).
// The private ref publishes the content and its complete metadata together.
func (c *Checkpoints) saveSnapshot(ctx context.Context, run Run, ws Workspace, message string) (journal.Entry, error) {
	if err := OnBranch(ctx, ws, run.Dir); err != nil {
		return journal.Entry{}, err
	}
	indexDir, err := os.MkdirTemp("", "istari-snapshot-index-")
	if err != nil {
		return journal.Entry{}, err
	}
	defer os.RemoveAll(indexDir) //nolint:errcheck // temporary index cleanup cannot invalidate a durable snapshot
	git := func(input string, args ...string) (string, error) {
		cmd := exec.CommandContext(ctx, "git", append([]string{"-c", "core.fsync=all"}, args...)...)
		cmd.Dir = run.Dir
		cmd.Env = append(checkEnv(), "GIT_INDEX_FILE="+filepath.Join(indexDir, "index"), "GIT_AUTHOR_NAME=istari", "GIT_AUTHOR_EMAIL=istari@localhost", "GIT_COMMITTER_NAME=istari", "GIT_COMMITTER_EMAIL=istari@localhost")
		cmd.Stdin = strings.NewReader(input)
		out, err := cmd.CombinedOutput()
		if err != nil {
			return "", fmt.Errorf("snapshot git %s: %v: %s", args[0], err, out)
		}
		return strings.TrimSpace(string(out)), nil
	}
	if _, err := git("", "read-tree", "HEAD"); err != nil {
		return journal.Entry{}, err
	}
	if _, err := git("", "add", "-A"); err != nil {
		return journal.Entry{}, err
	}
	tree, err := git("", "write-tree")
	if err != nil {
		return journal.Entry{}, err
	}
	head, err := git("", "rev-parse", "HEAD")
	if err != nil {
		return journal.Entry{}, err
	}
	done, next, _ := strings.Cut(message, ";")
	cp := &journal.CheckpointEntry{Done: strings.TrimSpace(done), Next: strings.TrimSpace(next), Reason: "explicit recovery save", Content: tree, Branch: ws.Branch, Checks: map[string]string{"typecheck": "unknown", "test": "unknown"}}
	entry := journal.Entry{Kind: journal.Checkpoint, At: c.ws.opts.Clock().UTC(), Actor: run.Agent(), Checkpoint: cp}
	// An unreferenced commit allows checks to run against the exact saved tree.
	content, err := git("recovery content\n", "commit-tree", tree, "-p", head)
	if err != nil {
		return journal.Entry{}, err
	}
	scratch := filepath.Join(indexDir, "checks")
	if _, err := git("", "worktree", "add", "--detach", scratch, content); err != nil {
		return journal.Entry{}, err
	}
	defer gitOut(context.WithoutCancel(ctx), run.Dir, "worktree", "remove", "--force", scratch) //nolint:errcheck // scratch cleanup cannot invalidate saved content
	checks, err := c.ws.checks(ctx, ws.Repo)
	if err != nil {
		return journal.Entry{}, err
	}
	files, err := git("", "diff", "--name-only", head, content)
	if err != nil {
		return journal.Entry{}, err
	}
	var tests []string
	if files != "" {
		cp.Files = strings.Split(files, "\n")
		for _, file := range cp.Files {
			if checks.IsTest(file) {
				tests = append(tests, file)
			}
		}
	}
	checked := run
	checked.Dir = scratch
	for _, check := range checks.List {
		if !check.RunsAt(pipeline.AtCheckpoint) {
			continue
		}
		cp.Checks[check.Name] = "unknown"
		if command, ok := check.CommandFor(tests); ok {
			if _, _, err := c.ws.recordCheck(ctx, checked, MomentCheckpoint, cp, check.Name, command); err != nil {
				return journal.Entry{}, err
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return journal.Entry{}, err
	}
	metadata, err := json.Marshal(entry)
	if err != nil {
		return journal.Entry{}, err
	}
	snapshot, err := git(string(metadata), "commit-tree", tree, "-p", head)
	if err != nil {
		return journal.Entry{}, err
	}
	if _, err := git("", "update-ref", "refs/istari/recovery/"+ws.Branch+"/"+snapshot, snapshot, ""); err != nil {
		return journal.Entry{}, err
	}
	cp.Snapshot = snapshot
	return entry, nil
}

// restoreSnapshot restores a complete local save before branch integration.
// Existing work stays in place. A missing worktree has no newer edits to lose.
func (w *Workspaces) restoreSnapshot(ctx context.Context, ws Workspace) error {
	return w.reconcileSnapshots(ctx, ws, true)
}

func (w *Workspaces) reconcileSnapshots(ctx context.Context, ws Workspace, restore bool) error {
	refs, err := gitOut(ctx, ws.Dir, "for-each-ref", "--format=%(objectname)", "refs/istari/recovery/"+ws.Branch+"/")
	if err != nil || refs == "" {
		return err
	}
	var latest journal.Entry
	var snapshot string
	var complete []journal.Entry
	for _, id := range strings.Fields(refs) {
		body, err := gitOut(ctx, ws.Dir, "show", "-s", "--format=%B", id)
		if err != nil {
			return err
		}
		var entry journal.Entry
		if err := json.Unmarshal([]byte(body), &entry); err != nil {
			return fmt.Errorf("recovery metadata for %s: %w", id, err)
		}
		if entry.Checkpoint == nil || entry.Checkpoint.Content == "" {
			return fmt.Errorf("recovery metadata missing for %s", id)
		}
		entry.Checkpoint.Snapshot = id
		complete = append(complete, entry)
		if snapshot == "" || entry.At.After(latest.At) {
			latest, snapshot = entry, id
		}
	}
	if snapshot == "" {
		return nil
	}
	slices.SortFunc(complete, func(a, b journal.Entry) int { return a.At.Compare(b.At) })
	ref, err := tickets.ParseRef(ws.Ticket)
	if err != nil {
		return err
	}
	j := journal.New(nil, w.store, w.opts.Clock)
	stored, err := j.Stored(ctx, ref)
	if err != nil {
		return err
	}
	for _, entry := range complete {
		found := slices.ContainsFunc(stored, func(e journal.Entry) bool {
			return e.Checkpoint != nil && e.Checkpoint.Snapshot == entry.Checkpoint.Snapshot
		})
		if !found {
			if err := j.Append(ctx, ref, entry); err != nil {
				return err
			}
		}
	}
	if !restore {
		return nil
	}
	_, err = gitOut(ctx, ws.Dir, "restore", "--source="+snapshot, "--staged", "--worktree", ".")
	return err
}
