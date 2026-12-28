package runner

import (
	"context"
	"errors"
	"path"
	"strings"
	"sync"

	"github.com/sbraznikov/istari/internal/pipeline"
	"github.com/sbraznikov/istari/internal/tickets/journal"
)

// proposalTests includes changed tests and tests beside changed production
// files. A failed diff or inventory is an error, never an empty selection.
func proposalTests(ctx context.Context, dir, base, head string, checks pipeline.Checks) ([]string, error) {
	diff, err := gitOut(ctx, dir, "diff", "--name-only", "-z", "--diff-filter=ACDMRT", base, head)
	if err != nil {
		return nil, err
	}
	files, err := gitOut(ctx, dir, "ls-files", "-z")
	if err != nil {
		return nil, err
	}
	changed, dirs := map[string]bool{}, map[string]bool{}
	all := false
	for _, file := range strings.Split(diff, "\x00") {
		if file == "" {
			continue
		}
		changed[file], dirs[path.Dir(file)] = true, true
		if !checks.IsTest(file) && path.Ext(file) != ".md" && path.Ext(file) != ".go" {
			all = true
		}
	}
	var tests []string
	for _, file := range strings.Split(files, "\x00") {
		if checks.IsTest(file) && (all || changed[file] || dirs[path.Dir(file)]) {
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

// schedule owns all result collection. Separate invocations share one admission
// lock, so their combined activity cannot exceed a configured limit.
func (w *Workspaces) schedule(ctx context.Context, run Run, moment string, checks pipeline.Checks, tests []string, base string, entry *journal.CheckpointEntry) error {
	w.checkMu.Lock()
	defer w.checkMu.Unlock()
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
			entry.Red = true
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
			provenance := w.checkCache[key]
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
			if w.checkCache == nil {
				w.checkCache = map[string]string{}
			}
			w.checkCache[result.key] = run.ID + "/" + moment
		}
		errs = errors.Join(errs, result.err)
		if result.status != "green" || result.err != nil {
			failed = true
			cancel()
		}
	}
	return errs
}

// executeCheck always emits a terminal event, including after cancellation.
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
