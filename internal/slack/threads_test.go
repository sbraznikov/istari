package slack_test

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sbraznikov/istari/internal/core"
	"github.com/sbraznikov/istari/internal/slack"
	"github.com/sbraznikov/istari/internal/slack/slacktest"
	"github.com/sbraznikov/istari/internal/store"
	"github.com/sbraznikov/istari/internal/tickets"
	"github.com/sbraznikov/istari/internal/tickets/journal"
	"github.com/sbraznikov/istari/internal/vcs"
)

// threadsFixture is a store with the ticket machine, the fake Slack with the
// work channel of project web, and Threads with its Outbox on top of them.
type threadsFixture struct {
	t       *testing.T
	store   *store.SQLite
	slack   *slacktest.Server
	work    slacktest.Channel
	tickets *core.Tickets
	outbox  *slack.Outbox
	threads *slack.Threads
}

func newThreadsFixture(t *testing.T) *threadsFixture {
	t.Helper()
	f := &threadsFixture{t: t, store: openStore(t, filepath.Join(t.TempDir(), "istari.db")), slack: slacktest.New(t)}
	f.work = f.slack.AddChannel(slacktest.Channel{Name: "web-agents", Member: true})
	f.tickets = core.NewTickets(f.store, core.TicketOptions{})
	f.outbox = slack.NewOutbox(slack.OutboxOptions{Store: f.store, Client: slack.New(slack.Options{BaseURL: f.slack.URL}), BotToken: f.slack.BotToken, Logf: t.Logf})
	f.threads = slack.NewThreads(slack.ThreadsOptions{Store: f.store, Outbox: f.outbox, Projects: map[string]slack.Channels{"web": {Work: f.work.ID}}})
	return f
}

// publish runs one step of Threads and flushes the Outbox.
func (f *threadsFixture) publish() {
	f.t.Helper()
	if err := f.threads.Step(f.t.Context()); err != nil {
		f.t.Fatalf("threads step: %v", err)
	}
	if err := f.outbox.Flush(f.t.Context()); err != nil {
		f.t.Fatalf("flush: %v", err)
	}
}

// create makes the ticket ref of project web in state new.
func (f *threadsFixture) create(ref, title string) {
	f.t.Helper()
	if _, err := f.tickets.CreateWith(f.t.Context(), "system", core.NewTicket{Ref: ref, Project: "web", Title: title, URL: "https://github.com/acme/web/issues/" + ref[strings.LastIndex(ref, "#")+1:]}); err != nil {
		f.t.Fatalf("create %s: %v", ref, err)
	}
}

