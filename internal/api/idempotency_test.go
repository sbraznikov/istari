package api_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/sbraznikov/istari/internal/api"
	"github.com/sbraznikov/istari/internal/config"
	"github.com/sbraznikov/istari/internal/core"
	"github.com/sbraznikov/istari/internal/runner"
	"github.com/sbraznikov/istari/internal/store"
	"github.com/sbraznikov/istari/internal/tickets"
	"github.com/sbraznikov/istari/internal/tickets/github"
	"github.com/sbraznikov/istari/internal/tickets/github/githubtest"
	"github.com/sbraznikov/istari/internal/tickets/journal"
)

const (
	ticketRef = "gh:acme/web#1"
	human     = "human:alex"
)

// keyedFixture is a Server over a real store, with one ticket. wrap, when it
// is set, puts a store between the Server and the real one.
type keyedFixture struct {
	srv     *api.Server
	journal *journal.Journal
	tickets *core.Tickets
	tasks   *core.Tasks
	store   store.Store
	ref     tickets.Ref
}

// newAskedFixture is newKeyedFixture with the needs_input hold and one open
// question on the ticket.
func newAskedFixture(t *testing.T, wrap func(store.Store) store.Store) keyedFixture {
	t.Helper()
	f := newKeyedFixture(t, wrap)
	f.do(t, "ticket.hold", "", api.TicketHoldRequest{Actor: human, Ref: ticketRef, Reason: "needs_input"})
	q := journal.Entry{Kind: journal.Question, Actor: "agent:refiner-1", ID: "r_1-q1", Text: "Which unit is a quota in?"}
	if err := f.journal.Append(context.Background(), f.ref, q); err != nil {
		t.Fatal(err)
	}
	return f
}

func newKeyedFixture(t *testing.T, wrap func(store.Store) store.Store) keyedFixture {
	t.Helper()
	return newKeyedFixtureWith(t, wrap, api.ServerOptions{})
}

// newKeyedFixtureWith is newKeyedFixture with the Server's options.
func newKeyedFixtureWith(t *testing.T, wrap func(store.Store) store.Store, opts api.ServerOptions) keyedFixture {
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
		srv:     api.NewServer(under, opts),
		journal: journal.New(nil, s, nil),
		tickets: core.NewTickets(s, core.TicketOptions{}),
		tasks:   core.NewTasks(s, core.TaskOptions{}),
		store:   s,
	}
	f.ref, err = tickets.ParseRef(ticketRef)
	if err != nil {
		t.Fatal(err)
	}
	f.do(t, "ticket.create", "", api.TicketCreateRequest{Actor: human, Ref: ticketRef})
	return f
}

func (f keyedFixture) call(op, key string, req any) error {
	raw, err := json.Marshal(req)
	if err != nil {
		return err
	}
	return f.srv.Do(context.Background(), op, key, raw)
}

// callHTTP makes the call over HTTP and decodes the answer into resp: the
// answer of a repeat is visible only there.
func (f keyedFixture) callHTTP(op, key string, req, resp any) error {
	raw, err := json.Marshal(req)
	if err != nil {
		return err
	}
	r := httptest.NewRequest(http.MethodPost, "/v1/"+op, bytes.NewReader(raw))
	r.Header.Set(api.IdempotencyHeader, key)
	w := httptest.NewRecorder()
	f.srv.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		return fmt.Errorf("%s: status %d: %s", op, w.Code, w.Body)
	}
	return json.Unmarshal(w.Body.Bytes(), resp)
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

