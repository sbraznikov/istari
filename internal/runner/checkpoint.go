package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/sbraznikov/istari/internal/core"
	"github.com/sbraznikov/istari/internal/pipeline"
	"github.com/sbraznikov/istari/internal/store"
	"github.com/sbraznikov/istari/internal/tickets"
	"github.com/sbraznikov/istari/internal/tickets/journal"
	"github.com/sbraznikov/istari/internal/vcs"
)

// checkTimeout bounds one check command.
const checkTimeout = 10 * time.Minute

// Checkpoints makes checkpoints (spec sections 4.6 and 7.7): a commit, a
// push to the ticket branch and a journal entry, with the checks run by code.
// What an agent says about its tests is not taken on trust.
type Checkpoints struct {
	ws      *Workspaces
	journal *journal.Journal
	tokens  vcs.Tokens // nil: pushes carry no token (a local remote)
	zones   string     // the zones parameter: off extends no change zone
}

// NewCheckpoints returns the checkpoint maker. zones is the zones parameter
// (spec 4.9).
func NewCheckpoints(ws *Workspaces, j *journal.Journal, tokens vcs.Tokens, zones string) *Checkpoints {
	return &Checkpoints{ws: ws, journal: j, tokens: tokens, zones: zones}
}

// Make makes a checkpoint of a run's worktree. message is "<done>; <next>".
// Leftover changes are committed (the hook adds the trailer); the typecheck
// and test commands of the main branch's .istari/pipeline.toml run; with
// verify_red the slice's new tests run on the previous checkpoint's code and
// must fail; the branch is pushed; the entry records the commit, the real
// results, the changed files and what code found.
func (c *Checkpoints) Make(ctx context.Context, run Run, message string) (journal.Entry, error) {
	ref, ws, err := c.resolve(ctx, run)
	if err != nil {
		return journal.Entry{}, err
	}
	e, err := c.check(ctx, run, ref, ws, message)
	if err != nil {
		return journal.Entry{}, err
	}
	if err := c.push(ctx, ws, run.Dir); err != nil {
		return journal.Entry{}, err
	}
	if err := c.journal.Append(ctx, ref, e); err != nil {
		return journal.Entry{}, err
	}
	return e, nil
}

// resolve returns the ticket and the workspace of a run's checkpoint.
func (c *Checkpoints) resolve(ctx context.Context, run Run) (tickets.Ref, Workspace, error) {
	ref, err := tickets.ParseRef(run.Ticket)
	if err != nil {
		return tickets.Ref{}, Workspace{}, err
	}
	ws, err := c.ws.Get(ctx, run.Ticket)
	return ref, ws, err
}