// fire fires trigger on ref.
func (f *threadsFixture) fire(ref, trigger string) {
	f.t.Helper()
	if _, err := f.tickets.Fire(f.t.Context(), "system", ref, trigger); err != nil {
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

	if _, err := f.tickets.SetSize(f.t.Context(), "agent:refiner-1", "gh:acme/web#1", "L"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.tickets.SetPriority(f.t.Context(), "human:alex", "gh:acme/web#1", "P1"); err != nil {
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
	restarted := slack.NewThreads(slack.ThreadsOptions{Store: f.store, Outbox: f.outbox, Projects: map[string]slack.Channels{"web": {Work: f.work.ID}}})
	if err := restarted.Step(f.t.Context()); err != nil {
		t.Fatalf("step after the restart: %v", err)
	}
	if err := f.outbox.Flush(f.t.Context()); err != nil {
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

// journal appends entry e to the journal of ref, in istari's log only.
func (f *threadsFixture) journal(ref string, e journal.Entry) {
	f.t.Helper()
	r, err := tickets.ParseRef(ref)
	if err != nil {
		f.t.Fatal(err)
	}
	if err := journal.New(nil, f.store, nil).Append(f.t.Context(), r, e); err != nil {
		f.t.Fatalf("journal %s of %s: %v", e.Kind, ref, err)
	}
}

func TestThePlanAndTheReviewAreRepliesUnderTheRoleNameAndTheTranscriptIsNot(t *testing.T) {
	t.Parallel()
	f := newThreadsFixture(t)
	ref := "gh:acme/web#1"
	f.create(ref, "Login page")
	f.fire(ref, "accept")
	f.journal(ref, journal.Entry{Kind: journal.Plan, Actor: "agent:planner-1", Plan: &journal.PlanEntry{
		Summary: "Add the login form.", Slices: []string{"form renders", "form submits"}}})
	f.journal(ref, journal.Entry{Kind: journal.Checkpoint, Actor: "agent:implementer-2", Checkpoint: &journal.CheckpointEntry{Done: "secret checkpoint"}})
	if _, err := f.store.Append(f.t.Context(), store.Event{Type: "run.tool", Actor: "agent:implementer-2", Ticket: ref, Payload: []byte(`{"tool":"Bash"}`)}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.Append(f.t.Context(), store.Event{Type: "run.usage", Actor: "agent:implementer-2", Ticket: ref, Payload: []byte(`{"total_usd":1}`)}); err != nil {
		t.Fatal(err)
	}
	f.journal(ref, journal.Entry{Kind: journal.Review, Actor: "agent:reviewer-1", Review: &journal.ReviewEntry{
		Verdict: "changes_requested", Summary: "Two findings.", Findings: []string{"one", "two"}}})
	f.publish()

	roots := f.roots()
	if len(roots) != 1 {
		t.Fatalf("roots = %+v, want one card", roots)
	}
	type reply struct{ author, text string }
	var got []reply
	for _, r := range f.replies(roots[0]) {
		got = append(got, reply{r.Username, r.Text})
	}
	want := []reply{
		{"", "Stage: new → ready (accept)"},
		{"planner-1", "Plan: Add the login form.\n1. form renders\n2. form submits"},
		{"reviewer-1", "Review: changes_requested, 2 findings. Two findings."},
	}
	if !slices.Equal(got, want) {
		t.Errorf("replies = %q, want %q", got, want)
	}
	if n := len(f.slack.Messages()); n != 1+len(want) {
		t.Errorf("Slack got %d messages, want the card and %d replies: %+v", n, len(want), f.slack.Messages())
	}
}

func TestAFinishedTicketsCardShowsTheOutcomeAndTheMergedPullRequest(t *testing.T) {
	t.Parallel()
	f := newThreadsFixture(t)
	f.create("gh:acme/web#1", "Login page")
	f.create("gh:acme/web#2", "Old idea")
	f.publish()
	if err := vcs.NewWatcher(nil, f.store, vcs.WatcherOptions{}).Track(f.t.Context(), "gh:acme/web#1", "acme/web", vcs.Opened{Number: 12, URL: "https://github.com/acme/web/pull/12"}); err != nil {
		t.Fatal(err)
	}
	f.fire("gh:acme/web#1", "complete")
	f.fire("gh:acme/web#2", "cancel")
	f.publish()

	roots := f.roots()
	if len(roots) != 2 {
		t.Fatalf("roots = %+v, want one per ticket", roots)
	}
	if want := "Outcome: done, merged <https://github.com/acme/web/pull/12|#12>"; !strings.Contains(roots[0].Text, want) {
		t.Errorf("card of the done ticket %q does not show %q", roots[0].Text, want)
	}
	if want := "Outcome: canceled"; !strings.Contains(roots[1].Text, want) {
		t.Errorf("card of the canceled ticket %q does not show %q", roots[1].Text, want)
	}
	if replies := f.replies(roots[0]); len(replies) != 1 {
		t.Errorf("replies of the done ticket = %+v, want the thread kept with its one stage change", replies)
	}
}

func TestAQuestionIsATopLevelMessageInTheDecisionsChannelWithALinkInTheTicketThread(t *testing.T) {
	t.Parallel()
	f := newThreadsFixture(t)
	decisions := f.slack.AddChannel(slacktest.Channel{Name: "web-decisions", Member: true})
	f.threads = slack.NewThreads(slack.ThreadsOptions{Store: f.store, Outbox: f.outbox,
		Projects: map[string]slack.Channels{"web": {Work: f.work.ID, Decisions: decisions.ID}}})
	f.create("gh:acme/web#1", "Login page")
	f.journal("gh:acme/web#1", journal.Entry{Kind: journal.Question, Actor: "agent:implementer-2", ID: "r1-q1", Text: "Which login provider?"})
	f.publish()

	var asked []slacktest.Message
	for _, m := range f.slack.Messages() {
		if m.Channel == decisions.ID {
			asked = append(asked, m)
		}
	}
	if len(asked) != 1 || asked[0].ThreadTS != "" || asked[0].Username != "implementer-2" || !strings.Contains(asked[0].Text, "Which login provider?") {
		t.Fatalf("decisions channel = %+v, want one top-level question by implementer-2", asked)
	}
	roots := f.roots()
	if len(roots) != 1 {
		t.Fatalf("work channel roots = %+v, want only the card", roots)
	}
	replies := f.replies(roots[0])
	if len(replies) != 1 || !strings.Contains(replies[0].Text, permalink(asked[0])) {
		t.Errorf("ticket thread = %+v, want one reply with the link %s", replies, permalink(asked[0]))
	}
}

func TestWithOnlyAWorkChannelAQuestionIsATopLevelMessageThere(t *testing.T) {
	t.Parallel()
	f := newThreadsFixture(t)
	f.create("gh:acme/web#1", "Login page")
	f.journal("gh:acme/web#1", journal.Entry{Kind: journal.Question, Actor: "agent:implementer-2", ID: "r1-q1", Text: "Which login provider?"})
	f.publish()

	roots := f.roots()
	if len(roots) != 2 || roots[1].Username != "implementer-2" || !strings.Contains(roots[1].Text, "Which login provider?") {
		t.Fatalf("work channel roots = %+v, want the card and the question, top-level", roots)
	}
	if replies := f.replies(roots[0]); len(replies) != 1 || !strings.Contains(replies[0].Text, permalink(roots[1])) {
		t.Errorf("ticket thread = %+v, want one reply with the link %s", replies, permalink(roots[1]))
	}
}

// permalink is the link the fake Slack gives to the message m.
func permalink(m slacktest.Message) string {
	return "https://acme.slack.com/archives/" + m.Channel + "/p" + strings.ReplaceAll(m.TS, ".", "")
}

func TestParentAndChildTicketsHaveTheirOwnThreadsWithLinksToEachOther(t *testing.T) {
	t.Parallel()
	f := newThreadsFixture(t)
	f.create("gh:acme/web#1", "Checkout")
	f.create("gh:acme/web#2", "Checkout: cart")
	f.create("gh:acme/web#3", "Checkout: payment")
	f.publish()
	if _, err := f.tickets.SetChildren(f.t.Context(), "agent:planner-1", "gh:acme/web#1", []string{"gh:acme/web#2", "gh:acme/web#3"}); err != nil {
		t.Fatal(err)
	}
	f.publish()

	roots := f.roots()
	if len(roots) != 3 {
		t.Fatalf("roots = %+v, want one per ticket", roots)
	}
	parent, cart, payment := roots[0], roots[1], roots[2]
	for _, child := range []slacktest.Message{cart, payment} {
		if !strings.Contains(parent.Text, "<"+permalink(child)+"|") {
			t.Errorf("parent card %q has no link to the child thread %s", parent.Text, permalink(child))
		}
		if !strings.Contains(child.Text, "Parent: <"+permalink(parent)+"|gh:acme/web#1>") {
			t.Errorf("child card %q has no link to the parent thread %s", child.Text, permalink(parent))
		}
	}
}

func TestParentAndChildLinksExistWhenTheSplitPrecedesTheFirstPublish(t *testing.T) {
	t.Parallel()
	f := newThreadsFixture(t)
	f.create("gh:acme/web#1", "Checkout")
	f.create("gh:acme/web#2", "Cart")
	if _, err := f.tickets.SetChildren(f.t.Context(), "agent:planner-1", "gh:acme/web#1", []string{"gh:acme/web#2"}); err != nil {
		t.Fatal(err)
	}
	f.publish()
	roots := f.roots()
	if len(roots) != 2 {
		t.Fatalf("roots = %+v, want two", roots)
	}
	if !strings.Contains(roots[0].Text, permalink(roots[1])) || !strings.Contains(roots[1].Text, permalink(roots[0])) {
		t.Errorf("cards = %+v, want links in both directions", roots)
	}
}

func TestUsageUpdatesTheCardCostWithoutPostingAReply(t *testing.T) {
	t.Parallel()
	f := newThreadsFixture(t)
	ref := "gh:acme/web#1"
	f.create(ref, "Login page")
	f.publish()
	// Feed the subscriber the event and projection of a running agent.
	if _, err := f.store.Append(f.t.Context(), store.Event{Type: "run.usage", Ticket: ref, Payload: []byte(`{"total_usd":1.25}`)},
		store.Change{Kind: "run", ID: "r1", Data: []byte(`{"id":"r1","ticket":"gh:acme/web#1","state":"running","estimate":{"cost_usd":1.25}}`)}); err != nil {
		t.Fatal(err)
	}
	f.publish()
	roots := f.roots()
	if len(roots) != 1 || !strings.Contains(roots[0].Text, "Cost: $1.25") {
		t.Fatalf("cards = %+v, want one card with cost $1.25", roots)
	}
	if replies := f.replies(roots[0]); len(replies) != 0 {
		t.Errorf("usage replies = %+v, want none", replies)
	}
}
