package main_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sbraznikov/istari/internal/pipeline"
	"github.com/sbraznikov/istari/internal/runner"
	"github.com/sbraznikov/istari/internal/tickets/github/githubtest"
)

func TestCheckpointAndPRCommandsMeasureThreeStepsBeforeAndAfterScheduling(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile("../../.istari/pipeline.toml")
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"legacy", "project"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			p, err := pipeline.Parse(data)
			if err != nil {
				t.Fatal(err)
			}
			commands := filepath.Join(t.TempDir(), "commands")
			config := "[checks]\nverify_red = true\nconcurrency = 2\n"
			for _, c := range p.Checks.List {
				if c.Name == "mockups" {
					continue
				}
				command := "echo " + c.Name + " {files} >> " + commands
				if c.Name == "test" {
					command += "; for file in tests/*.sh; do test -f \"$file\" || continue; sh \"$file\" || exit 1; done"
				} else {
					command = strings.ReplaceAll(command, " {files}", "")
				}
				at, needs := c.At, c.Needs
				if mode == "legacy" {
					needs = nil
					switch c.Name {
					case "typecheck", "test":
						at = []string{"checkpoint"}
					case "full", "lint", "tidy", "race":
						at = []string{"pr"}
					default:
						at = []string{"checkpoint", "pr"}
					}
				}
				quoted := func(values []string) string {
					var out []string
					for _, v := range values {
						out = append(out, fmt.Sprintf("%q", v))
					}
					return strings.Join(out, ", ")
				}
				config += fmt.Sprintf("%s = {run = %q, at = [%s], needs = [%s]}\n", c.Name, command, quoted(at), quoted(needs))
			}
			steps := `  mkdir -p tests
  for step in 1 2 3; do
    echo "step$step" >> feature.txt
    echo "grep -q step$step feature.txt" > "tests/step$step.sh"
    "$istari" checkpoint "Step $step; next step" >> "$log" 2>&1 || exit 1
  done
`
			started := time.Now()
			d, gh, n, log := pipelineDaemon(t, config, func(log string) string {
				script := fmt.Sprintf(earlyReviewAgent, binary, log, validReport)
				old := "  echo \"the feature\" > feature.txt\n  \"$istari\" checkpoint \"The feature file; next the pull request\" >> \"$log\" 2>&1\n"
				return strings.Replace(script, old, steps, 1)
			})
			ref := fmt.Sprintf("gh:%s#%d", githubtest.Repo, n)
			d.releaseImplementer(t, ref, log)
			endedRuns(t, d, log, "implementer", 1)
			if findPull(gh) == 0 {
				out, _ := os.ReadFile(log)
				t.Fatalf("no PR: %s", out)
			}
			var events []struct{ Payload runner.CheckEvent }
			d.mustCLI(t, &events, "tail", "--ticket", ref, "--type", "check.ended")
			var metrics struct{ Checks, Runs, Green int }
			d.mustCLI(t, &metrics, "tail", "--ticket", ref, "--metrics")
			if metrics.Checks != len(events) || metrics.Green != len(events) || metrics.Runs < 1 {
				t.Fatalf("metrics = %+v, want %d green checks and a run", metrics, len(events))
			}
			counts := map[string]int{}
			for _, event := range events {
				c := event.Payload
				counts[c.Moment+":"+c.Check]++
				if c.Result != "green" {
					t.Errorf("check = %+v, want green", c)
				}
			}
			for _, name := range []string{"full", "typecheck", "lint", "tidy", "race", "flaky"} {
				if mode == "project" && counts["checkpoint:"+name] != 0 {
					t.Errorf("checkpoint %s invocations = %d, want 0", name, counts["checkpoint:"+name])
				}
			}
			if counts["checkpoint:test"] != 3 || counts["checkpoint:verify_red"] != 3 || counts["pr:full"] != 1 || counts["pr:flaky"] != 1 {
				t.Errorf("counts = %v, want three checkpoint steps and complete final checks", counts)
			}
			output, err := os.ReadFile(commands)
			if err != nil {
				t.Fatal(err)
			}
			if mode == "project" && strings.Index(string(output), "lint") > strings.Index(string(output), "full") {
				t.Fatal("lint ran after full")
			}
			t.Logf("mode=%s elapsed=%s counts=%v commands:\n%s", mode, time.Since(started), counts, output)
			// Local checks alone cannot advance the independent required CI gate.
			d.step(t, "watch")
			d.step(t, "pipeline")
			if state := taskState(t, d, ref, "verify"); state == "completed" {
				t.Fatalf("verify = %s without remote CI, want pending", state)
			}
		})
	}
}
