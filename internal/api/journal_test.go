package api_test

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sbraznikov/istari/internal/api"
	"github.com/sbraznikov/istari/internal/tickets/journal"
)

func TestTicketJournalGivesTheEntriesInOrderAndTheWorkState(t *testing.T) {
	t.Parallel()
	f := newKeyedFixture(t, nil)
	at := time.Date(2026, 12, 1, 22, 0, 0, 0, time.UTC)
	entries := []journal.Entry{
		{Kind: journal.Transition, At: at, Actor: "system", Transition: &journal.TransitionEntry{From: "ready", To: "planning"}},
		{Kind: journal.Question, At: at.Add(time.Minute), Actor: "agent:planner-1", ID: "r_1-q1", Text: "Reverse format for v1?"},
		{Kind: journal.Checkpoint, At: at.Add(2 * time.Minute), Actor: "agent:implementer-1", Checkpoint: &journal.CheckpointEntry{Done: "slice 1 green", Next: "slice 2", Branch: "istari/1/report", Commit: "77b0f13"}},
	}
	for _, e := range entries {
		if err := f.journal.Append(context.Background(), f.ref, e); err != nil {
			t.Fatal(err)
		}
	}

	var got api.TicketJournal
	if err := f.callHTTP("ticket.journal", "", api.TicketShowRequest{Ref: ticketRef}, &got); err != nil {
		t.Fatal(err)
	}
	var kinds []journal.Kind
	for _, e := range got.Entries {
		kinds = append(kinds, e.Kind)
	}
	if want := []journal.Kind{journal.Transition, journal.Question, journal.Checkpoint}; !slices.Equal(kinds, want) {
		t.Errorf("entry kinds = %v, want %v", kinds, want)
	}
	w := got.WorkState
	if w.Stage != "planning" || w.Branch != "istari/1/report" || w.LastCheckpoint != "slice 1 green (77b0f13)" || w.Next != "slice 2" {
		t.Errorf("work state = %+v, want stage planning, branch istari/1/report, last checkpoint \"slice 1 green (77b0f13)\", next \"slice 2\"", w)
	}
	if want := []string{"Reverse format for v1?"}; !slices.Equal(w.OpenQuestions, want) {
		t.Errorf("open questions = %q, want %q", w.OpenQuestions, want)
	}
}

func TestTicketJournalRefusesATicketThatIsNotInTheStore(t *testing.T) {
	t.Parallel()
	f := newKeyedFixture(t, nil)
	code, body := post(t, f.srv, "ticket.journal", `{"ref":"gh:acme/web#99"}`)
	if code == http.StatusOK || !strings.Contains(body, "not_found") {
		t.Fatalf("ticket.journal of an unknown ticket: status %d, body %s; want a not_found refusal", code, body)
	}
}
