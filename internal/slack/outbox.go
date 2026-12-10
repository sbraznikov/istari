package slack

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sync"

	"github.com/sbraznikov/istari/internal/store"
)

// The events of the send queue and the record kind of a queued message.
const (
	eventMessageQueued  = "slack.message_queued"
	eventMessageSent    = "slack.message_sent"
	eventMessageRefused = "slack.message_refused"
	kindMessage         = "slack_message"
)

// Message is a message that istari posts with chat.postMessage or edits with
// chat.update.
type Message struct {
	Channel  string `json:"channel"`             // channel id
	TS       string `json:"ts,omitempty"`        // the message to edit; "": a new message
	ThreadTS string `json:"thread_ts,omitempty"` // the root of the thread; "": a top-level message
	Username string `json:"username,omitempty"`  // the author name; "": the app's name
	Text     string `json:"text"`
}

// OutboxOptions configure an Outbox.
type OutboxOptions struct {
	Store    store.Store
	Client   *Client
	BotToken string
	Logf     func(format string, args ...any) // nil: log.Printf
}

// Outbox is the send queue of spec section 6: while Slack is unavailable,
// messages wait in the store. Flush posts them once, in the order of Enqueue.
type Outbox struct {
	opts OutboxOptions
	mu   sync.Mutex // serializes Enqueue and Flush, so no message is posted twice
}

// NewOutbox returns the send queue that opts.Store holds.
func NewOutbox(opts OutboxOptions) *Outbox {
	if opts.Logf == nil {
		opts.Logf = log.Printf
	}
	return &Outbox{opts: opts}
}

// queued is the record of one message in the send queue.
type queued struct {
	Message
	Sent    bool   `json:"sent"`              // the queue is done with the message
	Refused string `json:"refused,omitempty"` // Slack's error code when Slack refused the message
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
		_, err = o.opts.Store.Append(ctx, store.Event{Type: eventMessageQueued, Payload: idPayload(id, "")},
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

// Flush posts the waiting messages in order. When Slack is unavailable, Flush
// stops and returns the error: the message stays at the head of the queue and
// the later messages wait behind it. A message that Slack refuses leaves the
// queue with a slack.message_refused event and a log line.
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
		event := store.Event{Type: eventMessageSent, Payload: idPayload(r.ID, "")}
		if _, err := o.opts.Client.PostMessage(ctx, o.opts.BotToken, q.Message); err != nil {
			code, refused := refusedMessage(err)
			if !refused {
				return err
			}
			// No new try posts this message, so the later messages do not wait for it.
			q.Refused = code
			event = store.Event{Type: eventMessageRefused, Payload: idPayload(r.ID, code)}
			o.opts.Logf("istari: slack: message %s to %s is not sent: Slack refused it: %s", r.ID, q.Channel, code)
		}
		q.Sent = true
		data, err := json.Marshal(q)
		if err != nil {
			return fmt.Errorf("slack: flush: message %s: %v", r.ID, err)
		}
		if _, err := o.opts.Store.Append(ctx, event,
			store.Change{Kind: kindMessage, ID: r.ID, Data: data, IfVersion: r.Version}); err != nil {
			return fmt.Errorf("slack: flush: message %s: %w", r.ID, err)
		}
	}
	return nil
}

// refusedMessage reports whether Slack refused the message itself, for
// example channel_not_found or msg_too_long, so that a new try cannot post it.
// An unavailable Slack, a rate limit and a refused bot token are not a refusal
// of the message: the message waits until Slack or a human repairs the cause.
func refusedMessage(err error) (code string, refused bool) {
	se := (*Error)(nil)
	if !errors.As(err, &se) || refusedToken(se.Code) {
		return "", false
	}
	switch se.Code {
	case "ratelimited", "internal_error", "fatal_error", "service_unavailable", "request_timeout", "team_access_not_granted":
		return "", false
	}
	return se.Code, true
}

func idPayload(id, code string) json.RawMessage {
	data, _ := json.Marshal(struct { // Safe to drop: two strings always marshal.
		Message string `json:"message"`
		Error   string `json:"error,omitempty"`
	}{id, code})
	return data
}
