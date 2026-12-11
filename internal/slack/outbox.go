package slack

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"

	"github.com/sbraznikov/istari/internal/store"
)

// The events of the send queue and the record kind of a queued message.
const (
	eventMessageQueued  = "slack.message_queued"
	eventMessageSent    = "slack.message_sent"
	eventMessageRefused = "slack.message_refused"
	kindMessage         = "slack_message"
	kindThread          = "slack_thread"
)

const eventMessageSendStarted = "slack.message_send_started"

// Message is a message that istari posts with chat.postMessage or edits with
// chat.update.
type Message struct {
	ClientID string `json:"client_msg_id,omitempty"` // durable identity for post retries

	Channel  string `json:"channel"`             // channel id
	TS       string `json:"ts,omitempty"`        // the message to edit; "": a new message
	ThreadTS string `json:"thread_ts,omitempty"` // the root of the thread; "": a top-level message
	Username string `json:"username,omitempty"`  // the author name; "": the app's name
	Text     string `json:"text"`
	// Thread is the key of a thread, for example a ticket id, for a message
	// of the Outbox. A reply in it waits until its root is posted; the Outbox
	// then sets ThreadTS.
	Thread string `json:"thread,omitempty"`
	// Root makes the message the root of Thread: the first one is posted, and
	// each later one replaces its text in place.
	Root bool `json:"root,omitempty"`
	// Links are the threads whose ThreadLink is in Text. The Outbox puts in
	// the link to each root when it sends the message, or the thread key
	// alone while the root is not posted.
	Links []string `json:"links,omitempty"`
}

// ThreadLink is the place in a message text where the Outbox puts the link
// to the root of the thread key; the message names key in Links.
func ThreadLink(key string) string {
	return "{thread " + key + "}"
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
	Attempted bool `json:"attempted,omitempty"` // saved before the HTTP request

	Sent    bool   `json:"sent"`              // the queue is done with the message
	Refused string `json:"refused,omitempty"` // Slack's error code when Slack refused the message
}

// Enqueue puts m at the end of the send queue. Flush posts it.
func (o *Outbox) Enqueue(ctx context.Context, m Message) error {
	return o.enqueue(ctx, []Message{m})
}

// enqueue puts msgs at the end of the send queue in one store append, which
// also writes the changes more. A conflict in more is returned: only a
// conflict on the id of a message is tried again.
func (o *Outbox) enqueue(ctx context.Context, msgs []Message, more ...store.Change) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	data := make([][]byte, len(msgs))
	for i, m := range msgs {
		var err error
		if data[i], err = json.Marshal(queued{Message: m}); err != nil {
			return fmt.Errorf("slack: enqueue: %v", err)
		}
	}
	last := -1
	for {
		all, err := o.opts.Store.List(ctx, kindMessage)
		if err != nil {
			return fmt.Errorf("slack: enqueue: %w", err)
		}
		if len(all) == last {
			return fmt.Errorf("slack: enqueue: %w", store.ErrConflict) // not the ids: a change of more
		}
		last = len(all)
		// Records are never removed, so the count gives the next id;
		// List orders by id, so the zero padding keeps the send order.
		ids := make([]string, len(msgs))
		changes := make([]store.Change, 0, len(msgs)+len(more))
		for i := range msgs {
			ids[i] = fmt.Sprintf("%020d", len(all)+1+i)
			changes = append(changes, store.Change{Kind: kindMessage, ID: ids[i], Data: data[i]})
		}
		_, err = o.opts.Store.Append(ctx, store.Event{Type: eventMessageQueued, Payload: idPayload(strings.Join(ids, ","), "")},
			append(changes, more...)...)
		if errors.Is(err, store.ErrConflict) {
			continue // another process took the id
		}
		if err != nil {
			return fmt.Errorf("slack: enqueue: %w", err)
		}
		return nil
	}
}

// thread is the record of a thread: where its root is. Refused holds Slack's
// error code when Slack refused the root: the replies cannot be posted then.
type thread struct {
	Channel string `json:"channel"`
	TS      string `json:"ts,omitempty"`
	Refused string `json:"refused,omitempty"`
}

// Flush posts the waiting messages in order. When Slack is unavailable, Flush
// stops and returns the error: the message stays at the head of the queue and
// the later messages wait behind it. A message that Slack refuses leaves the
// queue with a slack.message_refused event and a log line. A reply waits for
// the root of its thread, and the later replies of that thread wait behind it.
func (o *Outbox) Flush(ctx context.Context) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	for {
		sent, waiting, err := o.pass(ctx)
		if err != nil || !waiting || sent == 0 {
			return err
		}
	}
}

// pass sends each message whose thread root is posted, in order. It returns
// how many it sent and whether a message still waits for its root.
func (o *Outbox) pass(ctx context.Context) (sent int, waiting bool, err error) {
	all, err := o.opts.Store.List(ctx, kindMessage)
	if err != nil {
		return 0, false, fmt.Errorf("slack: flush: %w", err)
	}
	blocked := map[string]bool{} // threads with a reply that waits for its root
	for _, r := range all {
		var q queued
		if err := json.Unmarshal(r.Data, &q); err != nil {
			return sent, waiting, fmt.Errorf("slack: flush: message %s: %v", r.ID, err)
		}
		if q.Sent {
			continue
		}
		var root thread
		rootVersion := int64(0)
		if q.Thread != "" {
			rec, err := o.opts.Store.Get(ctx, kindThread, q.Thread)
			switch {
			case err == nil:
				if err := json.Unmarshal(rec.Data, &root); err != nil {
					return sent, waiting, fmt.Errorf("slack: flush: thread %s: %v", q.Thread, err)
				}
				rootVersion = rec.Version
			case !errors.Is(err, store.ErrNotFound):
				return sent, waiting, fmt.Errorf("slack: flush: thread %s: %w", q.Thread, err)
			}
			if !q.Root && (rootVersion == 0 || blocked[q.Thread]) {
				blocked[q.Thread], waiting = true, true
				continue
			}
		}
		if err := o.send(ctx, r, q, root, rootVersion); err != nil {
			return sent, waiting, err
		}
		if q.Root && rootVersion == 0 && len(q.Links) > 0 {
			waiting = true // complete links after the other roots are posted
		}
		sent++
	}
	return sent, waiting, nil
}

