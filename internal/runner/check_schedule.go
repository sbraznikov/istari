package runner

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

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

type scheduledResult struct {
	infrastructure       bool
	name, status, output string
	err                  error
	cached               string
	key                  string
	took                 float64
}

type checkScheduler struct {
	checkCapacity
	mu         sync.Mutex        // protects successful
	successful map[string]string // disposable successful results; only the collector writes
}

// schedule owns all result collection. Each ticket has an independent plan.
func (w *Workspaces) schedule(ctx context.Context, run Run, moment string, checks pipeline.Checks, tests []string, base string, entry *journal.CheckpointEntry) error {
	unlock, err := w.scheduler.lock(ctx, run.Ticket)
	if err != nil {
		return err
	}
	defer unlock()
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
			w.scheduler.mu.Lock()
			provenance := w.scheduler.successful[key]
			w.scheduler.mu.Unlock()
			timeout := check.Limit(entry.Durations["race"])
			wg.Go(func() {
				release, err := w.scheduler.reserve(limited, check.Name)
				if err != nil {
					results <- scheduledResult{name: check.Name, status: "canceled", output: err.Error(), err: err}
					return
				}
				defer release()
				result := w.runScheduled(limited, run, moment, check, command, key, provenance, timeout)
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
		if result.infrastructure {
			entry.Infrastructure = append(entry.Infrastructure, result.name)
		}
		result.err = errors.Join(result.err, w.checkEvent(context.WithoutCancel(ctx), run, EventCheckEnded, CheckEvent{Check: result.name, Moment: moment, Result: result.status, Took: &result.took, Reason: result.output, Reuse: result.cached}, w.opts.Clock()))
		if result.cached != "" {
			entry.Notes = append(entry.Notes, result.name+": local reuse "+result.cached)
		}
		if result.key != "" && result.status == "green" && result.err == nil {
			w.scheduler.mu.Lock()
			if w.scheduler.successful == nil {
				w.scheduler.successful = map[string]string{}
			}
			w.scheduler.successful[result.key] = run.ID + "/" + moment
			w.scheduler.mu.Unlock()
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
func (w *Workspaces) executeCheck(ctx context.Context, run Run, moment, name, command string, limit time.Duration) scheduledResult {
	result := scheduledResult{name: name, status: "red"}
	started := w.opts.Clock()
	if result.err = w.checkEvent(ctx, run, EventCheckStarted, CheckEvent{Check: name, Moment: moment, LimitSeconds: limit.Seconds()}, started); result.err != nil {
		result.status = "canceled"
		return result
	}
	passed, output, canceled, infra := runCheckStatus(ctx, run.Dir, command, limit, w.opts.DataDir)
	result.output = output
	result.infrastructure = infra
	if passed {
		result.status = "green"
	}
	if canceled {
		result.status = "canceled"
	}
	result.took = w.opts.Clock().Sub(started).Seconds()
	return result
}

// runScheduled retries a local deadline once within the same verification.
// The caller still owns the run deadline, the slot and the final source check.
func (w *Workspaces) runScheduled(ctx context.Context, run Run, moment string, check pipeline.Check, command, key, provenance string, limit time.Duration) scheduledResult {
	first := check.RetryTimeout
	if first == 0 && (command == "go test ./..." || command == "go test -race ./...") {
		first = checkTimeout
	}
	if first == 0 || moment == pipeline.AtCheckpoint || provenance != "" || ctx.Err() != nil {
		return w.executeOrReuse(ctx, run, moment, check.Name, command, key, provenance, limit)
	}
	// Identify the exact source even for a module that cannot use the result cache.
	before, err := captureRecoveryContent(ctx, run.Dir)
	if err != nil {
		return scheduledResult{name: check.Name, status: "canceled", err: err}
	}
	head, err := gitOut(ctx, run.Dir, "rev-parse", "HEAD")
	if err != nil {
		return scheduledResult{name: check.Name, status: "canceled", err: err}
	}
	result := w.executeCheck(ctx, run, moment, check.Name, command, first)
	if result.status != "canceled" || result.err != nil || ctx.Err() != nil {
		return result
	}
	after, err := captureRecoveryContent(ctx, run.Dir)
	if err != nil || before != after {
		result.err = err
		return result
	}
	current, err := gitOut(ctx, run.Dir, "rev-parse", "HEAD")
	if err != nil || current != head || ctx.Err() != nil {
		result.err = err
		return result
	}
	event := CheckEvent{Check: check.Name, Moment: moment, Result: result.status, Took: &result.took, Reason: result.output, Retry: true}
	if err := w.checkEvent(ctx, run, EventCheckEnded, event, w.opts.Clock()); err != nil {
		result.err = err
		return result
	}
	return w.executeCheck(ctx, run, moment, check.Name, command, max(limit, 2*first))
}
