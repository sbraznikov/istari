package runner

import (
	"context"
	"fmt"
	"os/exec"
	"strings"

	"github.com/sbraznikov/istari/internal/core"
	"github.com/sbraznikov/istari/internal/pipeline"
	"github.com/sbraznikov/istari/internal/tickets/journal"
	"github.com/sbraznikov/istari/internal/vcs"
)

// Submit saves the source and records a squash candidate (spec section 4.3).
func (c *Checkpoints) Submit(ctx context.Context, run Run, settings core.DeliverySettings) (*journal.CandidateEntry, error) {
	ref, ws, err := c.resolve(ctx, run)
	if err != nil {
		return nil, err
	}
	if err := OnBranch(ctx, ws, run.Dir); err != nil {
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
			if candidate != nil && candidate.Mode == "direct" && candidate.SourceBranch == ws.Branch && candidate.SourceHead == source && candidate.Round == run.Task && candidate.Target == settings.TargetBranch && candidate.Results != nil {
				if !candidate.Results.Red {
					return candidate, nil
				}
				if !mainRed(candidate.Results) {
					return nil, fmt.Errorf("delivery: checks already failed on %s; change the source and checkpoint before submission", source)
				}
				break
			}
		}
	}
	last := lastCheckpoint(entries, anyCheckpoint)
	content, err := captureRecoveryContent(ctx, run.Dir)
	if err != nil {
		return nil, err
	}
	if last == nil || (last.Content != content && (dirty != "" || last.Commit != shortCommit(source))) {
		saved, err := c.Make(ctx, run, "delivery submission")
		if err != nil {
			return nil, err
		}
		last = saved.Checkpoint
	}
	if last != nil && last.Red {
		return nil, fmt.Errorf("delivery: checkpoint checks failed: %s; fix the failure and checkpoint before submission", failedChecks(last))
	}
	if err := commitLeftovers(ctx, run, "Submit ticket\n\nTicket: "+run.Ticket); err != nil {
		return nil, err
	}
	// Keep the source reachable after recovery in another clone.
	if err := c.push(ctx, ws, run.Dir); err != nil {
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
	env := append(checkEnv(), "GIT_AUTHOR_NAME=istari", "GIT_AUTHOR_EMAIL=istari@localhost", "GIT_COMMITTER_NAME=istari", "GIT_COMMITTER_EMAIL=istari@localhost")
	merge := exec.CommandContext(ctx, "git", "merge", "--squash", source)
	merge.Dir = dir
	merge.Env = env
	if out, err := merge.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("delivery: resolve integration conflicts and submit again: git merge --squash: %v: %s", err, strings.TrimSpace(string(out)))
	}
	cmd := exec.CommandContext(ctx, "git", "-c", "core.hooksPath=/dev/null", "-c", "commit.gpgsign=false", "commit", "--allow-empty", "-m", "Integrate ticket\n\nTicket: "+run.Ticket)
	cmd.Dir = dir
	cmd.Env = env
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
	push, err := c.pushSpec(ctx, ws, dir)
	if err != nil {
		return nil, err
	}
	push.Force = false
	if err := vcs.Push(ctx, push); err != nil {
		return nil, err
	}
	entry := &journal.CandidateEntry{Mode: "direct", Target: settings.TargetBranch, Base: base, SourceBranch: sourceBranch, SourceHead: source, Candidate: head, Ref: "refs/heads/" + branch, Round: run.Task}
	var checks pipeline.Checks
	if hasRef(ctx, dir, base+":"+pipeline.Path) {
		data, err := gitOut(ctx, dir, "show", base+":"+pipeline.Path)
		if err != nil {
			return nil, err
		}
		config, err := pipeline.Parse([]byte(data))
		if err != nil {
			return nil, err
		}
		checks = config.Checks
	}
	result := &journal.CheckpointEntry{Done: "candidate checks", Commit: head, Checks: map[string]string{}}
	candidateRun := run
	candidateRun.Dir = dir
	_, full := checks.Get("full")
	suite := "full"
	if !full {
		suite = "test"
		result.Notes = append(result.Notes, "full: no command in the pipeline; use test when configured")
	}
	for _, check := range checks.List {
		runs := check.RunsAt(pipeline.AtPR) || check.RunsAt(pipeline.AtDelivery) || (check.Name == "test" && !full)
		if !runs {
			continue
		}
		if check.TakesTests() {
			result.Notes = append(result.Notes, check.Name+": skipped because the command needs slice test files")
			continue
		}
		passed, _, err := c.ws.recordCheck(ctx, candidateRun, "delivery", result, check.Name, check.Run)
		if err != nil {
			return nil, err
		}
		if !passed && check.Name == suite {
			result.Main, err = c.deliveryBaseline(ctx, run, base, check.Name, check.Run, entries)
			if err != nil {
				return nil, err
			}
		}
	}
	entry.Results = result
	if err := c.journal.Append(ctx, ref, journal.Entry{Kind: journal.Note, Actor: run.Agent(), Text: "Integration candidate submitted", Candidate: entry}); err != nil {
		return nil, err
	}
	if result.Red {
		if mainRed(result) {
			question := fmt.Sprintf("%s fails `%s` at %s", settings.TargetBranch, result.Main.Check, base)
			if err := c.journal.Append(ctx, ref, journal.Entry{Kind: journal.Question, Actor: "system", ID: run.ID + "-delivery-base", Text: question}); err != nil {
				return nil, err
			}
			return nil, fmt.Errorf("delivery: %s; end the run and wait for an answer: %w", question, ErrMainRed)
		}
		return nil, fmt.Errorf("delivery: checks failed: %s; fix the failure and submit again", failedChecks(result))
	}
	return entry, nil
}