// check commits the leftovers, runs the checks and returns the entry to
// record once the commit is pushed.
func (c *Checkpoints) check(ctx context.Context, run Run, ref tickets.Ref, ws Workspace, message string) (journal.Entry, error) {
	if ws.Branch == "" || !isWorktree(ctx, run.Dir) {
		return journal.Entry{}, fmt.Errorf("checkpoint: %s has no worktree", run.Ticket)
	}
	if err := OnBranch(ctx, ws, run.Dir); err != nil {
		return journal.Entry{}, fmt.Errorf("checkpoint: %w", err)
	}
	done, next, _ := strings.Cut(message, ";")
	entry := &journal.CheckpointEntry{Done: strings.TrimSpace(done), Next: strings.TrimSpace(next), Branch: ws.Branch, Checks: map[string]string{}}
	if entry.Done == "" {
		entry.Done = "checkpoint"
	}
	entries, err := c.journal.Stored(ctx, ref)
	if err != nil {
		return journal.Entry{}, err
	}
	prev, prevTest, err := c.previous(ctx, run, ws, entries)
	if err != nil {
		return journal.Entry{}, err
	}
	if err := commitLeftovers(ctx, run, entry.Done); err != nil {
		return journal.Entry{}, err
	}
	head, err := gitOut(ctx, run.Dir, "rev-parse", "HEAD")
	if err != nil {
		return journal.Entry{}, err
	}
	if head == prev {
		return journal.Entry{}, &core.Error{Code: core.CodeInvalidState, Message: "nothing changed since the last checkpoint"}
	}
	entry.Commit = shortCommit(head)
	checks, err := c.ws.checks(ctx, ws.Repo)
	if err != nil {
		return journal.Entry{}, err
	}
	var tests, gone []string // the slice's tests, as they are now; the test files it removed
	if out, err := gitOut(ctx, run.Dir, "diff", "--name-status", "-M", prev, head); err == nil && out != "" {
		for _, line := range strings.Split(out, "\n") {
			fields := strings.Split(line, "\t")
			status, paths := fields[0], fields[1:]
			entry.Files = append(entry.Files, paths[len(paths)-1])
			switch {
			case status == "D":
				if checks.IsTest(paths[0]) {
					gone = append(gone, paths[0])
				}
			case strings.HasPrefix(status, "R") && checks.IsTest(paths[0]):
				gone = append(gone, paths[0])
			}
			if status != "D" && checks.IsTest(paths[len(paths)-1]) {
				tests = append(tests, paths[len(paths)-1])
			}
		}
		slices.Sort(entry.Files)
	}
	if mainMoved(entries) {
		conflicts, err := c.ws.MergeMain(ctx, run.Ticket)
		if err != nil {
			return journal.Entry{}, fmt.Errorf("checkpoint: %w", err)
		}
		if len(conflicts) > 0 {
			return journal.Entry{}, &core.Error{Code: core.CodeInvalidState, Message: "checkpoint: the update from the main branch after a merge (spec 4.9) has conflicts in " +
				strings.Join(conflicts, ", ") + ": resolve them, commit and make the checkpoint again"}
		}
		if head, err = gitOut(ctx, run.Dir, "rev-parse", "HEAD"); err != nil {
			return journal.Entry{}, err
		}
		entry.Commit = shortCommit(head)
	}
	if based, main, err := c.ws.BasedOnMain(ctx, ws, run.Dir); err != nil {
		return journal.Entry{}, err
	} else if !based {
		entry.Notes = append(entry.Notes, "the branch is not based on the current "+main+": merge it before istari pr open")
	}
	if len(tests) == 0 {
		entry.Notes = append(entry.Notes, "no test change in this slice")
	}
	if entry.Zone, err = c.zoneExtension(ctx, ws, run.Dir, entries); err != nil {
		return journal.Entry{}, err
	}

	for _, name := range []string{"typecheck", "test"} {
		if _, ok := checks.Get(name); !ok {
			entry.Notes = append(entry.Notes, name+": no command in the main branch's "+pipeline.Path)
		}
	}
	for _, check := range checks.List {
		if !check.RunsAt(pipeline.AtCheckpoint) {
			continue
		}
		command, ok := check.CommandFor(tests)
		if !ok {
			entry.Notes = append(entry.Notes, check.Name+": not run, the slice has no test change to fill {files} or {dirs}")
			continue
		}
		if _, _, err := c.ws.recordCheck(ctx, run, MomentCheckpoint, entry, check.Name, command); err != nil {
			return journal.Entry{}, err
		}
	}
	if test, ok := checks.Get("test"); ok && checks.VerifyRed && len(tests) > 0 {
		var judged, passed bool
		var err error
		// verify_red is red only when the new tests pass on the previous code.
		_, _, eventErr := c.ws.timedCheck(ctx, run, MomentCheckpoint, "verify_red", func() (bool, string) {
			judged, passed, err = c.onPrevious(ctx, ws, run.Dir, prev, prevTest, tests, gone, test)
			return err == nil && (!judged || !passed), ""
		})
		if err == nil {
			err = eventErr
		}
		switch {
		case err != nil:
			return journal.Entry{}, err
		case !judged:
			entry.Notes = append(entry.Notes, "verify_red: the tests already fail on the code of the previous checkpoint, so red first cannot be judged")
		case passed:
			entry.Checks["verify_red"], entry.Red = "red", true
			entry.Notes = append(entry.Notes, "verify_red: the new tests ("+strings.Join(tests, ", ")+") pass on the code of the previous checkpoint: the slice is not counted")
		default:
			entry.Checks["verify_red"] = "green"
		}
		if judged && !test.TakesTests() {
			entry.Notes = append(entry.Notes, "verify_red: red first was judged on the whole test command, not on the new tests alone")
		}
	}
	if err := ctx.Err(); err != nil {
		// A check cut short by ctx is not a red one.
		return journal.Entry{}, err
	}
	return journal.Entry{Kind: journal.Checkpoint, Actor: run.Agent(), Checkpoint: entry}, nil
}