// send posts or edits the message of record r and marks it sent. root is the
// record of its thread at rootVersion; version 0: the thread has no root yet.
func (o *Outbox) send(ctx context.Context, r store.Record, q queued, root thread, rootVersion int64) error {
	m := q.Message
	var ts string
	var err error
	if m.Text, err = o.links(ctx, m); err != nil {
		return err
	}
	switch {
	case q.Thread != "" && root.Refused != "":
		err = &Error{Method: "chat.postMessage", Code: "root_refused"}
	case q.Root && rootVersion != 0:
		m.Channel, m.TS = root.Channel, root.TS
		err = o.opts.Client.UpdateMessage(ctx, o.opts.BotToken, m)
	default:
		if q.Thread != "" && !q.Root {
			m.ThreadTS = root.TS
		}
		if q.Attempted && m.ThreadTS == "" {
			ts, err = o.opts.Client.FindMessage(ctx, o.opts.BotToken, m)
			if err != nil {
				return err // An unavailable history cannot prove that the post is absent.
			}
		}
		if !q.Attempted {
			// Assign identities here so that messages queued before this version
			// also get an identity before their first send.
			if m.ClientID == "" {
				id := [16]byte{}
				if _, err := rand.Read(id[:]); err != nil {
					return fmt.Errorf("slack: message identity: %v", err)
				}
				id[6], id[8] = (id[6]&15)|64, (id[8]&63)|128
				m.ClientID = fmt.Sprintf("%x-%x-%x-%x-%x", id[:4], id[4:6], id[6:8], id[8:10], id[10:])
				q.ClientID = m.ClientID
			}
			q.Attempted = true
			data, err := json.Marshal(q)
			if err != nil {
				return fmt.Errorf("slack: prepare send: %v", err)
			}
			if _, err := o.opts.Store.Append(ctx, store.Event{Type: eventMessageSendStarted, Payload: idPayload(r.ID, "")},
				store.Change{Kind: kindMessage, ID: r.ID, IfVersion: r.Version, Data: data}); err != nil {
				return fmt.Errorf("slack: prepare send: %w", err)
			}
			r.Version++
		}
		if err == nil && ts == "" {
			ts, err = o.opts.Client.PostMessage(ctx, o.opts.BotToken, m)
			var se *Error
			if m.ThreadTS != "" && errors.As(err, &se) && se.Code == "duplicate_message" {
				err = nil // Replies need no timestamp; Slack already accepted this identity.
			}
		}
	}
	event := store.Event{Type: eventMessageSent, Payload: idPayload(r.ID, "")}
	if err != nil {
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
	if q.Root && rootVersion == 0 && q.Refused == "" && len(q.Links) > 0 {
		// A split can reach Slack before either root exists. Keep this edit
		// queued for the next pass, when both roots have their timestamps.
		q.Sent = false
	}
	data, err := json.Marshal(q)
	if err != nil {
		return fmt.Errorf("slack: flush: message %s: %v", r.ID, err)
	}
	changes := []store.Change{{Kind: kindMessage, ID: r.ID, Data: data, IfVersion: r.Version}}
	if q.Root && rootVersion == 0 {
		// The first root of the thread: its ts, or Slack's refusal, is kept for the replies and the edits.
		rec, err := json.Marshal(thread{Channel: q.Channel, TS: ts, Refused: q.Refused})
		if err != nil {
			return fmt.Errorf("slack: flush: thread %s: %v", q.Thread, err)
		}
		changes = append(changes, store.Change{Kind: kindThread, ID: q.Thread, Data: rec})
	}
	if _, err := o.opts.Store.Append(ctx, event, changes...); err != nil {
		return fmt.Errorf("slack: flush: message %s: %w", r.ID, err)
	}
	return nil
}

// links returns the text of m with the link to the root of each thread of
// m.Links, from chat.getPermalink. A thread whose root is not posted is its
// key alone.
func (o *Outbox) links(ctx context.Context, m Message) (string, error) {
	text := m.Text
	for _, key := range m.Links {
		shown := key
		rec, err := o.opts.Store.Get(ctx, kindThread, key)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return "", fmt.Errorf("slack: flush: thread %s: %w", key, err)
		}
		var root thread
		if err == nil {
			if err := json.Unmarshal(rec.Data, &root); err != nil {
				return "", fmt.Errorf("slack: flush: thread %s: %v", key, err)
			}
		}
		if root.TS != "" {
			url, err := o.opts.Client.Permalink(ctx, o.opts.BotToken, root.Channel, root.TS)
			if _, refused := refusedMessage(err); err != nil && !refused {
				return "", err
			}
			shown = link(url, key) // a refused link is the key alone
		}
		text = strings.ReplaceAll(text, ThreadLink(key), shown)
	}
	return text, nil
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
	case "ratelimited", "internal_error", "fatal_error", "service_unavailable", "request_timeout", "team_access_not_granted", "duplicate_message":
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
