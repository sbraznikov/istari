package cli_test

import (
	"strings"
	"testing"
	"time"

	"github.com/sbraznikov/istari/internal/api"
	"github.com/sbraznikov/istari/internal/harness"
	"github.com/sbraznikov/istari/internal/runner"
)

func TestTopShowsTheSpendOfTheDayAgainstTheDailyBudgetInTheHeader(t *testing.T) {
	// Not parallel: sets the process environment's ISTARI_SOCKET and NO_COLOR.
	now := time.Now()
	serveDaemonWith(t, api.ServerOptions{DailyBudgetUSD: 50, Clock: func() time.Time { return now }},
		runner.Run{ID: "r1", Project: "billing", State: runner.RunRunning, Started: now, Usage: harness.Usage{CostUSD: 18.40}})
	t.Setenv("NO_COLOR", "1")
	header := strings.Split(sgrRe.ReplaceAllString(top(t, "--config", themeInstall(t, billingConfig, nil)), ""), "\n")[0]
	// docs/tui/agents.png: 18.40 of 50 is 37%, 4 of 10 meter cells.
	if want := "$18.40 / $50 ━━━━──────"; !strings.HasSuffix(header, want) {
		t.Errorf("header = %q, want it to end with %q", header, want)
	}
}
