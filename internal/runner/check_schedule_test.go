package runner_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestThreeStepsMeasureTheProjectCheckSchedule(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile("../../.istari/pipeline.toml")
	if err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(t.TempDir(), "commands")
	config := string(data)
	// External tools log their arguments. The test command checks real slice behaviour.
	for _, command := range []string{"go vet ./...", "go test -short {dirs}", "go test ./...", "go test -race ./...", "go mod tidy -diff", "golangci-lint run ./...", "sh scripts/flaky.sh {files}", "sh scripts/flaky.sh", "test -z \\\"$(gofmt -l .)\\\""} {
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
			if result := c.Checks[name]; result != "" {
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
