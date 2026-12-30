package runner

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"

	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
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
		cmd.Env = append(checkEnv(), "GIT_AUTHOR_NAME=istari", "GIT_AUTHOR_EMAIL=istari@localhost", "GIT_COMMITTER_NAME=istari", "GIT_COMMITTER_EMAIL=istari@localhost")
		cmd.Stdin = strings.NewReader(input)
		out, err := cmd.CombinedOutput()
		if err != nil {
			return "", fmt.Errorf("snapshot git %s: %v: %s", args[0], err, out)
		}
		return strings.TrimSpace(string(out)), nil
	}
	tree, err := captureRecoveryContent(ctx, run.Dir)
	if err != nil {
		return journal.Entry{}, err
	}
	head, err := git("", "rev-parse", "HEAD")
	if err != nil {
		return journal.Entry{}, err
	}
	done, next, _ := strings.Cut(message, ";")
	cp := &journal.CheckpointEntry{Done: strings.TrimSpace(done), Next: strings.TrimSpace(next), Reason: "explicit recovery save", Content: tree, Branch: ws.Branch, Checks: map[string]string{"typecheck": "unknown", "test": "unknown"}}
	if cp.Done == "" {
		cp.Done = "checkpoint"
	}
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
	// The checkout must have its own index, including on a bare source clone.
	if indexed, err := gitOut(ctx, scratch, "write-tree"); err != nil || indexed != tree {
		return journal.Entry{}, fmt.Errorf("checkpoint infrastructure: index tree %s differs from saved tree %s (%v); repair the checkout before retrying", indexed, tree, err)
	}
	checks, err := c.ws.checks(ctx, ws.Repo)
	if err != nil {
		return journal.Entry{}, err
	}
	ref, err := tickets.ParseRef(run.Ticket)
	if err != nil {
		return journal.Entry{}, err
	}
	entries, err := c.journal.Stored(ctx, ref)
	if err != nil {
		return journal.Entry{}, err
	}
	correction := strings.HasPrefix(cp.Done, "test-only:")
	// Exclude the agent's message. An answer or changed inputs permit another attempt.
	config, err := json.Marshal(checks)
	if err != nil {
		return journal.Entry{}, err
	}
	metric, _, _ := strings.Cut(cp.Done, " ")
	metric, optimize := strings.CutPrefix(metric, "optimization:")
	if !optimize {
		metric = ""
	}
	base, err := c.mainBase(ctx, ws, run.Dir)
	if err != nil {
		return journal.Entry{}, err
	}
	key := fmt.Sprintf("%x", sha256.Sum256(fmt.Appendf(nil, "%s\x00%s\x00%s\x00%t\x00%s\x00%s", head, tree, base, correction, metric, config)))
	cp.CheckKey = key
	for _, e := range slices.Backward(entries) {
		if e.Kind == journal.Answer {
			break
		}
		if last := e.Checkpoint; last != nil {
			if last.Red && last.CheckKey == key && failedChecks(last) != "" {
				return journal.Entry{}, fmt.Errorf("checkpoint: unchanged failed checks at %s (%s); change the inputs or record a technical answer after repair", last.Snapshot, failedChecks(last))
			}
			break
		}
	}

	history := entries
	// Recheck the original delta on a retry of the same captured tree (7.7).
	if last := lastCheckpoint(entries, anyCheckpoint); last != nil && last.Red && last.Content == tree && !correction {
		history = nil
	}
	if correction {
		for i := len(entries) - 1; i >= 0; i-- {
			if last := entries[i].Checkpoint; last != nil {
				if last.Content != tree {
					break
				}
				history = entries[:i]
			}
		}
	}
	previous, prevTest, err := c.previous(ctx, run, ws, history)
	if optimize && err == nil {
		previous = base
		prevTest = ""
	}
	if err != nil {
		return journal.Entry{}, err
	}
	files, err := git("", "diff", "--name-status", "-M", previous, content)
	if err != nil {
		return journal.Entry{}, err
	}
	var tests, gone []string
	if files != "" {
		for _, line := range strings.Split(files, "\n") {
			fields := strings.Split(line, "\t")
			status, paths := fields[0], fields[1:]
			path := paths[len(paths)-1]
			cp.Files = append(cp.Files, path)
			if strings.HasPrefix(status, "R") {
				cp.Files = append(cp.Files, paths[0])
			}
			if (status == "D" || strings.HasPrefix(status, "R")) && checks.IsTest(paths[0]) {
				gone = append(gone, paths[0])
			}
			if status != "D" && checks.IsTest(path) {
				tests = append(tests, path)
			}
		}
		slices.Sort(cp.Files)
	}
	if based, main, err := c.ws.BasedOnMain(ctx, ws, run.Dir); err != nil {
		return journal.Entry{}, err
	} else if !based {
		cp.Notes = append(cp.Notes, "the branch is not based on the current "+main+": merge it before istari pr open")
	}
	checked := run
	if len(tests) == 0 {
		cp.Notes = append(cp.Notes, "no test change in this slice")
	}
	checked.Dir = scratch
	if cp.Zone, err = c.zoneExtension(ctx, ws, run.Dir, entries, content); err != nil {
		return journal.Entry{}, err
	}
	scheduled := checks
	scheduled.List = slices.Clone(checks.List)
	for i, check := range scheduled.List {
		if check.Name != "test" || !strings.Contains(check.Run, pipeline.DirsPlaceholder) || strings.Contains(check.Run, pipeline.FilesPlaceholder) {
			continue
		}
		affected := slices.Clone(tests)
		for _, file := range cp.Files {
			if strings.HasSuffix(file, ".go") {
				files, err := os.ReadDir(filepath.Join(scratch, filepath.Dir(file)))
				if err != nil {
					continue
				}
				for _, current := range files {
					if !current.IsDir() && strings.HasSuffix(current.Name(), ".go") {
						affected = append(affected, file)
						break
					}
				}
			}
		}
		if command, ok := check.CommandFor(affected); ok {
			scheduled.List[i].Run = command
		}
	}
	if err := c.ws.schedule(ctx, checked, pipeline.AtCheckpoint, scheduled, tests, previous, cp); err != nil {
		return journal.Entry{}, err
	}
	test, hasTest := checks.Get("test")
	switch {
	case correction:
		if len(tests) == 0 || len(tests) != len(cp.Files) || len(gone) > 0 || cp.Checks["test"] != "green" {
			cp.Red = true
			cp.Checks["verify_red"] = "red"
			cp.Notes = append(cp.Notes, "test-only: change only test files and pass the test check")
		} else {
			cp.Checks["verify_red"] = "skipped"
			cp.Notes = append(cp.Notes, "test-only: test correction, no behavior slice counted")
		}
	case optimize:
		measure, configured := checks.Get("measure_" + metric)
		var note string
		pass, _, eventErr := c.ws.timedCheck(ctx, run, MomentCheckpoint, "optimization", func() (bool, string) {
			if !configured || metric == "" || !hasTest || len(tests) == 0 || len(gone) > 0 || cp.Checks["test"] != "green" || cp.Red {
				note = "optimization: require a configured measure, changed tests and green checks"
				return false, note
			}
			var release func()
			release, err = c.ws.scheduler.baseline(ctx, run.Ticket, "optimization")
			if err != nil {
				return false, err.Error()
			}
			defer release()
			var judged, preserved bool
			judged, preserved, err = c.onPrevious(ctx, ws, scratch, previous, prevTest, tests, gone, test)
			if err != nil || !judged || !preserved {
				note = "optimization: tests must pass on both versions"
				return false, note
			}
			var improved bool
			improved, note = lowerCost(ctx, redDir(ws), scratch, measure.Run)
			return improved, note
		})
		if err != nil || eventErr != nil {
			return journal.Entry{}, errors.Join(err, eventErr)
		}
		cp.Notes = append(cp.Notes, note)
		cp.Checks["optimization"] = "green"
		if !pass {
			cp.Red = true
			cp.Checks["optimization"] = "red"
		}
	case hasTest && checks.VerifyRed && len(tests) > 0:
		var judged, passed bool
		// verify_red is red only when the new tests pass on the previous code.
		_, _, eventErr := c.ws.timedCheck(ctx, run, MomentCheckpoint, "verify_red", func() (bool, string) {
			var release func()
			release, err = c.ws.scheduler.baseline(ctx, run.Ticket, "verify_red")
			if err != nil {
				return false, err.Error()
			}
			defer release()
			judged, passed, err = c.onPrevious(ctx, ws, scratch, previous, prevTest, tests, gone, test)
			return err == nil && (!judged || !passed), ""
		})
		if err == nil {
			err = eventErr
		}
		switch {
		case err != nil:
			return journal.Entry{}, err
		case !judged:
			cp.Notes = append(cp.Notes, "verify_red: the tests already fail on the code of the previous checkpoint, so red first cannot be judged")
		case passed:
			cp.Checks["verify_red"], cp.Red = "red", true
			cp.Notes = append(cp.Notes, "verify_red: the new tests ("+strings.Join(tests, ", ")+") pass on the code of the previous checkpoint: the slice is not counted")
		default:
			cp.Checks["verify_red"] = "green"
		}
		if judged && !test.TakesTests() {
			cp.Notes = append(cp.Notes, "verify_red: red first was judged on the whole test command, not on the new tests alone")
		}
	}
	if strings.HasPrefix(cp.Done, "red:") && cp.Checks["test"] == "red" && len(tests) > 0 && len(cp.Infrastructure) == 0 && failedChecks(cp) == "test" {
		cp.ExpectedRed = true
		cp.Notes = append(cp.Notes, "Expected TDD failure. Continue implementation. Delivery still requires green checks.")
	}
	if err := ctx.Err(); err != nil {
		return journal.Entry{}, err
	}
	if mutation, ok := checks.Get("mutations"); ok && mutation.RunsAt(pipeline.AtDelivery) {
		current, err := captureRecoveryContent(ctx, run.Dir)
		if err != nil {
			return journal.Entry{}, err
		}
		if current != tree {
			return journal.Entry{}, fmt.Errorf("checkpoint infrastructure: worktree changed during checks; stop concurrent mutations before saving")
		}
	}
	refs, err := git("", "for-each-ref", "--format=%(objectname)", "refs/istari/recovery/"+ws.Branch+"/")
	if err != nil {
		return journal.Entry{}, err
	}
	cp.Sequence = len(strings.Fields(refs)) + 1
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
// Existing work and commits after the saved base stay in place.
func (w *Workspaces) restoreSnapshot(ctx context.Context, ws Workspace) error {
	return w.reconcileSnapshots(ctx, ws, true)
}

