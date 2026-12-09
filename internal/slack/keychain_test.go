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
