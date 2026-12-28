package runner

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/sbraznikov/istari/internal/pipeline"
	"github.com/sbraznikov/istari/internal/tickets"
	"github.com/sbraznikov/istari/internal/tickets/journal"
	"mvdan.cc/sh/v3/expand"
	"mvdan.cc/sh/v3/syntax"
)

// Cycles records daemon-owned red and green evidence independently of recovery.
type Cycles struct {
	cp *Checkpoints
}

// NewCycles returns the cycle service for the ticket workspaces.
func NewCycles(cp *Checkpoints) *Cycles { return &Cycles{cp: cp} }

// EvidenceRequirements binds a delivery gate to trusted current inputs.
// Empty CycleInputs means that this content does not require a TDD cycle.
type EvidenceRequirements struct {
	Mode        string
	Content     string
	CycleInputs string
	Checks      map[string]string // check name to exact relevant input identity
}

// RequireEvidence rejects absent, stale, failed and incomplete required evidence.
// Both delivery modes use this gate; direct submission connects it in #573.
func RequireEvidence(entries []journal.Entry, required EvidenceRequirements) error {
	if required.Mode != "pull_request" && required.Mode != "direct" {
		return fmt.Errorf("evidence: unknown delivery mode %q", required.Mode)
	}
	if required.Content == "" {
		return fmt.Errorf("evidence: capture complete content before checking evidence")
	}
	if required.CycleInputs != "" {
		var latest *journal.CycleEntry
		for i := len(entries) - 1; i >= 0; i-- {
			if cycle := entries[i].Cycle; cycle != nil {
				latest = cycle
				break
			}
		}
		if latest == nil || latest.Version != 1 || latest.Result != "accepted_green" || latest.Phase != "green" || latest.Content != required.Content || latest.Inputs != required.CycleInputs || latest.Ended.IsZero() {
			return fmt.Errorf("evidence: missing or stale accepted green; complete istari cycle red and istari cycle green for current content")
		}
	}
	for _, name := range slices.Sorted(maps.Keys(required.Checks)) {
		found := false
		for i := len(entries) - 1; i >= 0; i-- {
			check := entries[i].Check
			if check == nil || check.Name != name || check.Content != required.Content || check.Inputs != required.Checks[name] {
				continue
			}
			found = check.Version == 1 && check.Result == "green" && !check.Ended.IsZero() && check.ExitCode == 0
			if !found && check.Phase == MomentCheckpoint && !check.Ended.IsZero() && (check.Result == "red" || check.Result == "error") {
				return fmt.Errorf("evidence: failed checkpoint checks: %s; fix the failure and run the checks again", name)
			}
			break
		}
		if !found {
			return fmt.Errorf("evidence: missing or stale successful %s; run final checks for current content", name)
		}
	}
	return nil
}

