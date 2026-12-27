package runner

import (
	"context"
	"fmt"
	"os/exec"
	"strings"

	"github.com/sbraznikov/istari/internal/core"
	"github.com/sbraznikov/istari/internal/pipeline"
	"github.com/sbraznikov/istari/internal/tickets/journal"
)

// Submit saves the source and records a squash candidate (spec section 4.3).
func (c *Checkpoints) Submit(ctx context.Context, run Run, settings core.DeliverySettings) (*journal.CandidateEntry, error) {
	ref, ws, err := c.resolve(ctx, run)
	if err != nil {
		return nil, err
	}
	entries, err := c.journal.Stored(ctx, ref)
	if err != nil {
		return nil, err
	}
	source, err := gitOut(ctx, run.Dir, "rev-parse", "HEAD")
	if err != nil {
		return nil, err
	}
	dirty, err := gitOut(ctx, run.Dir, "status", "--porcelain")
	if err != nil {
		return nil, err
	}
	if dirty == "" {
		for i := len(entries) - 1; i >= 0; i-- {
			candidate := entries[i].Candidate
			if candidate != nil && candidate.SourceHead == source && candidate.Round == run.Task && candidate.Target == settings.TargetBranch && candidate.Results != nil && !candidate.Results.Red {
				return candidate, nil
			}
		}
	}
	last := lastCheckpoint(entries, anyCheckpoint)
	if dirty != "" || last == nil || last.Commit != shortCommit(source) {
		if _, err := c.Make(ctx, run, "delivery submission"); err != nil {
			return nil, err
		}
	}
	if err := OnBranch(ctx, ws, run.Dir); err != nil {
		return nil, err
	}
	if err := c.ws.fetch(ctx, c.ws.clonePath(ws.Repo)); err != nil {
		return nil, err
	}
	base, err := gitOut(ctx, run.Dir, "rev-parse", "refs/remotes/origin/"+settings.TargetBranch)
	if err != nil {
		return nil, err
	}
	source, err = gitOut(ctx, run.Dir, "rev-parse", "HEAD")
	if err != nil {
		return nil, err
	}
	dir := run.Dir + "-candidate"
	remove, err := c.ws.Scratch(ctx, run.Ticket, dir)
	if err != nil {
		return nil, err
	}
	defer remove()
	if _, err := gitOut(ctx, dir, "reset", "--hard", base); err != nil {
		return nil, err
	}
	if _, err := gitOut(ctx, dir, "merge", "--squash", source); err != nil {
		return nil, fmt.Errorf("delivery: resolve integration conflicts and submit again: %w", err)
	}
	cmd := exec.CommandContext(ctx, "git", "-c", "core.hooksPath=/dev/null", "commit", "--allow-empty", "-m", "Integrate ticket\n\nTicket: "+run.Ticket)
	cmd.Dir = dir
	cmd.Env = append(checkEnv(), "GIT_AUTHOR_NAME=istari", "GIT_AUTHOR_EMAIL=istari@localhost", "GIT_COMMITTER_NAME=istari", "GIT_COMMITTER_EMAIL=istari@localhost")
	if out, err := cmd.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("delivery: commit: %v: %s", err, strings.TrimSpace(string(out)))
	}
	head, err := gitOut(ctx, dir, "rev-parse", "HEAD")
	if err != nil {
		return nil, err
	}
	sourceBranch := ws.Branch
	branch := fmt.Sprintf("istari/candidates/%d/%s", ref.Number, head)
	ws.Branch = branch
	if err := c.push(ctx, ws, dir); err != nil {
		return nil, err
	}
	entry := &journal.CandidateEntry{Mode: "direct", Target: settings.TargetBranch, Base: base, SourceBranch: sourceBranch, SourceHead: source, Candidate: head, Ref: "refs/heads/" + branch, Round: run.Task}
	checks, err := c.ws.checks(ctx, ws.Repo)
	if err != nil {
		return nil, err
	}
	result := &journal.CheckpointEntry{Done: "candidate checks", Commit: head, Checks: map[string]string{}}
	candidateRun := run
	candidateRun.Dir = dir
	_, full := checks.Get("full")
	for _, check := range checks.List {
		if !check.RunsAt(pipeline.AtPR) && !check.RunsAt(pipeline.AtDelivery) && !(check.Name == "test" && !full) {
			continue
		}
		if check.TakesTests() {
			result.Notes = append(result.Notes, check.Name+": skipped because the command needs slice test files")
			continue
		}
		if _, _, err := c.ws.recordCheck(ctx, candidateRun, "delivery", result, check.Name, check.Run); err != nil {
			return nil, err
		}
	}
	entry.Results = result
	if err := c.journal.Append(ctx, ref, journal.Entry{Kind: journal.Note, Actor: run.Agent(), Text: "Integration candidate submitted", Candidate: entry}); err != nil {
		return nil, err
	}
	if result.Red {
		return nil, fmt.Errorf("delivery: checks failed: %s; fix the failure and submit again", failedChecks(result))
	}
	return entry, nil
}
