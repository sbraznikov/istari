package slack_test

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sbraznikov/istari/internal/slack"
	"github.com/sbraznikov/istari/internal/slack/slacktest"
	"github.com/sbraznikov/istari/internal/store"
)

type postTransport struct {
	after func()
}

func (p postTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	res, err := http.DefaultTransport.RoundTrip(r)
	if err == nil && r.URL.Path == "/chat.postMessage" {
		p.after()
	}
	return res, err
}

func TestAcceptedMessagesAreRecoveredAfterAStopBeforeTheStoreAppend(t *testing.T) {
	t.Parallel()
	for _, reply := range []bool{false, true} {
		t.Run(map[bool]string{false: "root", true: "reply"}[reply], func(t *testing.T) {
			t.Parallel()
			s := slacktest.New(t)
			work := s.AddChannel(slacktest.Channel{Name: "work", Member: true})
			path := filepath.Join(t.TempDir(), "istari.db")
			st := openStore(t, path)
			ctx := t.Context()
			client := slack.New(slack.Options{BaseURL: s.URL})
			o := slack.NewOutbox(slack.OutboxOptions{Store: st, Client: client, BotToken: s.BotToken})
			m := slack.Message{Channel: work.ID, Thread: "ticket", Root: true, Text: "card"}
			want := 1
			if reply {
				if err := o.Enqueue(ctx, m); err != nil {
					t.Fatal(err)
				}
				if err := o.Flush(ctx); err != nil {
					t.Fatal(err)
				}
				m.Root, m.Text = false, "Stage: new → ready"
				want = 2
			}
			if err := o.Enqueue(ctx, m); err != nil {
				t.Fatal(err)
			}
			client = slack.New(slack.Options{BaseURL: s.URL, HTTPClient: &http.Client{Transport: postTransport{after: func() {
				if err := st.Close(); err != nil {
					t.Error(err)
				}
			}}}})
			o = slack.NewOutbox(slack.OutboxOptions{Store: st, Client: client, BotToken: s.BotToken})
			if err := o.Flush(ctx); err == nil {
				t.Fatal("flush after store close succeeded")
			}
			o = slack.NewOutbox(slack.OutboxOptions{Store: openStore(t, path), Client: slack.New(slack.Options{BaseURL: s.URL}), BotToken: s.BotToken})
			if err := o.Flush(ctx); err != nil {
				t.Fatal(err)
			}
			if got := s.Messages(); len(got) != want {
				t.Fatalf("messages = %+v, want %d", got, want)
			}
		})
	}
}

type lostResponseTransport struct{}

func (lostResponseTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	res, err := http.DefaultTransport.RoundTrip(r)
	if err == nil && r.URL.Path == "/chat.postMessage" {
		// The server accepted the post, but its response never reaches the client.
		_ = res.Body.Close() // Safe to drop: the response is discarded.
		return nil, errors.New("response lost")
	}
	return res, err
}

func TestAnAcceptedPostWithALostResponseIsNotPostedAgain(t *testing.T) {
	t.Parallel()
	s := slacktest.New(t)
	work := s.AddChannel(slacktest.Channel{Name: "work", Member: true})
	st := openStore(t, filepath.Join(t.TempDir(), "istari.db"))
	ctx := t.Context()
	client := slack.New(slack.Options{BaseURL: s.URL, HTTPClient: &http.Client{Transport: lostResponseTransport{}}})
	o := slack.NewOutbox(slack.OutboxOptions{Store: st, Client: client, BotToken: s.BotToken})
	if err := o.Enqueue(ctx, slack.Message{Channel: work.ID, Thread: "ticket", Root: true, Text: "card"}); err != nil {
		t.Fatal(err)
	}
	if err := o.Flush(ctx); err == nil {
		t.Fatal("flush with lost response succeeded")
	}
	o = slack.NewOutbox(slack.OutboxOptions{Store: st, Client: slack.New(slack.Options{BaseURL: s.URL}), BotToken: s.BotToken})
	if err := o.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if got := s.Messages(); len(got) != 1 {
		t.Fatalf("messages = %+v, want one", got)
	}
}

// openStore opens the SQLite store at path and closes it when the test ends.
func openStore(t *testing.T, path string) *store.SQLite {
	t.Helper()
	st, err := store.Open(path)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() }) // Safe to drop: the test is over, and a close error changes no result.
	return st
}

