package cli

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/sbraznikov/istari/internal/config"
	"github.com/sbraznikov/istari/internal/slack"
)

// slackChecks are the Slack rows of istari doctor (spec section 6): both
// tokens, the bot token's scopes against the manifest, and the app's
// membership in each channel of the config. The address of the Slack Web API
// comes from SLACK_API_URL, as for istari slack setup.
func slackChecks(ctx context.Context, cfg *config.Config) []doctorCheck {
	var keychain slack.Keychain
	client := slack.New(slack.Options{BaseURL: os.Getenv("SLACK_API_URL")})

	bot := doctorCheck{Name: "slack bot token", OK: true}
	var id slack.Identity
	botToken, err := slack.Token(ctx, cfg.Slack.BotToken, slack.AccountBotToken, keychain)
	if err == nil {
		id, err = client.AuthTest(ctx, botToken)
	}
	if err != nil {
		bot.OK, bot.Detail = false, err.Error()
	} else {
		bot.Detail = fmt.Sprintf("Slack workspace %s, bot user %s", id.Team, id.User)
	}

	app := doctorCheck{Name: "slack app token", OK: true}
	appToken, err := slack.Token(ctx, cfg.Slack.AppToken, slack.AccountAppToken, keychain)
	if err == nil {
		// The address is not dialled: doctor only checks the token.
		_, err = client.ConnectionsOpen(ctx, appToken)
	}
	if err != nil {
		app.OK, app.Detail = false, err.Error()
	}
	// The scope and channel rows need the bot token.
	if !bot.OK {
		return []doctorCheck{bot, app}
	}
	checks := []doctorCheck{bot, app, scopesCheck(id.Scopes)}

	ch := doctorCheck{Name: "slack channel " + cfg.Slack.OpsChannel, OK: true}
	if _, _, err := client.Channel(ctx, botToken, cfg.Slack.OpsChannel); err != nil {
		ch.OK, ch.Detail = false, err.Error()
	}
	return append(checks, ch)
}

// scopesCheck compares the scopes Slack granted to the bot token with the bot
// scopes of the manifest of istari slack setup, and names each missing one.
func scopesCheck(granted []string) doctorCheck {
	required := slack.BotScopes()
	var missing []string
	for _, s := range required {
		if !slices.Contains(granted, s) {
			missing = append(missing, s)
		}
	}
	c := doctorCheck{Name: "slack scopes", OK: len(missing) == 0}
	if !c.OK {
		c.Detail = "missing: " + strings.Join(missing, ", ") + "; add them in OAuth & Permissions and reinstall the app"
		return c
	}
	c.Detail = fmt.Sprintf("all %d bot scopes of the manifest", len(required))
	return c
}
