package main_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// argsAgent is a harness binary that writes its arguments, one per line, to
// the file %[1]q and ends the run.
const argsAgent = `#!/bin/sh
[ "$1" = "--version" ] && { echo "0.0.0 (fake)"; exit 0; }
printf '%%s\n' "$@" > %[1]q.tmp && mv %[1]q.tmp %[1]q
echo '{"type":"result","subtype":"success","is_error":false,"session_id":"s1","num_turns":1,"result":"ok","total_cost_usd":0,"usage":{"input_tokens":1,"output_tokens":1}}'
`

// runModel starts a daemon with the extra config and returns the model its
// implementer run is started with.
func runModel(t *testing.T, extraConfig string) string {
	t.Helper()
	argsFile := filepath.Join(t.TempDir(), "args")
	d := startAgentDaemonWith(t, fmt.Sprintf(argsAgent, argsFile), extraConfig)
	var data []byte
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		var err error
		if data, err = os.ReadFile(argsFile); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the harness was not started\nstderr: %s", d.stderr)
		}
	}
	args := strings.Split(string(data), "\n")
	i := slices.Index(args, "--model")
	if i < 0 || i+1 >= len(args) {
		t.Fatalf("the harness got no --model: %q", args)
	}
	return args[i+1]
}

func TestWithNoRolesTheRunHasTheModelOfTheAdapter(t *testing.T) {
	t.Parallel()
	if got := runModel(t, ""); got != "claude-opus-5-5" {
		t.Errorf("--model = %q, want claude-opus-5-5", got)
	}
}

func TestAConfiguredModelOfARoleIsTheModelOfItsRun(t *testing.T) {
	t.Parallel()
	if got := runModel(t, "[roles.implementer]\nmodel = \"claude-sonnet-5-5\""); got != "claude-sonnet-5-5" {
		t.Errorf("--model = %q, want claude-sonnet-5-5", got)
	}
}

func TestADaemonWhoseRoleHasAnUnregisteredHarnessDoesNotStart(t *testing.T) {
	t.Parallel()
	dataDir := newDataDir(t)
	config := writeDaemonConfig(t, dataDir, "\n[roles.planner]\nharness = \"not-registered\"")
	// A daemon that starts runs until it is stopped: the limit ends it.
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, binary, "daemon", "--config", config).CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || ctx.Err() != nil {
		t.Fatalf("istari daemon: err = %v, want a non-zero exit; output:\n%s", err, out)
	}
	for _, want := range []string{"roles.planner", `"not-registered"`, "the registered harnesses are claude-code"} {
		if !strings.Contains(string(out), want) {
			t.Errorf("output does not name %s:\n%s", want, out)
		}
	}
}
