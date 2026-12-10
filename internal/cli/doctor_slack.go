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
// comes from SLACK_API_URL, as for istari slack setup. A config that names no
// Slack token and no Slack channel gets no rows and no Slack request.
func slackChecks(ctx context.Context, cfg *config.Config) []doctorCheck {
	if cfg.Slack.BotToken == "" && cfg.Slack.AppToken == "" && len(slackChannels(cfg)) == 0 {
		return nil
	}
	var keychain slack.Keychain
	client := slack.New(slack.Options{BaseURL: os.Getenv("SLACK_API_URL")})

	bot := doctorCheck{Name: "slack bot token", OK: true}
	var id slack.Identity
	botToken, err := slack.Token(ctx, cfg.Slack.BotToken, slack.AccountBotToken, keychain)
	if err == nil {
		id, err = client.AuthTest(ctx, botToken)
	}
	if err != nil {
		bot.OK, bot.Detail = false, err.Error()+"; copy the Bot User OAuth Token from OAuth & Permissions and run istari slack setup"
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
		app.OK, app.Detail = false, err.Error()+"; copy an app-level token with connections:write from Basic Information, App-Level Tokens and run istari slack setup"
	}
	// The scope and channel rows need the bot token.
	if !bot.OK {
		return []doctorCheck{bot, app}
	}
	checks := []doctorCheck{bot, app, scopesCheck(id.Scopes)}
	for _, name := range slackChannels(cfg) {
		checks = append(checks, channelCheck(ctx, client, botToken, name))
	}
	return checks
}

// slackChannels are the channels of the config: the ops channel, then the
// work and decisions channels of each project, each once.
func slackChannels(cfg *config.Config) []string {
	var names []string
	add := func(name string) {
		if name != "" && !slices.ContainsFunc(names, func(n string) bool {
			return strings.TrimPrefix(n, "#") == strings.TrimPrefix(name, "#")
		}) {
			names = append(names, name)
		}
	}
	add(cfg.Slack.OpsChannel)
	for _, p := range cfg.Projects {
		add(p.Slack.Work)
		add(p.Slack.Decisions)
	}
	return names
}

// channelCheck is the row of the app's membership in the channel name. Doctor
// does not create or join a channel: the person invites the app.
func channelCheck(ctx context.Context, client *slack.Client, token, name string) doctorCheck {
	c := doctorCheck{Name: "slack channel " + name}
	ch, found, err := client.Channel(ctx, token, name)
	switch {
	case err != nil:
		c.Detail = err.Error()
	case !found:
		c.Detail = fmt.Sprintf("the app cannot see %s: it does not exist, or it is private; create it or invite the app to %s", name, name)
	case !ch.IsMember:
		c.Detail = fmt.Sprintf("the app is not a member; invite the app to %s", name)
	default:
		c.OK = true
	}
	return c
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
