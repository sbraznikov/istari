package slack

import "gopkg.in/yaml.v3"

// manifest is the Slack app manifest that istari slack setup prints (spec
// section 6, "Who creates this and when", step 1). The person pastes it on
// Slack's "create an app from a manifest" page.
//
// The bot scopes, and what each is for:
//   - app_mentions:read: "@istari <assignment>" creates a ticket
//   - channels:history, groups:history: replies in ticket and question threads
//   - channels:join: join an existing public channel from the config
//   - channels:manage, groups:write: create channels, set descriptions, invite people
//   - channels:read, groups:read: find a channel from the config by its name
//   - chat:write: cards, questions and the morning report
//   - chat:write.customize: agents write under the name of their role
//   - commands: the /istari slash command
//   - reactions:read: the stop, pin and decision reactions
//   - users:read: istari user link and mentions of a person
//
// Socket Mode needs an app-level token with connections:write; Slack asks for
// it when the person makes the app token.
const manifest = `display_information:
  name: istari
  description: Moves tickets through agent stages to a merged pull request.
features:
  bot_user:
    display_name: istari
    always_online: true
  slash_commands:
    - command: /istari
      description: Show the status of istari or of a ticket, or admit a ticket to work
      usage_hint: status [ticket] | ready <ticket>
      should_escape: false
oauth_config:
  scopes:
    bot:
      - app_mentions:read
      - channels:history
      - channels:join
      - channels:manage
      - channels:read
      - chat:write
      - chat:write.customize
      - commands
      - groups:history
      - groups:read
      - groups:write
      - reactions:read
      - users:read
settings:
  event_subscriptions:
    bot_events:
      - app_mention
      - message.channels
      - message.groups
      - reaction_added
  interactivity:
    is_enabled: true
  org_deploy_enabled: false
  socket_mode_enabled: true
  token_rotation_enabled: false
`

// Manifest returns the Slack app manifest as YAML (spec section 6, step 1).
func Manifest() string {
	return manifest
}

// BotScopes returns the bot scopes of the manifest: the scopes istari doctor
// requires of the bot token (spec section 6). It reads them from the manifest,
// so that there is one list.
func BotScopes() []string {
	var m struct {
		OAuthConfig struct {
			Scopes struct {
				Bot []string `yaml:"bot"`
			} `yaml:"scopes"`
		} `yaml:"oauth_config"`
	}
	if err := yaml.Unmarshal([]byte(manifest), &m); err != nil {
		// The manifest is a constant; its test parses it.
		panic("slack: parse the manifest: " + err.Error())
	}
	return m.OAuthConfig.Scopes.Bot
}
