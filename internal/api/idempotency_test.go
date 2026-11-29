package api_test

import (
	"context"
	"encoding/json"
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
