package slack

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"

	"github.com/sbraznikov/istari/internal/core"
	"github.com/sbraznikov/istari/internal/store"
	"github.com/sbraznikov/istari/internal/tickets/journal"
)

// The records of Threads: its cursor in the log and the last card text of each ticket.
const (
	kindThreadsCursor = "slack_threads_cursor"
	kindCard          = "slack_card"
	threadsCursorID   = "threads"
)

// Channels are the channel ids of one project. Decisions "": decision-type
// messages go to Work (spec section 6).
type Channels struct {
	Work      string
	Decisions string
}

// ThreadsOptions configure Threads.
type ThreadsOptions struct {
	Store  store.Store
	Outbox *Outbox
	// Projects are the channels of each project by its name. A ticket of a
	// project without a work channel gets no thread.
	Projects map[string]Channels
	Logf     func(format string, args ...any) // nil: log.Printf
}

// Threads is the subscriber of the log that keeps one thread per ticket in
// the work channel (spec section 6): the ticket card as its root, edited in
// place, and a reply for each stage change, plan and review result. It
// publishes nothing of the run transcript and no checkpoint. Its cursor is
// stored with the messages it queues, so after a restart it continues from
// there and queues no message twice (spec section 8).
type Threads struct {
	opts   ThreadsOptions
	cursor store.Cursor
	loaded bool  // the cursor was read from the store
	saved  int64 // the version of the cursor record
}

// NewThreads returns Threads on the log of opts.Store.
func NewThreads(opts ThreadsOptions) *Threads {
	if opts.Logf == nil {
		opts.Logf = log.Printf
	}
	return &Threads{opts: opts}
}

// readBatch is how many events one read of Step takes.
const readBatch = 500

// Step reads the events after its cursor and queues their messages in the
// Outbox. Flush of the Outbox posts them.
func (t *Threads) Step(ctx context.Context) error {
	if err := t.load(ctx); err != nil {
		return err
	}
	for {
		events, err := t.opts.Store.Read(ctx, t.cursor, store.Filter{}, readBatch)
		if err != nil {
			return fmt.Errorf("slack: threads: %w", err)
		}
		for _, e := range events {
			if err := t.handle(ctx, e); err != nil {
				return err
			}
			t.cursor = e.Cursor
		}
		if len(events) < readBatch {
			return nil
		}
	}
}

// load reads the stored cursor once.
func (t *Threads) load(ctx context.Context) error {
	if t.loaded {
		return nil
	}
	rec, err := t.opts.Store.Get(ctx, kindThreadsCursor, threadsCursorID)
	switch {
	case errors.Is(err, store.ErrNotFound):
	case err != nil:
		return fmt.Errorf("slack: threads: cursor: %w", err)
	default:
		var c struct {
			Cursor store.Cursor `json:"cursor"`
		}
		if err := json.Unmarshal(rec.Data, &c); err != nil {
			return fmt.Errorf("slack: threads: cursor: %v", err)
		}
		t.cursor, t.saved = c.Cursor, rec.Version
	}
	t.loaded = true
	return nil
}

// cardEvents are the events that can change what a ticket card shows.
var cardEvents = map[string]bool{
	core.EventTicketTransitioned: true,
	core.EventTicketHoldSet:      true,
	core.EventTicketHoldCleared:  true,
	core.EventTicketSized:        true,
	core.EventTicketPrioritized:  true,
	core.EventTicketChildrenSet:  true,
	"vcs.tracked":                true,
	"vcs.checks":                 true,
	"vcs.closed":                 true,
	"run.usage":                  true,
	"run.exited":                 true,
}

// handle queues the messages of event e, with the cursor after e, in one append.
func (t *Threads) handle(ctx context.Context, e store.Event) error {
	if e.Ticket == "" || !cardEvents[e.Type] && !replyEvents[e.Type] && e.Type != eventQuestion {
		return nil
	}
	var msgs []Message
	var changes []store.Change
	// The children first: the parent card links to their roots.
	affected := []string{e.Ticket}
	if e.Type == core.EventTicketChildrenSet {
		var p struct {
			Children []string `json:"children"`
		}
		if err := json.Unmarshal(e.Payload, &p); err != nil {
			return fmt.Errorf("slack: threads: %s: %v", e.Ticket, err)
		}
		affected = append(p.Children, e.Ticket)
	}
	var ch Channels
	for _, ref := range affected {
		m, change, channels, err := t.card(ctx, ref)
		if err != nil {
			return err
		}
		if ref == e.Ticket {
			ch = channels
		}
		if m != nil {
			msgs, changes = append(msgs, *m), append(changes, change)
		}
	}
	if ch.Work == "" {
		return nil // not a ticket of istari, or its project has no work channel
	}
	if reply, ok, err := replyOf(e); err != nil {
		return fmt.Errorf("slack: threads: %s: %w", e.Ticket, err)
	} else if ok {
		reply.Channel, reply.Thread = ch.Work, e.Ticket
		msgs = append(msgs, reply)
	}
	decision, err := decisionOf(e, ch)
	if err != nil {
		return fmt.Errorf("slack: threads: %s: %w", e.Ticket, err)
	}
	msgs = append(msgs, decision...)
	if len(msgs) == 0 {
		return nil
	}
	data, _ := json.Marshal(map[string]store.Cursor{"cursor": e.Cursor}) // Safe to drop: a string always marshals.
	changes = append(changes, store.Change{Kind: kindThreadsCursor, ID: threadsCursorID, Data: data, IfVersion: t.saved})
	if err := t.opts.Outbox.enqueue(ctx, msgs, changes...); err != nil {
		return fmt.Errorf("slack: threads: %s: %w", e.Ticket, err)
	}
	t.saved++
	return nil
}