func (f keyedFixture) task(t *testing.T, id string) core.Task {
	t.Helper()
	task, err := f.tasks.Get(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return task
}

// pausedWithClaimedTask makes the ticket's task claimed, by a run that is
// gone, and pauses the ticket.
func pausedWithClaimedTask(t *testing.T, f keyedFixture) {
	t.Helper()
	f.do(t, "task.create", "", api.TaskCreateRequest{Actor: human, NewTask: core.NewTask{ID: "t_1", Ticket: ticketRef, Role: "implementer"}})
	f.do(t, "task.claim", "", api.TaskClaimRequest{Actor: "agent:implementer-1", ID: "t_1"})
	f.do(t, "ticket.hold", "", api.TicketHoldRequest{Actor: human, Ref: ticketRef, Reason: "paused"})
}

func TestAKeyedResumeRevokesTheClaimedTaskAndClearsPaused(t *testing.T) {
	t.Parallel()
	f := newKeyedFixture(t, nil)
	pausedWithClaimedTask(t, f)
	f.do(t, "ticket.resume", "k1", api.TicketResumeRequest{Actor: human, Ref: ticketRef})
	if s := f.task(t, "t_1").State; s != core.TaskReady {
		t.Errorf("after the resume the task is %s, want %s", s, core.TaskReady)
	}
	if h := f.hold(t); h != "" {
		t.Errorf("after the resume the hold is %q, want none", h)
	}
}

func TestARepeatOfAKeyedResumeClearsThePausedHoldThatTheFirstCallLeft(t *testing.T) {
	t.Parallel()
	fails := 1
	f := newKeyedFixture(t, failing(core.EventTicketHoldCleared, &fails))
	pausedWithClaimedTask(t, f)
	req := api.TicketResumeRequest{Actor: human, Ref: ticketRef}
	if err := f.call("ticket.resume", "k1", req); !errors.Is(err, errInjected) {
		t.Fatalf("the resume with the failing hold clear: %v, want %v", err, errInjected)
	}
	f.do(t, "ticket.resume", "k1", req)
	if s := f.task(t, "t_1").State; s != core.TaskReady {
		t.Errorf("after the repeat the task is %s, want %s", s, core.TaskReady)
	}
	if h := f.hold(t); h != "" {
		t.Errorf("after the repeat the hold is %q, want none", h)
	}
}

func TestAKeyedGateApproveClaimsAndCompletesTheGate(t *testing.T) {
	t.Parallel()
	f := newKeyedFixture(t, nil)
	f.do(t, "task.create", "", api.TaskCreateRequest{Actor: human, NewTask: core.NewTask{ID: "t_gate", Ticket: ticketRef, Role: "human"}})
	f.do(t, "gate.approve", "k1", api.TaskActRequest{Actor: human, ID: "t_gate"})
	if s := f.task(t, "t_gate").State; s != core.TaskCompleted {
		t.Errorf("after the approval the gate is %s, want %s", s, core.TaskCompleted)
	}
}

func TestARepeatOfAKeyedGateApproveCompletesTheGateThatTheFirstCallLeft(t *testing.T) {
	t.Parallel()
	fails := 1
	f := newKeyedFixture(t, failing("task.completed", &fails))
	f.do(t, "task.create", "", api.TaskCreateRequest{Actor: human, NewTask: core.NewTask{ID: "t_gate", Ticket: ticketRef, Role: "human"}})
	req := api.TaskActRequest{Actor: human, ID: "t_gate"}
	if err := f.call("gate.approve", "k1", req); !errors.Is(err, errInjected) {
		t.Fatalf("the approval with the failing complete: %v, want %v", err, errInjected)
	}
	f.do(t, "gate.approve", "k1", req)
	if s := f.task(t, "t_gate").State; s != core.TaskCompleted {
		t.Errorf("after the repeat the gate is %s, want %s", s, core.TaskCompleted)
	}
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
	f := newAskedFixture(t, failing(core.EventTicketHoldCleared, &fails))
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
	f := newAskedFixture(t, failing(core.EventTicketHoldCleared, &fails))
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
	f := newAskedFixture(t, nil)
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
	f := newAskedFixture(t, nil)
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

func TestARepeatOfAKeyedRecoverRecoversTheTicketThatTheFirstCallLeft(t *testing.T) {
	t.Parallel()
	gh := githubtest.New(t)
	first := gh.Seed("Add a cache", "## Context\n\nA cache.\n", "alex", "istari:in_progress")
	second := gh.Seed("Add limits", "## Context\n\nLimits.\n", "alex", "istari:in_progress")
	s, err := store.Open(filepath.Join(t.TempDir(), "istari.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	fails := 1
	srv := api.NewServer(failingStore{Store: s, typ: core.EventTicketTransitioned, fails: &fails}, api.ServerOptions{
		Tracker: github.New(github.Options{BaseURL: gh.URL, Token: gh.Token}),
		Repos:   []tickets.SyncRepo{{Repo: githubtest.Repo, Project: "web"}},
	})
	raw, err := json.Marshal(api.ActorRequest{Actor: human})
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Do(context.Background(), "recover", "k1", raw); !errors.Is(err, errInjected) {
		t.Fatalf("the recover with one failing ticket: %v, want %v", err, errInjected)
	}
	if err := srv.Do(context.Background(), "recover", "k1", raw); err != nil {
		t.Fatalf("the repeat: %v", err)
	}
	all := core.NewTickets(s, core.TicketOptions{})
	for _, n := range []int{first, second} {
		ref := tickets.Ref{Provider: "gh", Repo: githubtest.Repo, Number: n}.String()
		if _, err := all.Get(context.Background(), ref); err != nil {
			t.Errorf("after the repeat %s: %v, want it recovered", ref, err)
		}
	}
}

func TestARepeatOfAKeyedAnswerLeavesANeedsInputHoldSetAfterTheAnswer(t *testing.T) {
	t.Parallel()
	f := newAskedFixture(t, nil)
	req := api.TicketAnswerRequest{Actor: human, Ref: ticketRef, Text: "Requests per hour."}
	f.do(t, "ticket.answer", "k1", req)
	f.do(t, "ticket.hold", "", api.TicketHoldRequest{Actor: human, Ref: ticketRef, Reason: "needs_input"})
	f.do(t, "ticket.answer", "k1", req)
	if h := f.hold(t); h != "needs_input" {
		t.Errorf("after the repeat the hold is %q, want the later needs_input", h)
	}
}

// ask holds the ticket needs_input with one open question.
func (f keyedFixture) ask(t *testing.T, id, text string) {
	t.Helper()
	f.do(t, "ticket.hold", "", api.TicketHoldRequest{Actor: human, Ref: ticketRef, Reason: "needs_input"})
	q := journal.Entry{Kind: journal.Question, Actor: "agent:refiner-1", ID: id, Text: text}
	if err := f.journal.Append(context.Background(), f.ref, q); err != nil {
		t.Fatal(err)
	}
}

func TestARepeatOfAKeyedAnswerFindsItsOwnWriteUnderAFixedClock(t *testing.T) {
	t.Parallel()
	fixed := time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)
	fails := 0
	f := newKeyedFixtureWith(t, failing(core.EventTicketHoldCleared, &fails), api.ServerOptions{Clock: func() time.Time { return fixed }})
	f.ask(t, "r_1-q1", "Which unit is a quota in?")
	f.do(t, "ticket.answer", "", api.TicketAnswerRequest{Actor: human, Ref: ticketRef, Text: "Requests per hour."})
	f.ask(t, "r_1-q2", "Which limit is the default?")
	fails = 1
	req := api.TicketAnswerRequest{Actor: human, Ref: ticketRef, Text: "One hundred."}
	if err := f.call("ticket.answer", "k1", req); !errors.Is(err, errInjected) {
		t.Fatalf("the answer with the failing hold clear: %v, want %v", err, errInjected)
	}
	f.do(t, "ticket.answer", "k1", req)
	if h := f.hold(t); h != "" {
		t.Errorf("after the repeat the hold is %q, want none: the hold before the keyed answer is not a later decision", h)
	}
	if n := f.answers(t); n != 2 {
		t.Errorf("after the repeat the journal has %d answer entries, want 2", n)
	}
}

func TestARepeatOfAKeyedResumeLeavesAPauseSetAfterTheResume(t *testing.T) {
	t.Parallel()
	f := newKeyedFixture(t, nil)
	pausedWithClaimedTask(t, f)
	req := api.TicketResumeRequest{Actor: human, Ref: ticketRef}
	f.do(t, "ticket.resume", "k1", req)
	f.do(t, "task.claim", "", api.TaskClaimRequest{Actor: "agent:implementer-2", ID: "t_1"})
	f.do(t, "ticket.hold", "", api.TicketHoldRequest{Actor: human, Ref: ticketRef, Reason: "paused"})
	f.do(t, "ticket.resume", "k1", req)
	if h := f.hold(t); h != "paused" {
		t.Errorf("after the repeat the hold is %q, want the later paused", h)
	}
	if s := f.task(t, "t_1").State; s != core.TaskClaimed {
		t.Errorf("after the repeat the task is %s, want the later claim", s)
	}
}

// exhaustedFixture is a keyed fixture whose ticket used up its one review
// round and is held attempts_exhausted.
func exhaustedFixture(t *testing.T, wrap func(store.Store) store.Store) keyedFixture {
	t.Helper()
	f := newKeyedFixtureWith(t, wrap, api.ServerOptions{Defaults: config.Defaults{MaxReviewRounds: 1}})
	sum := sha256.Sum256([]byte(ticketRef))
	id := "s_" + hex.EncodeToString(sum[:])[:10] + "_r1_implement" // the engine's task of review round 1
	f.do(t, "task.create", "", api.TaskCreateRequest{Actor: human, NewTask: core.NewTask{ID: id, Ticket: ticketRef, Role: "implementer"}})
	f.do(t, "ticket.hold", "", api.TicketHoldRequest{Actor: human, Ref: ticketRef, Reason: "attempts_exhausted"})
	return f
}

// notes returns the texts of the ticket's note entries.
func (f keyedFixture) notes(t *testing.T) []string {
	t.Helper()
	entries, err := f.journal.Stored(context.Background(), f.ref)
	if err != nil {
		t.Fatal(err)
	}
	var texts []string
	for _, e := range entries {
		if e.Kind == journal.Note {
			texts = append(texts, e.Text)
		}
	}
	return texts
}

// events counts the ticket's events of one type.
func (f keyedFixture) events(t *testing.T, typ string) int {
	t.Helper()
	events, err := f.store.Read(context.Background(), "", store.Filter{Ticket: ticketRef, TypePrefix: typ}, 0)
	if err != nil {
		t.Fatal(err)
	}
	return len(events)
}

func TestARepeatOfAKeyedGrantRoundWritesTheNoteThatTheFirstCallLeft(t *testing.T) {
	t.Parallel()
	fails := 1
	f := exhaustedFixture(t, failing(journal.EventPrefix+string(journal.Note), &fails))
	req := api.TicketGrantRoundRequest{Actor: human, Ref: ticketRef, Reason: "the decision is in the ticket"}
	if err := f.call("ticket.grant_round", "k1", req); !errors.Is(err, errInjected) {
		t.Fatalf("the grant with the failing note: %v, want %v", err, errInjected)
	}
	var got api.TicketGrantRoundResponse
	if err := f.callHTTP("ticket.grant_round", "k1", req, &got); err != nil {
		t.Fatalf("the repeat: %v", err)
	}
	if want := (api.TicketGrantRoundResponse{Granted: true, Round: 2}); got != want {
		t.Errorf("the repeat answers %+v, want %+v", got, want)
	}
	if notes, want := f.notes(t), []string{"granted review round 2: the decision is in the ticket"}; !slices.Equal(notes, want) {
		t.Errorf("after the repeat the notes are %q, want %q", notes, want)
	}
	if n := f.events(t, core.EventTicketRoundGranted); n != 1 {
		t.Errorf("after the repeat the ticket has %d %s events, want 1", n, core.EventTicketRoundGranted)
	}
}

func TestARepeatOfAKeyedGrantRoundAfterALaterGrantWritesTheNoteOfItsOwnRound(t *testing.T) {
	t.Parallel()
	fails := 1
	f := exhaustedFixture(t, failing(journal.EventPrefix+string(journal.Note), &fails))
	req := api.TicketGrantRoundRequest{Actor: human, Ref: ticketRef, Reason: "the decision is in the ticket"}
	if err := f.call("ticket.grant_round", "k1", req); !errors.Is(err, errInjected) {
		t.Fatalf("the grant with the failing note: %v, want %v", err, errInjected)
	}
	// Round 2 runs out too, while the ticket stays held, and another request
	// grants round 3.
	sum := sha256.Sum256([]byte(ticketRef))
	f.do(t, "task.create", "", api.TaskCreateRequest{Actor: human, NewTask: core.NewTask{ID: "s_" + hex.EncodeToString(sum[:])[:10] + "_r2_implement", Ticket: ticketRef, Role: "implementer"}})
	f.do(t, "ticket.grant_round", "k2", api.TicketGrantRoundRequest{Actor: human, Ref: ticketRef, Reason: "one more"})

	var got api.TicketGrantRoundResponse
	if err := f.callHTTP("ticket.grant_round", "k1", req, &got); err != nil {
		t.Fatalf("the repeat: %v", err)
	}
	if want := (api.TicketGrantRoundResponse{Granted: true, Round: 2}); got != want {
		t.Errorf("the repeat answers %+v, want %+v", got, want)
	}
	want := []string{"granted review round 3: one more", "granted review round 2: the decision is in the ticket"}
	if notes := f.notes(t); !slices.Equal(notes, want) {
		t.Errorf("after the repeat the notes are %q, want %q", notes, want)
	}
	if n := f.events(t, core.EventTicketRoundGranted); n != 2 {
		t.Errorf("after the repeat the ticket has %d %s events, want 2", n, core.EventTicketRoundGranted)
	}
}

// overBudgetFixture is a keyed fixture whose task t_1 is blocked
// budget_exceeded and whose ticket is held so.
func overBudgetFixture(t *testing.T, wrap func(store.Store) store.Store) keyedFixture {
	t.Helper()
	return overBudgetFixtureWith(t, wrap, api.ServerOptions{})
}

// spentBudgetFixture is overBudgetFixture with a runner whose budget of the
// ticket's size is $0: the budget stays spent, so only --anyway lifts the hold.
func spentBudgetFixture(t *testing.T, wrap func(store.Store) store.Store) keyedFixture {
	t.Helper()
	return overBudgetFixtureWith(t, wrap, api.ServerOptions{
		Workspaces: runner.WorkspaceOptions{DataDir: t.TempDir()},
		Runner:     runner.RunnerOptions{Slots: []runner.Slot{{Profile: "planner-1", Role: "planner"}}, Budgets: map[string]float64{"M": 0}},
	})
}

func overBudgetFixtureWith(t *testing.T, wrap func(store.Store) store.Store, opts api.ServerOptions) keyedFixture {
	t.Helper()
	f := newKeyedFixtureWith(t, wrap, opts)
	f.do(t, "task.create", "", api.TaskCreateRequest{Actor: human, NewTask: core.NewTask{ID: "t_1", Ticket: ticketRef, Role: "implementer"}})
	lease, err := f.tasks.Claim(context.Background(), "agent:implementer-1", "t_1")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.tasks.Block(context.Background(), lease, "budget_exceeded"); err != nil {
		t.Fatal(err)
	}
	f.do(t, "ticket.hold", "", api.TicketHoldRequest{Actor: "system", Ref: ticketRef, Reason: "budget_exceeded"})
	return f
}

func TestARepeatOfAKeyedUnholdBudgetClearsTheHoldThatTheFirstCallLeft(t *testing.T) {
	t.Parallel()
	fails := 1
	f := overBudgetFixture(t, failing(core.EventTicketHoldCleared, &fails))
	req := api.TicketUnholdBudgetRequest{Actor: human, Ref: ticketRef}
	if err := f.call("ticket.unhold_budget", "k1", req); !errors.Is(err, errInjected) {
		t.Fatalf("the unhold with the failing hold clear: %v, want %v", err, errInjected)
	}
	f.do(t, "ticket.unhold_budget", "k1", req)
	if s := f.task(t, "t_1").State; s != core.TaskReady {
		t.Errorf("after the repeat the task is %s, want %s", s, core.TaskReady)
	}
	if h := f.hold(t); h != "" {
		t.Errorf("after the repeat the hold is %q, want none", h)
	}
}

func TestARepeatOfAKeyedUnholdBudgetReportsTheUnblockThatStillFails(t *testing.T) {
	t.Parallel()
	fails := -1
	f := overBudgetFixture(t, failing("task.unblocked", &fails))
	req := api.TicketUnholdBudgetRequest{Actor: human, Ref: ticketRef}
	for i := range 2 {
		if err := f.call("ticket.unhold_budget", "k1", req); !errors.Is(err, errInjected) {
			t.Errorf("call %d with the unblock failing: %v, want %v", i+1, err, errInjected)
		}
	}
	if s := f.task(t, "t_1").State; s != core.TaskBlocked {
		t.Errorf("the task is %s, want %s", s, core.TaskBlocked)
	}
	if h := f.hold(t); h != "budget_exceeded" {
		t.Errorf("the hold is %q, want budget_exceeded", h)
	}
}

func TestARepeatOfAKeyedUnholdBudgetAnywayClearsTheHoldWithoutASecondWaiver(t *testing.T) {
	t.Parallel()
	fails := 1
	f := spentBudgetFixture(t, failing(core.EventTicketHoldCleared, &fails))
	req := api.TicketUnholdBudgetRequest{Actor: human, Ref: ticketRef, Anyway: true}
	if err := f.call("ticket.unhold_budget", "k1", req); !errors.Is(err, errInjected) {
		t.Fatalf("the unhold with the failing hold clear: %v, want %v", err, errInjected)
	}
	f.do(t, "ticket.unhold_budget", "k1", req)
	if s := f.task(t, "t_1").State; s != core.TaskReady {
		t.Errorf("after the repeat the task is %s, want %s", s, core.TaskReady)
	}
	if h := f.hold(t); h != "" {
		t.Errorf("after the repeat the hold is %q, want none", h)
	}
	if n := f.events(t, runner.EventBudgetWaived); n != 1 {
		t.Errorf("after the repeat the ticket has %d %s events, want 1", n, runner.EventBudgetWaived)
	}
}

func TestAKeyedGrantRoundOrUnholdBudgetRefusesItsKeyForAnotherRequest(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name         string
		fixture      func(*testing.T, func(store.Store) store.Store) keyedFixture
		op           string
		first, other any
	}{
		{"grant_round", exhaustedFixture, "ticket.grant_round",
			api.TicketGrantRoundRequest{Actor: human, Ref: ticketRef, Reason: "the decision is in the ticket"},
			api.TicketGrantRoundRequest{Actor: human, Ref: ticketRef, Reason: "another reason"}},
		{"unhold_budget", overBudgetFixture, "ticket.unhold_budget",
			api.TicketUnholdBudgetRequest{Actor: human, Ref: ticketRef},
			api.TicketUnholdBudgetRequest{Actor: human, Ref: ticketRef, Anyway: true}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := c.fixture(t, nil)
			f.do(t, c.op, "k1", c.first)
			var ce *core.Error
			if err := f.call(c.op, "k1", c.other); !errors.As(err, &ce) || ce.Code != api.CodeIdempotencyMismatch {
				t.Errorf("%s with the used key: %v, want %s", c.op, err, api.CodeIdempotencyMismatch)
			}
		})
	}
}

func TestProposalLeavesTheOriginalQuestionOpen(t *testing.T) {
	t.Parallel()
	f := newAskedFixture(t, nil)
	for _, state := range []string{"interim", "proposal"} {
		f.do(t, "ticket.answer", state, api.TicketAnswerRequest{Actor: human, Ref: ticketRef, Status: state, Text: "Pending review"})
		if f.answers(t) != 0 || f.hold(t) != "needs_input" {
			t.Fatal("premature decision")
		}
	}
	f.do(t, "ticket.answer", "final", api.TicketAnswerRequest{Actor: human, Ref: ticketRef, Status: "decision", Text: "Approved"})
	if f.answers(t) != 1 || f.hold(t) != "" {
		t.Fatal("decision did not resume")
	}
}
