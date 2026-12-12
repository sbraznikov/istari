package main_test

import (
	"os"
	"strconv"
	"syscall"
	"testing"

	"github.com/sbraznikov/istari/internal/slack/slacktest"
)

func TestAHumanLinksTheirSlackUserAndTheIdentitySurvivesADaemonRestart(t *testing.T) {
	t.Parallel()
	s := slacktest.New(t)
	u := s.AddUser(slacktest.User{Name: "slack-name"})
	s.AddChannel(slacktest.Channel{Name: "web-agents", Member: true})
	dataDir := newDataDir(t)
	config := writeDaemonConfig(t, dataDir,
		"[slack]", "bot_token = "+strconv.Quote(s.BotToken),
		"[[project]]", `name = "web"`, `repo = "acme/web"`, `slack = { work = "#web-agents" }`)
	env := []string{"SLACK_API_URL=" + s.URL, "PATH=" + withoutHarness(t, os.Getenv("PATH"))}
	d := startSteppedDaemon(t, dataDir, config, env...)
	var linked struct{ Workspace, User, Actor string }
	d.mustCLI(t, &linked, "user", "link", u.ID, "--idempotency-key", "link-1")
	if linked.Workspace != "T0001" || linked.User != u.ID || linked.Actor != "human:tester" {
		t.Fatalf("linked identity = %+v, want T0001/%s as human:tester", linked, u.ID)
	}
	if err := d.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if err := d.wait(); err != nil {
		t.Fatal(err)
	}
	d = startSteppedDaemon(t, dataDir, config, env...)
	var resolved struct{ Workspace, User, Actor string }
	d.call(t, "user.resolve", map[string]string{"workspace": "T0001", "user": u.ID}, &resolved)
	if resolved != linked {
		t.Fatalf("identity after restart = %+v, want %+v", resolved, linked)
	}
	var events []struct{ Actor string }
	d.mustCLI(t, &events, "tail", "--type", "user.linked")
	if len(events) != 1 || events[0].Actor != "human:tester" {
		t.Fatalf("link events = %+v, want one event by human:tester", events)
	}
}