// MakeWithin makes a stopping run's checkpoint within limit (spec section
// 4.2). The limit bounds the commit, the checks and the push. Past the limit,
// a push the remote took still makes the checkpoint; otherwise it is
// abandoned: a commit it made of the leftovers is undone, the work stays
// uncommitted in the worktree, and a journal note names the limit. The limit
// is reached when reached fires, time.After(limit) outside tests.
func (c *Checkpoints) MakeWithin(ctx context.Context, limit time.Duration, reached <-chan time.Time, run Run, message string) (journal.Entry, error) {
	ref, ws, err := c.resolve(ctx, run)
	if err != nil {
		return journal.Entry{}, err
	}
	before, err := gitOut(ctx, run.Dir, "rev-parse", "HEAD")
	if err != nil {
		return journal.Entry{}, err
	}
	limited, cancel := context.WithCancelCause(ctx)
	var wg sync.WaitGroup
	defer wg.Wait()
	defer cancel(nil) // ends the wait for the limit
	wg.Go(func() {
		select {
		case <-reached:
			cancel(errLimitReached)
		case <-limited.Done():
		}
	})
	e, err := c.check(limited, run, ref, ws, message)
	pushing := err == nil
	if pushing {
		err = c.push(limited, ws, run.Dir)
	}
	if err != nil && errors.Is(context.Cause(limited), errLimitReached) {
		var taken bool
		var unknown error // why the remote could not tell whether it took the push
		if pushing {
			taken, unknown = c.pushed(ctx, ws, run.Dir)
		}
		if !taken {
			return journal.Entry{}, c.abandon(ctx, run, ref, before, limit, err, unknown)
		}
		err = nil
	}
	if err != nil {
		return journal.Entry{}, err
	}
	if err := c.journal.Append(ctx, ref, e); err != nil {
		return journal.Entry{}, err
	}
	return e, nil
}

// errLimitReached is why a stop checkpoint's work was cut short at its limit.
var errLimitReached = errors.New("the stop checkpoint reached its limit")

// confirmTimeout bounds asking the remote whether it took a push cut short.
const confirmTimeout = 30 * time.Second

// pushed tells whether the ticket's remote branch is at the worktree's HEAD.
func (c *Checkpoints) pushed(ctx context.Context, ws Workspace, dir string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, confirmTimeout)
	defer cancel()
	head, err := gitOut(ctx, dir, "rev-parse", "HEAD")
	if err != nil {
		return false, err
	}
	spec, err := c.pushSpec(ctx, ws, dir)
	if err != nil {
		return false, err
	}
	remote, err := vcs.RemoteHead(ctx, spec)
	return err == nil && remote == head, err
}

// abandon undoes the commit a stop checkpoint made of the leftovers, back to
// before, and notes in the journal that the checkpoint was abandoned at its
// limit. unknown, when not nil, is why istari could not tell whether the
// remote took the push.
func (c *Checkpoints) abandon(ctx context.Context, run Run, ref tickets.Ref, before string, limit time.Duration, cause, unknown error) error {
	if head, err := gitOut(ctx, run.Dir, "rev-parse", "HEAD"); err == nil && head != before {
		if _, err := gitOut(ctx, run.Dir, "reset", "-q", "--soft", before); err != nil {
			return err
		}
	}
	sent := "nothing was committed or pushed"
	if unknown != nil {
		sent = fmt.Sprintf("nothing was committed, and whether the remote took the push is unknown (%v)", unknown)
	}
	note := journal.Entry{Kind: journal.Note, Actor: "system", ID: run.Task, Text: fmt.Sprintf(
		"The stop checkpoint was abandoned at its limit of %s ([daemon] stop_checkpoint_timeout): %s, and the work is uncommitted in the worktree.", limit, sent)}
	if err := c.journal.Append(ctx, ref, note); err != nil {
		return err
	}
	return fmt.Errorf("checkpoint: abandoned at its limit of %s: %v", limit, cause)
}

// push pushes a worktree's branch to the ticket's remote branch.
func (c *Checkpoints) push(ctx context.Context, ws Workspace, dir string) error {
	spec, err := c.pushSpec(ctx, ws, dir)
	if err != nil {
		return err
	}
	return vcs.Push(ctx, spec)
}