// Red freezes the previous implementation and tests the selected changes there.
func (c *Cycles) Red(ctx context.Context, run Run) (*journal.CycleEntry, error) {
	c.cp.mu.Lock()
	defer c.cp.mu.Unlock()
	ref, ws, err := c.cp.resolve(ctx, run)
	if err != nil {
		return nil, err
	}
	if err := OnBranch(ctx, ws, run.Dir); err != nil {
		return nil, err
	}
	checks, err := c.cp.ws.checks(ctx, ws.Repo)
	if err != nil {
		return nil, err
	}
	base, err := c.cp.mainBase(ctx, ws, run.Dir)
	if err != nil {
		return nil, err
	}
	baseline, err := gitOut(ctx, run.Dir, "rev-parse", base+"^{tree}")
	if err != nil {
		return nil, err
	}
	entries, err := c.cp.journal.Stored(ctx, ref)
	if err != nil {
		return nil, err
	}
	for i := len(entries) - 1; i >= 0; i-- {
		if prior := entries[i].Cycle; prior != nil && prior.Result == "accepted_green" {
			baseline = prior.Content
			base, err = c.pin(ctx, run, ws, "baseline-"+randomHex(12), baseline)
			if err != nil {
				return nil, err
			}
			break
		}
	}
	content, err := captureRecoveryContent(ctx, run.Dir)
	if err != nil {
		return nil, err
	}
	id := "cycle-" + randomHex(12)
	commit, err := c.pin(ctx, run, ws, id, content)
	if err != nil {
		return nil, err
	}
	tests, err := selectedTests(ctx, run.Dir, baseline, content, checks)
	if err != nil {
		return nil, err
	}
	phase := &journal.CycleEntry{Version: 1, Ticket: run.Ticket, Task: run.Task, Cycle: id, Attempt: "attempt-" + randomHex(12), Phase: "red", Baseline: baseline, Content: content, Tests: tests, Result: "incomplete", Started: c.cp.ws.opts.Clock().UTC()}
	phase.Inputs, err = executionInputs(checks)
	if err != nil {
		return nil, err
	}
	if err := c.append(ctx, ref, phase); err != nil {
		return nil, err
	}
	finish := func(result string) (*journal.CycleEntry, error) {
		phase.Result, phase.Ended = result, c.cp.ws.opts.Clock().UTC()
		return phase, c.append(context.WithoutCancel(ctx), ref, phase)
	}
	if !checks.VerifyRed {
		return finish("disabled")
	}
	test, ok := checks.Get("test")
	if !ok || len(tests) == 0 {
		return finish("missing_tests")
	}
	scratch, err := c.cp.ws.redCheckout(ctx, ws, base)
	if err != nil {
		return phase, err
	}
	paths := testPaths(tests)
	command, ok := test.CommandFor(paths)
	if !ok {
		return finish("missing_tests")
	}
	baselineCommand := command
	if test.TakesTests() {
		files, err := gitOut(ctx, run.Dir, "ls-tree", "-r", "--name-only", "-z", baseline)
		if err != nil {
			return phase, err
		}
		var baselineTests []string
		for _, path := range strings.Split(files, "\x00") {
			if checks.IsTest(path) {
				baselineTests = append(baselineTests, path)
			}
		}
		baselineCommand, ok = test.CommandFor(baselineTests)
		if !ok {
			// With no existing tests, check the repository root without
			// supplying test files that do not exist on the baseline.
			baselineCommand = strings.NewReplacer(pipeline.FilesPlaceholder, "", pipeline.DirsPlaceholder, ".").Replace(test.Run)
		}
	}
	baselineCheck, err := c.execute(ctx, run, scratch, checks, phase, "baseline", baseline, test, baselineCommand)
	if err != nil {
		return phase, err
	}
	if baselineCheck.Result != "green" {
		return finish("unhealthy_baseline")
	}
	// Baseline command output must not become part of the red test content.
	scratch, err = c.cp.ws.redCheckout(ctx, ws, base)
	if err != nil {
		return phase, err
	}
	for _, file := range tests {
		args := []string{"restore", "--source=" + commit, "--worktree", "--", file.Path}
		if file.Status == "deleted" {
			if err := os.Remove(filepath.Join(scratch, file.Path)); err != nil && !errors.Is(err, os.ErrNotExist) {
				return phase, err
			}
			continue
		}
		if _, err := gitOut(ctx, scratch, args...); err != nil {
			return phase, err
		}
	}
	tested, err := captureRecoveryContent(ctx, scratch)
	if err != nil {
		return phase, err
	}
	if _, err := c.pin(ctx, run, ws, id+"-red-tests", tested); err != nil {
		return phase, err
	}
	result, err := c.execute(ctx, run, scratch, checks, phase, "red", tested, test, command)
	if err != nil {
		return phase, err
	}
	if result.Result == "red" {
		return finish("verified_red")
	}
	if result.Result != "green" {
		return finish("execution_error")
	}
	return finish("not_red")
}

