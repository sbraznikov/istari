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

// Checkpoints saves immutable local recovery content and metadata (spec section 4.6).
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

// Make saves local recovery content without moving the branch or its index.
// message is "<done>; <next>". Configured checks run on captured content.
func (c *Checkpoints) Make(ctx context.Context, run Run, message string) (journal.Entry, error) {
	return c.makeSnapshot(ctx, run, message, false)
}

func (c *Checkpoints) makeSnapshot(ctx context.Context, run Run, message string, stopping bool) (journal.Entry, error) {
	var unlock func()
	var err error
	if stopping {
		unlock, err = c.ws.snapshots.lock(ctx, run.Ticket)
	} else {
		value, _ := c.ws.snapshots.tickets.LoadOrStore(run.Ticket, make(chan struct{}, 1))
		gate := value.(chan struct{})
		select {
		case gate <- struct{}{}:
			unlock = func() { <-gate }
		default:
			return journal.Entry{}, fmt.Errorf("checkpoint already running for %s. Wait for its result", run.Ticket)
		}
	}
	if err != nil {
		return journal.Entry{}, err
	}
	defer unlock()
	ref, ws, err := c.resolve(ctx, run)
	if err != nil {
		return journal.Entry{}, err
	}
	if err := c.ws.reconcileSnapshots(ctx, ws, false); err != nil {
		return journal.Entry{}, err
	}
	if err := publishRecovery(ctx, c.journal, ref); err != nil {
		return journal.Entry{}, err
	}
	e, err := c.saveSnapshot(ctx, run, ws, message)
	if err != nil {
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

// MakeWithin bounds a stopping run’s local save (spec section 4.2).
// Interrupted saves do not rewrite HEAD. reached fires at limit.
func (c *Checkpoints) MakeWithin(ctx context.Context, limit time.Duration, reached <-chan time.Time, run Run, message string) (journal.Entry, error) {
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
	e, err := c.makeSnapshot(limited, run, message, true)
	if err != nil && errors.Is(context.Cause(limited), errLimitReached) {
		ref, parseErr := tickets.ParseRef(run.Ticket)
		if parseErr != nil {
			return e, errors.Join(err, parseErr)
		}
		note := journal.Entry{Kind: journal.Note, Actor: "system", ID: run.Task, Text: fmt.Sprintf("The stop checkpoint reached its limit of %s ([daemon] stop_checkpoint_timeout). Work stays uncommitted in the worktree. Complete private recovery refs remain available; partial saves are not recovery points.", limit)}
		return e, errors.Join(err, c.journal.Append(ctx, ref, note))
	}
	return e, err
}

// errLimitReached is why a stop checkpoint's work was cut short at its limit.
var errLimitReached = errors.New("the stop checkpoint reached its limit")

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
		if cp := entries[i].Checkpoint; cp != nil {
			id := cp.Snapshot
			if id == "" {
				id = cp.Commit
			}
			if id == "" {
				continue
			}
			if full, err := gitOut(ctx, run.Dir, "rev-parse", "--verify", "-q", id+"^{commit}"); err == nil {
				return full, cp.Checks["test"], nil
			}
		}
	}
	commit, err = c.mainBase(ctx, ws, run.Dir)
	return commit, "", err
}

// mainBase returns the branch point at the delivery target (spec section 7.7).
func (c *Checkpoints) mainBase(ctx context.Context, ws Workspace, dir string) (string, error) {
	tk, err := core.NewTickets(c.ws.store, core.TicketOptions{}).Get(ctx, ws.Ticket)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return "", err
	}
	if tk.Delivery.Mode == "direct" {
		return gitOut(ctx, dir, "merge-base", "HEAD", "refs/remotes/origin/"+tk.Delivery.TargetBranch)
	}
	main, err := mainBranch(ctx, c.ws.clonePath(ws.Repo))
	if err != nil {
		return "", err
	}
	return gitOut(ctx, dir, "merge-base", "HEAD", "refs/remotes/origin/"+main)
}

