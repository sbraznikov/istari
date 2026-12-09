package slack

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/coder/websocket"
)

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
	AppToken string                                // the app-level token for Socket Mode
	Handle   func(ctx context.Context, e Envelope) // gets each envelope after its ack
}

// Gateway keeps the Socket Mode connection of the Slack Gateway (spec sections
// 3.1 and 6): an outbound WebSocket connection, so istari needs no public URL.
type Gateway struct {
	opts GatewayOptions
}

// NewGateway returns a gateway; Run connects it.
func NewGateway(opts GatewayOptions) *Gateway {
	return &Gateway{opts: opts}
}

// Run connects to Slack and hands each envelope to the handler until ctx ends.
func (g *Gateway) Run(ctx context.Context) error {
	url, err := g.opts.Client.ConnectionsOpen(ctx, g.opts.AppToken)
	if err != nil {
		return err
	}
	return g.serve(ctx, url)
}

// serve dials the Socket Mode address and reads envelopes until the
// connection ends. Slack wants each envelope acknowledged within three
// seconds, so the gateway sends the ack before it calls the handler.
func (g *Gateway) serve(ctx context.Context, url string) error {
	conn, _, err := websocket.Dial(ctx, url, &websocket.DialOptions{HTTPClient: g.opts.Client.http})
	if err != nil {
		return fmt.Errorf("slack: socket mode: dial: %v", err)
	}
	defer conn.CloseNow() //nolint:errcheck // the connection is done; a close error changes nothing
	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			return fmt.Errorf("slack: socket mode: read: %v", err)
		}
		var msg struct {
			Type       string          `json:"type"`
			EnvelopeID string          `json:"envelope_id"`
			Payload    json.RawMessage `json:"payload"`
		}
		if err := json.Unmarshal(data, &msg); err != nil {
			return fmt.Errorf("slack: socket mode: decode message: %v", err)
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
