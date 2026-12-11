package claudecode_test

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sbraznikov/istari/internal/exectest"
	"github.com/sbraznikov/istari/internal/harness"
	"github.com/sbraznikov/istari/internal/harness/claudecode"
)

var ctx = context.Background()

// fakeClaude is a stand-in for the claude binary. It records its arguments,
// working directory and environment, then acts by FAKE_MODE: replay a stream
// and exit with FAKE_EXIT, or hang until it is stopped.
const fakeClaude = `#!/bin/sh
out="$FAKE_DIR"
printf '%s\n' "$@" > "$out/args"
pwd > "$out/pwd"
env > "$out/env"
case "$FAKE_MODE" in
stream)
	cat "$FAKE_STREAM"
	exit "${FAKE_EXIT:-0}"
	;;
exit-on-term)
	trap 'echo TERM >> "$out/signals"; exit 143' TERM
	echo ready > "$out/ready"
	while :; do sleep 0.05; done
	;;
ignore-term)
	trap 'echo TERM >> "$out/signals"' TERM
	echo ready > "$out/ready"
	while :; do sleep 0.05; done
	;;
flood)
	i=0
	while [ $i -lt 500 ]; do
		echo '{"type":"assistant","message":{"id":"m'$i'","content":[{"type":"text","text":"x"}]}}'
		i=$((i+1))
	done
	;;
orphan)
	cat "$FAKE_STREAM"
	sleep 30 &
	exit 0
	;;
esac
`

type fake struct {
	bin, dir string
}

func newFake(t *testing.T) fake {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "claude")
	exectest.Write(t, bin, fakeClaude)
	return fake{bin: bin, dir: dir}
}

func (f fake) read(t *testing.T, name string) string {
	t.Helper()
	data, _ := os.ReadFile(filepath.Join(f.dir, name))
	return string(data)
}

func (f fake) spec(t *testing.T, mode string, extra map[string]string) harness.RunSpec {
	t.Helper()
	stream, _ := filepath.Abs("testdata/stream.jsonl")
	env := map[string]string{"FAKE_DIR": f.dir, "FAKE_MODE": mode, "FAKE_STREAM": stream, "ISTARI_TICKET": "gh:acme/web#1"}
	for k, v := range extra {
		env[k] = v
	}
	return harness.RunSpec{
		Workdir:      t.TempDir(),
		Brief:        "Implement gh:acme/web#1.",
		Instructions: "You are the implementer.",
		Env:          env,
		Model:        "claude-opus-5-5",
		Permissions:  harness.Permissions{WriteWorktree: true, Commands: []harness.Command{{Words: "istari"}}},
		MaxBudgetUSD: 5,
	}
}

// startArgs starts the adapter on spec and returns the claude command line.
func (f fake) startArgs(t *testing.T, spec harness.RunSpec) []string {
	t.Helper()
	s, err := claudecode.New(claudecode.Options{Binary: f.bin}).Start(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	collect(t, s)
	if _, err := s.Wait(); err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(f.read(t, "args")), "\n")
}

// TestEachRolesClaudeCommandLineIsTheOneOfSpec73 writes out by hand the
// command line each role had when its profile held Claude Code rules: the
// neutral permission set must give the same line (spec 7.3, Claude Code
// mapping).
func TestEachRolesClaudeCommandLineIsTheOneOfSpec73(t *testing.T) {
	t.Parallel()
	head := []string{"--print", "--output-format", "stream-json", "--verbose", "--append-system-prompt", "You are it.", "--model", "claude-opus-5-5"}
	tail := []string{"--max-budget-usd", "5", "--", "Do it."}
	readOnly := []string{"--permission-mode", "dontAsk", "--allowedTools", "Read", "Grep", "Glob", "Bash(istari *)", "Bash(git log *)", "Bash(git diff *)", "Bash(git show *)"}
	result := []string{"Write(//r/result.yaml)", "Edit(//r/result.yaml)"}
	for role, want := range map[string][]string{
		"refiner":     slices.Concat(readOnly, result),
		"planner":     slices.Concat(readOnly, result),
		"reviewer":    slices.Concat(readOnly, []string{"Bash(git fetch origin main)"}, result),
		"implementer": {"--permission-mode", "acceptEdits", "--allowedTools", "Read", "Edit", "Write", "Grep", "Glob", "Bash(istari *)", "Bash(git *)", "Bash(go test *)"},
	} {
		t.Run(role, func(t *testing.T) {
			t.Parallel()
			f := newFake(t)
			base := f.spec(t, "stream", nil)
			spec := claudecode.DefaultProfiles()[role].Apply(harness.RunSpec{Workdir: base.Workdir, Env: base.Env, Brief: "Do it.", Instructions: "You are it.", MaxBudgetUSD: 5})
			// What the Runner adds: the result file, or the check commands.
			if role == "implementer" {
				spec.Permissions.Commands = append(spec.Permissions.Commands, harness.Command{Words: "go test"})
			} else {
				spec.Permissions.Files = append(spec.Permissions.Files, "/r/result.yaml")
			}
			if got, want := f.startArgs(t, spec), slices.Concat(head, want, tail); !slices.Equal(got, want) {
				t.Errorf("claude command line =\n%q\nwant\n%q", got, want)
			}
		})
	}
}

