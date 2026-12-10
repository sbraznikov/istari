package slack_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/sbraznikov/istari/internal/slack"
	"github.com/sbraznikov/istari/internal/slack/slacktest"
)

func TestAValidBotTokenGivesTheTeamAndTheBotUser(t *testing.T) {
	t.Parallel()
	s := slacktest.New(t)
	c := slack.New(slack.Options{BaseURL: s.URL})
	id, err := c.AuthTest(context.Background(), s.BotToken)
	if err != nil {
		t.Fatalf("auth.test: %v", err)
	}
	if id.Team != "Acme" || id.User != "istari" {
		t.Errorf("auth.test = %+v, want team Acme, user istari", id)
	}
}

func TestAuthTestOfTheBotTokenGivesTheScopesSlackGranted(t *testing.T) {
	t.Parallel()
	s := slacktest.New(t)
	s.SetScopes("chat:write", "commands")
	c := slack.New(slack.Options{BaseURL: s.URL})
	id, err := c.AuthTest(context.Background(), s.BotToken)
	if err != nil {
		t.Fatalf("auth.test: %v", err)
	}
	if want := []string{"chat:write", "commands"}; !slices.Equal(id.Scopes, want) {
		t.Errorf("scopes = %q, want %q", id.Scopes, want)
	}
}

func TestAnInvalidBotTokenGivesSlacksErrorWithoutTheToken(t *testing.T) {
	t.Parallel()
	s := slacktest.New(t)
	c := slack.New(slack.Options{BaseURL: s.URL})
	const token = "xoxb-not-a-real-token"
	_, err := c.AuthTest(context.Background(), token)
	var se *slack.Error
	if !errors.As(err, &se) || se.Code != "invalid_auth" {
		t.Fatalf("auth.test error = %v, want Slack's invalid_auth", err)
	}
	if strings.Contains(err.Error(), token) {
		t.Errorf("error %q contains the token", err)
	}
}

func TestAValidAppTokenOpensASocketModeConnection(t *testing.T) {
	t.Parallel()
	s := slacktest.New(t)
	c := slack.New(slack.Options{BaseURL: s.URL})
	if _, err := c.ConnectionsOpen(context.Background(), s.AppToken); err != nil {
		t.Fatalf("apps.connections.open: %v", err)
	}
}

func TestEnsureChannelCreatesAChannelThatDoesNotExist(t *testing.T) {
	t.Parallel()
	s := slacktest.New(t)
	c := slack.New(slack.Options{BaseURL: s.URL})
	id, created, err := c.EnsureChannel(context.Background(), s.BotToken, "#agents-ops")
	if err != nil {
		t.Fatalf("ensure channel: %v", err)
	}
	if !created {
		t.Error("created = false, want true")
	}
	got := s.Channels()
	if len(got) != 1 || got[0].Name != "agents-ops" || got[0].ID != id || !got[0].Member {
		t.Errorf("channels = %+v, want one agents-ops with id %s and the app as member", got, id)
	}
}

func TestEnsureChannelJoinsAPublicChannelThatExists(t *testing.T) {
	t.Parallel()
	s := slacktest.New(t)
	s.SetPageSize(1) // the channel is on the third page
	s.AddChannel(slacktest.Channel{Name: "general"})
	s.AddChannel(slacktest.Channel{Name: "random"})
	want := s.AddChannel(slacktest.Channel{Name: "agents-ops"})
	c := slack.New(slack.Options{BaseURL: s.URL})
	id, created, err := c.EnsureChannel(context.Background(), s.BotToken, "#agents-ops")
	if err != nil {
		t.Fatalf("ensure channel: %v", err)
	}
	if created || id != want.ID {
		t.Errorf("ensure channel = %s, created %v; want %s, joined", id, created, want.ID)
	}
	got := s.Channels()
	if len(got) != 3 || !got[2].Member {
		t.Errorf("channels = %+v, want the three channels and the app a member of agents-ops", got)
	}
}

func TestEnsureChannelTellsToInviteTheAppToAPrivateChannel(t *testing.T) {
	t.Parallel()
	s := slacktest.New(t)
	s.AddChannel(slacktest.Channel{Name: "agents-ops", Private: true})
	c := slack.New(slack.Options{BaseURL: s.URL})
	_, _, err := c.EnsureChannel(context.Background(), s.BotToken, "agents-ops")
	if err == nil || !strings.Contains(err.Error(), "invite the app") {
		t.Fatalf("ensure channel error = %v, want one that says to invite the app", err)
	}
}

func TestEnsureChannelUsesAPrivateChannelTheAppWasInvitedTo(t *testing.T) {
	t.Parallel()
	s := slacktest.New(t)
	want := s.AddChannel(slacktest.Channel{Name: "agents-ops", Private: true, Member: true})
	c := slack.New(slack.Options{BaseURL: s.URL})
	id, created, err := c.EnsureChannel(context.Background(), s.BotToken, "agents-ops")
	if err != nil {
		t.Fatalf("ensure channel: %v", err)
	}
	if created || id != want.ID {
		t.Errorf("ensure channel = %s, created %v; want %s, not created", id, created, want.ID)
	}
}

func TestChannelFindsAChannelByNameOnALaterPageAndSaysWhetherTheAppIsAMember(t *testing.T) {
	t.Parallel()
	s := slacktest.New(t)
	s.SetPageSize(1) // the channels are on the second and third page
	s.AddChannel(slacktest.Channel{Name: "general"})
	s.AddChannel(slacktest.Channel{Name: "agents-ops", Member: true})
	s.AddChannel(slacktest.Channel{Name: "web-agents"})
	c := slack.New(slack.Options{BaseURL: s.URL})
	for _, tc := range []struct {
		name   string
		member bool
	}{
		{"#agents-ops", true},
		{"web-agents", false},
	} {
		ch, found, err := c.Channel(context.Background(), s.BotToken, tc.name)
		if err != nil {
			t.Fatalf("channel %s: %v", tc.name, err)
		}
		if !found || ch.IsMember != tc.member {
			t.Errorf("channel %s = %+v, found %v; want found, member %v", tc.name, ch, found, tc.member)
		}
	}
}

func TestChannelDoesNotFindAPrivateChannelTheAppIsNotIn(t *testing.T) {
	t.Parallel()
	s := slacktest.New(t)
	s.AddChannel(slacktest.Channel{Name: "web-decisions", Private: true})
	c := slack.New(slack.Options{BaseURL: s.URL})
	_, found, err := c.Channel(context.Background(), s.BotToken, "#web-decisions")
	if err != nil {
		t.Fatalf("channel: %v", err)
	}
	if found {
		t.Error("found = true, want false: the app cannot see a private channel it is not in")
	}
}

func TestABotTokenGivenAsTheAppTokenGivesSlacksError(t *testing.T) {
	t.Parallel()
	s := slacktest.New(t)
	c := slack.New(slack.Options{BaseURL: s.URL})
	_, err := c.ConnectionsOpen(context.Background(), s.BotToken)
	var se *slack.Error
	if !errors.As(err, &se) || se.Code != "not_allowed_token_type" {
		t.Fatalf("apps.connections.open error = %v, want Slack's not_allowed_token_type", err)
	}
}