// Green tests captured implementation content for a stable cycle identity.
// Only accepted green advances the implementation baseline (spec section 7.7).
func (c *Cycles) Green(ctx context.Context, run Run, id string) (*journal.CycleEntry, error) {
	c.cp.mu.Lock()
	defer c.cp.mu.Unlock()
	ref, ws, err := c.cp.resolve(ctx, run)
	if err != nil {
		return nil, err
	}
	if err := OnBranch(ctx, ws, run.Dir); err != nil {
		return nil, err
	}
	entries, err := c.cp.journal.Stored(ctx, ref)
	if err != nil {
		return nil, err
	}
	var red *journal.CycleEntry
	for i := len(entries) - 1; i >= 0; i-- {
		if prior := entries[i].Cycle; prior != nil {
			if prior.Cycle != id {
				return nil, fmt.Errorf("cycle: a newer cycle is active; use cycle %s", prior.Cycle)
			}
			if prior.Phase == "red" {
				red = prior
				break
			}
		}
	}
	if red == nil {
		return nil, fmt.Errorf("cycle: no red attempt for this ticket; run istari cycle red")
	}
	checks, err := c.cp.ws.checks(ctx, ws.Repo)
	if err != nil {
		return nil, err
	}
	if checks.VerifyRed && red.Result != "verified_red" {
		return nil, fmt.Errorf("cycle: red is not verified; fix the test and run istari cycle red")
	}
	inputs, err := executionInputs(checks)
	if err != nil {
		return nil, err
	}
	if red.Inputs != inputs {
		return nil, fmt.Errorf("cycle: check inputs changed after red; run istari cycle red again")
	}
	content, err := captureRecoveryContent(ctx, run.Dir)
	if err != nil {
		return nil, err
	}
	changed, err := selectedTests(ctx, run.Dir, red.Content, content, checks)
	if err != nil {
		return nil, err
	}
	if len(changed) != 0 {
		return nil, fmt.Errorf("cycle: tests changed after red; run istari cycle red again")
	}
	commit, err := c.pin(ctx, run, ws, id+"-green-"+randomHex(12), content)
	if err != nil {
		return nil, err
	}
	scratch, err := c.cp.ws.redCheckout(ctx, ws, commit)
	if err != nil {
		return nil, err
	}
	phase := &journal.CycleEntry{Version: 1, Ticket: run.Ticket, Task: run.Task, Cycle: id, Attempt: "attempt-" + randomHex(12), Phase: "green", Baseline: red.Baseline, Content: content, Inputs: inputs, Tests: red.Tests, Result: "incomplete", Started: c.cp.ws.opts.Clock().UTC()}
	if err := c.append(ctx, ref, phase); err != nil {
		return nil, err
	}
	phase.Result = "missing_tests"
	if test, ok := checks.Get("test"); ok {
		if command, ok := test.CommandFor(testPaths(red.Tests)); ok {
			result, err := c.execute(ctx, run, scratch, checks, phase, "green", content, test, command)
			if err != nil {
				return phase, err
			}
			phase.Result = "failed_green"
			if result.Result == "green" {
				phase.Result = "accepted_green"
			}
		}
	}
	phase.Ended = c.cp.ws.opts.Clock().UTC()
	return phase, c.append(context.WithoutCancel(ctx), ref, phase)
}

func (c *Cycles) append(ctx context.Context, ref tickets.Ref, phase *journal.CycleEntry) error {
	if err := c.cp.journal.Append(ctx, ref, journal.Entry{Kind: journal.Cycle, Actor: "system", Cycle: phase}); err != nil {
		return err
	}
	if phase.Ended.IsZero() {
		return nil
	}
	return c.publishChecks(ctx, ref, phase.Attempt, nil)
}

func (c *Cycles) publishChecks(ctx context.Context, ref tickets.Ref, attempt string, inputs map[string]string) error {
	entries, err := c.cp.journal.Stored(ctx, ref)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.Check != nil && ((attempt != "" && entry.Check.Attempt == attempt) || inputs[entry.Check.Name] == entry.Check.Inputs) {
			if err := c.cp.journal.Append(ctx, ref, entry); err != nil {
				return err
			}
		}
	}
	return nil
}