func TestClaudeCodePassesCheckGuard(t *testing.T) {
	t.Parallel()
	if err := harness.CheckGuard(claudecode.New(claudecode.Options{})); err != nil {
		t.Fatalf("CheckGuard(claudecode) = %v, want nil: the adapter runs the git guard as a hook", err)
	}
}

func TestTheRefusalNoteSaysAChainIsDeniedWholeAndTheResultCommandsStillWork(t *testing.T) {
	t.Parallel()
	var h harness.Harness = claudecode.New(claudecode.Options{})
	n, ok := h.(harness.RefusalNoter)
	if !ok {
		t.Fatal("the adapter gives no refusal note")
	}
	want := "Run each `istari` command on its own, not chained with other commands by `;`, `&&` or `|`: a chain is denied whole when one of its parts is. " +
		"A denied command denies only that command: the others, and the `istari` commands that submit your result and `istari complete` above all, still work."
	if got := n.RefusalNote(); got != want {
		t.Fatalf("RefusalNote() =\n%s\nwant\n%s", got, want)
	}
}

func TestAReadOnlyRunWithNoCommandsMayStillReadTheWorktree(t *testing.T) {
	t.Parallel()
	f := newFake(t)
	spec := f.spec(t, "stream", nil)
	spec.Permissions = harness.Permissions{}
	if args := f.startArgs(t, spec); !containsRun(args, []string{"--permission-mode", "dontAsk", "--allowedTools", "Read", "Grep", "Glob", "--max-budget-usd"}) {
		t.Errorf("arguments %q: want dontAsk and only the reading tools", args)
	}
}

func TestAReadOnlyDirectoryIsAddedAndItsWritesAreDenied(t *testing.T) {
	t.Parallel()
	for _, write := range []bool{false, true} {
		f := newFake(t)
		spec := f.spec(t, "stream", nil)
		spec.Permissions = harness.Permissions{WriteWorktree: write, ReadDirs: []string{"/data/7.repos/acme/api", "/data/7.repos/acme/db"}}
		args := f.startArgs(t, spec)
		for _, w := range [][]string{
			{"--add-dir", "/data/7.repos/acme/api", "/data/7.repos/acme/db"},
			{"--disallowedTools", "Edit(//data/7.repos/acme/api/**)", "Write(//data/7.repos/acme/api/**)", "Edit(//data/7.repos/acme/db/**)", "Write(//data/7.repos/acme/db/**)"},
		} {
			if !containsRun(args, w) {
				t.Errorf("write the worktree %v: arguments %q lack %q", write, args, w)
			}
		}
	}
}

func TestARunWithoutReadOnlyDirectoriesAddsNoneAndDeniesNothing(t *testing.T) {
	t.Parallel()
	f := newFake(t)
	spec := f.spec(t, "stream", nil)
	args := f.startArgs(t, spec)
	if slices.Contains(args, "--add-dir") || slices.Contains(args, "--disallowedTools") {
		t.Errorf("arguments %q: want no --add-dir and no --disallowedTools", args)
	}
}

func collect(t *testing.T, s harness.Session) []harness.Event {
	t.Helper()
	var events []harness.Event
	timeout := time.After(10 * time.Second)
	for {
		select {
		case e, ok := <-s.Events():
			if !ok {
				return events
			}
			events = append(events, e)
		case <-timeout:
			t.Fatal("the event stream did not end")
		}
	}
}

