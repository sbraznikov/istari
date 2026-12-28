package runner_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sbraznikov/istari/internal/runner"
	"github.com/sbraznikov/istari/internal/store"
	"github.com/sbraznikov/istari/internal/tickets"
	"github.com/sbraznikov/istari/internal/tickets/journal"
)

func TestRedRecordsTheExpectedFailureWithoutSavingRecoveryContent(t *testing.T) {
	t.Parallel()
	f := newCheckpoints(t)
	f.run.Task = "task-1"
	head := gitIn(t, f.ws.Dir, "rev-parse", "HEAD")
	index := gitIn(t, f.ws.Dir, "write-tree")
	write(t, filepath.Join(f.ws.Dir, "tests", "feature.sh"), "echo expected-failure\nexit 1\n")
	cycle, err := runner.NewCycles(f.cp).Red(ctx, f.run)
	if err != nil {
		t.Fatal(err)
	}
	if cycle.Result != "verified_red" || cycle.Cycle == "" || cycle.Attempt == "" || cycle.Baseline == "" || cycle.Content == "" {
		t.Fatalf("red = %+v, want verified red with content identities", cycle)
	}
	if got := gitIn(t, f.ws.Dir, "rev-parse", "HEAD"); got != head {
		t.Fatalf("HEAD = %s, want %s", got, head)
	}
	if got := gitIn(t, f.ws.Dir, "write-tree"); got != index {
		t.Fatalf("index = %s, want %s", got, index)
	}
	if got := gitIn(t, f.ws.Dir, "for-each-ref", "refs/istari/recovery/"); got != "" {
		t.Fatalf("recovery refs = %s, want none", got)
	}
	started, ended := f.events(t, runner.EventCheckStarted), f.events(t, runner.EventCheckEnded)
	if len(started) != 2 || len(ended) != 2 {
		t.Fatalf("check events = %d started, %d ended, want two each", len(started), len(ended))
	}
	for _, event := range append(started, ended...) {
		var payload map[string]any
		if err := json.Unmarshal(event.Payload, &payload); err != nil {
			t.Fatal(err)
		}
		if payload["cycle"] != cycle.Cycle || payload["attempt"] != cycle.Attempt || payload["content"] == "" {
			t.Fatalf("check event identity = %v, want cycle and tested content", payload)
		}
	}
}

func TestRecoveryChecksCannotUseContentChangedByAnEarlierCheck(t *testing.T) {
	t.Parallel()
	f := newCheckpointsWith(t, "[checks]\nverify_red = false\ntypecheck = 'printf changed > src.txt'\ntest = 'read value < src.txt; test \"$value\" = changed'\n")
	for range 2 {
		saved := f.checkpoint(t, "save recovery; continue")
		if !saved.Red || saved.Checks["typecheck"] != "error" || saved.Checks["test"] != "red" {
			t.Fatalf("checks = %v, want content mutation error and test failure on original content", saved.Checks)
		}
	}
}

func TestBaselineCommandOutputCannotMakeANewTestVerifyRed(t *testing.T) {
	t.Parallel()
	f := newCheckpointsWith(t, "[checks]\ntest = 'if test -f tests/feature.sh; then test ! -f artifact; else touch artifact; fi'\n")
	write(t, filepath.Join(f.ws.Dir, "tests", "feature.sh"), "exit 0\n")
	red, err := runner.NewCycles(f.cp).Red(ctx, f.run)
	if err != nil || red.Result != "not_red" {
		t.Fatalf("red = %+v, %v, want not_red with baseline output removed", red, err)
	}
}

func TestReplacingAQuotedExecutableInvalidatesCycleEvidence(t *testing.T) {
	t.Parallel()
	tool := filepath.Join(t.TempDir(), "quoted checker")
	write(t, tool, "#!/bin/sh\nexit 0\n")
	if err := os.Chmod(tool, 0o755); err != nil {
		t.Fatal(err)
	}
	f := newCheckpointsWith(t, "[checks]\nverify_red = false\ntest = \"'"+tool+"' {files}\"\n")
	write(t, filepath.Join(f.ws.Dir, "tests", "feature.sh"), "exit 0\n")
	service := runner.NewCycles(f.cp)
	red, err := service.Red(ctx, f.run)
	if err != nil {
		t.Fatal(err)
	}
	if green, err := service.Green(ctx, f.run, red.Cycle); err != nil || green.Result != "accepted_green" {
		t.Fatalf("green = %+v, %v, want accepted_green", green, err)
	}
	write(t, tool, "#!/bin/sh\nexit 1\n")
	if _, err := service.Green(ctx, f.run, red.Cycle); err == nil {
		t.Fatal("green reused evidence after the quoted executable changed")
	}
	if err := service.Require(ctx, f.run, "pull_request"); err == nil {
		t.Fatal("final gate accepted evidence after the quoted executable changed")
	}
}

