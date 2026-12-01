package pipeline_test

import (
	"strings"
	"testing"

	"github.com/sbraznikov/istari/internal/config"
	"github.com/sbraznikov/istari/internal/core"
	"github.com/sbraznikov/istari/internal/pipeline"
	"github.com/sbraznikov/istari/internal/tickets"
	"github.com/sbraznikov/istari/internal/tickets/journal"
)

// zoneFixture is an engine with a journal, where each ticket's planner
// publishes a plan with a change zone.
type zoneFixture struct {
	*engineFixture
	journal *journal.Journal
}

func newZoneEngine(t *testing.T, mode string) *zoneFixture {
	t.Helper()
	f := newEngine(t, config.Defaults{}, nil)
	j := journal.New(nil, f.store, nil)
	f.engine = pipeline.NewEngine(f.tasks, f.tickets, pipeline.EngineOptions{Defaults: config.Defaults{Zones: mode}, Journal: j})
	return &zoneFixture{engineFixture: f, journal: j}
}

// planned takes a ready ticket to planning and completes its plan task
// after the planner published a plan with the zone.
func (f *zoneFixture) planned(t *testing.T, ref string, zone ...string) {
	t.Helper()
	f.readyTicket(t, ref)
	f.reconcile(t)
	r, err := tickets.ParseRef(ref)
	if err != nil {
		t.Fatal(err)
	}
	plan := journal.Entry{Kind: journal.Plan, Actor: "agent:planner-1", Plan: &journal.PlanEntry{Summary: "the plan", Zone: zone}}
	if err := f.journal.Append(ctx, r, plan); err != nil {
		t.Fatal(err)
	}
	f.finish(t, ref, "plan", "agent:planner-1")
}

// fire fires the triggers on the ticket, as a human or an agent would.
func (f *zoneFixture) fire(t *testing.T, ref string, triggers ...string) {
	t.Helper()
	for _, tr := range triggers {
		if _, err := f.tickets.Fire(ctx, "system", ref, tr); err != nil {
			t.Fatalf("%s %s: %v", ref, tr, err)
		}
	}
}

// zoneNotes returns the ticket's journal notes about a zone overlap.
func (f *zoneFixture) zoneNotes(t *testing.T, ref string) []string {
	t.Helper()
	r, err := tickets.ParseRef(ref)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := f.journal.Stored(ctx, r)
	if err != nil {
		t.Fatal(err)
	}
	var notes []string
	for _, e := range entries {
		if e.Kind == journal.Note && strings.Contains(e.Text, "change zone") {
			notes = append(notes, e.Text)
		}
	}
	return notes
}

const (
	refA = "gh:acme/web#11"
	refB = "gh:acme/web#12"
	refC = "gh:acme/web#13"
)

// wantState fails unless the ticket is in the state with the hold.
func (f *zoneFixture) wantState(t *testing.T, ref string, state core.TicketState, hold string) {
	t.Helper()
	if st, h := f.state(t, ref), f.hold(t, ref); st != state || h != hold {
		t.Fatalf("%s is %s, hold %q; want %s, hold %q", ref, st, h, state, hold)
	}
}

func TestATicketWhoseZoneOverlapsATicketInProgressWaitsForTheZone(t *testing.T) {
	t.Parallel()
	f := newZoneEngine(t, "serialize")
	f.planned(t, refA, "a.go")
	f.reconcile(t)
	f.wantState(t, refA, core.TicketInProgress, "")
	f.planned(t, refB, "a.go (new)")
	f.reconcile(t)
	f.wantState(t, refB, core.TicketPlanning, "waiting_zone")
}

func TestATicketWhoseZoneDoesNotOverlapStartsBesideATicketInProgress(t *testing.T) {
	t.Parallel()
	f := newZoneEngine(t, "serialize")
	f.planned(t, refA, "a.go")
	f.reconcile(t)
	f.planned(t, refB, "b.go (new)", "a_test.go")
	f.reconcile(t)
	f.wantState(t, refB, core.TicketInProgress, "")
}

func TestOfTwoWaitingTicketsTheHigherPriorityStartsFirstThenTheOlder(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		first, second string // the order of the plans: the first is older
		priority      map[string]string
		want          string // the waiting ticket that starts first
	}{
		"priority": {first: refB, second: refC, priority: map[string]string{refC: "P1"}, want: refC},
		"age":      {first: refC, second: refB, want: refC},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newZoneEngine(t, "serialize")
			f.planned(t, refA, "a.go")
			f.reconcile(t)
			f.planned(t, c.first, "a.go")
			f.planned(t, c.second, "a.go")
			for r, p := range c.priority {
				if _, err := f.tickets.SetPriority(ctx, "human:alex", r, p); err != nil {
					t.Fatal(err)
				}
			}
			f.reconcile(t)
			f.wantState(t, refB, core.TicketPlanning, "waiting_zone")
			f.wantState(t, refC, core.TicketPlanning, "waiting_zone")
			f.fire(t, refA, "pr_ready", "review_passed", "merged")
			f.reconcile(t)
			other := refB
			if c.want == refB {
				other = refC
			}
			f.wantState(t, c.want, core.TicketInProgress, "")
			f.wantState(t, other, core.TicketPlanning, "waiting_zone")
			f.fire(t, c.want, "pr_ready", "review_passed", "merged")
			f.reconcile(t)
			f.wantState(t, other, core.TicketInProgress, "")
		})
	}
}

func TestAWaitingTicketStartsWhenTheOverlappingTicketIsMergedOrCanceled(t *testing.T) {
	t.Parallel()
	for name, end := range map[string][]string{
		"merged":   {"pr_ready", "review_passed", "merged"},
		"canceled": {"cancel"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newZoneEngine(t, "serialize")
			f.planned(t, refA, "a.go")
			f.reconcile(t)
			f.planned(t, refB, "a.go (new)")
			f.reconcile(t)
			f.wantState(t, refB, core.TicketPlanning, "waiting_zone")
			f.fire(t, refA, end...)
			f.reconcile(t)
			f.wantState(t, refB, core.TicketInProgress, "")
		})
	}
}