func TestTheAdapterStartsClaudeHeadlessAndYieldsEveryKindOfEventInOrder(t *testing.T) {
	t.Parallel()
	f := newFake(t)
	h := claudecode.New(claudecode.Options{Binary: f.bin})
	spec := f.spec(t, "stream", nil)
	s, err := h.Start(ctx, spec)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	events := collect(t, s)
	var kinds []harness.EventKind
	for _, e := range events {
		kinds = append(kinds, e.Kind)
	}
	want := []harness.EventKind{harness.EventMessage, harness.EventUsage, harness.EventToolCall, harness.EventMessage, harness.EventUsage}
	if !slices.Equal(kinds, want) {
		t.Fatalf("event kinds = %v, want %v", kinds, want)
	}
	if events[0].Text != "I will read the ticket first." || events[3].Text != "The ticket is ready; done." {
		t.Errorf("messages = %q, %q", events[0].Text, events[3].Text)
	}
	var input struct{ Command string }
	if err := json.Unmarshal(events[2].ToolInput, &input); err != nil {
		t.Fatal(err)
	}
	if events[2].Tool != "Bash" || input.Command != "istari ticket show gh:acme/web#1" {
		t.Errorf("tool call = %s %s", events[2].Tool, events[2].ToolInput)
	}
	if s.ID() != "sess-42" {
		t.Errorf("session id = %q, want sess-42", s.ID())
	}

	args := strings.Split(strings.TrimSpace(f.read(t, "args")), "\n")
	for _, w := range [][]string{
		{"--", "Implement gh:acme/web#1."}, // the brief, after --: it may start with a dash
		{"--append-system-prompt", "You are the implementer."},
		{"--output-format", "stream-json"},
		{"--model", "claude-opus-5-5"},
		{"--permission-mode", "acceptEdits"},
		{"--allowedTools", "Read", "Edit", "Write", "Grep", "Glob", "Bash(istari *)"},
		{"--max-budget-usd", "5"},
	} {
		if !containsRun(args, w) {
			t.Errorf("arguments %q lack %q", args, w)
		}
	}
	if !slices.Contains(args, "--print") || args[len(args)-1] != "Implement gh:acme/web#1." {
		t.Errorf("arguments %q: want --print and the brief last", args)
	}
	if !slices.Contains(args, "--verbose") {
		t.Errorf("arguments %q lack --verbose, which stream-json with --print requires", args)
	}
	if got := strings.TrimSpace(f.read(t, "pwd")); !samePath(got, spec.Workdir) {
		t.Errorf("started in %s, want the workdir %s", got, spec.Workdir)
	}
}

func containsRun(args, run []string) bool {
	for i := range args {
		if i+len(run) <= len(args) && slices.Equal(args[i:i+len(run)], run) {
			return true
		}
	}
	return false
}

func samePath(a, b string) bool {
	ra, _ := filepath.EvalSymlinks(a)
	rb, _ := filepath.EvalSymlinks(b)
	return ra == rb
}

