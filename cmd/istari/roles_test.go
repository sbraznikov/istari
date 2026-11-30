package main_test

import (
	"context"
	"errors"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func TestADaemonWhoseRoleHasAnUnregisteredHarnessDoesNotStart(t *testing.T) {
	t.Parallel()
	dataDir := newDataDir(t)
	config := writeDaemonConfig(t, dataDir, "\n[roles.planner]\nharness = \"codex\"")
	// A daemon that starts runs until it is stopped: the limit ends it.
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, binary, "daemon", "--config", config).CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || ctx.Err() != nil {
		t.Fatalf("istari daemon: err = %v, want a non-zero exit; output:\n%s", err, out)
	}
	for _, want := range []string{"roles.planner", `"codex"`, "the registered harnesses are claude-code"} {
		if !strings.Contains(string(out), want) {
			t.Errorf("output does not name %s:\n%s", want, out)
		}
	}
}
