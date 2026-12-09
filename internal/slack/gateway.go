package slack

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
)

// maxEnvelope is the largest Socket Mode message the gateway reads. Slack
// sets no documented limit; this one keeps a broken message from using all memory.
const maxEnvelope = 16 << 20

// Envelope is a Socket Mode message from Slack: an event, a button press or a
// slash command. Payload is the JSON that Slack sent in the envelope.
type Envelope struct {
	ID      string
	Type    string
	Payload json.RawMessage
}

// GatewayOptions configure a Gateway.
type GatewayOptions struct {
	Client   *Client
	AppToken string // the app-level token for Socket Mode
	// Handle gets each envelope after its ack; it must not be nil. The
	// gateway reads the next envelope only after Handle returns, so Handle
	// returns quickly: Slack sends an envelope again if its ack is late.
	Handle func(ctx context.Context, e Envelope)
	// OnConnect runs after each connection that opened, beside the reading
	// of envelopes: Slack is back, so Outbox.Flush can post the send queue.
	// After an error the gateway logs it and runs OnConnect again, with the
	// backoff of Run, until it returns nil or the connection ends. nil:
	// nothing runs.
	OnConnect func(ctx context.Context) error

	Backoff    time.Duration                    // first wait before a new connection; 0: one second
	MaxBackoff time.Duration                    // longest wait; 0: one minute
	Logf       func(format string, args ...any) // nil: log.Printf
}

// Gateway keeps the Socket Mode connection of the Slack Gateway (spec sections
// 3.1 and 6): an outbound WebSocket connection, so istari needs no public URL.
type Gateway struct {
	opts GatewayOptions
}

// NewGateway returns a gateway; Run connects it. It fills the defaults of opts.
func NewGateway(opts GatewayOptions) *Gateway {
	if opts.Backoff == 0 {
		opts.Backoff = time.Second
	}
	if opts.MaxBackoff == 0 {
		opts.MaxBackoff = time.Minute
	}
	opts.MaxBackoff = max(opts.MaxBackoff, opts.Backoff)
	if opts.Logf == nil {
		opts.Logf = log.Printf
	}
	return &Gateway{opts: opts}
}

// Run connects to Slack and hands each envelope to the handler until ctx
// ends. After a dropped connection it waits and connects again; the wait
// doubles after each failed try, up to MaxBackoff, and starts again at
// Backoff after a connection that worked. A disconnect message of Slack and
// an unavailable Slack also cause a new try. Run ends with an *Error only when
// Slack refuses the app token, and with nil when ctx ends.
func (g *Gateway) Run(ctx context.Context) error {
	wait := g.opts.Backoff
	for {
		connected, err := g.connect(ctx)
		if ctx.Err() != nil {
			return nil
		}
		if se := (*Error)(nil); errors.As(err, &se) && refusedToken(se.Code) {
			return err // no try helps until a human gives a new token
		}
		if connected {
			wait = g.opts.Backoff
		}
		g.opts.Logf("istari: slack gateway: %v; connecting again in %s", err, wait)
		if wait = g.backoff(ctx, wait); wait == 0 {
			return nil
		}
	}
}

// backoff waits for wait or the end of ctx. It gives the next wait: double
// wait, up to MaxBackoff; it gives 0 when ctx ended.
func (g *Gateway) backoff(ctx context.Context, wait time.Duration) time.Duration {
	select {
	case <-ctx.Done():
		return 0
	case <-time.After(wait):
	}
	return min(2*wait, g.opts.MaxBackoff)
}

// refusedToken reports whether Slack's error code says that the app token is
// not valid, so a new try cannot work.
func refusedToken(code string) bool {
	switch code {
	case "invalid_auth", "not_authed", "account_inactive", "token_revoked", "token_expired", "not_allowed_token_type", "missing_scope":
		return true
	}
	return false
}

// connect opens one Socket Mode connection and reads envelopes until it
// ends; connected reports whether the connection opened.
func (g *Gateway) connect(ctx context.Context) (connected bool, err error) {
	address, err := g.opts.Client.ConnectionsOpen(ctx, g.opts.AppToken)
	if err != nil {
		return false, err
	}
	conn, _, err := websocket.Dial(ctx, address, &websocket.DialOptions{HTTPClient: g.opts.Client.http})
	if err != nil {
		return false, fmt.Errorf("slack: socket mode: dial: %s", withoutAddress(err, address))
	}
	defer conn.CloseNow() //nolint:errcheck // the connection is done; a close error changes nothing
	// The library reads at most 32 KiB by default. A larger envelope would end
	// the connection, and Slack would send it again after each reconnect.
	conn.SetReadLimit(maxEnvelope)
	if g.opts.OnConnect != nil {
		// The hook stops with the connection; connect waits for it.
		var wg sync.WaitGroup
		defer wg.Wait()
		hookCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		wg.Go(func() { g.afterConnect(hookCtx) })
	}
	return true, g.read(ctx, conn)
}

// afterConnect runs OnConnect until it returns nil or ctx ends. After an
// error it logs the error and waits with backoff. So a Web API that is still
// unavailable after the connect does not keep the send queue waiting until
// the next connect.
func (g *Gateway) afterConnect(ctx context.Context) {
	wait := g.opts.Backoff
	for {
		err := g.opts.OnConnect(ctx)
		if err == nil || ctx.Err() != nil {
			return
		}
		g.opts.Logf("istari: slack gateway: after the connect: %v; trying again in %s", err, wait)
		if wait = g.backoff(ctx, wait); wait == 0 {
			return
		}
	}
}

// withoutAddress gives the text of err without the Socket Mode address: its
// ticket opens a connection, so no log line holds it (spec section 11). The
// HTTP client shows the address with https:// or http:// in place of wss://
// or ws://, so the address in a *url.Error is replaced as well.
func withoutAddress(err error, address string) string {
	text := strings.ReplaceAll(err.Error(), address, "<socket mode address>")
	if ue := (*url.Error)(nil); errors.As(err, &ue) && ue.URL != "" {
		text = strings.ReplaceAll(text, ue.URL, "<socket mode address>")
	}
	return text
}

// read handles the messages of one connection until it ends. Slack wants
// each envelope acknowledged within three seconds, so read sends the ack
// before it calls the handler.
func (g *Gateway) read(ctx context.Context, conn *websocket.Conn) error {
	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			return fmt.Errorf("slack: socket mode: read: %v", err)
		}
		var msg struct {
			Type       string          `json:"type"`
			EnvelopeID string          `json:"envelope_id"`
			Payload    json.RawMessage `json:"payload"`
			Reason     string          `json:"reason"`
		}
		if err := json.Unmarshal(data, &msg); err != nil {
			return fmt.Errorf("slack: socket mode: decode message: %v", err)
		}
		if msg.Type == "disconnect" {
			// Slack ends this connection soon; the gateway opens a new one.
			return fmt.Errorf("slack: socket mode: Slack sent disconnect: %s", msg.Reason)
		}
		if msg.EnvelopeID == "" {
			continue // hello
		}
		ack, err := json.Marshal(map[string]string{"envelope_id": msg.EnvelopeID})
		if err != nil {
			return fmt.Errorf("slack: socket mode: ack: %v", err)
		}
		if err := conn.Write(ctx, websocket.MessageText, ack); err != nil {
			return fmt.Errorf("slack: socket mode: ack: %v", err)
		}
		g.opts.Handle(ctx, Envelope{ID: msg.EnvelopeID, Type: msg.Type, Payload: msg.Payload})
	}
}
