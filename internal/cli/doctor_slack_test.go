package cli_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/sbraznikov/istari/internal/cli"
	"github.com/sbraznikov/istari/internal/slack/slacktest"
)

// doctorRow is one row of istari doctor --json.
type doctorRow struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Warn   bool   `json:"warn"`
	Detail string `json:"detail"`
}

// slackDoctor runs istari doctor --json against the fake Slack s with the
// config body below a [daemon] table in a temp dir. It returns the exit code
// and the rows whose name starts with "slack ".
func slackDoctor(t *testing.T, s *slacktest.Server, body string) (int, []doctorRow) {
	t.Helper()
	t.Setenv("SLACK_API_URL", s.URL)
	cfg := filepath.Join(t.TempDir(), "config.toml")
	body = "[daemon]\ndata_dir = " + strconv.Quote(t.TempDir()) + "\n\n" + body
	if err := os.WriteFile(cfg, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr strings.Builder
	code := cli.Execute([]string{"doctor", "--config", cfg, "--json"}, &stdout, &stderr)
	var rows []doctorRow
	if err := json.Unmarshal([]byte(stdout.String()), &rows); err != nil {
		t.Fatalf("istari doctor --json (exit %d): %v; stdout:\n%s\nstderr:\n%s", code, err, stdout.String(), stderr.String())
	}
	var slackRows []doctorRow
	for _, r := range rows {
		if strings.HasPrefix(r.Name, "slack ") {
			slackRows = append(slackRows, r)
		}
	}
	return code, slackRows
}

// slackTokens is the [slack] table with the fake's tokens and the ops channel.
func slackTokens(s *slacktest.Server, bot, app string) string {
	return "[slack]\nbot_token = " + strconv.Quote(bot) + "\napp_token = " + strconv.Quote(app) + "\nops_channel = \"#agents-ops\"\n"
}

// row returns the row named name; it fails the test when there is none.
func row(t *testing.T, rows []doctorRow, name string) doctorRow {
	t.Helper()
	for _, r := range rows {
		if r.Name == name {
			return r
		}
	}
	t.Fatalf("no row %q in %+v", name, rows)
	return doctorRow{}
}

func TestDoctorChecksTheSlackTokensScopesAndOpsChannel(t *testing.T) {
	// Not parallel: sets the process environment's SLACK_API_URL.
	s := slacktest.New(t)
	s.AddChannel(slacktest.Channel{Name: "agents-ops", Member: true})
	_, rows := slackDoctor(t, s, slackTokens(s, s.BotToken, s.AppToken))
	var names []string
	for _, r := range rows {
		names = append(names, r.Name)
		if !r.OK || r.Warn {
			t.Errorf("row %+v, want ok", r)
		}
	}
	want := []string{"slack bot token", "slack app token", "slack scopes", "slack channel #agents-ops"}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Fatalf("slack rows = %q, want %q", names, want)
	}
	if d := row(t, rows, "slack bot token").Detail; !strings.Contains(d, "Acme") || !strings.Contains(d, "istari") {
		t.Errorf("bot token detail = %q, want the workspace Acme and the bot user istari", d)
	}
}
