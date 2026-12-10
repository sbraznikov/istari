package cli

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/sbraznikov/istari/internal/slack"
)

func newSlackCommand(opts *Options) *cobra.Command {
	cmd := &cobra.Command{Use: "slack", Short: "Set up the Slack app", Args: Args(cobra.NoArgs)}
	cmd.AddCommand(&cobra.Command{
		Use:   "setup",
		Short: "Print the Slack app manifest, check and store the tokens, create the ops channel",
		Long: `Print the Slack app manifest, check and store the tokens, create the ops channel (spec section 6).

The command reads the app token and then the bot token from stdin, one per line.
It checks them with Slack, stores them in the system secret store and creates
the ops channel of [slack] ops_channel, or joins it when it exists. It does not
change the config file. SLACK_API_URL replaces the address of the Slack Web API.`,
		Args: Args(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error { return slackSetup(cmd, opts) },
	})
	return cmd
}

// slackSetup does steps 1 and 4 of "Who creates this and when" (spec section
// 6); the person does steps 2 and 3 in Slack between them. It checks both
// tokens before it stores one, and stores both before it touches a channel.
func slackSetup(cmd *cobra.Command, opts *Options) error {
	cfg, err := loadConfig(opts.Config)
	if err != nil {
		return err
	}
	ops := cfg.Slack.OpsChannel
	if ops == "" {
		return errors.New("slack setup: [slack] ops_channel is empty; set it in the config file, for example ops_channel = \"#agents-ops\"")
	}
	out := cmd.OutOrStdout()
	fmt.Fprintln(out, "1. Open https://api.slack.com/apps, choose \"Create New App\" and \"From a manifest\", paste this manifest and install the app:")
	fmt.Fprintln(out)
	fmt.Fprint(out, slack.Manifest())
	fmt.Fprintln(out)
	fmt.Fprintln(out, "2. Make an app-level token with the scope connections:write (Basic Information, App-Level Tokens).")
	fmt.Fprintln(out, "3. Copy the bot token (OAuth & Permissions, Bot User OAuth Token).")
	in := bufio.NewReader(cmd.InOrStdin())
	appToken, err := readToken(out, in, "App token (xapp-...): ")
	if err != nil {
		return err
	}
	botToken, err := readToken(out, in, "Bot token (xoxb-...): ")
	if err != nil {
		return err
	}

	ctx := cmd.Context()
	client := slack.New(slack.Options{BaseURL: os.Getenv("SLACK_API_URL")})
	id, err := client.AuthTest(ctx, botToken)
	if err != nil {
		return fmt.Errorf("slack setup: Slack refused the bot token; copy the Bot User OAuth Token from OAuth & Permissions again and run istari slack setup again: %w", err)
	}
	// The address is not dialled: setup only checks the token.
	if _, err := client.ConnectionsOpen(ctx, appToken); err != nil {
		return fmt.Errorf("slack setup: Slack refused the app token; copy an app-level token with connections:write from Basic Information, App-Level Tokens again and run istari slack setup again: %w", err)
	}
	fmt.Fprintf(out, "tokens: valid for the Slack workspace %s, bot user %s\n", id.Team, id.User)

	var keychain slack.Keychain
	if err := keychain.Set(ctx, slack.AccountAppToken, appToken); err != nil {
		return err
	}
	if err := keychain.Set(ctx, slack.AccountBotToken, botToken); err != nil {
		return err
	}
	fmt.Fprintf(out, "tokens: stored in the system secret store as %s/%s and %s/%s\n", slack.Service, slack.AccountAppToken, slack.Service, slack.AccountBotToken)

	_, created, err := client.EnsureChannel(ctx, botToken, ops)
	if err != nil {
		return err
	}
	what := "joined"
	if created {
		what = "created"
	}
	fmt.Fprintf(out, "ops channel %s: %s\n", ops, what)
	return nil
}

// readToken prompts for one token and reads its line.
func readToken(out io.Writer, in *bufio.Reader, prompt string) (string, error) {
	fmt.Fprint(out, prompt)
	line, err := in.ReadString('\n')
	token := strings.TrimSpace(line)
	if token != "" {
		return token, nil
	}
	if err != nil && !errors.Is(err, io.EOF) {
		return "", fmt.Errorf("slack setup: read the token: %v", err)
	}
	return "", errors.New("slack setup: no token given; paste the app token and the bot token, one per line")
}
