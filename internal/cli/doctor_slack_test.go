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

func TestDoctorNamesAnInvalidBotTokenWithSlacksErrorAndSkipsTheRowsThatNeedIt(t *testing.T) {
	// Not parallel: sets the process environment's SLACK_API_URL.
	s := slacktest.New(t)
	s.AddChannel(slacktest.Channel{Name: "agents-ops", Member: true})
	const token = "xoxb-not-valid"
	code, rows := slackDoctor(t, s, slackTokens(s, token, s.AppToken))
	if code == cli.ExitOK {
		t.Errorf("exit code = %d, want a failure", code)
	}
	bot := row(t, rows, "slack bot token")
	if bot.OK || !strings.Contains(bot.Detail, "invalid_auth") || strings.Contains(bot.Detail, token) {
		t.Errorf("bot token row = %+v, want FAIL with invalid_auth and without the token", bot)
	}
	if len(rows) != 2 || !row(t, rows, "slack app token").OK {
		t.Errorf("slack rows = %+v, want the bot token row and an ok app token row only", rows)
	}
}

func TestDoctorNamesEachMissingScope(t *testing.T) {
	// Not parallel: sets the process environment's SLACK_API_URL.
	s := slacktest.New(t)
	s.AddChannel(slacktest.Channel{Name: "agents-ops", Member: true})
	s.SetScopes("app_mentions:read", "channels:history", "channels:join", "channels:manage", "channels:read",
		"chat:write", "chat:write.customize", "commands", "groups:history", "groups:read", "groups:write")
	code, rows := slackDoctor(t, s, slackTokens(s, s.BotToken, s.AppToken))
	if code == cli.ExitOK {
		t.Errorf("exit code = %d, want a failure", code)
	}
	scopes := row(t, rows, "slack scopes")
	if scopes.OK || !strings.Contains(scopes.Detail, "reactions:read") || !strings.Contains(scopes.Detail, "users:read") {
		t.Errorf("scopes row = %+v, want FAIL that names reactions:read and users:read", scopes)
	}
	if strings.Contains(scopes.Detail, "chat:write,") || strings.Contains(scopes.Detail, "commands") {
		t.Errorf("scopes row = %+v, names a scope that Slack granted", scopes)
	}
}

func TestDoctorNamesEachChannelTheAppIsNotAMemberOf(t *testing.T) {
	// Not parallel: sets the process environment's SLACK_API_URL.
	s := slacktest.New(t)
	s.AddChannel(slacktest.Channel{Name: "agents-ops", Member: true})
	s.AddChannel(slacktest.Channel{Name: "web-agents"})
	s.AddChannel(slacktest.Channel{Name: "web-decisions", Private: true})
	project := "\n[[project]]\nname = \"web\"\n\n[project.slack]\nwork = \"#web-agents\"\ndecisions = \"#web-decisions\"\n"
	code, rows := slackDoctor(t, s, slackTokens(s, s.BotToken, s.AppToken)+project)
	if code == cli.ExitOK {
		t.Errorf("exit code = %d, want a failure", code)
	}
	if ops := row(t, rows, "slack channel #agents-ops"); !ops.OK {
		t.Errorf("ops channel row = %+v, want ok", ops)
	}
	for _, name := range []string{"#web-agents", "#web-decisions"} {
		r := row(t, rows, "slack channel "+name)
		if r.OK || !strings.Contains(r.Detail, "invite the app to "+name) {
			t.Errorf("row = %+v, want FAIL that says to invite the app to %s", r, name)
		}
	}
}

func TestDoctorWithoutSlackInTheConfigHasNoSlackRows(t *testing.T) {
	// Not parallel: sets the process environment's SLACK_API_URL.
	s := slacktest.New(t)
	project := "[[project]]\nname = \"web\"\n"
	if _, rows := slackDoctor(t, s, project); len(rows) != 0 {
		t.Errorf("slack rows = %+v, want none", rows)
	}
}

func TestDoctorNamesAnInvalidAppTokenWithSlacksError(t *testing.T) {
	// Not parallel: sets the process environment's SLACK_API_URL.
	s := slacktest.New(t)
	s.AddChannel(slacktest.Channel{Name: "agents-ops", Member: true})
	const token = "xapp-not-valid"
	code, rows := slackDoctor(t, s, slackTokens(s, s.BotToken, token))
	if code == cli.ExitOK {
		t.Errorf("exit code = %d, want a failure", code)
	}
	app := row(t, rows, "slack app token")
	if app.OK || !strings.Contains(app.Detail, "invalid_auth") || strings.Contains(app.Detail, token) {
		t.Errorf("app token row = %+v, want FAIL with invalid_auth and without the token", app)
	}
}
