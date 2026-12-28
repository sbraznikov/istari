package runner

import (
	"context"
	"errors"
	"strings"
	"sync"

	"github.com/sbraznikov/istari/internal/pipeline"
	"github.com/sbraznikov/istari/internal/tickets/journal"
)

// proposalTests selects changed test files across the complete proposal.
// A failed diff is an error, never an empty successful selection.
func proposalTests(ctx context.Context, dir, base, head string, checks pipeline.Checks) ([]string, error) {
	diff, err := gitOut(ctx, dir, "diff", "--name-only", "-z", "--diff-filter=ACMRT", base, head)
	if err != nil {
		return nil, err
	}
	var tests []string
	for _, file := range strings.Split(diff, "\x00") {
		if file != "" && checks.IsTest(file) {
			tests = append(tests, file)
		}
	}
	return tests, nil
}

// checkPlan selects commands without Git operations (spec sections 7.7 and 12).
func checkPlan(checks pipeline.Checks, moment string) []pipeline.Check {
	return checks.Plan(moment)
}

type scheduledResult struct {
	name, status, output string
	err                  error
	cached               string
	key                  string
	took                 float64
}

type checkScheduler struct {
	mu         sync.Mutex        // serializes plans, the cache and shared baseline worktrees
	successful map[string]string // disposable successful results; only the collector writes
}

// schedule owns all result collection. Separate invocations share one admission
// lock, so their combined activity cannot exceed a configured limit.
func (w *Workspaces) schedule(ctx context.Context, run Run, moment string, checks pipeline.Checks, tests []string, base string, entry *journal.CheckpointEntry) error {
	w.scheduler.mu.Lock()
	defer w.scheduler.mu.Unlock()
	limited, cancel := context.WithCancel(ctx)
	defer cancel()
	var wg sync.WaitGroup
	defer wg.Wait()
	pending := checks.Plan(moment)
	limit := max(1, checks.Concurrency)
	results := make(chan scheduledResult, limit)
	running := map[string]bool{}
	exclusive, failed := false, false
	var errs error
	terminal := func(name, status, reason string) {
		entry.Checks[name] = status
		if status != "green" {
			// Checkpoints save progress even without selected tests. Final
			// gates still run every required command on the complete proposal.
			if status != "skipped" || reason != "no changed tests to fill {files} or {dirs}" {
				entry.Red = true
			}
			if entry.Failures == nil {
				entry.Failures = map[string]string{}
			}
			entry.Failures[name] = reason
		}
	}
	if entry.Durations == nil {
		entry.Durations = map[string]float64{}
	}
	for len(pending) > 0 || len(running) > 0 {
		for i := 0; i < len(pending); {
			check := pending[i]
			waiting, reason, status := false, "", "skipped"
			for _, need := range check.Needs {
				found := running[need]
				for _, p := range pending {
					found = found || p.Name == need
				}
				waiting = waiting || found
				if !found && entry.Checks[need] != "green" {
					reason = "prerequisite " + need + " did not succeed"
				}
			}
			command, applicable := check.CommandFor(tests)
			if !applicable {
				reason = "no changed tests to fill {files} or {dirs}"
			}
			if failed {
				reason = "required check failed; admission stopped"
			}
			if ctx.Err() != nil {
				status, reason = "canceled", ctx.Err().Error()
			}
			if reason != "" {
				terminal(check.Name, status, reason)
				entry.Durations[check.Name] = 0
				entry.Notes = append(entry.Notes, check.Name+": "+status+": "+reason)
				zero := float64(0)
				errs = errors.Join(errs, w.checkEvent(context.WithoutCancel(ctx), run, EventCheckEnded, CheckEvent{Check: check.Name, Moment: moment, Result: status, Took: &zero, Reason: reason}, w.opts.Clock()))
				pending = append(pending[:i], pending[i+1:]...)
				continue
			}
			if waiting {
				i++
				continue
			}
			if exclusive || len(running) == limit || (check.Exclusive && len(running) > 0) {
				break
			}
			pending = append(pending[:i], pending[i+1:]...)
			running[check.Name], exclusive = true, check.Exclusive
			key := localCheckIdentity(limited, run.Dir, check, command, checks, tests, base)
			provenance := w.scheduler.successful[key]
			wg.Go(func() {
				result := w.executeOrReuse(limited, run, moment, check.Name, command, key, provenance)
				if result.status == "green" && key != "" {
					if localCheckIdentity(limited, run.Dir, check, command, checks, tests, base) == key {
						result.key = key
					} else {
						result.status, result.output = "canceled", "inputs changed during verification"
					}
				}
				results <- result
			})
			if exclusive {
				break
			}
		}
		if len(running) == 0 {
			continue
		}
		result := <-results
		delete(running, result.name)
		exclusive = false
		terminal(result.name, result.status, result.output)
		entry.Durations[result.name] = result.took
		result.err = errors.Join(result.err, w.checkEvent(context.WithoutCancel(ctx), run, EventCheckEnded, CheckEvent{Check: result.name, Moment: moment, Result: result.status, Took: &result.took, Reason: result.output, Reuse: result.cached}, w.opts.Clock()))
		if result.cached != "" {
			entry.Notes = append(entry.Notes, result.name+": local reuse "+result.cached)
		}
		if result.key != "" && result.status == "green" && result.err == nil {
			if w.scheduler.successful == nil {
				w.scheduler.successful = map[string]string{}
			}
			w.scheduler.successful[result.key] = run.ID + "/" + moment
		}
		errs = errors.Join(errs, result.err)
		if result.status != "green" || result.err != nil {
			failed = true
			cancel()
		}
	}
	return errs
}

// executeCheck records a start and returns the terminal outcome to its owner.
func (w *Workspaces) executeCheck(ctx context.Context, run Run, moment, name, command string) scheduledResult {
	result := scheduledResult{name: name, status: "red"}
	started := w.opts.Clock()
	if result.err = w.checkEvent(ctx, run, EventCheckStarted, CheckEvent{Check: name, Moment: moment}, started); result.err != nil {
		result.status = "canceled"
		return result
	}
	passed, output, canceled := runCheckStatus(ctx, run.Dir, command)
	result.output = output
	if passed {
		result.status = "green"
	}
	if canceled {
		result.status = "canceled"
	}
	result.took = w.opts.Clock().Sub(started).Seconds()
	return result
}