func TestTheFirstTestCycleChecksBaselineHealthWithoutExistingTests(t *testing.T) {
	t.Parallel()
	for _, command := range []string{"test -s src.txt && sh run-tests.sh {dirs}", "test -s src.txt; for f in {files}; do sh \"$f\" || exit $?; done"} {
		t.Run(command, func(t *testing.T) {
			t.Parallel()
			f := newCheckpointsWith(t, "[checks]\ntest = '"+command+"'\n")
			write(t, filepath.Join(f.ws.Dir, "tests", "feature.sh"), "read value < src.txt\ntest \"$value\" = new\n")
			service := runner.NewCycles(f.cp)
			red, err := service.Red(ctx, f.run)
			if err != nil || red.Result != "verified_red" {
				t.Fatalf("first red = %+v, %v, want verified_red", red, err)
			}
			write(t, filepath.Join(f.ws.Dir, "src.txt"), "new\n")
			green, err := service.Green(ctx, f.run, red.Cycle)
			if err != nil || green.Result != "accepted_green" {
				t.Fatalf("first green = %+v, %v, want accepted_green", green, err)
			}
		})
	}
}

func TestTheSharedEvidenceGateRejectsMissingFailedPartialAndStaleRecordsInBothModes(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"pull_request", "direct"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			f := newCheckpoints(t)
			ref, err := tickets.ParseRef(f.run.Ticket)
			if err != nil {
				t.Fatal(err)
			}
			j := journal.New(nil, f.store, nil)
			required := runner.EvidenceRequirements{Mode: mode, Content: "current-tree", CycleInputs: "trusted-config", Checks: map[string]string{"full": "full-inputs"}}
			if err := runner.RequireEvidence(nil, required); err == nil {
				t.Fatal("missing evidence passed")
			}
			cycle := journal.Entry{Kind: journal.Cycle, Actor: "system", Cycle: &journal.CycleEntry{Version: 1, Ticket: f.run.Ticket, Task: f.run.Task, Cycle: "cycle-1", Attempt: "green-1", Phase: "green", Baseline: "base-tree", Content: "current-tree", Inputs: "trusted-config", Result: "accepted_green", Started: time.Unix(1, 0).UTC(), Ended: time.Unix(2, 0).UTC()}}
			check := journal.Entry{Kind: journal.Check, Actor: "system", Check: &journal.CheckEntry{Version: 1, Ticket: f.run.Ticket, Task: f.run.Task, Attempt: "check-1", Phase: "pr", Baseline: "base-tree", Content: "current-tree", Name: "full", Command: "true", Expanded: "true", Inputs: "full-inputs", Result: "red", Started: time.Unix(1, 0).UTC(), Ended: time.Unix(2, 0).UTC()}}
			if err := j.Append(ctx, ref, cycle); err != nil {
				t.Fatal(err)
			}
			for _, result := range []string{"red", "incomplete", "green"} {
				check.Check.Attempt = "check-" + result
				check.Check.Result = result
				if result == "incomplete" {
					check.Check.Ended = time.Time{}
				} else {
					check.Check.Ended = time.Unix(2, 0).UTC()
				}
				if err := j.Append(ctx, ref, check); err != nil {
					t.Fatal(err)
				}
				entries, err := j.Stored(ctx, ref)
				if err != nil {
					t.Fatal(err)
				}
				if err := runner.RequireEvidence(entries, required); (err == nil) != (result == "green") {
					t.Fatalf("gate for %s = %v, want success only for green", result, err)
				}
				if result == "green" {
					required.Content = "changed-tree"
					if err := runner.RequireEvidence(entries, required); err == nil {
						t.Fatal("stale content passed")
					}
					required.Content = "current-tree"
					required.Checks["full"] = "changed-command-inputs"
					if err := runner.RequireEvidence(entries, required); err == nil {
						t.Fatal("stale command inputs passed")
					}
				}
			}
		})
	}
}

