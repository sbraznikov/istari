package cli_test

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sbraznikov/istari/internal/cli"
	"github.com/sbraznikov/istari/internal/slack"
	"github.com/sbraznikov/istari/internal/slack/slacktest"
)

// slackSetup runs istari slack setup against the fake Slack s with the
// fake secret store first on PATH, with stdin as the input of the person. It
// returns the command's output, the store's directory and the command's error.
func slackSetup(t *testing.T, s *slacktest.Server, cfg, stdin string) (stdout, stderr, store string, err error) {
	t.Helper()
	store = slacktest.FakeSecretStore(t)
	t.Setenv("SLACK_API_URL", s.URL)
	var out, errOut strings.Builder
	root := cli.NewRoot(&cli.Options{})
	root.SetArgs([]string{"slack", "setup", "--config", cfg})
	root.SetIn(strings.NewReader(stdin))
	root.SetOut(&out)
	root.SetErr(&errOut)
	_, err = root.ExecuteC()
	return out.String(), errOut.String(), store, err
}

func slackConfig(t *testing.T) string {
	t.Helper()
	cfg := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(cfg, []byte("[slack]\nops_channel = \"#agents-ops\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestSlackSetupPrintsTheManifestStoresTheTokensAndCreatesTheOpsChannel(t *testing.T) {
	// Not parallel: sets the process environment's PATH and SLACK_API_URL.
	s := slacktest.New(t)
	stdout, stderr, store, err := slackSetup(t, s, slackConfig(t), s.AppToken+"\n"+s.BotToken+"\n")
	if err != nil {
		t.Fatalf("istari slack setup: %v; stderr:\n%s", err, stderr)
	}
	if !strings.Contains(stdout, slack.Manifest()) {
		t.Errorf("stdout does not hold the manifest:\n%s", stdout)
	}
	for account, want := range map[string]string{slack.AccountAppToken: s.AppToken, slack.AccountBotToken: s.BotToken} {
		if got := slacktest.Secret(t, store, account); got != want {
			t.Errorf("secret store %s = %q, want %q", account, got, want)
		}
	}
	if ch := s.Channels(); len(ch) != 1 || ch[0].Name != "agents-ops" {
		t.Errorf("channels = %+v, want one agents-ops", ch)
	}
	if !strings.Contains(stdout, "#agents-ops: created") {
		t.Errorf("stdout does not say the ops channel was created:\n%s", stdout)
	}
}

func TestSlackSetupJoinsTheOpsChannelWhenItExists(t *testing.T) {
	// Not parallel: sets the process environment's PATH and SLACK_API_URL.
	s := slacktest.New(t)
	s.AddChannel(slacktest.Channel{Name: "agents-ops"})
	stdout, stderr, _, err := slackSetup(t, s, slackConfig(t), s.AppToken+"\n"+s.BotToken+"\n")
	if err != nil {
		t.Fatalf("istari slack setup: %v; stderr:\n%s", err, stderr)
	}
	if ch := s.Channels(); len(ch) != 1 || !ch[0].Member {
		t.Errorf("channels = %+v, want the one agents-ops with the app as member", ch)
	}
	if !strings.Contains(stdout, "#agents-ops: joined") {
		t.Errorf("stdout does not say the ops channel was joined:\n%s", stdout)
	}
}

func TestSlackSetupRejectsAnInvalidTokenWithSlacksErrorAndStoresNothing(t *testing.T) {
	// Not parallel: the subtests set the process environment's PATH and SLACK_API_URL.
	for _, tc := range []struct {
		name  string
		stdin func(s *slacktest.Server) string
		want  string
		next  string
	}{
		{"bot token", func(s *slacktest.Server) string { return s.AppToken + "\nxoxb-wrong\n" }, "invalid_auth", "OAuth & Permissions"},
		{"app token", func(s *slacktest.Server) string { return "xapp-wrong\n" + s.BotToken + "\n" }, "invalid_auth", "App-Level Tokens"},
		{"bot token as app token", func(s *slacktest.Server) string { return s.BotToken + "\n" + s.BotToken + "\n" }, "not_allowed_token_type", "App-Level Tokens"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Not parallel: sets the process environment's PATH and SLACK_API_URL.
			s := slacktest.New(t)
			_, _, store, err := slackSetup(t, s, slackConfig(t), tc.stdin(s))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("istari slack setup error = %v, want Slack's %s", err, tc.want)
			}
			if !strings.Contains(err.Error(), tc.next) || !strings.Contains(err.Error(), "run istari slack setup again") {
				t.Errorf("istari slack setup error = %v, want the next step: copy the token from %s and run istari slack setup again", err, tc.next)
			}
			if _, statErr := os.Stat(filepath.Join(store, "argv")); !errors.Is(statErr, fs.ErrNotExist) {
				t.Errorf("the secret store was called: %v", statErr)
			}
			if ch := s.Channels(); len(ch) != 0 {
				t.Errorf("channels = %+v, want none", ch)
			}
		})
	}
}

func TestSlackSetupWritesTheTokensNeitherToTheOutputNorToTheConfig(t *testing.T) {
	// Not parallel: sets the process environment's PATH and SLACK_API_URL.
	s := slacktest.New(t)
	cfg := slackConfig(t)
	before, err := os.ReadFile(cfg)
	if err != nil {
		t.Fatal(err)
	}
	stdout, stderr, _, err := slackSetup(t, s, cfg, s.AppToken+"\n"+s.BotToken+"\n")
	if err != nil {
		t.Fatalf("istari slack setup: %v; stderr:\n%s", err, stderr)
	}
	after, err := os.ReadFile(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(before) {
		t.Errorf("config file = %q, want it unchanged %q", after, before)
	}
	for _, token := range []string{s.AppToken, s.BotToken} {
		if strings.Contains(stdout, token) || strings.Contains(stderr, token) {
			t.Errorf("the output holds the token %s:\nstdout:\n%s\nstderr:\n%s", token, stdout, stderr)
		}
	}
}
