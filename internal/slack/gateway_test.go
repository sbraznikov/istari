package slack_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sbraznikov/istari/internal/slack"
	"github.com/sbraznikov/istari/internal/slack/slacktest"
)

// runGateway starts g.Run and stops it when the test ends. It returns a
// channel that gives the error of Run.
func runGateway(t *testing.T, g *slack.Gateway) <-chan error {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	var wg sync.WaitGroup
	wg.Go(func() { done <- g.Run(ctx) })
	t.Cleanup(func() {
		cancel()
		wg.Wait()
	})
	return done
}

// waitCtx is the deadline of one wait on the fake.
func waitCtx(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func TestTheGatewayAcknowledgesAnEnvelopeAndHandsItsPayloadToTheHandler(t *testing.T) {
	t.Parallel()
	s := slacktest.New(t)
	got := make(chan slack.Envelope, 1)
	g := slack.NewGateway(slack.GatewayOptions{
		Client:   slack.New(slack.Options{BaseURL: s.URL}),
		AppToken: s.AppToken,
		Handle:   func(_ context.Context, e slack.Envelope) { got <- e },
	})
	runGateway(t, g)
	ctx := waitCtx(t)
	sock, err := s.NextSocket(ctx)
	if err != nil {
		t.Fatalf("wait for the Socket Mode connection: %v", err)
	}
	if err := sock.Push(ctx, slacktest.Envelope{ID: "env-1", Type: "events_api", Payload: `{"event":{"type":"message","text":"hi"}}`}); err != nil {
		t.Fatalf("push envelope: %v", err)
	}
	ack, err := sock.Ack(ctx)
	if err != nil {
		t.Fatalf("wait for the ack: %v", err)
	}
	if ack != "env-1" {
		t.Errorf("ack envelope_id = %q, want env-1", ack)
	}
	select {
	case e := <-got:
		var p struct {
			Event struct {
				Text string `json:"text"`
			} `json:"event"`
		}
		if err := json.Unmarshal(e.Payload, &p); err != nil {
			t.Fatalf("decode payload %s: %v", e.Payload, err)
		}
		if e.ID != "env-1" || e.Type != "events_api" || p.Event.Text != "hi" {
			t.Errorf("handled envelope = %s %s %s, want env-1 events_api with text hi", e.ID, e.Type, e.Payload)
		}
	case <-ctx.Done():
		t.Fatal("the handler got no envelope")
	}
}

func TestTheGatewayAcknowledgesAnEnvelopeLargerThanTheWebSocketDefaultLimit(t *testing.T) {
	t.Parallel()
	s := slacktest.New(t)
	g := slack.NewGateway(slack.GatewayOptions{
		Client:   slack.New(slack.Options{BaseURL: s.URL}),
		AppToken: s.AppToken,
		Handle:   func(context.Context, slack.Envelope) {},
	})
	runGateway(t, g)
	ctx := waitCtx(t)
	sock, err := s.NextSocket(ctx)
	if err != nil {
		t.Fatalf("wait for the Socket Mode connection: %v", err)
	}
	// 100 KiB of text: a long message with blocks can be this large.
	text := strings.Repeat("x", 100<<10)
	if err := sock.Push(ctx, slacktest.Envelope{ID: "env-large", Type: "events_api", Payload: `{"event":{"text":"` + text + `"}}`}); err != nil {
		t.Fatalf("push envelope: %v", err)
	}
	ack, err := sock.Ack(ctx)
	if err != nil {
		t.Fatalf("wait for the ack: %v", err)
	}
	if ack != "env-large" {
		t.Errorf("ack envelope_id = %q, want env-large", ack)
	}
}

// pushAndAck pushes an envelope with id on sock and checks that the gateway
// acknowledges it.
func pushAndAck(ctx context.Context, t *testing.T, sock *slacktest.Socket, id string) {
	t.Helper()
	if err := sock.Push(ctx, slacktest.Envelope{ID: id, Type: "events_api", Payload: `{}`}); err != nil {
		t.Fatalf("push envelope %s: %v", id, err)
	}
	ack, err := sock.Ack(ctx)
	if err != nil {
		t.Fatalf("wait for the ack of %s: %v", id, err)
	}
	if ack != id {
		t.Errorf("ack envelope_id = %q, want %s", ack, id)
	}
}

func TestTheGatewayReconnectsAfterADroppedConnection(t *testing.T) {
	t.Parallel()
	s := slacktest.New(t)
	g := slack.NewGateway(slack.GatewayOptions{
		Client:   slack.New(slack.Options{BaseURL: s.URL}),
		AppToken: s.AppToken,
		Handle:   func(context.Context, slack.Envelope) {},
		Backoff:  time.Millisecond,
	})
	runGateway(t, g)
	ctx := waitCtx(t)
	first, err := s.NextSocket(ctx)
	if err != nil {
		t.Fatalf("wait for the first connection: %v", err)
	}
	first.Drop()
	second, err := s.NextSocket(ctx)
	if err != nil {
		t.Fatalf("wait for a new connection after the drop: %v", err)
	}
	pushAndAck(ctx, t, second, "env-after-drop")
}

func TestTheGatewayReconnectsWhenSlackSendsADisconnectMessage(t *testing.T) {
	t.Parallel()
	s := slacktest.New(t)
	g := slack.NewGateway(slack.GatewayOptions{
		Client:   slack.New(slack.Options{BaseURL: s.URL}),
		AppToken: s.AppToken,
		Handle:   func(context.Context, slack.Envelope) {},
		Backoff:  time.Millisecond,
	})
	runGateway(t, g)
	ctx := waitCtx(t)
	first, err := s.NextSocket(ctx)
	if err != nil {
		t.Fatalf("wait for the first connection: %v", err)
	}
	if err := first.Disconnect(ctx, "refresh_requested"); err != nil {
		t.Fatalf("send disconnect: %v", err)
	}
	second, err := s.NextSocket(ctx)
	if err != nil {
		t.Fatalf("wait for a new connection after the disconnect message: %v", err)
	}
	pushAndAck(ctx, t, second, "env-after-refresh")
}

func TestTheGatewayTriesAgainWhileSlackIsUnavailable(t *testing.T) {
	t.Parallel()
	s := slacktest.New(t)
	s.SetAvailable(false)
	logged := make(chan string, 100)
	g := slack.NewGateway(slack.GatewayOptions{
		Client:   slack.New(slack.Options{BaseURL: s.URL}),
		AppToken: s.AppToken,
		Handle:   func(context.Context, slack.Envelope) {},
		Backoff:  time.Millisecond,
		Logf: func(format string, args ...any) {
			select {
			case logged <- fmt.Sprintf(format, args...):
			default:
			}
		},
	})
	done := runGateway(t, g)
	ctx := waitCtx(t)
	select {
	case <-logged: // the first try failed
	case err := <-done:
		t.Fatalf("run ended while Slack was unavailable: %v", err)
	case <-ctx.Done():
		t.Fatal("the gateway logged no failed try")
	}
	s.SetAvailable(true)
	sock, err := s.NextSocket(ctx)
	if err != nil {
		t.Fatalf("wait for the connection after Slack is back: %v", err)
	}
	pushAndAck(ctx, t, sock, "env-after-outage")
}

func TestQueuedMessagesGoOutOnceInOrderAfterTheGatewayReconnects(t *testing.T) {
	t.Parallel()
	s := slacktest.New(t)
	ops := s.AddChannel(slacktest.Channel{Name: "agents-ops", Member: true})
	client := slack.New(slack.Options{BaseURL: s.URL})
	o := slack.NewOutbox(slack.OutboxOptions{
		Store:    openStore(t, filepath.Join(t.TempDir(), "istari.db")),
		Client:   client,
		BotToken: s.BotToken,
	})
	flushed := make(chan error, 10)
	g := slack.NewGateway(slack.GatewayOptions{
		Client:   client,
		AppToken: s.AppToken,
		Handle:   func(context.Context, slack.Envelope) {},
		Backoff:  time.Millisecond,
		OnConnect: func(ctx context.Context) error {
			err := o.Flush(ctx)
			flushed <- err
			return err
		},
	})
	runGateway(t, g)
	ctx := waitCtx(t)
	first, err := s.NextSocket(ctx)
	if err != nil {
		t.Fatalf("wait for the first connection: %v", err)
	}
	waitFlush(ctx, t, flushed)
	s.SetAvailable(false)
	first.Drop()
	for _, text := range []string{"one", "two", "three"} {
		if err := o.Enqueue(ctx, slack.Message{Channel: ops.ID, Text: text}); err != nil {
			t.Fatalf("enqueue %s: %v", text, err)
		}
	}
	s.SetAvailable(true)
	if _, err := s.NextSocket(ctx); err != nil {
		t.Fatalf("wait for the connection after the drop: %v", err)
	}
	waitFlush(ctx, t, flushed)
	want := []slacktest.Message{
		{Channel: ops.ID, TS: "1700000000.000001", Text: "one"},
		{Channel: ops.ID, TS: "1700000000.000002", Text: "two"},
		{Channel: ops.ID, TS: "1700000000.000003", Text: "three"},
	}
	if got := s.Messages(); !slices.Equal(got, want) {
		t.Errorf("posted = %+v, want %+v", got, want)
	}
}

func TestTheGatewayTriesAFailedFlushAgainWhileTheConnectionStaysUp(t *testing.T) {
	t.Parallel()
	s := slacktest.New(t)
	ops := s.AddChannel(slacktest.Channel{Name: "agents-ops", Member: true})
	client := slack.New(slack.Options{BaseURL: s.URL})
	o := slack.NewOutbox(slack.OutboxOptions{
		Store:    openStore(t, filepath.Join(t.TempDir(), "istari.db")),
		Client:   client,
		BotToken: s.BotToken,
	})
	ctx := waitCtx(t)
	if err := o.Enqueue(ctx, slack.Message{Channel: ops.ID, Text: "one"}); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	s.FailNextPosts(2)
	flushed := make(chan error, 10)
	g := slack.NewGateway(slack.GatewayOptions{
		Client:   client,
		AppToken: s.AppToken,
		Handle:   func(context.Context, slack.Envelope) {},
		Backoff:  time.Millisecond,
		Logf:     t.Logf,
		OnConnect: func(ctx context.Context) error {
			err := o.Flush(ctx)
			flushed <- err
			return err
		},
	})
	runGateway(t, g)
	if _, err := s.NextSocket(ctx); err != nil {
		t.Fatalf("wait for the connection: %v", err)
	}
	for range 2 {
		select {
		case err := <-flushed:
			if err == nil {
				t.Fatal("flush worked although chat.postMessage failed")
			}
		case <-ctx.Done():
			t.Fatal("the gateway did not flush the send queue after the connect")
		}
	}
	waitFlush(ctx, t, flushed)
	want := []slacktest.Message{{Channel: ops.ID, TS: "1700000000.000001", Text: "one"}}
	if got := s.Messages(); !slices.Equal(got, want) {
		t.Errorf("posted = %+v, want %+v", got, want)
	}
	// The flush runs after a connect, so a connect between the tries would
	// show before the successful flush.
	if n := s.ConnectionsOpened(); n != 1 {
		t.Errorf("apps.connections.open calls = %d, want 1: the new try runs on the same connection", n)
	}
}

// waitFlush waits for a flush after a connect that worked.
func waitFlush(ctx context.Context, t *testing.T, flushed <-chan error) {
	t.Helper()
	select {
	case err := <-flushed:
		if err != nil {
			t.Fatalf("flush after the connect: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("the gateway did not flush the send queue after the connect")
	}
}

// lockedLog collects the lines of a gateway's Logf.
type lockedLog struct {
	mu    sync.Mutex // serializes the gateway's writes and the test's reads
	lines []string
	added chan struct{} // gets a value for each line, when there is room
}

func newLockedLog() *lockedLog {
	return &lockedLog{added: make(chan struct{}, 1)}
}

func (l *lockedLog) logf(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, fmt.Sprintf(format, args...))
	select {
	case l.added <- struct{}{}:
	default:
	}
}

func (l *lockedLog) text() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.lines, "\n")
}