func TestGreenReusesOnlySuccessfulChecksForIdenticalContent(t *testing.T) {
	t.Parallel()
	count := filepath.Join(t.TempDir(), "executions")
	f := newCheckpointsWith(t, "[checks]\ntest = \"echo run >> '"+count+"'; sh run-tests.sh\"\nverify_red = false\n")
	f.run.Task = "task-1"
	write(t, filepath.Join(f.ws.Dir, "tests", "feature.sh"), "exit 0\n")
	service := runner.NewCycles(f.cp)
	red, err := service.Red(ctx, f.run)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		green, err := service.Green(ctx, f.run, red.Cycle)
		if err != nil || green.Result != "accepted_green" {
			t.Fatalf("green = %+v, %v, want accepted_green", green, err)
		}
	}
	gitIn(t, f.ws.Dir, "add", ".")
	gitIn(t, f.ws.Dir, "commit", "-q", "-m", "logical commit")
	if _, err := service.Green(ctx, f.run, red.Cycle); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(count)
	if err != nil || string(data) != "run\n" {
		t.Fatalf("executions = %q, %v, want one", data, err)
	}
	write(t, filepath.Join(f.ws.Dir, "src.txt"), "different implementation\n")
	if _, err := service.Green(ctx, f.run, red.Cycle); err != nil {
		t.Fatal(err)
	}
	data, err = os.ReadFile(count)
	if err != nil || string(data) != "run\nrun\n" {
		t.Fatalf("executions after implementation change = %q, %v, want two", data, err)
	}
}

func TestRedChecksExistingBaselineFilesAndKeepsDeletedAndQuotedTestPaths(t *testing.T) {
	t.Parallel()
	f := newCheckpointsWith(t, "[checks]\ntest = 'for f in {files}; do sh \"$f\" || exit $?; done'\n")
	seed := filepath.Join(f.root, "seed")
	write(t, filepath.Join(seed, "tests", "baseline.sh"), "exit 0\n")
	gitIn(t, seed, "add", ".")
	gitIn(t, seed, "commit", "-q", "-m", "baseline test")
	gitIn(t, seed, "push", "-q", "origin", "main")
	gitIn(t, f.ws.Dir, "fetch", "-q", "origin")
	gitIn(t, f.ws.Dir, "merge", "--ff-only", "origin/main")
	if err := os.Remove(filepath.Join(f.ws.Dir, "tests", "baseline.sh")); err != nil {
		t.Fatal(err)
	}
	path := "tests/новый 'feature'.sh"
	write(t, filepath.Join(f.ws.Dir, path), "echo expected-failure\nexit 1\n")
	red, err := runner.NewCycles(f.cp).Red(ctx, f.run)
	if err != nil || red.Result != "verified_red" {
		t.Fatalf("red = %+v, %v, want verified_red", red, err)
	}
	if len(red.Tests) != 2 || red.Tests[0].Path != "tests/baseline.sh" || red.Tests[0].Status != "deleted" || red.Tests[1].Path != path {
		t.Fatalf("selected tests = %+v, want the deletion and exact quoted path", red.Tests)
	}
}

func TestGreenRejectsChangedTestsAndPreservesFailedAttempts(t *testing.T) {
	t.Parallel()
	f := newCheckpoints(t)
	f.run.Task = "task-1"
	service := runner.NewCycles(f.cp)
	path := filepath.Join(f.ws.Dir, "tests", "feature.sh")
	write(t, path, "test \"$(cat src.txt)\" = new || { echo implementation-missing; exit 1; }\n")
	red, err := service.Red(ctx, f.run)
	if err != nil {
		t.Fatal(err)
	}
	failed, err := service.Green(ctx, f.run, red.Cycle)
	if err != nil || failed.Result != "failed_green" {
		t.Fatalf("green = %+v, %v, want failed_green", failed, err)
	}
	write(t, path, "exit 0\n")
	if _, err := service.Green(ctx, f.run, red.Cycle); err == nil {
		t.Fatal("green accepted tests that changed after red")
	}
	write(t, path, "test \"$(cat src.txt)\" = new || { echo implementation-missing; exit 1; }\n")
	write(t, filepath.Join(f.ws.Dir, "src.txt"), "new\n")
	f.run.Task = "task-2" // a rework task can continue durable evidence for its ticket
	if green, err := service.Green(ctx, f.run, red.Cycle); err != nil || green.Result != "accepted_green" {
		t.Fatalf("green retry = %+v, %v, want accepted_green", green, err)
	}
	ref, err := tickets.ParseRef(f.run.Ticket)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := journal.New(nil, f.store, nil).Stored(ctx, ref)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, entry := range entries {
		if entry.Cycle != nil && entry.Cycle.Attempt == failed.Attempt && entry.Cycle.Result == "failed_green" {
			found = true
		}
	}
	if !found {
		t.Fatal("the failed green attempt was removed")
	}
}