// pushSpec is the push of a worktree's branch to the ticket's remote branch.
func (c *Checkpoints) pushSpec(ctx context.Context, ws Workspace, dir string) (vcs.PushSpec, error) {
	url, private := c.ws.PushTarget(ws.Repo)
	var token string
	if c.tokens != nil {
		var err error
		if token, err = c.tokens.Token(ctx, ws.Repo); err != nil {
			return vcs.PushSpec{}, err
		}
	}
	return vcs.PushSpec{Worktree: dir, URL: url, Private: private, Own: ws.Branch, Target: ws.Branch, Force: true, Token: token}, nil
}

// previous returns the commit of the ticket's last checkpoint in its journal
// entries and the test result it recorded, or where its branch left the main
// branch and no result.
func (c *Checkpoints) previous(ctx context.Context, run Run, ws Workspace, entries []journal.Entry) (commit, test string, err error) {
	for i := len(entries) - 1; i >= 0; i-- {
		if cp := entries[i].Checkpoint; cp != nil && cp.Commit != "" {
			if full, err := gitOut(ctx, run.Dir, "rev-parse", "--verify", "-q", cp.Commit+"^{commit}"); err == nil {
				return full, cp.Checks["test"], nil
			}
		}
	}
	commit, err = c.mainBase(ctx, ws, run.Dir)
	return commit, "", err
}

// mainBase returns where the worktree's branch left the main branch.
func (c *Checkpoints) mainBase(ctx context.Context, ws Workspace, dir string) (string, error) {
	main, err := mainBranch(ctx, c.ws.clonePath(ws.Repo))
	if err != nil {
		return "", err
	}
	return gitOut(ctx, dir, "merge-base", "HEAD", "refs/remotes/origin/"+main)
}

// zoneExtension returns the files the branch changes against the main branch
// that are outside the ticket's change zone in its journal entries (spec
// 4.9). It returns nil in off mode, and for a ticket without a declared zone.
func (c *Checkpoints) zoneExtension(ctx context.Context, ws Workspace, dir string, entries []journal.Entry) ([]string, error) {
	zone := journal.Zone(entries)
	if c.zones == "off" || len(zone) == 0 {
		return nil, nil
	}
	base, err := c.mainBase(ctx, ws, dir)
	if err != nil {
		return nil, err
	}
	out, err := gitOut(ctx, dir, "diff", "--name-only", "--no-renames", base, "HEAD")
	if err != nil || out == "" {
		return nil, err
	}
	var outside []string
	for _, p := range strings.Split(out, "\n") {
		if !slices.Contains(zone, p) {
			outside = append(outside, p)
		}
	}
	return outside, nil
}

// mainMoved tells whether the engine noted a merge into the main branch that
// changed the ticket's change zone after its last checkpoint: the branch is
// then updated from the main branch (spec 4.9).
func mainMoved(entries []journal.Entry) bool {
	for i := len(entries) - 1; i >= 0; i-- {
		switch en := entries[i]; {
		case en.Kind == journal.Checkpoint:
			return false
		case en.Kind == journal.Note && strings.HasPrefix(en.Text, pipeline.MergedNotePrefix):
			return true
		}
	}
	return false
}

// checks reads the check commands from the main branch: the ticket's branch
// must not choose the checks that judge it, nor what its agent may run.
func (w *Workspaces) checks(ctx context.Context, repo string) (pipeline.Checks, error) {
	data, err := w.MainFile(ctx, repo, pipeline.Path)
	if errors.Is(err, fs.ErrNotExist) {
		return pipeline.Checks{}, nil
	}
	if err != nil {
		return pipeline.Checks{}, err
	}
	p, err := pipeline.Parse(data)
	if err != nil {
		return pipeline.Checks{}, err
	}
	return p.Checks, nil
}

// onPrevious runs the test check on the previous checkpoint's code in a
// ticket's verify_red worktree with the slice's tests in place, which must
// fail; a command with {files} or {dirs} runs them alone. The previous code
// must pass on its own for red first to be judged: prevTest is its recorded
// test result; without one a command of the whole suite runs there as it is
// first. It reports whether it could judge, and whether the slice's tests
// passed there.
func (c *Checkpoints) onPrevious(ctx context.Context, ws Workspace, dir, prev, prevTest string, tests, gone []string, test pipeline.Check) (judged, passed bool, err error) {
	if prevTest == "red" {
		return false, false, nil
	}
	cmd, _ := test.CommandFor(tests)
	scratch, err := c.ws.redCheckout(ctx, ws, prev)
	if err != nil {
		return false, false, err
	}
	if prevTest == "" && !test.TakesTests() {
		if ok, _ := runCheck(ctx, scratch, cmd); !ok {
			return false, false, nil
		}
	}
	for _, t := range gone {
		if err := os.Remove(filepath.Join(scratch, t)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return false, false, err
		}
	}
	for _, t := range tests {
		data, err := os.ReadFile(filepath.Join(dir, t))
		if err != nil {
			return false, false, err
		}
		target := filepath.Join(scratch, t)
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return false, false, err
		}
		if err := os.WriteFile(target, data, 0o644); err != nil {
			return false, false, err
		}
	}
	ok, _ := runCheck(ctx, scratch, cmd)
	return true, ok, nil
}

