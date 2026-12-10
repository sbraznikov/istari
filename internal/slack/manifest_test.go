package slack_test

import (
	"slices"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/sbraznikov/istari/internal/slack"
)

// manifest is the part of a Slack app manifest that istari relies on.
type manifest struct {
	DisplayInformation struct {
		Name string `yaml:"name"`
	} `yaml:"display_information"`
	Features struct {
		BotUser struct {
			DisplayName string `yaml:"display_name"`
		} `yaml:"bot_user"`
		SlashCommands []struct {
			Command string `yaml:"command"`
		} `yaml:"slash_commands"`
	} `yaml:"features"`
	OAuthConfig struct {
		Scopes struct {
			Bot []string `yaml:"bot"`
		} `yaml:"scopes"`
	} `yaml:"oauth_config"`
	Settings struct {
		Interactivity struct {
			IsEnabled bool `yaml:"is_enabled"`
		} `yaml:"interactivity"`
		SocketModeEnabled bool `yaml:"socket_mode_enabled"`
	} `yaml:"settings"`
}

func TestTheManifestNamesTheAppItsScopesTheSlashCommandSocketModeAndInteractivity(t *testing.T) {
	t.Parallel()
	var m manifest
	if err := yaml.Unmarshal([]byte(slack.Manifest()), &m); err != nil {
		t.Fatalf("parse manifest: %v\n%s", err, slack.Manifest())
	}
	if m.DisplayInformation.Name != "istari" {
		t.Errorf("display_information.name = %q, want istari", m.DisplayInformation.Name)
	}
	if m.Features.BotUser.DisplayName != "istari" {
		t.Errorf("features.bot_user.display_name = %q, want istari", m.Features.BotUser.DisplayName)
	}
	wantScopes := []string{
		"app_mentions:read", "channels:history", "channels:join", "channels:manage", "channels:read",
		"chat:write", "chat:write.customize", "commands", "groups:history", "groups:read", "groups:write",
		"reactions:read", "users:read",
	}
	if got := m.OAuthConfig.Scopes.Bot; !slices.Equal(got, wantScopes) {
		t.Errorf("oauth_config.scopes.bot = %v, want %v", got, wantScopes)
	}
	if got := slack.BotScopes(); !slices.Equal(got, wantScopes) {
		t.Errorf("BotScopes() = %v, want the manifest's %v", got, wantScopes)
	}
	if len(m.Features.SlashCommands) != 1 || m.Features.SlashCommands[0].Command != "/istari" {
		t.Errorf("features.slash_commands = %+v, want one /istari", m.Features.SlashCommands)
	}
	if !m.Settings.SocketModeEnabled {
		t.Error("settings.socket_mode_enabled = false, want true")
	}
	if !m.Settings.Interactivity.IsEnabled {
		t.Error("settings.interactivity.is_enabled = false, want true")
	}
}
