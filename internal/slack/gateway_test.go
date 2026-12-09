package slack_test

import (
	"context"
	"encoding/json"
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
	go func() { done <- g.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		<-done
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