func (w *Workspaces) reconcileSnapshots(ctx context.Context, ws Workspace, restore bool) error {
	refs, err := gitOut(ctx, ws.Dir, "for-each-ref", "--format=%(objectname)", "refs/istari/recovery/"+ws.Branch+"/")
	if err != nil {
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
		if snapshot == "" || entry.Checkpoint.Sequence > latest.Checkpoint.Sequence || (entry.Checkpoint.Sequence == latest.Checkpoint.Sequence && entry.At.After(latest.At)) {
			latest, snapshot = entry, id
		}
	}
	slices.SortFunc(complete, func(a, b journal.Entry) int {
		if a.Checkpoint.Sequence < b.Checkpoint.Sequence {
			return -1
		}
		if a.Checkpoint.Sequence > b.Checkpoint.Sequence {
			return 1
		}
		return a.At.Compare(b.At)
	})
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
	// Legacy checkpoints name reachable branch commits. Journal order is
	// authoritative when it contains a later completed save.
	stored, err = j.Stored(ctx, ref)
	if err != nil {
		return err
	}
	localSnapshot := snapshot != ""
	for i := len(stored) - 1; i >= 0; i-- {
		if cp := stored[i].Checkpoint; cp != nil {
			id := cp.Snapshot
			if id == "" {
				id = cp.Commit
			}
			if id != "" && hasRef(ctx, ws.Dir, id+"^{commit}") {
				snapshot = id
				localSnapshot = cp.Snapshot != ""
				break
			}
		}
	}
	if snapshot == "" {
		return nil
	}
	base := snapshot
	if localSnapshot {
		base = snapshot + "^"
	}
	// Restore only at the saved base. A changed branch can contain newer
	// committed work even when its worktree was deleted (spec section 4.6).
	savedBase, err := gitOut(ctx, ws.Dir, "rev-parse", base)
	if err != nil {
		return err
	}
	head, err := gitOut(ctx, ws.Dir, "rev-parse", "HEAD")
	if err != nil || head != savedBase {
		return err
	}
	_, err = gitOut(ctx, ws.Dir, "restore", "--source="+snapshot, "--staged", "--worktree", ".")
	return err
}