func TestTheGatewayLogShowsNoTokenAndNoConnectionTicket(t *testing.T) {
	t.Parallel()
	s := slacktest.New(t)
	s.SetAvailable(false)
	s.RefuseNextSocket()
	logged := newLockedLog()
	g := slack.NewGateway(slack.GatewayOptions{
		Client:   slack.New(slack.Options{BaseURL: s.URL}),
		AppToken: s.AppToken,
		Handle:   func(context.Context, slack.Envelope) {},
		Backoff:  time.Millisecond,
		Logf:     logged.logf,
	})
	runGateway(t, g)
	ctx := waitCtx(t)
	select {
	case <-logged.added: // a try while Slack is unavailable failed
	case <-ctx.Done():
		t.Fatal("the gateway logged no failed try")
	}
	s.SetAvailable(true)
	// The first dial after the outage is refused; the next one opens.
	first, err := s.NextSocket(ctx)
	if err != nil {
		t.Fatalf("wait for the connection after the refused dial: %v", err)
	}
	if err := first.Disconnect(ctx, "refresh_requested"); err != nil {
		t.Fatalf("send disconnect: %v", err)
	}
	second, err := s.NextSocket(ctx)
	if err != nil {
		t.Fatalf("wait for the connection after the disconnect message: %v", err)
	}
	second.Drop()
	if _, err := s.NextSocket(ctx); err != nil {
		t.Fatalf("wait for the connection after the drop: %v", err)
	}
	text := logged.text()
	if !strings.Contains(text, "slack") {
		t.Fatalf("log = %q, want the failed tries", text)
	}
	for _, secret := range []string{s.AppToken, s.BotToken, "ticket="} {
		if strings.Contains(text, secret) {
			t.Errorf("log %q contains %q", text, secret)
		}
	}
}

func TestTheGatewayStopsWhenSlackRefusesTheAppToken(t *testing.T) {
	t.Parallel()
	s := slacktest.New(t)
	const token = "xapp-revoked"
	g := slack.NewGateway(slack.GatewayOptions{
		Client:   slack.New(slack.Options{BaseURL: s.URL}),
		AppToken: token,
		Handle:   func(context.Context, slack.Envelope) {},
		Backoff:  time.Millisecond,
	})
	done := runGateway(t, g)
	select {
	case err := <-done:
		var se *slack.Error
		if !errors.As(err, &se) || se.Code != "invalid_auth" {
			t.Fatalf("run error = %v, want Slack's invalid_auth", err)
		}
		if strings.Contains(err.Error(), token) {
			t.Errorf("run error %q contains the token", err)
		}
	case <-waitCtx(t).Done():
		t.Fatal("run did not end after invalid_auth")
	}
}
