package cli_test

import (
	"strings"
	"testing"

	"github.com/sbraznikov/istari/internal/cli"
)

func TestCheckpointHelpDescribesALocalRecoverySave(t *testing.T) {
	t.Parallel()
	code, out, errOut := run(t, "checkpoint", "--help")
	if code != cli.ExitOK || !strings.Contains(out, "local recovery snapshot") {
		t.Fatalf("checkpoint help = %d, %q, %q, want local recovery snapshot", code, out, errOut)
	}
}