// commitLeftovers commits what the agent left uncommitted.
func commitLeftovers(ctx context.Context, run Run, message string) error {
	status, err := gitOut(ctx, run.Dir, "status", "--porcelain")
	if err != nil || status == "" {
		return err
	}
	if _, err := gitOut(ctx, run.Dir, "add", "-A"); err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, "git", "commit", "-q", "-m", message)
	cmd.Dir = run.Dir
	who := run.Profile + " (istari)"
	cmd.Env = append(checkEnv(), "GIT_AUTHOR_NAME="+who, "GIT_AUTHOR_EMAIL=istari@localhost", "GIT_COMMITTER_NAME="+who, "GIT_COMMITTER_EMAIL=istari@localhost")
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("git commit: %v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// runCheck runs a check command in dir and tells whether it passed, with
// the end of its output. The agent wrote the code it runs, so it runs without
// the daemon's secrets, and its whole process group ends at the timeout.
func runCheck(ctx context.Context, dir, command string) (bool, string) {
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", "-c", command)
	cmd.Dir = dir
	cmd.Env = checkEnv()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 5 * time.Second
	out, err := cmd.CombinedOutput()
	tail := string(out)
	if len(tail) > 1500 {
		tail = "…" + tail[len(tail)-1500:]
	}
	if ctx.Err() != nil {
		tail += "\n[stopped after " + checkTimeout.String() + "]"
	}
	return err == nil, strings.TrimSpace(tail)
}

// recordCheck runs the command of a check in the run's worktree and records
// it in entry by name: green, or red with its output kept. It tells whether
// the check passed, with that output. The log gets check.started and
// check.ended of the run at moment (spec section 8).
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

// timedCheck runs check between a check.started and a check.ended of the
// run at moment. The result in check.ended is green when check passed.
func (w *Workspaces) timedCheck(ctx context.Context, run Run, moment, name string, check func() (bool, string)) (bool, string, error) {
	started := w.opts.Clock()
	if err := w.checkEvent(ctx, run, EventCheckStarted, CheckEvent{Check: name, Moment: moment}, started); err != nil {
		return false, "", err
	}
	passed, output := check()
	ended := w.opts.Clock()
	took := ended.Sub(started).Seconds()
	result := "red"
	if passed {
		result = "green"
	}
	// The end is recorded also when ctx ended the check: a later reader
	// must not see the check as running.
	err := w.checkEvent(context.WithoutCancel(ctx), run, EventCheckEnded, CheckEvent{Check: name, Moment: moment, Result: result, Took: &took}, ended)
	return passed, output, err
}

// checkEvent appends a check.* event of the run.
func (w *Workspaces) checkEvent(ctx context.Context, run Run, typ string, payload CheckEvent, at time.Time) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	_, err = w.store.Append(ctx, store.Event{Type: typ, At: at.UTC(), Actor: "system", Project: run.Project, Ticket: run.Ticket, Task: run.Task, Run: run.ID, Payload: raw})
	return err
}

// checkEnv is the daemon's environment without its secrets: tokens, keys,
// passwords and istari's own variables.
func checkEnv() []string {
	var env []string
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		upper := strings.ToUpper(name)
		secret := strings.HasPrefix(upper, "ISTARI_") || strings.HasPrefix(upper, "SLACK_") || strings.HasPrefix(upper, "ANTHROPIC_") ||
			strings.HasPrefix(upper, "GH_") || strings.HasPrefix(upper, "GITHUB_") || strings.HasPrefix(upper, "GIT_CONFIG_")
		for _, part := range []string{"TOKEN", "SECRET", "PASSWORD", "API_KEY", "PRIVATE_KEY", "CREDENTIAL"} {
			secret = secret || strings.Contains(upper, part)
		}
		if !secret {
			env = append(env, kv)
		}
	}
	return env
}
