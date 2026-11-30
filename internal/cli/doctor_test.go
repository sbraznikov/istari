package cli_test

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/sbraznikov/istari/internal/cli"
	"github.com/sbraznikov/istari/internal/harness/harnesstest"
)

// hooklessCount makes each fake's name unique when -count runs a test again.
var hooklessCount atomic.Int64

func TestDoctorFailsTheRowOfAHarnessThatCannotRunTheGitGuard(t *testing.T) {
	t.Parallel()
	name := harnesstest.RegisterHookless("hookless-doctor-" + strconv.FormatInt(hooklessCount.Add(1), 10)).Name()
	cfg := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(cfg, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr strings.Builder
	code := cli.Execute([]string{"doctor", "--config", cfg}, &stdout, &stderr)
	if code == cli.ExitOK {
		t.Fatalf("istari doctor: exit code = %d, want a failure; stdout:\n%s", code, stdout.String())
	}
	var row string
	for line := range strings.SplitSeq(stdout.String(), "\n") {
		if strings.Contains(line, "harness "+name+" ") {
			row = line
		}
	}
	if !strings.Contains(row, "FAIL") || !strings.Contains(row, "git guard") || !strings.Contains(row, "set [roles.<role>] harness in the installation config") {
		t.Fatalf("row = %q, want FAIL with the git guard as the reason and the next step; stdout:\n%s", row, stdout.String())
	}
}
