package scheduler_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/sbraznikov/istari/internal/api"
	"github.com/sbraznikov/istari/internal/config"
	"github.com/sbraznikov/istari/internal/core"
	"github.com/sbraznikov/istari/internal/store"
	"github.com/sbraznikov/istari/internal/tickets"
	"github.com/sbraznikov/istari/internal/tickets/github"
	"github.com/sbraznikov/istari/internal/tickets/github/githubtest"
	"github.com/sbraznikov/istari/internal/tickets/journal"
)

// retentionDaemon is a stepped daemon whose [retention] events table is
// events, with two tickets and one task seeded at the start of its clock.
// seeded holds the five seeded events in log order:
//
//	0 ticket.transitioned gh:acme/web#1 (create): a kept kind
//	1 ticket.prioritized  gh:acme/web#1
//	2 task.created        gh:acme/web#1 t_1
//	3 ticket.transitioned gh:acme/web#2 (create): the last of #2
//	4 task.canceled       gh:acme/web#1 t_1: the last of #1 and of t_1
type retentionDaemon struct {
	clock  *clock
	store  *store.SQLite
	srv    *api.Server
	seeded []store.Event
}

func startRetention(t *testing.T, events config.RetentionRule) retentionDaemon {
	t.Helper()
	c := newClock()
	s, err := store.Open(filepath.Join(t.TempDir(), "istari.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	retention := config.DefaultRetention()
	retention.Events = events
	srv := api.NewServer(s, api.ServerOptions{Clock: c.Now, Stepped: true, Retention: &retention})
	first, second := "gh:acme/web#1", "gh:acme/web#2"
	if _, err := srv.Tickets().Create(ctx, "human:alex", first, "web"); err != nil {
		t.Fatal(err)
	}
	if _, err := srv.Tickets().SetPriority(ctx, "human:alex", first, "P1"); err != nil {
		t.Fatal(err)
	}
	if _, err := srv.Tasks().Create(ctx, "system", core.NewTask{ID: "t_1", Ticket: first, Role: "implementer"}); err != nil {
		t.Fatal(err)
	}
	if _, err := srv.Tickets().Create(ctx, "human:alex", second, "web"); err != nil {
		t.Fatal(err)
	}
	if err := srv.Tasks().Cancel(ctx, "human:alex", "t_1"); err != nil {
		t.Fatal(err)
	}
	seeded, err := s.Read(ctx, "", store.Filter{}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(seeded) != 5 {
		t.Fatalf("seeded %d events, want 5: %+v", len(seeded), seeded)
	}
	return retentionDaemon{clock: c, store: s, srv: srv, seeded: seeded}
}

// pass advances the clock by after and steps the scheduler loop once; the
// retention pass runs at the first step.
func (d retentionDaemon) pass(t *testing.T, after time.Duration) {
	t.Helper()
	d.clock.Advance(after)
	if err := d.srv.Step(ctx, api.LoopScheduler); err != nil {
		t.Fatal(err)
	}
}

// eventsRemoved returns the removed count of the events table in the
// retention.passed event.
func eventsRemoved(t *testing.T, passed store.Event) int {
	t.Helper()
	if passed.Type != api.EventRetentionPassed {
		t.Fatalf("event %s, want %s", passed.Type, api.EventRetentionPassed)
	}
	var payload struct {
		Tables []retentionTable `json:"tables"`
	}
	if err := json.Unmarshal(passed.Payload, &payload); err != nil {
		t.Fatal(err)
	}
	for _, table := range payload.Tables {
		if table.Table == "events" {
			return table.Removed
		}
	}
	t.Fatalf("retention.passed has no events table: %s", passed.Payload)
	return 0
}

func cursors(events []store.Event) []store.Cursor {
	out := make([]store.Cursor, len(events))
	for i, e := range events {
		out[i] = e.Cursor
	}
	return out
}

func TestTheRetentionPassDeletesOldEventsButKeepsTheLastOfEachTicketAndTaskAndTheKeptKinds(t *testing.T) {
	t.Parallel()
	d := startRetention(t, config.RetentionRule{Mode: config.RetentionDelete, After: "1h"})

	d.pass(t, 2*time.Hour) // the seeded events are two hours old: older than after

	all, err := d.store.Read(ctx, "", store.Filter{}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 4 {
		t.Fatalf("log after the pass = %+v, want the create of #1, the last of #2, the last of #1 and t_1, and retention.passed", all)
	}
	if want := []store.Cursor{d.seeded[0].Cursor, d.seeded[3].Cursor, d.seeded[4].Cursor}; !slices.Equal(cursors(all[:3]), want) {
		t.Errorf("kept events = %v, want %v", cursors(all[:3]), want)
	}
	if got := eventsRemoved(t, all[3]); got != 2 {
		t.Errorf("retention.passed events removed = %d, want 2", got)
	}
	for _, ref := range []string{"gh:acme/web#1", "gh:acme/web#2"} {
		if _, err := d.srv.Tickets().Get(ctx, ref); err != nil {
			t.Errorf("ticket %s after the pass: %v", ref, err)
		}
	}
	if _, err := d.srv.Tasks().Get(ctx, "t_1"); err != nil {
		t.Errorf("task t_1 after the pass: %v", err)
	}
}

// history is what istari shows of an open ticket from the events of its
// full history: the answer to a repeat of its keyed plan, its journal, its
// gate approvals, and its review rounds with the answer to a repeat of its
// keyed grant.
type history struct {
	Plan     map[string]string
	Journal  []journal.Entry
	Approved []json.RawMessage
	Granted  int
	Grant    api.TicketGrantRoundResponse
}

// historyDaemon is a stepped daemon with [retention] events and a ticket
// tracker, whose ticket gh:acme/web#1 got a plan, a gate approval and one
// granted review round at the start of its clock.
type historyDaemon struct {
	retentionDaemon
	ref tickets.Ref
}

func startHistory(t *testing.T, events config.RetentionRule) historyDaemon {
	t.Helper()
	gh := githubtest.New(t)
	parent := gh.Seed("Add a cache", "## Context\n\nA cache.\n", "alex")
	c := newClock()
	s, err := store.Open(filepath.Join(t.TempDir(), "istari.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	retention := config.DefaultRetention()
	retention.Events = events
	srv := api.NewServer(s, api.ServerOptions{
		Clock: c.Now, Stepped: true, Retention: &retention,
		Defaults: config.Defaults{MaxReviewRounds: 1},
		Tracker:  github.New(github.Options{BaseURL: gh.URL, Token: gh.Token}),
		Repos:    []tickets.SyncRepo{{Repo: githubtest.Repo, Project: "web"}},
	})
	d := historyDaemon{retentionDaemon: retentionDaemon{clock: c, store: s, srv: srv}}
	d.ref = tickets.Ref{Provider: "gh", Repo: githubtest.Repo, Number: parent}
	ref := d.ref.String()
	d.do(t, "ticket.create", "", api.TicketCreateRequest{Actor: "human:alex", Ref: ref, Project: "web"})
	d.do(t, "ticket.plan", "plan-1", api.TicketPlanRequest{Actor: "human:alex", Plan: tickets.Plan{
		Tickets: []tickets.PlanTicket{{Key: "a", Title: "Part A", Body: "## Context\n\nPart A.\n", Parent: ref}},
	}})
	plan := journal.Entry{Kind: journal.Plan, Actor: "agent:planner-1", Plan: &journal.PlanEntry{Summary: "One slice.", Slices: []string{"1 store"}}}
	if err := journal.New(nil, s, c.Now).Append(ctx, d.ref, plan); err != nil {
		t.Fatal(err)
	}
	// istari gate approve writes this event only for a pull request that the
	// PR watch tracks on GitHub; the test writes it as approveMerge does.
	if _, err := s.Append(ctx, store.Event{Type: api.EventGateApproved, At: c.Now(), Actor: "human:alex", Ticket: ref,
		Payload: json.RawMessage(`{"by":"alex","head":"h1"}`)}); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(ref))
	implement := "s_" + hex.EncodeToString(sum[:])[:10] + "_r1_implement" // the engine's task of review round 1
	d.do(t, "task.create", "", api.TaskCreateRequest{Actor: "human:alex", NewTask: core.NewTask{ID: implement, Ticket: ref, Role: "implementer"}})
	d.do(t, "ticket.hold", "", api.TicketHoldRequest{Actor: "human:alex", Ref: ref, Reason: "attempts_exhausted"})
	d.do(t, "ticket.grant_round", "grant-1", api.TicketGrantRoundRequest{Actor: "human:alex", Ref: ref, Reason: "the decision is in the ticket"})
	d.do(t, "task.cancel", "", api.TaskActRequest{Actor: "human:alex", ID: implement})
	return d
}

func (d historyDaemon) do(t *testing.T, op, key string, req any) {
	t.Helper()
	raw, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.srv.Do(ctx, op, key, raw); err != nil {
		t.Fatalf("%s: %v", op, err)
	}
}

// repeat repeats the keyed request over HTTP, where its answer is visible,
// and decodes the answer into resp.
func (d historyDaemon) repeat(t *testing.T, op, key string, req, resp any) {
	t.Helper()
	raw, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, "/v1/"+op, bytes.NewReader(raw))
	r.Header.Set(api.IdempotencyHeader, key)
	w := httptest.NewRecorder()
	d.srv.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("repeat of %s: status %d: %s", op, w.Code, w.Body)
	}
	if err := json.Unmarshal(w.Body.Bytes(), resp); err != nil {
		t.Fatal(err)
	}
}

func (d historyDaemon) history(t *testing.T) history {
	t.Helper()
	ref := d.ref.String()
	var h history
	d.repeat(t, "ticket.plan", "plan-1", api.TicketPlanRequest{Actor: "human:alex", Plan: tickets.Plan{
		Tickets: []tickets.PlanTicket{{Key: "a", Title: "Part A", Body: "## Context\n\nPart A.\n", Parent: ref}},
	}}, &h.Plan)
	var err error
	if h.Journal, err = journal.New(nil, d.store, nil).Stored(ctx, d.ref); err != nil {
		t.Fatal(err)
	}
	approved, err := d.store.Read(ctx, "", store.Filter{Ticket: ref, TypePrefix: api.EventGateApproved}, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range approved {
		h.Approved = append(h.Approved, e.Payload)
	}
	tk, err := d.srv.Tickets().Get(ctx, ref)
	if err != nil {
		t.Fatal(err)
	}
	h.Granted = tk.GrantedRounds
	d.repeat(t, "ticket.grant_round", "grant-1",
		api.TicketGrantRoundRequest{Actor: "human:alex", Ref: ref, Reason: "the decision is in the ticket"}, &h.Grant)
	return h
}

func TestTheRetentionPassKeepsThePlanTheGateApprovalAndTheReviewRoundsOfAnOpenTicket(t *testing.T) {
	t.Parallel()
	d := startHistory(t, config.RetentionRule{Mode: config.RetentionDelete, After: "1h"})
	before := d.history(t)
	if len(before.Plan) != 1 || len(before.Journal) < 2 || len(before.Approved) != 1 || before.Granted != 1 ||
		before.Grant != (api.TicketGrantRoundResponse{Granted: true, Round: 2}) {
		t.Fatalf("the history before the pass = %+v, want a plan, journal entries, a gate approval and granted round 2", before)
	}

	d.pass(t, 2*time.Hour) // the ticket's events are two hours old: older than after

	if removed := d.removedEvents(t); removed == 0 {
		t.Fatalf("the pass removed no events: the test shows nothing")
	}
	if after := d.history(t); !reflect.DeepEqual(after, before) {
		t.Errorf("the history after the pass = %+v\nwant the history before it = %+v", after, before)
	}
}

// removedEvents returns the removed count of the events table of the last
// retention.passed event.
func (d historyDaemon) removedEvents(t *testing.T) int {
	t.Helper()
	passed, err := d.store.Read(ctx, "", store.Filter{TypePrefix: api.EventRetentionPassed}, 0)
	if err != nil || len(passed) == 0 {
		t.Fatalf("no retention.passed event: %v", err)
	}
	return eventsRemoved(t, passed[len(passed)-1])
}

func TestASubscriberContinuesFromItsStoredCursorAfterTheRetentionPass(t *testing.T) {
	t.Parallel()
	d := startRetention(t, config.RetentionRule{Mode: config.RetentionDelete, After: "1h"})
	stored := d.seeded[1].Cursor // the subscriber has read up to the priority event

	d.pass(t, 2*time.Hour) // the pass removes the stored cursor's event

	got, err := d.store.Read(ctx, stored, store.Filter{}, 0)
	if err != nil {
		t.Fatalf("Read after the stored cursor %s: %v", stored, err)
	}
	if len(got) != 3 || got[0].Cursor != d.seeded[3].Cursor || got[1].Cursor != d.seeded[4].Cursor ||
		got[2].Type != api.EventRetentionPassed {
		t.Errorf("events after the stored cursor = %+v, want the last of #2, the last of #1 and t_1, then retention.passed", got)
	}
}