func TestQueuedMessagesWaitWhileSlackIsUnavailableAndGoOutOnceInOrder(t *testing.T) {
	t.Parallel()
	s := slacktest.New(t)
	ops := s.AddChannel(slacktest.Channel{Name: "agents-ops", Member: true})
	o := slack.NewOutbox(slack.OutboxOptions{
		Store:    openStore(t, filepath.Join(t.TempDir(), "istari.db")),
		Client:   slack.New(slack.Options{BaseURL: s.URL}),
		BotToken: s.BotToken,
	})
	ctx := context.Background()
	s.SetAvailable(false)
	for _, text := range []string{"one", "two", "three"} {
		if err := o.Enqueue(ctx, slack.Message{Channel: ops.ID, Text: text}); err != nil {
			t.Fatalf("enqueue %s: %v", text, err)
		}
	}
	if err := o.Flush(ctx); err == nil {
		t.Error("flush while Slack is unavailable gave no error")
	} else if strings.Contains(err.Error(), s.BotToken) {
		t.Errorf("flush error %q contains the bot token", err)
	}
	if got := s.Messages(); len(got) != 0 {
		t.Fatalf("posted while Slack is unavailable = %+v, want none", got)
	}
	s.SetAvailable(true)
	if err := o.Flush(ctx); err != nil {
		t.Fatalf("flush: %v", err)
	}
	if err := o.Flush(ctx); err != nil {
		t.Fatalf("second flush: %v", err)
	}
	want := []slacktest.Message{
		{Channel: ops.ID, TS: "1700000000.000001", Text: "one"},
		{Channel: ops.ID, TS: "1700000000.000002", Text: "two"},
		{Channel: ops.ID, TS: "1700000000.000003", Text: "three"},
	}
	if got := s.Messages(); !slices.Equal(got, want) {
		t.Errorf("posted = %+v, want %+v", got, want)
	}
}

func TestTheSendQueueSurvivesARestart(t *testing.T) {
	t.Parallel()
	s := slacktest.New(t)
	ops := s.AddChannel(slacktest.Channel{Name: "agents-ops", Member: true})
	path := filepath.Join(t.TempDir(), "istari.db")
	ctx := context.Background()
	s.SetAvailable(false)
	before := openStore(t, path)
	o := slack.NewOutbox(slack.OutboxOptions{Store: before, Client: slack.New(slack.Options{BaseURL: s.URL}), BotToken: s.BotToken})
	for _, text := range []string{"one", "two"} {
		if err := o.Enqueue(ctx, slack.Message{Channel: ops.ID, Text: text}); err != nil {
			t.Fatalf("enqueue %s: %v", text, err)
		}
	}
	if err := before.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	s.SetAvailable(true)
	after := slack.NewOutbox(slack.OutboxOptions{Store: openStore(t, path), Client: slack.New(slack.Options{BaseURL: s.URL}), BotToken: s.BotToken})
	if err := after.Flush(ctx); err != nil {
		t.Fatalf("flush after the restart: %v", err)
	}
	want := []slacktest.Message{{Channel: ops.ID, TS: "1700000000.000001", Text: "one"}, {Channel: ops.ID, TS: "1700000000.000002", Text: "two"}}
	if got := s.Messages(); !slices.Equal(got, want) {
		t.Errorf("posted = %+v, want %+v", got, want)
	}
}

func TestAMessageThatSlackRefusesDoesNotHoldTheMessagesBehindIt(t *testing.T) {
	t.Parallel()
	s := slacktest.New(t)
	ops := s.AddChannel(slacktest.Channel{Name: "agents-ops", Member: true})
	outside := s.AddChannel(slacktest.Channel{Name: "general", Member: false})
	o := slack.NewOutbox(slack.OutboxOptions{
		Store:    openStore(t, filepath.Join(t.TempDir(), "istari.db")),
		Client:   slack.New(slack.Options{BaseURL: s.URL}),
		BotToken: s.BotToken,
		Logf:     t.Logf,
	})
	ctx := context.Background()
	for _, m := range []slack.Message{{Channel: "C9999", Text: "gone"}, {Channel: outside.ID, Text: "outside"}, {Channel: ops.ID, Text: "two"}} {
		if err := o.Enqueue(ctx, m); err != nil {
			t.Fatalf("enqueue %s: %v", m.Text, err)
		}
	}
	if err := o.Flush(ctx); err != nil {
		t.Fatalf("flush: %v", err)
	}
	if err := o.Enqueue(ctx, slack.Message{Channel: ops.ID, Text: "three"}); err != nil {
		t.Fatalf("enqueue three: %v", err)
	}
	if err := o.Flush(ctx); err != nil {
		t.Fatalf("second flush: %v", err)
	}
	want := []slacktest.Message{{Channel: ops.ID, TS: "1700000000.000001", Text: "two"}, {Channel: ops.ID, TS: "1700000000.000002", Text: "three"}}
	if got := s.Messages(); !slices.Equal(got, want) {
		t.Errorf("posted = %+v, want %+v", got, want)
	}
}

