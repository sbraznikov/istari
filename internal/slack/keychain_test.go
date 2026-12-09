package slack_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sbraznikov/istari/internal/slack"
	"github.com/sbraznikov/istari/internal/slack/slacktest"
)

func TestTheSecretStoreKeepsATokenOutOfTheCommandLine(t *testing.T) {
	// Not parallel: sets the process environment's PATH.
	for _, goos := range []string{"darwin", "linux"} {
		t.Run(goos, func(t *testing.T) {
			// Not parallel: sets the process environment's PATH.
			store := slacktest.FakeSecretStore(t)
			ctx := context.Background()
			k := slack.Keychain{GOOS: goos}
			const token = "xoxb-1234-secret"
			if err := k.Set(ctx, slack.AccountBotToken, token); err != nil {
				t.Fatalf("set: %v", err)
			}
			got, err := k.Get(ctx, slack.AccountBotToken)
			if err != nil || got != token {
				t.Fatalf("get = %q, %v; want %q", got, err, token)
			}
			argv, err := os.ReadFile(filepath.Join(store, "argv"))
			if err != nil {
				t.Fatal(err)
			}
			if len(argv) == 0 || strings.Contains(string(argv), token) {
				t.Errorf("the command lines of the secret store hold the token:\n%s", argv)
			}
		})
	}
}

func TestATokenValueWithEnvReadsTheEnvironment(t *testing.T) {
	// Not parallel: sets the process environment's SLACK_BOT_TOKEN.
	t.Setenv("SLACK_BOT_TOKEN", "xoxb-from-env")
	got, err := slack.Token(context.Background(), "env:SLACK_BOT_TOKEN", slack.AccountBotToken, slack.Keychain{})
	if err != nil || got != "xoxb-from-env" {
		t.Errorf("token = %q, %v; want xoxb-from-env", got, err)
	}
}

func TestATokenValueWithAnUnsetEnvIsAnError(t *testing.T) {
	// Not parallel: sets the process environment's SLACK_BOT_TOKEN.
	t.Setenv("SLACK_BOT_TOKEN", "")
	_, err := slack.Token(context.Background(), "env:SLACK_BOT_TOKEN", slack.AccountBotToken, slack.Keychain{})
	if err == nil || !strings.Contains(err.Error(), "SLACK_BOT_TOKEN") {
		t.Errorf("token error = %v, want one that names SLACK_BOT_TOKEN", err)
	}
}

func TestALiteralTokenValueIsTheToken(t *testing.T) {
	t.Parallel()
	got, err := slack.Token(context.Background(), "xoxb-literal", slack.AccountBotToken, slack.Keychain{GOOS: "plan9"})
	if err != nil || got != "xoxb-literal" {
		t.Errorf("token = %q, %v; want xoxb-literal", got, err)
	}
}

func TestAnEmptyTokenValueReadsTheSecretStore(t *testing.T) {
	// Not parallel: sets the process environment's PATH.
	slacktest.FakeSecretStore(t)
	ctx := context.Background()
	k := slack.Keychain{GOOS: "linux"}
	if err := k.Set(ctx, slack.AccountAppToken, "xapp-stored"); err != nil {
		t.Fatal(err)
	}
	got, err := slack.Token(ctx, "", slack.AccountAppToken, k)
	if err != nil || got != "xapp-stored" {
		t.Errorf("token = %q, %v; want xapp-stored", got, err)
	}
}

func TestAnEmptyTokenValueWithoutAStoredTokenSaysToRunSetup(t *testing.T) {
	// Not parallel: sets the process environment's PATH.
	slacktest.FakeSecretStore(t)
	_, err := slack.Token(context.Background(), "", slack.AccountAppToken, slack.Keychain{GOOS: "linux"})
	if !errors.Is(err, slack.ErrNoSecret) || !strings.Contains(err.Error(), "istari slack setup") {
		t.Errorf("token error = %v, want ErrNoSecret that says to run istari slack setup", err)
	}
}

func TestAnAbsentSecretIsErrNoSecret(t *testing.T) {
	// Not parallel: sets the process environment's PATH.
	for _, goos := range []string{"darwin", "linux"} {
		t.Run(goos, func(t *testing.T) {
			// Not parallel: sets the process environment's PATH.
			slacktest.FakeSecretStore(t)
			_, err := slack.Keychain{GOOS: goos}.Get(context.Background(), slack.AccountAppToken)
			if !errors.Is(err, slack.ErrNoSecret) {
				t.Errorf("get error = %v, want ErrNoSecret", err)
			}
		})
	}
}