// zoneExtension returns the files the branch changes against the main branch
// that are outside the ticket's change zone in its journal entries (spec
// 4.9). It returns nil in off mode, and for a ticket without a declared zone.
func (c *Checkpoints) zoneExtension(ctx context.Context, ws Workspace, dir string, entries []journal.Entry, content string) ([]string, error) {
	zone := journal.Zone(entries)
	if c.zones == "off" || len(zone) == 0 {
		return nil, nil
	}
	base, err := c.mainBase(ctx, ws, dir)
	if err != nil {
		return nil, err
	}
	out, err := gitOut(ctx, dir, "diff", "--name-only", "--no-renames", base, content)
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

// onPrevious runs the test check on the previous checkpoint's code in a
// ticket's verify_red worktree with the slice's tests in place, which must
// fail; a command with {files} or {dirs} runs them alone. The previous code
// must pass on its own for red first to be judged: prevTest is its recorded
// test result; without one a command of the whole suite runs there as it is
// first. It reports whether it could judge, and whether the slice's tests
// passed there.
// The caller holds the scheduler lock through any measurements.
func (c *Checkpoints) onPrevious(ctx context.Context, ws Workspace, dir, prev, prevTest string, tests, gone []string, test pipeline.Check) (judged, passed bool, err error) {
	if prevTest == "red" {
		return false, false, nil
	}
	cmd, _ := test.CommandFor(tests)
	scratch, err := c.ws.redCheckout(ctx, ws, prev)
	if err != nil {
		return false, false, err
	}
	if prevTest != "green" && !test.TakesTests() {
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
// the start and end of its output. The agent wrote the code it runs, so it runs without
// the daemon's secrets, and its whole process group ends at the timeout.
func runCheck(ctx context.Context, dir, command string) (bool, string) {
	passed, output, _, _ := runCheckStatus(ctx, dir, command, checkTimeout, "")
	return passed, output
}

// runCheckStatus distinguishes interrupted work from a command failure.
func runCheckStatus(ctx context.Context, dir, command string, limit time.Duration, dataDir string) (bool, string, bool, bool) {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", "-c", command)
	cmd.Dir = dir
	cmd.Env = checkEnv()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 5 * time.Second
	out, err := cmd.CombinedOutput()
	// A shell can exit while a background child still runs. Stop the group
	// also after ordinary exit; Wait has already reaped the command itself.
	if cmd.Process != nil {
		if cleanup := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); cleanup != nil && !errors.Is(cleanup, syscall.ESRCH) {
			err = errors.Join(err, cleanup)
		}
	}
	tail := string(out)
	if len(tail) > 1500 {
		tail = strings.ToValidUTF8(tail[:750], "") + "\n…\n" + strings.ToValidUTF8(tail[len(tail)-750:], "")
	}
	infra := err != nil && (cmd.ProcessState == nil || cmd.ProcessState.ExitCode() == 126 || cmd.ProcessState.ExitCode() == 127 || errors.Is(ctx.Err(), context.DeadlineExceeded))
	if infra {
		tail = "Check infrastructure: " + err.Error() + "\n" + tail
	}
	if err != nil && dataDir != "" {
		path, logErr := saveCheckLog(dataDir, out)
		if logErr != nil {
			tail += "\nCould not save check log: " + logErr.Error()
		} else if len(out) > 1500 {
			tail += "\nLocal check log: " + filepath.Base(path)
		}
	}
	if errors.Is(ctx.Err(), context.Canceled) {
		tail += "\n[canceled]"
	} else if ctx.Err() != nil {
		tail += "\n[stopped after " + limit.String() + "]"
	}
	return err == nil, strings.TrimSpace(tail), ctx.Err() != nil, infra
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

func saveCheckLog(dataDir string, output []byte) (string, error) {
	dir := filepath.Join(dataDir, "check-logs")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	f, err := os.CreateTemp(dir, "check-*.log")
	if err != nil {
		return "", err
	}
	_, err = f.Write(output)
	return f.Name(), errors.Join(err, f.Close())
}