func TestAThreadHasOneRootEditedInPlaceAndItsRepliesWaitForIt(t *testing.T) {
	t.Parallel()
	s := slacktest.New(t)
	work := s.AddChannel(slacktest.Channel{Name: "web-agents", Member: true})
	path := filepath.Join(t.TempDir(), "istari.db")
	ctx := context.Background()
	before := openStore(t, path)
	o := slack.NewOutbox(slack.OutboxOptions{Store: before, Client: slack.New(slack.Options{BaseURL: s.URL}), BotToken: s.BotToken})
	for _, m := range []slack.Message{
		{Channel: work.ID, Thread: "gh:acme/web#1", Username: "planner-1", Text: "plan"},
		{Channel: work.ID, Thread: "gh:acme/web#1", Root: true, Text: "card: new"},
		{Channel: work.ID, Thread: "gh:acme/web#1", Root: true, Text: "card: planned"},
	} {
		if err := o.Enqueue(ctx, m); err != nil {
			t.Fatalf("enqueue %s: %v", m.Text, err)
		}
	}
	if err := o.Flush(ctx); err != nil {
		t.Fatalf("flush: %v", err)
	}
	if err := before.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	after := slack.NewOutbox(slack.OutboxOptions{Store: openStore(t, path), Client: slack.New(slack.Options{BaseURL: s.URL}), BotToken: s.BotToken})
	if err := after.Enqueue(ctx, slack.Message{Channel: work.ID, Thread: "gh:acme/web#1", Username: "reviewer-1", Text: "review"}); err != nil {
		t.Fatalf("enqueue after the restart: %v", err)
	}
	if err := after.Flush(ctx); err != nil {
		t.Fatalf("flush after the restart: %v", err)
	}
	want := []slacktest.Message{
		{Channel: work.ID, TS: "1700000000.000001", Text: "card: planned", Edits: 1},
		{Channel: work.ID, TS: "1700000000.000002", ThreadTS: "1700000000.000001", Username: "planner-1", Text: "plan"},
		{Channel: work.ID, TS: "1700000000.000003", ThreadTS: "1700000000.000001", Username: "reviewer-1", Text: "review"},
	}
	if got := s.Messages(); !slices.Equal(got, want) {
		t.Errorf("posted = %+v, want %+v", got, want)
	}
}

func TestARefusedBotTokenKeepsTheMessagesInTheQueue(t *testing.T) {
	t.Parallel()
	s := slacktest.New(t)
	ops := s.AddChannel(slacktest.Channel{Name: "agents-ops", Member: true})
	st := openStore(t, filepath.Join(t.TempDir(), "istari.db"))
	client := slack.New(slack.Options{BaseURL: s.URL})
	ctx := context.Background()
	revoked := slack.NewOutbox(slack.OutboxOptions{Store: st, Client: client, BotToken: "xoxb-revoked", Logf: t.Logf})
	if err := revoked.Enqueue(ctx, slack.Message{Channel: ops.ID, Text: "one"}); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	if err := revoked.Flush(ctx); err == nil {
		t.Error("flush with a refused bot token gave no error")
	}
	renewed := slack.NewOutbox(slack.OutboxOptions{Store: st, Client: client, BotToken: s.BotToken, Logf: t.Logf})
	if err := renewed.Flush(ctx); err != nil {
		t.Fatalf("flush with a new bot token: %v", err)
	}
	want := []slacktest.Message{{Channel: ops.ID, TS: "1700000000.000001", Text: "one"}}
	if got := s.Messages(); !slices.Equal(got, want) {
		t.Errorf("posted = %+v, want %+v", got, want)
	}
}
