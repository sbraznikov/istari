package slack_test

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sbraznikov/istari/internal/core"
	"github.com/sbraznikov/istari/internal/slack"
	"github.com/sbraznikov/istari/internal/slack/slacktest"
	"github.com/sbraznikov/istari/internal/store"
)

// threadsFixture is a store with the ticket machine, the fake Slack with the
// work channel of project web, and Threads with its Outbox on top of them.
type threadsFixture struct {
	t       *testing.T
	ctx     context.Context
	store   *store.SQLite
	slack   *slacktest.Server
	work    slacktest.Channel
	tickets *core.Tickets
	outbox  *slack.Outbox
	threads *slack.Threads
}

func newThreadsFixture(t *testing.T) *threadsFixture {
	t.Helper()
	f := &threadsFixture{t: t, ctx: context.Background(), store: openStore(t, filepath.Join(t.TempDir(), "istari.db")), slack: slacktest.New(t)}
	f.work = f.slack.AddChannel(slacktest.Channel{Name: "web-agents", Member: true})
	f.tickets = core.NewTickets(f.store, core.TicketOptions{})
	f.outbox = slack.NewOutbox(slack.OutboxOptions{Store: f.store, Client: slack.New(slack.Options{BaseURL: f.slack.URL}), BotToken: f.slack.BotToken, Logf: t.Logf})
	f.threads = slack.NewThreads(slack.ThreadsOptions{Store: f.store, Outbox: f.outbox, Projects: map[string]slack.Channels{"web": {Work: f.work.ID}}, Logf: t.Logf})
	return f
}

// publish runs one step of Threads and flushes the Outbox.
func (f *threadsFixture) publish() {
	f.t.Helper()
	if err := f.threads.Step(f.ctx); err != nil {
		f.t.Fatalf("threads step: %v", err)
	}
	if err := f.outbox.Flush(f.ctx); err != nil {
		f.t.Fatalf("flush: %v", err)
	}
}

// create makes the ticket ref of project web in state new.
func (f *threadsFixture) create(ref, title string) {
	f.t.Helper()
	if _, err := f.tickets.CreateWith(f.ctx, "system", core.NewTicket{Ref: ref, Project: "web", Title: title, URL: "https://github.com/acme/web/issues/" + ref[strings.LastIndex(ref, "#")+1:]}); err != nil {
		f.t.Fatalf("create %s: %v", ref, err)
	}
}

// fire fires trigger on ref.
func (f *threadsFixture) fire(ref, trigger string) {
	f.t.Helper()
	if _, err := f.tickets.Fire(f.ctx, "system", ref, trigger); err != nil {
		f.t.Fatalf("fire %s on %s: %v", trigger, ref, err)
	}
}

// roots returns the top-level messages of the work channel.
func (f *threadsFixture) roots() []slacktest.Message {
	var roots []slacktest.Message
	for _, m := range f.slack.Messages() {
		if m.Channel == f.work.ID && m.ThreadTS == "" {
			roots = append(roots, m)
		}
	}
	return roots
}

// replies returns the replies under root.
func (f *threadsFixture) replies(root slacktest.Message) []slacktest.Message {
	var replies []slacktest.Message
	for _, m := range f.slack.Messages() {
		if m.ThreadTS == root.TS {
			replies = append(replies, m)
		}
	}
	return replies
}

func TestATicketHasOneRootCardForItsWholeLifeEditedInPlace(t *testing.T) {
	t.Parallel()
	f := newThreadsFixture(t)
	f.create("gh:acme/web#1", "Login page")
	f.publish()
	roots := f.roots()
	if len(roots) != 1 || !strings.Contains(roots[0].Text, "gh:acme/web#1") || !strings.Contains(roots[0].Text, "Login page") || roots[0].Username != "" {
		t.Fatalf("roots after create = %+v, want one card of gh:acme/web#1 by istari", roots)
	}

	if _, err := f.tickets.SetSize(f.ctx, "agent:refiner-1", "gh:acme/web#1", "L"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.tickets.SetPriority(f.ctx, "human:alex", "gh:acme/web#1", "P1"); err != nil {
		t.Fatal(err)
	}
	f.publish()
	f.publish()
	roots = f.roots()
	if len(roots) != 1 || roots[0].Edits == 0 {
		t.Fatalf("roots after size and priority = %+v, want the one card, edited", roots)
	}
	for _, want := range []string{"Size: L", "Priority: P1", "Stage: new"} {
		if !strings.Contains(roots[0].Text, want) {
			t.Errorf("card %q does not show %s", roots[0].Text, want)
		}
	}
}

func TestEachStageChangePostsOneReplyAndARestartPostsNoneTwice(t *testing.T) {
	t.Parallel()
	f := newThreadsFixture(t)
	f.create("gh:acme/web#1", "Login page")
	f.fire("gh:acme/web#1", "accept")
	f.publish()
	f.fire("gh:acme/web#1", "start")
	f.publish()

	// A new Threads on the same store is the daemon after a restart.
	restarted := slack.NewThreads(slack.ThreadsOptions{Store: f.store, Outbox: f.outbox, Projects: map[string]slack.Channels{"web": {Work: f.work.ID}}, Logf: t.Logf})
	if err := restarted.Step(f.ctx); err != nil {
		t.Fatalf("step after the restart: %v", err)
	}
	if err := f.outbox.Flush(f.ctx); err != nil {
		t.Fatalf("flush: %v", err)
	}

	roots := f.roots()
	if len(roots) != 1 || !strings.Contains(roots[0].Text, "Stage: planning") {
		t.Fatalf("roots = %+v, want one card at planning", roots)
	}
	var got []string
	for _, r := range f.replies(roots[0]) {
		got = append(got, r.Text)
	}
	want := []string{"Stage: new → ready (accept)", "Stage: ready → planning (start)"}
	if !slices.Equal(got, want) {
		t.Errorf("replies = %q, want %q", got, want)
	}
}