// pin keeps evidence content reachable without a recovery save or branch commit.
func (c *Cycles) pin(ctx context.Context, run Run, ws Workspace, id, tree string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", "commit-tree", tree)
	cmd.Dir = run.Dir
	cmd.Env = append(checkEnv(), "GIT_AUTHOR_NAME=istari", "GIT_AUTHOR_EMAIL=istari@localhost", "GIT_COMMITTER_NAME=istari", "GIT_COMMITTER_EMAIL=istari@localhost")
	cmd.Stdin = strings.NewReader("cycle evidence\n")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("cycle: pin content: %v: %s", err, out)
	}
	commit := strings.TrimSpace(string(out))
	_, err = gitOut(ctx, run.Dir, "update-ref", "refs/istari/evidence/"+ws.Branch+"/"+id, commit)
	return commit, err
}

func selectedTests(ctx context.Context, dir, baseline, content string, checks pipeline.Checks) ([]journal.TestFile, error) {
	out, err := gitOut(ctx, dir, "diff", "--name-status", "--no-renames", "-z", baseline, content)
	if err != nil {
		return nil, err
	}
	var tests []journal.TestFile
	parts := strings.Split(out, "\x00")
	for i := 0; i+1 < len(parts); i += 2 {
		status, path := parts[i], parts[i+1]
		if !checks.IsTest(path) {
			continue
		}
		name := "changed"
		switch status {
		case "D":
			name = "deleted"
		case "A":
			name = "added"
		}
		tests = append(tests, journal.TestFile{Path: path, Status: name})
	}
	return tests, nil
}

func testPaths(tests []journal.TestFile) []string {
	var paths []string
	for _, file := range tests {
		if file.Status != "deleted" {
			paths = append(paths, file.Path)
		}
	}
	return paths
}

// executionInputs includes trusted configuration, environment and executable bytes.
// Git metadata and recovery identities do not affect a command's inputs.
func executionInputs(checks pipeline.Checks) (string, error) {
	env := checkEnv()
	slices.Sort(env)
	tools := map[string]string{}
	for _, command := range append([]pipeline.Check{{Run: "sh"}}, checks.List...) {
		file, err := syntax.NewParser(syntax.Variant(syntax.LangPOSIX)).Parse(strings.NewReader(command.Run), "")
		if err != nil {
			return "", fmt.Errorf("cycle: parse check command: %w", err)
		}
		var words []string
		var expansionErr error
		syntax.Walk(file, func(node syntax.Node) bool {
			if call, ok := node.(*syntax.CallExpr); ok && len(call.Args) > 0 {
				if _, err := expand.Literal(&expand.Config{Env: expand.ListEnviron(env...)}, call.Args[0]); err != nil {
					expansionErr = err
				}
			}
			word, ok := node.(*syntax.Word)
			if !ok {
				return true
			}
			text, err := expand.Literal(&expand.Config{Env: expand.ListEnviron(env...)}, word)
			if err != nil {
				// Visit commands inside argument substitutions separately.
				return true
			}
			words = append(words, text)
			return true
		})
		if expansionErr != nil {
			return "", fmt.Errorf("cycle: cannot identify check inputs; use an explicit executable: %w", expansionErr)
		}
		for _, word := range words {
			path, err := exec.LookPath(word)
			if err != nil {
				continue // shell syntax and builtins have no executable file
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return "", fmt.Errorf("cycle: read executable %s: %w", path, err)
			}
			tools[path] = fmt.Sprintf("%x", sha256.Sum256(data))
		}
	}
	data, err := json.Marshal([]any{"executor-v2", checks, env, tools, runtime.GOOS, runtime.GOARCH})
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(data)), nil
}