// card returns the card of ticket ref as a root message, with the change of
// its card record, when the card text is not the one shown; m is nil when it
// is. ch are the channels of the ticket's project; ch.Work is "" for a ticket
// that istari does not know or whose project has no work channel.
func (t *Threads) card(ctx context.Context, ref string) (m *Message, change store.Change, ch Channels, err error) {
	c, err := readCard(ctx, t.opts.Store, ref)
	if ce := (*core.Error)(nil); errors.As(err, &ce) && ce.Code == core.CodeNotFound {
		return nil, store.Change{}, Channels{}, nil
	}
	if err != nil {
		return nil, store.Change{}, Channels{}, fmt.Errorf("slack: threads: %s: %w", ref, err)
	}
	ch = t.opts.Projects[c.ticket.Project]
	if ch.Work == "" {
		return nil, store.Change{}, Channels{}, nil
	}
	text := c.text()
	shown, version, err := t.shownCard(ctx, ref)
	if err != nil || text == shown {
		return nil, store.Change{}, ch, err
	}
	data, _ := json.Marshal(map[string]string{"text": text}) // Safe to drop: a string always marshals.
	return &Message{Channel: ch.Work, Thread: ref, Root: true, Text: text, Links: c.links()},
		store.Change{Kind: kindCard, ID: ref, Data: data, IfVersion: version}, ch, nil
}

// replyEvents are the events of the structured results that agents hand each
// other (spec section 6, "Agent ↔ agent"). A checkpoint is not one of them:
// checkpoints and the run transcript are not published to Slack.
var replyEvents = map[string]bool{
	journal.EventPrefix + string(journal.Plan):   true,
	journal.EventPrefix + string(journal.Review): true,
}

// replyOf is the reply in the ticket thread that event e gives, without its
// channel and thread: a stage change, a plan or a review result, under the
// name of who made it. ok is false for every other event.
func replyOf(e store.Event) (m Message, ok bool, err error) {
	var text string
	switch e.Type {
	case core.EventTicketTransitioned:
		var p struct {
			From    string `json:"from"`
			To      string `json:"to"`
			Trigger string `json:"trigger"`
		}
		if err := json.Unmarshal(e.Payload, &p); err != nil {
			return Message{}, false, err
		}
		if p.From == "" {
			return Message{}, false, nil // the ticket is created: the card says it
		}
		text = fmt.Sprintf("Stage: %s → %s (%s)", p.From, p.To, p.Trigger)
	case journal.EventPrefix + string(journal.Plan), journal.EventPrefix + string(journal.Review):
		var entry journal.Entry
		if err := json.Unmarshal(e.Payload, &entry); err != nil {
			return Message{}, false, err
		}
		switch {
		case entry.Plan != nil:
			text = "Plan: " + entry.Plan.Summary
			for i, s := range entry.Plan.Slices {
				text += fmt.Sprintf("\n%d. %s", i+1, s)
			}
		case entry.Review != nil:
			text = fmt.Sprintf("Review: %s, %d findings.", entry.Review.Verdict, len(entry.Review.Findings))
			if entry.Review.Summary != "" {
				text += " " + entry.Review.Summary
			}
		default:
			return Message{}, false, nil
		}
	default:
		return Message{}, false, nil
	}
	return Message{Username: author(e.Actor), Text: text}, true, nil
}

// eventQuestion is the event of a factual question of an agent.
const eventQuestion = journal.EventPrefix + string(journal.Question)

// decisionOf returns the messages of a decision-type event (spec section 6,
// "What goes where"): a factual question is a separate message in the
// decisions channel, or in the work channel when the project has no decisions
// channel, and a reply in the ticket thread links to it. Other events give none.
func decisionOf(e store.Event, ch Channels) ([]Message, error) {
	if e.Type != eventQuestion {
		return nil, nil
	}
	var entry journal.Entry
	if err := json.Unmarshal(e.Payload, &entry); err != nil {
		return nil, err
	}
	// The question is the root of a thread of its own: the answer goes there.
	key := "question " + e.Ticket + " " + entry.ID
	return []Message{
		{Channel: cmp.Or(ch.Decisions, ch.Work), Thread: key, Root: true, Username: author(e.Actor),
			Text: "Question on " + ThreadLink(e.Ticket) + ": " + entry.Text, Links: []string{e.Ticket}},
		{Channel: ch.Work, Thread: e.Ticket, Text: "Question: " + ThreadLink(key), Links: []string{key}},
	}, nil
}

// author is the name a message of actor shows: the profile of an agent, or
// "" (the app, istari) for code and humans.
func author(actor string) string {
	if profile, ok := strings.CutPrefix(actor, "agent:"); ok {
		return profile
	}
	return ""
}

// shownCard returns the last card text queued for ticket and the version of its record.
func (t *Threads) shownCard(ctx context.Context, ticket string) (string, int64, error) {
	rec, err := t.opts.Store.Get(ctx, kindCard, ticket)
	if errors.Is(err, store.ErrNotFound) {
		return "", 0, nil
	}
	if err != nil {
		return "", 0, fmt.Errorf("slack: threads: card of %s: %w", ticket, err)
	}
	var c struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(rec.Data, &c); err != nil {
		return "", 0, fmt.Errorf("slack: threads: card of %s: %v", ticket, err)
	}
	return c.Text, rec.Version, nil
}
