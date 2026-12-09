package slack_test

import (
	"context"
	"errors"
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
	if err := c.ConnectionsOpen(context.Background(), s.AppToken); err != nil {
		t.Fatalf("apps.connections.open: %v", err)
	}
}

func TestABotTokenGivenAsTheAppTokenGivesSlacksError(t *testing.T) {
	t.Parallel()
	s := slacktest.New(t)
	c := slack.New(slack.Options{BaseURL: s.URL})
	err := c.ConnectionsOpen(context.Background(), s.BotToken)
	var se *slack.Error
	if !errors.As(err, &se) || se.Code != "not_allowed_token_type" {
		t.Fatalf("apps.connections.open error = %v, want Slack's not_allowed_token_type", err)
	}
}