func (c *Cycles) checkRecord(run Run, dir string, checks pipeline.Checks, phase *journal.CycleEntry, intent, content string, check pipeline.Check, command string) (*journal.CheckEntry, error) {
	executor, err := executionInputs(checks)
	if err != nil {
		return nil, err
	}
	inputs, err := json.Marshal([]any{content, phase.Baseline, phase.Tests, check, command, executor, dir})
	if err != nil {
		return nil, err
	}
	return &journal.CheckEntry{Version: 1, Ticket: run.Ticket, Task: run.Task, Cycle: phase.Cycle, Attempt: phase.Attempt, Phase: intent, Baseline: phase.Baseline, Content: content, Tests: phase.Tests, Name: check.Name, Command: check.Run, Expanded: command, Inputs: fmt.Sprintf("%x", sha256.Sum256(inputs)), Result: "incomplete", Started: c.cp.ws.opts.Clock().UTC()}, nil
}

func (c *Cycles) execute(ctx context.Context, run Run, dir string, checks pipeline.Checks, phase *journal.CycleEntry, intent, content string, check pipeline.Check, command string) (*journal.CheckEntry, error) {
	// Each command starts with the captured content, including after a cache hit.
	if _, err := gitOut(ctx, dir, "read-tree", "--reset", "-u", content); err != nil {
		return nil, err
	}
	if _, err := gitOut(ctx, dir, "clean", "-q", "-fdx"); err != nil {
		return nil, err
	}
	actual, err := captureRecoveryContent(ctx, dir)
	if err != nil {
		return nil, err
	}
	if actual != content {
		return nil, fmt.Errorf("cycle: check content differs from captured content; capture and run checks again")
	}
	record, err := c.checkRecord(run, dir, checks, phase, intent, content, check, command)
	if err != nil {
		return nil, err
	}
	ref, err := tickets.ParseRef(run.Ticket)
	if err != nil {
		return nil, err
	}
	entries, err := c.cp.journal.Stored(ctx, ref)
	if err != nil {
		return nil, err
	}
	for i := len(entries) - 1; i >= 0; i-- {
		if prior := entries[i].Check; prior != nil && prior.Inputs == record.Inputs {
			if prior.Result == "green" && !prior.Ended.IsZero() {
				return prior, nil
			}
			break
		}
	}
	local := journal.New(nil, c.cp.ws.store, c.cp.ws.opts.Clock)
	if err := local.Append(ctx, ref, journal.Entry{Kind: journal.Check, Actor: "system", Check: record}); err != nil {
		return nil, err
	}
	moment := intent
	if intent == "red" || intent == "green" || intent == "baseline" {
		moment = "cycle"
	}
	event := CheckEvent{Check: check.Name, Moment: moment, Content: content, Cycle: phase.Cycle, Attempt: phase.Attempt, Phase: intent}
	if err := c.cp.ws.checkEvent(ctx, run, EventCheckStarted, event, record.Started); err != nil {
		return nil, err
	}
	limited, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	cmd := exec.CommandContext(limited, "sh", "-c", command)
	cmd.Dir, cmd.Env = dir, checkEnv()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 5 * time.Second
	out, executionErr := cmd.CombinedOutput()
	record.Output, record.Ended = string(out), c.cp.ws.opts.Clock().UTC()
	record.ExitCode, record.Result = 0, "green"
	if executionErr != nil {
		record.ExitCode, record.Result = -1, "error"
		var exit *exec.ExitError
		if errors.As(executionErr, &exit) {
			record.ExitCode = exit.ExitCode()
			if record.ExitCode > 0 && record.ExitCode < 126 && limited.Err() == nil {
				record.Result = "red"
			}
		}
	}
	// Untracked command output is permitted and removed before the next check.
	// Files in the captured tree must remain unchanged.
	_, contentErr := gitOut(context.WithoutCancel(ctx), dir, "diff", "--exit-code", content, "--")
	if contentErr != nil {
		record.Result = "error"
		record.Output += "\nistari: check changed captured content or content could not be verified; fix the check and run it again\n"
	}
	took := record.Ended.Sub(record.Started).Seconds()
	event.Result, event.Took = record.Result, &took
	err = errors.Join(local.Append(context.WithoutCancel(ctx), ref, journal.Entry{Kind: journal.Check, Actor: "system", Check: record}), c.cp.ws.checkEvent(context.WithoutCancel(ctx), run, EventCheckEnded, event, record.Ended))
	return record, err
}

