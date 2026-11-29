package cli_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/sbraznikov/istari/internal/cli"
	"github.com/sbraznikov/istari/internal/harness"
)

// hooklessHarness can run here but cannot run the git guard: it has no
// ReadHook.
type hooklessHarness struct{ name string }

func (h hooklessHarness) Name() string                { return h.name }
func (hooklessHarness) Check(context.Context) error   { return nil }
func (hooklessHarness) Start(context.Context, harness.RunSpec) (harness.Session, error) {
	return nil, errors.New("the hookless fake runs no session")
}

// hooklessCount makes each fake's name unique when -count runs a test again.
var hooklessCount atomic.Int64

func TestDoctorFailsTheRowOfAHarnessThatCannotRunTheGitGuard(t *testing.T) {
	t.Parallel()
	h := hooklessHarness{name: "hookless-doctor-" + strconv.FormatInt(hooklessCount.Add(1), 10)}
	harness.Register(h)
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
		if strings.Contains(line, "harness "+h.name+" ") {
			row = line
		}
	}
	if !strings.Contains(row, "FAIL") || !strings.Contains(row, "git guard") {
		t.Fatalf("row = %q, want FAIL with the git guard as the reason; stdout:\n%s", row, stdout.String())
	}
}