func TestUsageIsSummedOncePerMessageAndTheExitCodeIsSurfaced(t *testing.T) {
	t.Parallel()
	want := harness.Usage{InputTokens: 2700, OutputTokens: 65, CacheReadTokens: 800, CacheWriteTokens: 100}
	f := newFake(t)
	h := claudecode.New(claudecode.Options{Binary: f.bin})

	s, err := h.Start(ctx, f.spec(t, "stream", map[string]string{"FAKE_EXIT": "3"}))
	if err != nil {
		t.Fatal(err)
	}
	collect(t, s)
	res, err := s.Wait()
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if res.ExitCode != 3 {
		t.Errorf("exit code = %d, want 3", res.ExitCode)
	}
	withCost := want
	withCost.CostUSD = 0.0421
	if res.Usage != withCost {
		t.Errorf("usage = %+v, want %+v", res.Usage, withCost)
	}

	// Without the final result line (the process died), the totals are the
	// sum over messages, each message counted once although it spans lines,
	// and the cost is the estimate by claude-opus-5-5's prices: 2700 in,
	// 65 out, 800 read, 100 write = $0.0108 + $0.0013 + $0.00016 + $0.0008.
	const estimate = 0.01306
	truncated := filepath.Join(t.TempDir(), "stream.jsonl")
	full, _ := os.ReadFile("testdata/stream.jsonl")
	lines := strings.Split(strings.TrimSpace(string(full)), "\n")
	if err := os.WriteFile(truncated, []byte(strings.Join(lines[:len(lines)-1], "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	s, err = h.Start(ctx, f.spec(t, "stream", map[string]string{"FAKE_STREAM": truncated, "FAKE_EXIT": "1"}))
	if err != nil {
		t.Fatal(err)
	}
	collect(t, s)
	res, _ = s.Wait()
	cost := res.Usage.CostUSD
	res.Usage.CostUSD = 0
	if res.Usage != want || !near(cost, estimate) || res.ExitCode != 1 {
		t.Errorf("without a result line: tokens %+v cost %v exit %d, want %+v cost %v exit 1", res.Usage, cost, res.ExitCode, want, estimate)
	}
}

// writeStream writes lines as a stream file for FAKE_STREAM.
func writeStream(t *testing.T, lines ...string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "stream.jsonl")
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// usageCosts runs the fake on a stream and returns the cost of each usage
// event and the run's result.
func usageCosts(t *testing.T, lines ...string) ([]float64, harness.Result) {
	t.Helper()
	f := newFake(t)
	s, err := claudecode.New(claudecode.Options{Binary: f.bin}).Start(ctx, f.spec(t, "stream", map[string]string{"FAKE_STREAM": writeStream(t, lines...)}))
	if err != nil {
		t.Fatal(err)
	}
	var costs []float64
	for _, e := range collect(t, s) {
		if e.Kind == harness.EventUsage {
			costs = append(costs, e.Usage.CostUSD)
		}
	}
	res, err := s.Wait()
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	return costs, res
}

func near(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func TestUsageEventsCarryACostDuringTheRunBeforeAnyResultLine(t *testing.T) {
	t.Parallel()
	// claude-opus-5-5 at $4 input, $20 output, $0.20 cache read and $8
	// cache write per million tokens:
	// 1000 in + 500 out = $0.004 + $0.010 = $0.014;
	// 10 in + 100 out + 200000 read + 10000 write = $0.00004 + $0.002 + $0.04 + $0.08 = $0.12204.
	costs, res := usageCosts(t,
		`{"type":"assistant","session_id":"s","message":{"id":"m1","model":"claude-opus-5-5","content":[{"type":"text","text":"a"}],"usage":{"input_tokens":1000,"output_tokens":500}}}`,
		`{"type":"assistant","session_id":"s","message":{"id":"m2","model":"claude-opus-5-5","content":[{"type":"text","text":"b"}],"usage":{"input_tokens":10,"output_tokens":100,"cache_read_input_tokens":200000,"cache_creation_input_tokens":10000}}}`,
	)
	if len(costs) != 2 || !near(costs[0], 0.014) || !near(costs[1], 0.12204) {
		t.Fatalf("usage event costs = %v, want [0.014 0.12204]", costs)
	}
	if !near(res.Usage.CostUSD, 0.13604) {
		t.Errorf("without a result line the run cost = %v, want the estimate 0.13604", res.Usage.CostUSD)
	}
}

func TestAModelMissingFromThePriceTableIsPricedAtItsHighestRate(t *testing.T) {
	t.Parallel()
	// The highest rate in the table is claude-opus-5-5's: 1000 in + 500 out
	// = $0.014. A message that names no model is priced the same way.
	costs, _ := usageCosts(t,
		`{"type":"assistant","session_id":"s","message":{"id":"m1","model":"claude-future-9","content":[],"usage":{"input_tokens":1000,"output_tokens":500}}}`,
		`{"type":"assistant","session_id":"s","message":{"id":"m2","content":[],"usage":{"input_tokens":1000,"output_tokens":500}}}`,
	)
	if len(costs) != 2 || !near(costs[0], 0.014) || !near(costs[1], 0.014) {
		t.Fatalf("usage event costs = %v, want [0.014 0.014]", costs)
	}
}

func TestTheResultLinesCostIsTheRunsCostEvenBelowTheEstimate(t *testing.T) {
	t.Parallel()
	// The estimate of the message is $0.12204; Claude Code says $0.05.
	_, res := usageCosts(t,
		`{"type":"assistant","session_id":"s","message":{"id":"m1","model":"claude-opus-5-5","content":[],"usage":{"input_tokens":10,"output_tokens":100,"cache_read_input_tokens":200000,"cache_creation_input_tokens":10000}}}`,
		`{"type":"result","subtype":"success","is_error":false,"session_id":"s","total_cost_usd":0.05,"usage":{"input_tokens":10,"output_tokens":100,"cache_read_input_tokens":200000,"cache_creation_input_tokens":10000}}`,
	)
	if res.Usage.CostUSD != 0.05 {
		t.Fatalf("the run cost = %v, want Claude Code's 0.05", res.Usage.CostUSD)
	}
}

func TestStopSendsSIGTERMThenSIGKILLAfterTheGracePeriod(t *testing.T) {
	t.Parallel()
	f := newFake(t)
	h := claudecode.New(claudecode.Options{Binary: f.bin})

	s, err := h.Start(ctx, f.spec(t, "exit-on-term", nil))
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return f.read(t, "ready") != "" }) // its trap is set
	start := time.Now()
	if err := s.Stop(5 * time.Second); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if took := time.Since(start); took > 3*time.Second {
		t.Errorf("a process that exits on SIGTERM took %s to stop", took)
	}
	if !strings.Contains(f.read(t, "signals"), "TERM") {
		t.Error("the process did not receive SIGTERM")
	}

	f2 := newFake(t)
	h2 := claudecode.New(claudecode.Options{Binary: f2.bin})
	s, err = h2.Start(ctx, f2.spec(t, "ignore-term", nil))
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return f2.read(t, "ready") != "" })
	start = time.Now()
	if err := s.Stop(300 * time.Millisecond); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	took := time.Since(start)
	if took < 300*time.Millisecond || took > 5*time.Second {
		t.Errorf("a process that ignores SIGTERM stopped after %s, want just after the 300ms grace", took)
	}
	if !strings.Contains(f2.read(t, "signals"), "TERM") {
		t.Error("the process did not receive SIGTERM before SIGKILL")
	}
	res, _ := s.Wait()
	if res.ExitCode != -1 {
		t.Errorf("exit code after SIGKILL = %d, want -1 (killed by a signal)", res.ExitCode)
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestTheAgentGetsOnlyItsOwnEnvironment(t *testing.T) {
	// Serial: sets GITHUB_TOKEN with t.Setenv.
	t.Setenv("GITHUB_TOKEN", "daemon-secret")
	f := newFake(t)
	s, err := claudecode.New(claudecode.Options{Binary: f.bin}).Start(ctx, f.spec(t, "stream", nil))
	if err != nil {
		t.Fatal(err)
	}
	collect(t, s)
	if _, err := s.Wait(); err != nil {
		t.Fatal(err)
	}
	env := f.read(t, "env")
	if strings.Contains(env, "daemon-secret") {
		t.Fatal("the daemon's GITHUB_TOKEN reached the agent")
	}
	if !strings.Contains(env, "ISTARI_TICKET=gh:acme/web#1") || !strings.Contains(env, "PATH=") {
		t.Fatalf("the agent's environment lacks its own variables or PATH:\n%s", env)
	}
}

func TestTheAgentFindsTheDaemonsOwnBinaryFirstOnItsPath(t *testing.T) {
	// Serial: sets PATH with t.Setenv. The test binary stands in for the
	// istari binary the daemon runs from; its directory is not on PATH.
	t.Setenv("PATH", "/usr/bin:/bin")
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	f := newFake(t)
	s, err := claudecode.New(claudecode.Options{Binary: f.bin}).Start(ctx, f.spec(t, "stream", nil))
	if err != nil {
		t.Fatal(err)
	}
	collect(t, s)
	if _, err := s.Wait(); err != nil {
		t.Fatal(err)
	}
	want := "PATH=" + filepath.Dir(self) + ":/usr/bin:/bin\n"
	if env := f.read(t, "env"); !strings.Contains("\n"+env, "\n"+want) {
		t.Fatalf("the agent's environment lacks %q:\n%s", want, env)
	}
}

func TestWithoutADaemonPathTheAgentStillFindsTheDaemonsOwnBinary(t *testing.T) {
	// Serial: unsets PATH. The agent's PATH then holds only the test
	// binary's directory, so the fake names env by absolute path and runs
	// in a mode that does nothing else.
	t.Setenv("PATH", "")
	if err := os.Unsetenv("PATH"); err != nil {
		t.Fatal(err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	f := newFake(t)
	script := strings.Replace(fakeClaude, "env > ", "/usr/bin/env > ", 1)
	exectest.Write(t, f.bin, script)
	s, err := claudecode.New(claudecode.Options{Binary: f.bin}).Start(ctx, f.spec(t, "exit", nil))
	if err != nil {
		t.Fatal(err)
	}
	collect(t, s)
	if _, err := s.Wait(); err != nil {
		t.Fatal(err)
	}
	want := "PATH=" + filepath.Dir(self) + "\n"
	if env := f.read(t, "env"); !strings.Contains("\n"+env, "\n"+want) {
		t.Fatalf("the agent's environment lacks %q:\n%s", want, env)
	}
}

func TestSendIsNotSupportedInPrintMode(t *testing.T) {
	t.Parallel()
	f := newFake(t)
	s, err := claudecode.New(claudecode.Options{Binary: f.bin}).Start(ctx, f.spec(t, "stream", nil))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Send("hello"); !errors.Is(err, harness.ErrSendNotSupported) {
		t.Fatalf("Send = %v, want ErrSendNotSupported", err)
	}
	collect(t, s)
	if _, err := s.Wait(); err != nil {
		t.Fatal(err)
	}
}

func TestResumeContinuesTheSession(t *testing.T) {
	t.Parallel()
	f := newFake(t)
	h := claudecode.New(claudecode.Options{Binary: f.bin})
	var r harness.Resumer = h
	s, err := r.Resume(ctx, "sess-42", f.spec(t, "stream", nil))
	if err != nil {
		t.Fatal(err)
	}
	collect(t, s)
	if _, err := s.Wait(); err != nil {
		t.Fatal(err)
	}
	if args := strings.Split(f.read(t, "args"), "\n"); !containsRun(args, []string{"--resume", "sess-42"}) {
		t.Fatalf("arguments %q lack --resume sess-42", args)
	}
}

func TestCheckReportsAMissingBinaryClearly(t *testing.T) {
	t.Parallel()
	h := claudecode.New(claudecode.Options{Binary: filepath.Join(t.TempDir(), "no-such-claude")})
	err := h.Check(ctx)
	if err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("Check = %v, want a not-found message", err)
	}
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	f := newFake(t)
	if err := claudecode.New(claudecode.Options{Binary: f.bin}).Check(ctx); err != nil {
		t.Fatalf("Check with a binary that runs: %v", err)
	}
}

func TestClaudeCodeRunsTheGitGuardSoItsRolesKeepTheirSlots(t *testing.T) {
	t.Parallel()
	f := newFake(t)
	if err := harness.Usable(ctx, claudecode.New(claudecode.Options{Binary: f.bin})); err != nil {
		t.Fatalf("Usable = %v, want nil: Claude Code runs the git guard as a hook", err)
	}
}

func TestACallerThatDoesNotReadEventsCanStillWaitAndStop(t *testing.T) {
	t.Parallel()
	f := newFake(t)
	h := claudecode.New(claudecode.Options{Binary: f.bin})
	s, err := h.Start(ctx, f.spec(t, "flood", nil)) // more events than any buffer
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan harness.Result, 1)
	go func() { res, _ := s.Wait(); done <- res }()
	select {
	case res := <-done:
		if res.ExitCode != 0 {
			t.Fatalf("exit code = %d", res.ExitCode)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Wait hung while nobody read the events")
	}
	if err := s.Stop(time.Second); err != nil { // after the exit: a no-op
		t.Fatalf("Stop after exit: %v", err)
	}
}

func TestABackgroundChildHoldingTheOutputDoesNotHoldTheSession(t *testing.T) {
	t.Parallel()
	f := newFake(t)
	s, err := claudecode.New(claudecode.Options{Binary: f.bin}).Start(ctx, f.spec(t, "orphan", nil))
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan []harness.Event, 1)
	go func() { done <- collect(t, s) }()
	select {
	case events := <-done:
		if len(events) != 5 {
			t.Fatalf("got %d events before the stream was closed, want all 5", len(events))
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the event stream stayed open after the harness exited")
	}
	if res, err := s.Wait(); err != nil || res.ExitCode != 0 {
		t.Fatalf("Wait = %+v, %v", res, err)
	}
}

func TestCancellingTheContextStopsTheRun(t *testing.T) {
	t.Parallel()
	f := newFake(t)
	runCtx, cancel := context.WithCancel(ctx)
	s, err := claudecode.New(claudecode.Options{Binary: f.bin}).Start(runCtx, f.spec(t, "exit-on-term", nil))
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return f.read(t, "ready") != "" })
	cancel()
	done := make(chan struct{})
	go func() { s.Wait(); close(done) }() //nolint:errcheck // a canceled run: only that it ends counts
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("cancelling the context did not stop the run")
	}
	if !strings.Contains(f.read(t, "signals"), "TERM") {
		t.Fatal("the run was not sent SIGTERM")
	}
}