// recordCheck retains direct submission's check contract until its scheduler
// integration in #573. PR and checkpoint checks use schedule.
func (w *Workspaces) recordCheck(ctx context.Context, run Run, moment string, entry *journal.CheckpointEntry, name, command string) (bool, string, error) {
	passed, output, err := w.timedCheck(ctx, run, moment, name, func() (bool, string) { return runCheck(ctx, run.Dir, command) })
	if err != nil {
		return false, "", err
	}
	if passed {
		entry.Checks[name] = "green"
		return true, output, nil
	}
	entry.Checks[name], entry.Red = "red", true
	if entry.Failures == nil {
		entry.Failures = map[string]string{}
	}
	entry.Failures[name] = output
	return false, output, nil
}

// deliveryBaseline diagnoses a red suite on the recorded base (spec section 7.7).
func (c *Checkpoints) deliveryBaseline(ctx context.Context, run Run, base, name, command string, entries []journal.Entry) (*journal.MainCheck, error) {
	for i := len(entries) - 1; i >= 0; i-- {
		candidate := entries[i].Candidate
		if candidate != nil && candidate.Results != nil && candidate.Results.Main != nil {
			previous := candidate.Results.Main
			if previous.Commit == base && previous.Check == name {
				return previous, nil
			}
		}
	}
	dir := run.Dir + "-delivery-base"
	remove, err := c.ws.Scratch(ctx, run.Ticket, dir)
	if err != nil {
		return nil, err
	}
	defer remove()
	if _, err := gitOut(ctx, dir, "reset", "--hard", base); err != nil {
		return nil, err
	}
	result := &journal.MainCheck{Commit: base, Check: name, Result: "red"}
	for range 2 {
		passed, output := runCheck(ctx, dir, command)
		if passed {
			result.Result, result.Output = "green", ""
			break
		}
		result.Output = output
	}
	return result, nil
}

// RequireSubmitted refuses completion without a current checked direct candidate.
func (c *Checkpoints) RequireSubmitted(ctx context.Context, run Run, settings core.DeliverySettings) error {
	ref, ws, err := c.resolve(ctx, run)
	if err != nil {
		return err
	}
	if err := OnBranch(ctx, ws, run.Dir); err != nil {
		return err
	}
	dirty, err := gitOut(ctx, run.Dir, "status", "--porcelain")
	if err != nil {
		return err
	}
	if dirty != "" {
		return &core.Error{Code: core.CodeInvalidState, Message: "checkpoint the changed worktree and run istari delivery submit before completion"}
	}
	head, err := gitOut(ctx, run.Dir, "rev-parse", "HEAD")
	if err != nil {
		return err
	}
	entries, err := c.journal.Stored(ctx, ref)
	if err != nil {
		return err
	}
	for i := len(entries) - 1; i >= 0; i-- {
		candidate := entries[i].Candidate
		if candidate == nil {
			continue
		}
		if candidate.Mode == "direct" && candidate.Target == settings.TargetBranch && candidate.SourceBranch == ws.Branch && candidate.SourceHead == head && candidate.Round == run.Task && candidate.Results != nil && !candidate.Results.Red {
			return nil
		}
		break
	}
	return &core.Error{Code: core.CodeInvalidState, Message: "run istari delivery submit for the current source and round before completion"}
}
