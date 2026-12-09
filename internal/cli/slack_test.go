package cli_test

import (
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