func TestTheModelProvidersCredentialsReachTheHarness(t *testing.T) {
	// Serial: sets ANTHROPIC_API_KEY, HTTPS_PROXY and SLACK_BOT_TOKEN with t.Setenv.
	t.Setenv("ANTHROPIC_API_KEY", "model-key")
	t.Setenv("HTTPS_PROXY", "http://proxy:3128")
	t.Setenv("SLACK_BOT_TOKEN", "daemon-secret")
	f := newFake(t)
	s, err := claudecode.New(claudecode.Options{Binary: f.bin}).Start(ctx, f.spec(t, "stream", nil))
	if err != nil {
		t.Fatal(err)
	}
	collect(t, s)
	if _, err := s.Wait(); err != nil {
		t.Fatal(err)
	}
	env := f.read(t, "env")
	for _, want := range []string{"ANTHROPIC_API_KEY=model-key", "HTTPS_PROXY=http://proxy:3128"} {
		if !strings.Contains(env, want) {
			t.Errorf("the harness lacks %s", want)
		}
	}
	if strings.Contains(env, "daemon-secret") {
		t.Error("the daemon's Slack token reached the agent")
	}
}

func TestAResultLineThatReportsAnErrorIsSurfaced(t *testing.T) {
	t.Parallel()
	stream := filepath.Join(t.TempDir(), "stream.jsonl")
	if err := os.WriteFile(stream, []byte(`{"type":"result","subtype":"error_max_budget_usd","is_error":true,"session_id":"s","total_cost_usd":5.01,"usage":{"input_tokens":1,"output_tokens":1}}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	f := newFake(t)
	s, err := claudecode.New(claudecode.Options{Binary: f.bin}).Start(ctx, f.spec(t, "stream", map[string]string{"FAKE_STREAM": stream, "FAKE_EXIT": "1"}))
	if err != nil {
		t.Fatal(err)
	}
	collect(t, s)
	res, _ := s.Wait()
	if !res.Failed || res.Reason != "error_max_budget_usd" || res.Usage.CostUSD != 5.01 {
		t.Fatalf("result = %+v, want a failed run with its reason and cost", res)
	}
	if !res.BudgetSpent {
		t.Errorf("result = %+v, want the budget reported spent", res)
	}
}

func TestARunThatFailsForAnotherReasonHasNotSpentItsBudget(t *testing.T) {
	t.Parallel()
	_, res := usageCosts(t, `{"type":"result","subtype":"error_max_turns","is_error":true,"session_id":"s","total_cost_usd":1,"usage":{"input_tokens":1,"output_tokens":1}}`)
	if !res.Failed || res.BudgetSpent {
		t.Fatalf("result = %+v, want a failed run whose budget is not spent", res)
	}
}

func TestTheRolesDefaultsNameTheHarnessAndAModel(t *testing.T) {
	t.Parallel()
	profiles := claudecode.DefaultProfiles()
	for _, role := range []string{"refiner", "planner", "implementer", "reviewer"} {
		p, ok := profiles[role]
		if !ok {
			t.Fatalf("no profile for %s", role)
		}
		if p.Model == "" || p.Harness != claudecode.Name {
			t.Errorf("%s profile = %+v", role, p)
		}
		// The default profiles have no files; give the copy one, so that
		// a loss of the files in Apply shows.
		p.Permissions.Files = []string{"/run/result.yaml"}
		spec := p.Apply(harness.RunSpec{Brief: "b"})
		if spec.Model != p.Model || spec.Permissions.WriteWorktree != p.Permissions.WriteWorktree || !slices.Equal(spec.Permissions.Commands, p.Permissions.Commands) ||
			!slices.Equal(spec.Permissions.Files, []string{"/run/result.yaml"}) || spec.Brief != "b" {
			t.Errorf("Apply(%s) = %+v", role, spec)
		}
	}
	if profiles["reviewer"].Permissions.WriteWorktree {
		t.Error("the reviewer may write the worktree")
	}
}

func TestApplyGivesTheSpecItsOwnCopyOfTheProfilesCommands(t *testing.T) {
	t.Parallel()
	p := claudecode.DefaultProfiles()["planner"]
	spec := p.Apply(harness.RunSpec{})
	spec.Permissions.Commands[0] = harness.Command{Words: "curl"}
	if p.Permissions.Commands[0].Words != "istari" {
		t.Fatalf("changing the spec changed the profile: %+v", p.Permissions.Commands)
	}
}

func TestOnlyTheReviewerAmongTheReadOnlyRolesMayFetchTheMainBranch(t *testing.T) {
	t.Parallel()
	profiles := claudecode.DefaultProfiles()
	fetch := harness.Command{Words: "git fetch origin main", Exact: true}
	if !slices.Contains(profiles["reviewer"].Permissions.Commands, fetch) {
		t.Errorf("reviewer commands = %+v, want git fetch origin main", profiles["reviewer"].Permissions.Commands)
	}
	for _, role := range []string{"refiner", "planner"} {
		for _, c := range profiles[role].Permissions.Commands {
			if strings.Contains(c.Words, "git fetch") {
				t.Errorf("the %s may run %s", role, c.Words)
			}
		}
	}
}

func TestTheGuardRunsAsAHookBeforeEveryShellCommandAndCannotBeSwitchedOff(t *testing.T) {
	t.Parallel()
	f := newFake(t)
	h := claudecode.New(claudecode.Options{Binary: f.bin})
	spec := f.spec(t, "stream", nil)
	spec.Guard = "'/opt/istari bin/istari' hook git-guard"
	s, err := h.Start(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	collect(t, s)
	args := strings.Split(strings.TrimSpace(f.read(t, "args")), "\n")
	i := slices.Index(args, "--settings")
	if i < 0 || i+1 >= len(args) {
		t.Fatalf("arguments %q lack --settings", args)
	}
	var settings struct {
		DisableAllHooks *bool `json:"disableAllHooks"`
		Hooks           struct {
			PreToolUse []struct {
				Matcher string
				Hooks   []struct{ Type, Command string }
			}
		}
	}
	if err := json.Unmarshal([]byte(args[i+1]), &settings); err != nil {
		t.Fatalf("settings %q: %v", args[i+1], err)
	}
	pre := settings.Hooks.PreToolUse
	if len(pre) != 1 || pre[0].Matcher != "Bash|Write|Edit|MultiEdit|NotebookEdit" || len(pre[0].Hooks) != 1 || pre[0].Hooks[0].Type != "command" || pre[0].Hooks[0].Command != spec.Guard+" --harness claude-code" {
		t.Fatalf("hooks = %+v", settings.Hooks)
	}
	if settings.DisableAllHooks == nil || *settings.DisableAllHooks {
		t.Fatal("the settings leave a repository free to switch the hooks off")
	}
}

// limitStream is what Claude Code prints when the account's usage limit is
// reached: one assistant text, no tool call, no tokens.
func limitStream(t *testing.T, text string) string {
	t.Helper()
	line, _ := json.Marshal(map[string]any{"type": "assistant", "session_id": "s", "message": map[string]any{
		"id": "m1", "content": []map[string]string{{"type": "text", "text": text}}}})
	stream := filepath.Join(t.TempDir(), "stream.jsonl")
	if err := os.WriteFile(stream, append(line, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
	return stream
}

func runLimit(t *testing.T, now time.Time, text string) []harness.Event {
	t.Helper()
	f := newFake(t)
	h := claudecode.New(claudecode.Options{Binary: f.bin, Clock: func() time.Time { return now }})
	s, err := h.Start(ctx, f.spec(t, "stream", map[string]string{"FAKE_STREAM": limitStream(t, text), "FAKE_EXIT": "1"}))
	if err != nil {
		t.Fatal(err)
	}
	events := collect(t, s)
	if res, _ := s.Wait(); res.ExitCode != 1 {
		t.Errorf("exit code = %d, want 1", res.ExitCode)
	}
	return events
}

func TestTheUsageLimitMessageYieldsAUsageLimitEventWithTheResetTime(t *testing.T) {
	t.Parallel()
	berlin, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Skip("no time zone data:", err)
	}
	text := "You've hit your 5-hour limit · resets 10pm (Europe/Berlin)"
	for _, c := range []struct {
		name string
		now  time.Time
		want time.Time
	}{
		{"before the reset today", time.Date(2026, 11, 26, 19, 32, 0, 0, berlin), time.Date(2026, 11, 26, 22, 0, 0, 0, berlin)},
		{"after the reset time of today", time.Date(2026, 11, 26, 23, 5, 0, 0, berlin), time.Date(2026, 11, 27, 22, 0, 0, 0, berlin)},
		{"a clock in another zone", time.Date(2026, 11, 26, 18, 32, 0, 0, time.UTC), time.Date(2026, 11, 26, 22, 0, 0, 0, berlin)},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			events := runLimit(t, c.now, text)
			var kinds []harness.EventKind
			for _, e := range events {
				kinds = append(kinds, e.Kind)
			}
			// The message stays in the transcript.
			if want := []harness.EventKind{harness.EventMessage, harness.EventUsageLimit}; !slices.Equal(kinds, want) {
				t.Fatalf("event kinds = %v, want %v", kinds, want)
			}
			limit := events[1]
			if limit.Text != text {
				t.Errorf("limit text = %q, want %q", limit.Text, text)
			}
			if !limit.Reset.Equal(c.want) {
				t.Errorf("reset = %v, want %v", limit.Reset, c.want)
			}
		})
	}
}

func TestAUsageLimitWithoutAResetTimeHasNoReset(t *testing.T) {
	t.Parallel()
	events := runLimit(t, time.Date(2026, 11, 26, 19, 32, 0, 0, time.UTC), "You've hit your 5-hour limit")
	if len(events) != 2 || events[1].Kind != harness.EventUsageLimit {
		t.Fatalf("events = %+v, want a message and a usage limit", events)
	}
	if !events[1].Reset.IsZero() {
		t.Errorf("reset = %v, want none", events[1].Reset)
	}
}

func TestATextThatOnlyTalksAboutLimitsIsAnOrdinaryMessage(t *testing.T) {
	t.Parallel()
	events := runLimit(t, time.Now(), "The function has hit its recursion limit; I will fix it.")
	if len(events) != 1 || events[0].Kind != harness.EventMessage {
		t.Fatalf("events = %+v, want one message", events)
	}
}
