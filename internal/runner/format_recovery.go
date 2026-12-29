package runner

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/sbraznikov/istari/internal/tickets/journal"
)

// RepairFormat accepts only the files of the recorded, unchanged snapshot.
// The formatter receives bytes on stdin. No question text reaches a command.
func (c *Checkpoints) RepairFormat(ctx context.Context, ws Workspace, cp *journal.CheckpointEntry) (journal.Entry, error) {
	if cp == nil || cp.Snapshot == "" || cp.Content == "" || cp.Branch != ws.Branch || cp.Checks["format"] != "red" {
		return journal.Entry{}, fmt.Errorf("no failed format checkpoint")
	}
	if ws.State != "active" {
		return journal.Entry{}, fmt.Errorf("worktree is not active")
	}
	if err := OnBranch(ctx, ws, ws.Dir); err != nil {
		return journal.Entry{}, err
	}
	saved, err := gitOut(ctx, ws.Dir, "rev-parse", "refs/istari/recovery/"+ws.Branch+"/"+cp.Snapshot+"^{tree}")
	if err != nil || saved != cp.Content {
		return journal.Entry{}, fmt.Errorf("checkpoint no longer belongs to this worktree")
	}
	head, err := gitOut(ctx, ws.Dir, "rev-parse", "HEAD")
	base, baseErr := gitOut(ctx, ws.Dir, "rev-parse", cp.Snapshot+"^")
	if err != nil || baseErr != nil || head != base {
		return journal.Entry{}, fmt.Errorf("checkpoint base changed")
	}
	branch, err := gitOut(ctx, ws.Dir, "branch", "--show-current")
	if err != nil || branch != ws.Branch {
		return journal.Entry{}, fmt.Errorf("worktree branch changed")
	}
	tree, err := captureRecoveryContent(ctx, ws.Dir)
	if err != nil || tree != cp.Content {
		return journal.Entry{}, fmt.Errorf("worktree changed after checkpoint")
	}
	root, err := os.OpenRoot(ws.Dir)
	if err != nil {
		return journal.Entry{}, err
	}
	defer root.Close() //nolint:errcheck // closing a directory cannot invalidate the checked files
	type change struct {
		name                string
		original, formatted []byte
		info                os.FileInfo
	}
	var edits []change
	for _, name := range cp.Files {
		if !strings.HasSuffix(name, ".go") {
			continue
		}
		if !filepath.IsLocal(name) || filepath.Clean(name) != name || strings.HasPrefix(name, ".git/") {
			return journal.Entry{}, fmt.Errorf("unsafe path %q", name)
		}
		for path := name; path != "."; path = filepath.Dir(path) {
			info, err := root.Lstat(path)
			if err != nil || info.Mode()&os.ModeSymlink != 0 || (path == name && !info.Mode().IsRegular()) {
				return journal.Entry{}, fmt.Errorf("unsafe file %q", path)
			}
		}
		info, err := root.Lstat(name)
		if err != nil {
			return journal.Entry{}, err
		}
		data, err := root.ReadFile(name)
		if err != nil {
			return journal.Entry{}, err
		}
		cmd := exec.CommandContext(ctx, "gofmt")
		cmd.Stdin = bytes.NewReader(data)
		out, err := cmd.Output()
		if err != nil {
			return journal.Entry{}, fmt.Errorf("gofmt %q: %w", name, err)
		}
		if !bytes.Equal(data, out) {
			edits = append(edits, change{name, data, out, info})
		}
	}
	if len(edits) == 0 {
		return journal.Entry{}, fmt.Errorf("no safe formatting change")
	}
	tree, err = captureRecoveryContent(ctx, ws.Dir)
	if err != nil || tree != cp.Content {
		return journal.Entry{}, fmt.Errorf("concurrent edit")
	}
	for _, edit := range edits {
		if err := ctx.Err(); err != nil {
			return journal.Entry{}, err
		}
		tmp := edit.name + ".istari-" + randomHex(10)
		f, err := root.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, edit.info.Mode().Perm())
		if err != nil {
			return journal.Entry{}, err
		}
		defer root.Remove(tmp) //nolint:errcheck // rename consumes the temporary file
		_, err = f.Write(edit.formatted)
		closeErr := f.Close()
		if err != nil || closeErr != nil {
			return journal.Entry{}, fmt.Errorf("cannot write formatted file")
		}
		current, err := root.ReadFile(edit.name)
		info, statErr := root.Lstat(edit.name)
		if err != nil || statErr != nil || !os.SameFile(info, edit.info) || !bytes.Equal(current, edit.original) {
			return journal.Entry{}, fmt.Errorf("concurrent edit of %s", edit.name)
		}
		if err := root.Rename(tmp, edit.name); err != nil {
			return journal.Entry{}, err
		}
	}
	cmd := exec.CommandContext(ctx, "gofmt", "-l", ".")
	cmd.Dir = ws.Dir
	if out, err := cmd.CombinedOutput(); err != nil || len(out) > 0 {
		return journal.Entry{}, fmt.Errorf("format still fails: %.500s", out)
	}
	return c.saveSnapshot(ctx, Run{ID: "format-" + cp.Snapshot, Ticket: ws.Ticket, Project: ws.Project, Dir: ws.Dir, Profile: "format-recovery", Role: "implementer"}, ws, "Verified Go formatting; "+cp.Next)
}