// Require checks current content evidence without executing commands.
// Direct submission can use this boundary before publication (spec section 7.7).
func (c *Cycles) Require(ctx context.Context, run Run, mode string) error {
	ref, ws, err := c.cp.resolve(ctx, run)
	if err != nil {
		return err
	}
	content, err := captureRecoveryContent(ctx, run.Dir)
	if err != nil {
		return err
	}
	checks, err := c.cp.ws.checks(ctx, ws.Repo)
	if err != nil {
		return err
	}
	entries, err := c.cp.journal.Stored(ctx, ref)
	if err != nil {
		return err
	}
	required, _, err := c.requirements(ctx, run, ws, mode, content, checks, entries)
	if err != nil {
		return err
	}
	return RequireEvidence(entries, required)
}

func (c *Cycles) requirements(ctx context.Context, run Run, ws Workspace, mode, content string, checks pipeline.Checks, entries []journal.Entry) (EvidenceRequirements, *journal.CycleEntry, error) {
	required := EvidenceRequirements{Mode: mode, Content: content, Checks: map[string]string{}}
	base, err := c.cp.mainBase(ctx, ws, run.Dir)
	if err != nil {
		return required, nil, err
	}
	baseline, err := gitOut(ctx, run.Dir, "rev-parse", base+"^{tree}")
	if err != nil {
		return required, nil, err
	}
	tests, err := selectedTests(ctx, run.Dir, baseline, content, checks)
	if err != nil {
		return required, nil, err
	}
	phase := &journal.CycleEntry{Ticket: run.Ticket, Task: run.Task, Attempt: "final-" + randomHex(12), Baseline: baseline, Content: content, Tests: tests}
	needCycle := len(tests) > 0
	for i := len(entries) - 1; i >= 0; i-- {
		if cycle := entries[i].Cycle; cycle != nil {
			needCycle = true
			if cycle.Result == "accepted_green" && cycle.Content == content {
				phase.Baseline, phase.Tests = cycle.Baseline, cycle.Tests
				break
			}
		}
	}
	if needCycle {
		required.CycleInputs, err = executionInputs(checks)
		if err != nil {
			return required, nil, err
		}
	}
	for _, check := range checks.Final(mode) {
		if check.TakesTests() {
			continue // existing compatibility: final checks use the whole suite
		}
		record, err := c.checkRecord(run, redDir(ws), checks, phase, "final", content, check, check.Run)
		if err != nil {
			return required, nil, err
		}
		required.Checks[check.Name] = record.Inputs
	}
	// Retain applicable checkpoint failures without treating snapshot metadata
	// as proof. Final checks supersede the same configured check name.
	for _, check := range checks.List {
		if !check.RunsAt(pipeline.AtCheckpoint) || required.Checks[check.Name] != "" {
			continue
		}
		for i := len(entries) - 1; i >= 0; i-- {
			prior := entries[i].Check
			if prior == nil || prior.Content != content || prior.Phase != MomentCheckpoint || prior.Name != check.Name {
				continue
			}
			command, ok := check.CommandFor(testPaths(prior.Tests))
			if !ok {
				break
			}
			checkpoint := &journal.CycleEntry{Baseline: prior.Baseline, Tests: prior.Tests}
			record, err := c.checkRecord(run, redDir(ws), checks, checkpoint, MomentCheckpoint, content, check, command)
			if err != nil {
				return required, nil, err
			}
			if record.Inputs == prior.Inputs {
				required.Checks[check.Name] = record.Inputs
			}
			break
		}
	}
	return required, phase, nil
}