// recoveryConflicts compares saved bytes with current bytes using a temporary
// index. The ticket's index and newer edits stay unchanged (spec section 4.6).
func (w *Workspaces) recoveryConflicts(ctx context.Context, ws Workspace) (string, error) {
	ref, err := tickets.ParseRef(ws.Ticket)
	if err != nil {
		return "", err
	}
	entries, err := journal.New(nil, w.store, w.opts.Clock).Stored(ctx, ref)
	if err != nil {
		return "", err
	}
	var snapshot string
	for i := len(entries) - 1; i >= 0; i-- {
		if cp := entries[i].Checkpoint; cp != nil {
			snapshot = cp.Snapshot
			if snapshot == "" {
				snapshot = cp.Commit
			}
			break
		}
	}
	if snapshot == "" {
		return "", nil
	}
	// Committed delivery supersedes a recovery save. Only uncommitted
	// content needs protection from startup integration.
	status, err := gitOut(ctx, ws.Dir, "status", "--porcelain", "--untracked-files=all")
	if err != nil || status == "" {
		return "", err
	}
	tree, err := captureRecoveryContent(ctx, ws.Dir)
	if err != nil {
		return "", err
	}
	paths, err := gitOut(ctx, ws.Dir, "diff", "--name-only", snapshot, tree)
	if err != nil || paths == "" {
		return "", err
	}
	return "recovery conflicts with newer local edits in " + strings.ReplaceAll(paths, "\n", ", ") + "; preserve these edits and save a new checkpoint before main integration", nil
}

