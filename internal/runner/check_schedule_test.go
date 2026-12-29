package runner_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/sbraznikov/istari/internal/pipeline"
	"github.com/sbraznikov/istari/internal/runner"
)

func TestCanceledChecksStopTheirChildProcessesAndEmitTerminalEvents(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"failure", "cancel", "early exit"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			config := "[checks]\nconcurrency = 2\nverify_red = false\na = {run = 'sleep 100 & echo $! > " + dir + "/child; wait', at = ['checkpoint'], exclusive = false}\n"
			if mode == "early exit" {
				// The child must be stopped even when it does not hold output pipes open.
				config = strings.Replace(config, "sleep 100 &", "sleep 100 >/dev/null 2>&1 &", 1)
				config = strings.Replace(config, "; wait", "; exit 1", 1)
			}
			if mode == "failure" {
				config += "b = {run = 'while ! test -f " + dir + "/child; do sleep 0.01; done; exit 1', at = ['checkpoint'], exclusive = false}\n"
			}
			f := newCheckpointsWith(t, config)
			bounded, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			done := make(chan error, 1)
			var checks sync.WaitGroup
			defer checks.Wait()
			checks.Go(func() {
				_, err := f.cp.Make(bounded, f.run, "Cancel checks")
				done <- err
			})
			waitForCheckFile(t, bounded, filepath.Join(dir, "child"))
			if mode == "cancel" {
				cancel()
			}
			if err := <-done; err != nil && mode == "failure" {
				t.Fatal(err)
			}
			status := "canceled"
			if mode == "early exit" {
				status = "red"
			}
			if events := f.checkEvents(t, "r_1"); !strings.Contains(events, "check.ended a checkpoint "+status) {
				t.Fatalf("events = %s, want %s terminal event", events, status)
			}
			data, err := os.ReadFile(filepath.Join(dir, "child"))
			if err != nil {
				t.Fatal(err)
			}
			pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
			if err != nil {
				t.Fatal(err)
			}
			deadline := time.After(5 * time.Second)
			ticker := time.NewTicker(5 * time.Millisecond)
			defer ticker.Stop()
			for syscall.Kill(pid, 0) == nil {
				select {
				case <-deadline:
					t.Fatalf("child %d still runs after cancellation", pid)
				case <-ticker.C:
				}
			}
		})
	}
}

