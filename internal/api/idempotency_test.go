package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"

	"github.com/sbraznikov/istari/internal/api"
	"github.com/sbraznikov/istari/internal/core"
	"github.com/sbraznikov/istari/internal/store"
	"github.com/sbraznikov/istari/internal/tickets"
	"github.com/sbraznikov/istari/internal/tickets/journal"
)

const (
	ticketRef = "gh:acme/web#1"
	human     = "human:alex"
)

// keyedFixture is a Server over a real store, with a ticket that has the
// needs_input hold and one open question.
type keyedFixture struct {
	srv     *api.Server
	store   *store.SQLite
	journal *journal.Journal
	tickets *core.Tickets
	ref     tickets.Ref
}

func newKeyedFixture(t *testing.T, wrap func(store.Store) store.Store) keyedFixture {
	t.Helper()
	s, err := store.Open(filepath.Join(t.TempDir(), "istari.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	var under store.Store = s
	if wrap != nil {
		under = wrap(s)
	}
	f := keyedFixture{
		srv:     api.NewServer(under, api.ServerOptions{}),
		store:   s,
		journal: journal.New(nil, s, nil),
		tickets: core.NewTickets(s, core.TicketOptions{}),
	}
	f.ref, err = tickets.ParseRef(ticketRef)
	if err != nil {
		t.Fatal(err)
	}
	f.do(t, "ticket.create", "", api.TicketCreateRequest{Actor: human, Ref: ticketRef})
	f.do(t, "ticket.hold", "", api.TicketHoldRequest{Actor: human, Ref: ticketRef, Reason: "needs_input"})
	q := journal.Entry{Kind: journal.Question, Actor: "agent:refiner-1", ID: "r_1-q1", Text: "Which unit is a quota in?"}
	if err := f.journal.Append(context.Background(), f.ref, q); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f keyedFixture) call(op, key string, req any) error {
	raw, err := json.Marshal(req)
	if err != nil {
		return err
	}
	return f.srv.Do(context.Background(), op, key, raw)
}

func (f keyedFixture) do(t *testing.T, op, key string, req any) {
	t.Helper()
	if err := f.call(op, key, req); err != nil {
		t.Fatalf("%s: %v", op, err)
	}
}

// answers counts the ticket's answer entries.
func (f keyedFixture) answers(t *testing.T) int {
	t.Helper()
	entries, err := f.journal.Stored(context.Background(), f.ref)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, e := range entries {
		if e.Kind == journal.Answer {
			n++
		}
	}
	return n
}

func (f keyedFixture) hold(t *testing.T) string {
	t.Helper()
	tk, err := f.tickets.Get(context.Background(), ticketRef)
	if err != nil {
		t.Fatal(err)
	}
	return tk.Hold
}

var errInjected = errors.New("injected append failure")

// failingStore fails each append of one event type while fails is above
// zero; a negative fails fails every one.
type failingStore struct {
	store.Store
	typ   string
	fails *int
}

func (s failingStore) Append(ctx context.Context, e store.Event, changes ...store.Change) (store.Event, error) {
	if e.Type == s.typ && *s.fails != 0 {
		*s.fails--
		return store.Event{}, errInjected
	}
	return s.Store.Append(ctx, e, changes...)
}

func failing(typ string, fails *int) func(store.Store) store.Store {
	return func(s store.Store) store.Store { return failingStore{Store: s, typ: typ, fails: fails} }
}

func TestARepeatOfAKeyedAnswerClearsTheHoldThatTheFirstCallLeft(t *testing.T) {
	t.Parallel()
	fails := 1
	f := newKeyedFixture(t, failing(core.EventTicketHoldCleared, &fails))
	req := api.TicketAnswerRequest{Actor: human, Ref: ticketRef, Text: "Requests per hour."}
	if err := f.call("ticket.answer", "k1", req); !errors.Is(err, errInjected) {
		t.Fatalf("the answer with the failing hold clear: %v, want %v", err, errInjected)
	}
	if h := f.hold(t); h != "needs_input" {
		t.Fatalf("after the failed clear the hold is %q, want needs_input", h)
	}
	f.do(t, "ticket.answer", "k1", req)
	if n := f.answers(t); n != 1 {
		t.Errorf("after the repeat the journal has %d answer entries, want 1", n)
	}
	if h := f.hold(t); h != "" {
		t.Errorf("after the repeat the hold is %q, want none", h)
	}
}

func TestARepeatOfAKeyedAnswerReportsTheClearThatStillFails(t *testing.T) {
	t.Parallel()
	fails := -1
	f := newKeyedFixture(t, failing(core.EventTicketHoldCleared, &fails))
	req := api.TicketAnswerRequest{Actor: human, Ref: ticketRef, Text: "Requests per hour."}
	for i := range 2 {
		if err := f.call("ticket.answer", "k1", req); !errors.Is(err, errInjected) {
			t.Errorf("call %d with the clear failing: %v, want %v", i+1, err, errInjected)
		}
	}
	if n := f.answers(t); n != 1 {
		t.Errorf("the journal has %d answer entries, want 1", n)
	}
	if h := f.hold(t); h != "needs_input" {
		t.Errorf("the hold is %q, want needs_input", h)
	}
}

func TestAKeyedAnswerToTheLastQuestionRecordsOneAnswerAndClearsNeedsInput(t *testing.T) {
	t.Parallel()
	f := newKeyedFixture(t, nil)
	f.do(t, "ticket.answer", "k1", api.TicketAnswerRequest{Actor: human, Ref: ticketRef, Text: "Requests per hour."})
	if n := f.answers(t); n != 1 {
		t.Errorf("the journal has %d answer entries, want 1", n)
	}
	if h := f.hold(t); h != "" {
		t.Errorf("the hold is %q after the answer, want none", h)
	}
}

func TestARepeatOfAKeyedAnswerSucceedsWithoutAnotherAnswerAndAnotherRequestIsRefused(t *testing.T) {
	t.Parallel()
	f := newKeyedFixture(t, nil)
	req := api.TicketAnswerRequest{Actor: human, Ref: ticketRef, Text: "Requests per hour."}
	f.do(t, "ticket.answer", "k1", req)
	f.do(t, "ticket.answer", "k1", req)
	if n := f.answers(t); n != 1 {
		t.Errorf("after the repeat the journal has %d answer entries, want 1", n)
	}
	if h := f.hold(t); h != "" {
		t.Errorf("after the repeat the hold is %q, want none", h)
	}
	other := []struct {
		op  string
		req any
	}{
		{"ticket.answer", api.TicketAnswerRequest{Actor: human, Ref: ticketRef, Text: "Requests per day."}},
		{"ticket.hold", api.TicketHoldRequest{Actor: human, Ref: ticketRef, Reason: "paused"}},
	}
	for _, o := range other {
		var ce *core.Error
		if err := f.call(o.op, "k1", o.req); !errors.As(err, &ce) || ce.Code != api.CodeIdempotencyMismatch {
			t.Errorf("%s with the used key: %v, want %s", o.op, err, api.CodeIdempotencyMismatch)
		}
	}
}
