package main_test

import (
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/sbraznikov/istari/internal/slack/slacktest"
)

func TestASteppedDaemonPublishesTheTicketCardAndAStageChangeInTheWorkChannel(t *testing.T) {
	t.Parallel()
	s := slacktest.New(t)
	work := s.AddChannel(slacktest.Channel{Name: "web-agents", Member: true})
	dataDir := newDataDir(t)
	config := writeDaemonConfig(t, dataDir,
		"[slack]", "bot_token = "+strconv.Quote(s.BotToken),
		"[[project]]", `name = "web"`, `repo = "acme/web"`, `slack = { work = "#web-agents" }`)
	d := startSteppedDaemon(t, dataDir, config, "SLACK_API_URL="+s.URL, "PATH="+withoutHarness(t, os.Getenv("PATH")))
	ref := "gh:acme/web#1"
	createTicket(t, d, ref)
	d.call(t, "ticket.fire", map[string]any{"actor": "human:alex", "ref": ref, "trigger": "cancel"}, nil)
	if got := s.Messages(); len(got) != 0 {
		t.Fatalf("a stepped daemon posted to Slack before a slack step: %+v", got)
	}

	d.step(t, "slack")
	msgs := s.Messages()
	if len(msgs) != 2 {
		t.Fatalf("Slack after the slack step = %+v, want the card and one reply\ndaemon:\n%s", msgs, d.logged())
	}
	card, reply := msgs[0], msgs[1]
	if card.Channel != work.ID || card.ThreadTS != "" || !strings.Contains(card.Text, ref) || !strings.Contains(card.Text, "Outcome: canceled") {
		t.Errorf("card = %+v, want the root of %s in #web-agents with its outcome", card, ref)
	}
	if reply.ThreadTS != card.TS || reply.Text != "Stage: new → canceled (cancel)" {
		t.Errorf("reply = %+v, want the stage change in the thread of the card", reply)
	}
}

func TestADaemonWithoutASlackBotTokenPostsNothingAndSaysWhy(t *testing.T) {
	t.Parallel()
	s := slacktest.New(t)
	s.AddChannel(slacktest.Channel{Name: "web-agents", Member: true})
	dataDir := newDataDir(t)
	config := writeDaemonConfig(t, dataDir,
		"[slack]", `bot_token = "env:ISTARI_TEST_NO_SUCH_TOKEN"`,
		"[[project]]", `name = "web"`, `repo = "acme/web"`, `slack = { work = "#web-agents" }`)
	d := startSteppedDaemon(t, dataDir, config, "SLACK_API_URL="+s.URL, "PATH="+withoutHarness(t, os.Getenv("PATH")))
	if status, body := d.stepStatus(t, "slack"); status != 409 || !strings.Contains(body, "Slack") {
		t.Errorf("slack step without a bot token: %d %s, want 409 saying Slack is off", status, body)
	}
	if !strings.Contains(d.logged(), "slack: off") {
		t.Errorf("the daemon log does not say Slack is off:\n%s", d.logged())
	}
	if n := s.Requests(); n != 0 {
		t.Errorf("Slack got %d requests, want none", n)
	}
}
