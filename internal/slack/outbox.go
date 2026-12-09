package slack

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"

	"github.com/sbraznikov/istari/internal/store"
)

// The events of the send queue and the record kind of a queued message.
const (
	eventMessageQueued = "slack.message_queued"
	eventMessageSent   = "slack.message_sent"
	kindMessage        = "slack_message"
)

// Message is a message that istari posts with chat.postMessage.
type Message struct {
	Channel string `json:"channel"` // channel id
	Text    string `json:"text"`
}

// OutboxOptions configure an Outbox.
type OutboxOptions struct {
	Store    store.Store
	Client   *Client
	BotToken string
}

// Outbox is the send queue of spec section 6: while Slack is unavailable,
// messages wait in the store. Flush posts them once, in the order of Enqueue.
type Outbox struct {
	opts OutboxOptions
	mu   sync.Mutex // serializes Enqueue and Flush, so no message is posted twice
}

// NewOutbox returns the send queue that opts.Store holds.
func NewOutbox(opts OutboxOptions) *Outbox {
	return &Outbox{opts: opts}
}

// queued is the record of one message in the send queue.
type queued struct {
	Message
	Sent bool `json:"sent"`
}

// Enqueue puts m at the end of the send queue. Flush posts it.
func (o *Outbox) Enqueue(ctx context.Context, m Message) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	data, err := json.Marshal(queued{Message: m})
	if err != nil {
		return fmt.Errorf("slack: enqueue: %v", err)
	}
	for {
		all, err := o.opts.Store.List(ctx, kindMessage)
		if err != nil {
			return fmt.Errorf("slack: enqueue: %w", err)
		}
		// Records are never removed, so the count gives the next id;
		// List orders by id, so the zero padding keeps the send order.
		id := fmt.Sprintf("%020d", len(all)+1)
		_, err = o.opts.Store.Append(ctx, store.Event{Type: eventMessageQueued, Payload: idPayload(id)},
			store.Change{Kind: kindMessage, ID: id, Data: data})
		if errors.Is(err, store.ErrConflict) {
			continue // another process took the id
		}
		if err != nil {
			return fmt.Errorf("slack: enqueue: %w", err)
		}
		return nil
	}
}

// Flush posts the waiting messages in order. It stops at the first message
// that Slack does not take and returns that error: the message stays at the
// head of the queue and the later messages wait behind it.
func (o *Outbox) Flush(ctx context.Context) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	all, err := o.opts.Store.List(ctx, kindMessage)
	if err != nil {
		return fmt.Errorf("slack: flush: %w", err)
	}
	for _, r := range all {
		var q queued
		if err := json.Unmarshal(r.Data, &q); err != nil {
			return fmt.Errorf("slack: flush: message %s: %v", r.ID, err)
		}
		if q.Sent {
			continue
		}
		if err := o.opts.Client.PostMessage(ctx, o.opts.BotToken, q.Message); err != nil {
			return err
		}
		q.Sent = true
		data, err := json.Marshal(q)
		if err != nil {
			return fmt.Errorf("slack: flush: message %s: %v", r.ID, err)
		}
		if _, err := o.opts.Store.Append(ctx, store.Event{Type: eventMessageSent, Payload: idPayload(r.ID)},
			store.Change{Kind: kindMessage, ID: r.ID, Data: data, IfVersion: r.Version}); err != nil {
			return fmt.Errorf("slack: flush: message %s: %w", r.ID, err)
		}
	}
	return nil
}

func idPayload(id string) json.RawMessage {
	return json.RawMessage(`{"message":"` + id + `"}`)
}