// captureRecoveryContent stores current bytes without changing the ticket index.
func captureRecoveryContent(ctx context.Context, worktree string) (string, error) {
	dir, err := os.MkdirTemp("", "istari-recovery-index-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir) //nolint:errcheck // temporary index cleanup does not affect recovery content
	git := func(args ...string) (string, error) {
		cmd := exec.CommandContext(ctx, "git", append([]string{"-c", "core.fsync=all"}, args...)...)
		cmd.Dir = worktree
		cmd.Env = append(checkEnv(), "GIT_INDEX_FILE="+filepath.Join(dir, "index"))
		out, err := cmd.CombinedOutput()
		if err != nil {
			return "", fmt.Errorf("recovery comparison: %v: %s", err, out)
		}
		return strings.TrimSpace(string(out)), nil
	}
	if _, err := git("read-tree", "HEAD"); err != nil {
		return "", err
	}
	if _, err := git("add", "-A"); err != nil {
		return "", err
	}
	return git("write-tree")
}

// publishRecovery retries journal publication by stable snapshot identity.
func publishRecovery(ctx context.Context, j *journal.Journal, ref tickets.Ref) error {
	entries, err := j.Stored(ctx, ref)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.Checkpoint != nil && entry.Checkpoint.Snapshot != "" {
			if err := j.Append(ctx, ref, entry); err != nil {
				return err
			}
		}
	}
	return nil
}

// lowerCost compares three samples per tree with the same main-branch command.
func lowerCost(ctx context.Context, base, candidate, command string) (bool, string) {
	var samples [2][3]float64
	for i := range 3 {
		for j, dir := range []string{base, candidate} {
			ok, out := runCheck(ctx, dir, command)
			value, err := strconv.ParseFloat(strings.TrimSpace(out), 64)
			if !ok || err != nil || value < 0 || math.IsNaN(value) || math.IsInf(value, 0) {
				return false, "optimization: expected one finite nonnegative cost per run: " + out
			}
			samples[j][i] = value
		}
	}
	for i := range samples {
		slices.Sort(samples[i][:])
	}
	before, after := samples[0][1], samples[1][1]
	return after < before, fmt.Sprintf("optimization: median cost before %g, after %g", before, after)
}