func TestReproduciblePRChecksReuseOnlyIdenticalInputs(t *testing.T) {
	// Not parallel: sets PATH for the external Go tool fixture.
	bin := t.TempDir()
	log := filepath.Join(t.TempDir(), "runs")
	tool := "#!/bin/sh\ncase $1 in version) echo fixture-toolchain; exit 0;; env) echo '{\"CGO_ENABLED\":\"0\"}'; exit 0;; esac\necho run >> " + log + "\n"
	if err := os.WriteFile(filepath.Join(bin, "go"), []byte(tool), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	f, _, prs := prFixture(t, "[checks]\nverify_red = false\nfull = {run = 'go test ./...', exclusive = false, reuse = true}\n")
	const module = "module fixture\n\ngo 1.25\n"
	write(t, filepath.Join(f.ws.Dir, "go.mod"), module)
	open := func(want int) {
		t.Helper()
		if _, err := prs.Open(ctx, f.run, "Reuse", description); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(log)
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Count(string(data), "run\n"); got != want {
			t.Fatalf("invocations = %d, want %d", got, want)
		}
	}
	open(1)
	open(1)
	write(t, filepath.Join(f.ws.Dir, "src.txt"), "changed\n")
	open(2)
	t.Setenv("CHECK_REUSE_INPUT", "changed")
	open(3)
	if err := os.WriteFile(filepath.Join(bin, "go"), []byte(tool+"# new toolchain\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	open(4)
	write(t, filepath.Join(f.ws.Dir, "go.mod"), "module fixture\nrequire example.com/dependency v1.0.0\n")
	open(5)
	open(6) // External dependencies are uncertain, even when source is unchanged.
	write(t, filepath.Join(f.ws.Dir, "go.mod"), module)
	open(6) // Identical dependency-free content can use the earlier result.
	seed := filepath.Join(f.root, "seed")
	gitIn(t, seed, "commit", "--allow-empty", "-qm", "New proposal base")
	gitIn(t, seed, "push", "-q", "origin", "main")
	gitIn(t, f.ws.Dir, "fetch", "origin")
	gitIn(t, f.ws.Dir, "merge", "--no-edit", "origin/main")
	open(7) // The base changed while source contents stayed identical.
	open(7)
	f, _, prs = prFixture(t, "[checks]\nverify_red = false\nfull = {run = 'go test -overlay=external.json ./...', exclusive = false, reuse = true}\n")
	write(t, filepath.Join(f.ws.Dir, "go.mod"), module)
	open(8)
	open(9) // Unknown flags can name external inputs and must never reuse.
}

func TestIndependentChecksOverlapWithinTheLimitAndExclusiveChecksWait(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	config := "[checks]\nconcurrency = 2\nverify_red = false\n"
	for _, name := range []string{"a", "b", "c"} {
		command := "touch " + dir + "/" + name + ".started " + dir + "/" + name + ".active; while ! test -f " + dir + "/release; do sleep 0.01; done; rm " + dir + "/" + name + ".active"
		config += name + " = {run = '" + command + "', exclusive = false, at = ['checkpoint']}\n"
	}
	config += "z = {run = 'test -f " + dir + "/c.started && test ! -f " + dir + "/a.active && test ! -f " + dir + "/b.active && test ! -f " + dir + "/c.active', at = ['checkpoint']}\n"
	f := newCheckpointsWith(t, config)
	bounded, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	done := make(chan error, 1)
	var checks sync.WaitGroup
	defer checks.Wait()
	checks.Go(func() {
		entry, err := f.cp.Make(bounded, f.run, "Overlap")
		if err == nil && entry.Checkpoint.Red {
			err = fmt.Errorf("overlap checks = %v, want green", entry.Checkpoint.Checks)
		}
		done <- err
	})
	defer func() {
		if t.Failed() {
			cancel()
		}
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	for _, name := range []string{"a", "b"} {
		waitForCheckFile(t, bounded, filepath.Join(dir, name+".started"))
	}
	if _, err := os.Stat(filepath.Join(dir, "c.started")); !os.IsNotExist(err) {
		t.Fatalf("third check started before a slot was free: %v", err)
	}
	write(t, filepath.Join(dir, "release"), "release")
}

func waitForCheckFile(t *testing.T, ctx context.Context, path string) {
	t.Helper()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		if _, err := os.Stat(path); err == nil {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("check did not create %s: %v", path, ctx.Err())
		case <-ticker.C:
		}
	}
}

func TestFailedPrerequisitesSkipDependentChecksAtCheckpoint(t *testing.T) {
	t.Parallel()
	log := filepath.Join(t.TempDir(), "expensive")
	f := newCheckpointsWith(t, "[checks]\ntest = 'exit 1'\nverify_red = false\nexpensive = {run = 'echo started > "+log+"', at = ['checkpoint'], needs = ['test']}\n")
	c := f.checkpoint(t, "Fail fast")
	if c.Checks["test"] != "red" || c.Checks["expensive"] != "skipped" || !c.Red {
		t.Fatalf("checks = %v, red = %v, want failed prerequisite and skipped dependent", c.Checks, c.Red)
	}
	if _, err := os.Stat(log); !os.IsNotExist(err) {
		t.Fatalf("dependent command started: %v", err)
	}
}

func TestANoTestCheckpointCanProceedToRequiredFinalVerification(t *testing.T) {
	t.Parallel()
	f, _, prs := prFixture(t, "[checks]\nverify_red = false\ntest = 'true {dirs}'\nfull = 'true'\n")
	write(t, filepath.Join(f.ws.Dir, "notes.md"), "Documentation only.\n")
	c := f.checkpoint(t, "Documentation")
	if c.Red || c.Checks["test"] != "skipped" {
		t.Fatalf("checkpoint = %+v, want skipped test without a failure", c)
	}
	if _, err := prs.Open(ctx, f.run, "Documentation", description); err != nil {
		t.Fatal(err)
	}
}

func TestCheckpointDirectoryChecksIncludeChangedGoPackagesWithoutNewTests(t *testing.T) {
	t.Parallel()
	log := filepath.Join(t.TempDir(), "directories")
	f := newCheckpointsWith(t, "[checks]\nverify_red = false\ntest = 'echo {dirs} > "+log+"'\n")
	write(t, filepath.Join(f.ws.Dir, "feature", "feature.go"), "package feature\n")
	write(t, filepath.Join(f.ws.Dir, "feature", "remaining.go"), "package feature\n")
	c := f.checkpoint(t, "Production code")
	data, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	if c.Checks["test"] != "green" || strings.TrimSpace(string(data)) != "./feature" {
		t.Fatalf("checks = %v, selection = %q, want ./feature", c.Checks, data)
	}
	if err := os.Remove(filepath.Join(f.ws.Dir, "feature", "feature.go")); err != nil {
		t.Fatal(err)
	}
	if c := f.checkpoint(t, "Delete production code"); c.Checks["test"] != "green" {
		t.Fatalf("checks after deletion = %v, want the affected package checked", c.Checks)
	}
}

func TestCheckpointDirectoryChecksIncludeBothPackagesOfARename(t *testing.T) {
	t.Parallel()
	log := filepath.Join(t.TempDir(), "directories")
	f := newCheckpointsWith(t, "[checks]\nverify_red = false\ntest = 'echo {dirs} > "+log+"'\n")
	write(t, filepath.Join(f.ws.Dir, "a", "move.go"), "package example\nfunc Value() int { return 42 }\n")
	write(t, filepath.Join(f.ws.Dir, "a", "remaining.go"), "package example\n")
	write(t, filepath.Join(f.ws.Dir, "b", "remaining.go"), "package example\n")
	f.checkpoint(t, "Initial packages")
	if err := os.Rename(filepath.Join(f.ws.Dir, "a", "move.go"), filepath.Join(f.ws.Dir, "b", "move.go")); err != nil {
		t.Fatal(err)
	}
	c := f.checkpoint(t, "Move production code")
	data, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	if c.Checks["test"] != "green" || strings.TrimSpace(string(data)) != "./a ./b" {
		t.Fatalf("checks = %v, selection = %q, want ./a ./b", c.Checks, data)
	}
}

func TestPRChecksSelectTestsAcrossSnapshotsAndAMainMerge(t *testing.T) {
	t.Parallel()
	log := filepath.Join(t.TempDir(), "selection")
	f, _, prs := prFixture(t, "[checks]\nverify_red = false\ntest = 'true'\nfull = 'true'\nselected = {run = 'echo {base} {files} >> "+log+"', at = ['pr']}\n")
	write(t, filepath.Join(f.ws.Dir, "tests", "first.sh"), "true\n")
	write(t, filepath.Join(f.ws.Dir, "tests", "rename.sh"), "true\n")
	write(t, filepath.Join(f.ws.Dir, "tests", "removed.sh"), "true\n")
	f.checkpoint(t, "First step")
	gitIn(t, f.ws.Dir, "add", ".")
	gitIn(t, f.ws.Dir, "commit", "-qm", "first")
	seed := filepath.Join(f.root, "seed")
	write(t, filepath.Join(seed, "main.txt"), "main moved\n")
	write(t, filepath.Join(seed, "tests", "unchanged.sh"), "true\n")
	gitIn(t, seed, "add", ".")
	gitIn(t, seed, "commit", "-qm", "main")
	gitIn(t, seed, "push", "-q", "origin", "main")
	gitIn(t, f.ws.Dir, "fetch", "origin")
	gitIn(t, f.ws.Dir, "merge", "--no-edit", "origin/main")
	gitIn(t, f.ws.Dir, "mv", "tests/rename.sh", "tests/moved.sh")
	if err := os.Remove(filepath.Join(f.ws.Dir, "tests", "removed.sh")); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(f.ws.Dir, "tests", "last.sh"), "true\n")
	f.checkpoint(t, "Last step")
	if _, err := prs.Open(ctx, f.run, "Full change", description); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	selection := string(data)
	if !strings.Contains(selection, "tests/first.sh") || !strings.Contains(selection, "tests/last.sh") || !strings.Contains(selection, "tests/moved.sh") || strings.Contains(selection, "removed.sh") || strings.Contains(selection, "unchanged.sh") || strings.Contains(selection, "{base}") {
		t.Fatalf("selection = %q, want both steps and a resolved base", selection)
	}
}

func TestThreeStepsMeasureTheProjectCheckSchedule(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile("../../.istari/pipeline.toml")
	if err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(t.TempDir(), "commands")
	config := string(data)
	// External tools log their arguments. The test command checks real slice behaviour.
	for _, command := range []string{"go vet ./...", "go test -short {dirs}", "go test ./...", "go test -race ./...", "go mod tidy -diff", "golangci-lint run ./...", "sh scripts/flaky.sh --base {base} {files}", "test -z \\\"$(gofmt -l .)\\\""} {
		replacement := "echo '" + command + "' >> " + log
		if strings.HasPrefix(command, "go test -short") {
			replacement += "; sh run-tests.sh"
		}
		config = strings.ReplaceAll(config, command, replacement)
	}
	f, _, prs := prFixture(t, config)
	started := time.Now()
	for step := 1; step <= 3; step++ {
		write(t, filepath.Join(f.ws.Dir, "src.txt"), fmt.Sprintf("step%d\n", step))
		write(t, filepath.Join(f.ws.Dir, "tests", fmt.Sprintf("step%d.sh", step)), fmt.Sprintf("grep -q step%d src.txt\n", step))
		// Each new implementation also satisfies all earlier tests.
		write(t, filepath.Join(f.ws.Dir, "src.txt"), "step1\nstep2\nstep3\n"[:step*6])
		c := f.checkpoint(t, fmt.Sprintf("Step %d", step))
		t.Logf("step=%d checks=%v files=%v elapsed=%s", step, c.Checks, c.Files, time.Since(started))
		if c.Red {
			t.Fatalf("step %d: checks=%v notes=%v", step, c.Checks, c.Notes)
		}
		for _, name := range []string{"full", "typecheck", "lint", "race", "flaky", "tidy"} {
			if result := c.Checks[name]; result != "" && result != "unknown" {
				t.Errorf("checkpoint step %d ran %s: %s", step, name, result)
			}
		}
	}
	if _, err := prs.Open(ctx, f.run, "Three steps", description); err != nil {
		t.Fatal(err)
	}
	commands, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("commands (%d), elapsed=%s:\n%s", len(strings.Split(strings.TrimSpace(string(commands)), "\n")), time.Since(started), commands)
}

func TestOnlyTheTimedOutCommandRepeatsOnUnchangedSource(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	config := "[checks]\nverify_red=false\nfast={run='echo fast >> " + dir + "/log', at=['pr']}\nfull={run='echo full >> " + dir + "/log; if ! test -f " + dir + "/once; then touch " + dir + "/once; sleep 60; fi', needs=['fast'], retry_timeout='1s'}\n"
	f, _, prs := prFixture(t, config)
	if _, err := prs.Open(ctx, f.run, "Retry", description); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(dir + "/log")
	if err != nil || string(data) != "fast\nfull\nfull\n" {
		t.Fatalf("checks = %q, %v, want fast once and full twice", data, err)
	}
}

func TestTheProjectRejectsFastFailuresBeforeExpensiveChecks(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile("../../.istari/pipeline.toml")
	if err != nil {
		t.Fatal(err)
	}
	for _, failure := range []string{"none", "lint", "tidy"} {
		t.Run(failure, func(t *testing.T) {
			log := filepath.Join(t.TempDir(), "calls")
			for _, order := range []string{"previous", "current"} {
				config := "[checks]\nverify_red=false\n"
				p, err := pipeline.Parse(data)
				if err != nil {
					t.Fatal(err)
				}
				for _, check := range p.Checks.Plan(pipeline.AtPR) {
					needs := check.Needs
					if order == "previous" {
						switch check.Name {
						case "typecheck", "lint", "tidy":
							needs = []string{"full"}
						case "full":
							needs = []string{"format"}
						}
					}
					command := "echo " + check.Name + " >> " + log + "; test " + check.Name + " != " + failure
					if check.Name == "full" {
						command = "sleep 0.1; " + command
					}
					deps, err := json.Marshal(append([]string{}, needs...))
					if err != nil {
						t.Fatal(err)
					}
					config += fmt.Sprintf("%s={run=%q, at=['pr'], needs=%s}\n", check.Name, command, deps)
				}
				f, _, prs := prFixture(t, config)
				start := time.Now()
				_, err = prs.Open(ctx, f.run, "Schedule", description)
				if (err == nil) != (failure == "none") {
					t.Fatalf("failure=%s: %v", failure, err)
				}
				calls, err := os.ReadFile(log)
				if err != nil {
					t.Fatal(err)
				}
				t.Logf("%s failure=%s elapsed=%v commands=%v", order, failure, time.Since(start), strings.Fields(string(calls)))
				if strings.Contains(string(calls), "full") != (failure == "none" || order == "previous") {
					t.Fatalf("unexpected full suite for %s: %s", order, calls)
				}
				if err := os.Remove(log); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestADeadlineCannotRepeatChecksAfterASourceChange(t *testing.T) {
	t.Parallel()
	log := filepath.Join(t.TempDir(), "calls")
	config := "[checks]\nverify_red=false\nprobe={run='echo call >> " + log + "; echo changed >> src.txt; sleep 60', at=['pr'], retry_timeout='1s'}\n"
	f, _, prs := prFixture(t, config)
	if _, err := prs.Open(ctx, f.run, "Retry", description); err == nil {
		t.Fatal("opened PR after a timed out check changed the source")
	}
	calls, err := os.ReadFile(log)
	if err != nil || string(calls) != "call\n" {
		t.Fatalf("calls = %q, %v, want one", calls, err)
	}
}

func TestAFlakyCheckDoesNotBlockAnotherTicketsFormat(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	f := newCheckpointsWith(t, "[checks]\nverify_red=false\nformat={run='touch "+dir+"/format',at=['checkpoint']}\nflaky={run='if test -f slow; then touch "+dir+"/started; while ! test -f "+dir+"/release; do sleep 0.02; done; fi',needs=['format'],at=['checkpoint']}\n")
	tk := f.ticket(t, 22, "Other ticket")
	spaces := runner.NewWorkspaces(f.store, runner.WorkspaceOptions{DataDir: f.data, Server: "file://" + filepath.Join(f.root, "remotes")})
	w, err := spaces.Ensure(ctx, tk)
	if err != nil {
		t.Fatal(err)
	}
	other := f.run
	other.ID = "r_2"
	other.Dir = w.Dir
	other.Ticket = tk.Ref
	write(t, filepath.Join(f.ws.Dir, "slow"), "yes")
	bounded, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	done := make(chan error, 2)
	start := func(run runner.Run) { go func() { _, err := f.cp.Make(bounded, run, "checkpoint"); done <- err }() }
	start(f.run)
	waitForCheckFile(t, bounded, filepath.Join(dir, "started"))
	if err := os.Remove(filepath.Join(dir, "format")); err != nil {
		t.Fatal(err)
	}
	start(other)
	defer func() {
		write(t, filepath.Join(dir, "release"), "yes")
		for range 2 {
			if err := <-done; err != nil {
				t.Error(err)
			}
		}
	}()
	waitForCheckFile(t, bounded, filepath.Join(dir, "format"))
}