func TestRecoveryReusesMatchingEvidenceWithoutAdvancingTheCycleBaseline(t *testing.T) {
	t.Parallel()
	count := filepath.Join(t.TempDir(), "executions")
	f := newCheckpointsWith(t, "[checks]\ntest = \"echo run >> '"+count+"'; sh run-tests.sh\"\nverify_red = false\n")
	write(t, filepath.Join(f.ws.Dir, "tests", "feature.sh"), "exit 0\n")
	service := runner.NewCycles(f.cp)
	red, err := service.Red(ctx, f.run)
	if err != nil {
		t.Fatal(err)
	}
	green, err := service.Green(ctx, f.run, red.Cycle)
	if err != nil || green.Result != "accepted_green" {
		t.Fatalf("green = %+v, %v", green, err)
	}
	for range 2 {
		cp := f.checkpoint(t, "save recovery; continue")
		if cp.Red || cp.Checks["test"] != "green" || cp.Content != green.Content {
			t.Fatalf("checkpoint = %+v, want matching successful evidence", cp)
		}
	}
	data, err := os.ReadFile(count)
	if err != nil || string(data) != "run\n" {
		t.Fatalf("executions = %q, %v, want one", data, err)
	}
}

func TestChangedTrustedConfigurationInvalidatesCycleAndRecoveryEvidence(t *testing.T) {
	t.Parallel()
	f := newCheckpoints(t)
	service := runner.NewCycles(f.cp)
	write(t, filepath.Join(f.ws.Dir, "tests", "feature.sh"), "read value < src.txt\ntest \"$value\" = new\n")
	red, err := service.Red(ctx, f.run)
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(f.ws.Dir, "src.txt"), "new\n")
	if green, err := service.Green(ctx, f.run, red.Cycle); err != nil || green.Result != "accepted_green" {
		t.Fatalf("green = %+v, %v", green, err)
	}
	seed := filepath.Join(f.root, "seed")
	write(t, filepath.Join(seed, ".istari", "pipeline.toml"), pipelineFile+"format = 'true'\n")
	gitIn(t, seed, "add", ".")
	gitIn(t, seed, "commit", "-q", "-m", "trusted configuration changed")
	gitIn(t, seed, "push", "-q", "origin", "main")
	gitIn(t, f.ws.Dir, "fetch", "-q", "origin")
	if _, err := service.Green(ctx, f.run, red.Cycle); err == nil {
		t.Fatal("green reused red with changed trusted configuration")
	}
	checkpoint := f.checkpoint(t, "Recovery after configuration change; continue")
	if checkpoint.Checks["verify_red"] != "green" || checkpoint.Checks["format"] != "green" {
		t.Fatalf("checkpoint checks = %v, want fresh compatibility checks", checkpoint.Checks)
	}
}

func TestCancelledGreenRetainsItsOutputAndMatchedCheckEnd(t *testing.T) {
	t.Parallel()
	f := newCheckpoints(t)
	marker := filepath.Join(t.TempDir(), "started")
	write(t, filepath.Join(f.ws.Dir, "tests", "feature.sh"), "read value < src.txt\nif [ \"$value\" = new ]; then echo green-started; printf started > '"+marker+"'; while :; do :; done; fi\necho implementation-missing\nexit 1\n")
	service := runner.NewCycles(f.cp)
	red, err := service.Red(ctx, f.run)
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(f.ws.Dir, "src.txt"), "new\n")
	limited, cancel := context.WithCancel(ctx)
	type result struct {
		cycle *journal.CycleEntry
		err   error
	}
	completed := make(chan result, 1)
	var wg sync.WaitGroup
	wg.Go(func() {
		cycle, err := service.Green(limited, f.run, red.Cycle)
		completed <- result{cycle, err}
	})
	defer wg.Wait()
	defer cancel()
	deadline := time.NewTimer(20 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for {
		if _, err := os.Stat(marker); err == nil {
			break
		}
		select {
		case <-deadline.C:
			t.Fatal("green check did not start its process")
		case <-tick.C:
		}
	}
	cancel()
	got := <-completed
	if got.err != nil || got.cycle.Result == "accepted_green" {
		t.Fatalf("cancelled green = %+v, %v, want a retained failure", got.cycle, got.err)
	}
	ended := false
	for _, event := range f.events(t, runner.EventCheckEnded) {
		var payload runner.CheckEvent
		if err := json.Unmarshal(event.Payload, &payload); err != nil {
			t.Fatal(err)
		}
		if payload.Attempt == got.cycle.Attempt && payload.Phase == "green" && payload.Result == "error" {
			ended = true
		}
	}
	if !ended {
		t.Fatal("cancelled check has no matched end event")
	}
	ref, err := tickets.ParseRef(f.run.Ticket)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := journal.New(nil, f.store, nil).Stored(ctx, ref)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if check := entry.Check; check != nil && check.Attempt == got.cycle.Attempt && !check.Ended.IsZero() && strings.Contains(check.Output, "green-started") {
			return
		}
	}
	t.Fatal("cancelled check output was not retained")
}

