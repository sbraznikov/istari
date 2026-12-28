package api_test

import (
	"context"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sbraznikov/istari/internal/api"
	"github.com/sbraznikov/istari/internal/tickets/journal"
)

func TestDirectReviewRetainsTheCompleteReportAfterTrackerRecovery(t *testing.T) {
	t.Parallel()
	f := newDirectReviewFixture(t)
	report := candidateFinding + `  - axis: spec
    kind: wrong
    file: source.txt
    line: 1
    source: ticket
    quote: Candidate behavior is required.
    text: This finding is outside the candidate.
`
	if code, body := f.submit(t, report); code != http.StatusOK {
		t.Fatalf("review.submit = %d: %s", code, body)
	}
	before, ok := journal.LatestReview(f.journalAPI(t).Entries)
	if !ok {
		t.Fatal("journal has no review")
	}
	recovered := journal.New(f.tracker, withRuns(t), nil)
	if err := recovered.Restore(context.Background(), f.ref); err != nil {
		t.Fatal(err)
	}
	entries, err := recovered.Stored(context.Background(), f.ref)
	if err != nil {
		t.Fatal(err)
	}
	after, ok := journal.LatestReview(entries)
	if !ok || !reflect.DeepEqual(after, before) {
		t.Fatalf("recovered report = %+v, want %+v", after, before)
	}
	full := after
	if full.Standards != "No standards findings." || full.Spec != "One missing requirement." || full.Base != f.candidate.Base || full.Candidate != f.candidate.Candidate || full.Round != directTask("implement") || full.Task != directTask("review") {
		t.Errorf("report identity and summaries = %+v, want recorded candidate identity and both summaries", full)
	}
	if len(full.Accepted) != 1 || full.Accepted[0].ID == "" || full.Accepted[0].File != "candidate.txt" || full.Accepted[0].Line != 1 || full.Accepted[0].Quote != "Candidate behavior is required." || full.Accepted[0].Text != "The candidate omits the required behavior." {
		t.Errorf("accepted findings = %+v, want complete accepted finding with stable ID", full.Accepted)
	}
	if len(full.Discarded) != 1 || full.Discarded[0].Finding.File != "source.txt" || full.Discarded[0].Finding.Quote != "Candidate behavior is required." || full.Discarded[0].Finding.Line != 1 || full.Discarded[0].Reason == "" {
		t.Errorf("discarded findings = %+v, want complete finding and reason", full.Discarded)
	}
	if full.Verdict != "changes_requested" {
		t.Errorf("verdict = %s, want changes_requested", full.Verdict)
	}
	for _, want := range []string{full.ID, full.Base, full.Candidate, full.Round, full.Task, full.Standards, full.Spec, full.Findings[0], full.Dropped[0]} {
		if !strings.Contains(journal.Text(journal.Entry{Kind: journal.Review, Actor: "agent:reviewer-1", Review: &full}), want) {
			t.Errorf("readable review misses %q", want)
		}
	}
}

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