func TestThreeCyclesUseEachPreviousGreenWithUnchangedHEADAcrossRestart(t *testing.T) {
	t.Parallel()
	f := newCheckpoints(t)
	f.run.Task = "task-1"
	head := gitIn(t, f.ws.Dir, "rev-parse", "HEAD")
	index := gitIn(t, f.ws.Dir, "write-tree")
	remote := gitIn(t, f.ws.Dir, "ls-remote", "origin", "refs/heads/"+f.ws.Branch)
	saved := f.checkpoint(t, "Recovery baseline; start the cycles")
	service := runner.NewCycles(f.cp)
	var previous string
	for i, value := range []string{"one", "old", "two"} {
		write(t, filepath.Join(f.ws.Dir, "tests", "feature.sh"), "test \"$(cat src.txt)\" = "+value+" || { echo expected-"+value+"; exit 1; }\n")
		red, err := service.Red(ctx, f.run)
		if err != nil || red.Result != "verified_red" {
			t.Fatalf("cycle %d red = %+v, %v, want verified_red", i+1, red, err)
		}
		if previous != "" && red.Baseline != previous {
			t.Fatalf("baseline = %s, want previous green %s", red.Baseline, previous)
		}
		if i == 1 {
			if err := f.store.Close(); err != nil {
				t.Fatal(err)
			}
			reopened, err := store.Open(filepath.Join(f.storeDir, "istari.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := reopened.Close(); err != nil {
					t.Error(err)
				}
			})
			f.store = reopened
			spaces := runner.NewWorkspaces(reopened, runner.WorkspaceOptions{DataDir: f.data, Server: "file://" + filepath.Join(f.root, "remotes")})
			service = runner.NewCycles(runner.NewCheckpoints(spaces, journal.New(nil, reopened, nil), nil, "serialize"))
		}
		write(t, filepath.Join(f.ws.Dir, "src.txt"), value+"\n")
		green, err := service.Green(ctx, f.run, red.Cycle)
		if err != nil || green.Result != "accepted_green" {
			t.Fatalf("cycle %d green = %+v, %v, want accepted_green", i+1, green, err)
		}
		previous = green.Content
	}
	if got := gitIn(t, f.ws.Dir, "rev-parse", "HEAD"); got != head {
		t.Fatalf("HEAD = %s, want %s", got, head)
	}
	if got := gitIn(t, f.ws.Dir, "write-tree"); got != index {
		t.Fatalf("index = %s, want %s", got, index)
	}
	ref, err := tickets.ParseRef(f.run.Ticket)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := journal.New(nil, f.store, nil).Stored(ctx, ref)
	if err != nil {
		t.Fatal(err)
	}
	if got := gitIn(t, f.ws.Dir, "ls-remote", "origin", "refs/heads/"+f.ws.Branch); got != remote {
		t.Fatalf("remote branch = %s, want unchanged %s", got, remote)
	}
	greens, failures, checkpoints := 0, 0, 0
	for _, entry := range entries {
		if entry.Checkpoint != nil {
			checkpoints++
			if entry.Checkpoint.Snapshot != saved.Snapshot {
				t.Fatal("a cycle saved a new recovery checkpoint")
			}
		}
		if entry.Cycle != nil && entry.Cycle.Result == "accepted_green" {
			greens++
		}
		if entry.Check != nil && entry.Check.Result == "red" && strings.Contains(entry.Check.Output, "expected-") {
			failures++
		}
	}
	if greens != 3 || failures != 3 || checkpoints != 1 {
		t.Fatalf("green cycles = %d, failed outputs = %d, checkpoints = %d, want 3, 3, 1", greens, failures, checkpoints)
	}
}
