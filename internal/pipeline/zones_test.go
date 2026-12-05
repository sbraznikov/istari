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

// split takes a ready ticket to planning, where its planner publishes a plan
// with the zone and splits the ticket into one child (T5): the ticket is a
// split parent in progress.
func (f *zoneFixture) split(t *testing.T, ref, child string, zone ...string) {
	t.Helper()
	f.readyTicket(t, ref)
	f.reconcile(t)
	r, err := tickets.ParseRef(ref)
	if err != nil {
		t.Fatal(err)
	}
	plan := journal.Entry{Kind: journal.Plan, Actor: "agent:planner-1", Plan: &journal.PlanEntry{Summary: "the split plan", Zone: zone}}
	if err := f.journal.Append(ctx, r, plan); err != nil {
		t.Fatal(err)
	}
	if _, err := f.tickets.Create(ctx, "agent:planner-1", child, "web"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.tickets.SetChildren(ctx, "agent:planner-1", ref, []string{child}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.tickets.Fire(ctx, "agent:planner-1", ref, "split"); err != nil {
		t.Fatal(err)
	}
	f.finish(t, ref, "plan", "agent:planner-1")
}

// extended records a checkpoint that extends the ticket's zone by the paths.
func (f *zoneFixture) extended(t *testing.T, ref string, paths ...string) {
	t.Helper()
	r, err := tickets.ParseRef(ref)
	if err != nil {
		t.Fatal(err)
	}
	cp := journal.Entry{Kind: journal.Checkpoint, Actor: "agent:implementer-1", Checkpoint: &journal.CheckpointEntry{Done: "a slice", Zone: paths}}
	if err := f.journal.Append(ctx, r, cp); err != nil {
		t.Fatal(err)
	}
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

func TestTheSamePathInTwoRepositoriesIsNoOverlap(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"serialize", "warn"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			f := newZoneEngine(t, mode)
			f.planned(t, refA, "README.md")
			f.reconcile(t)
			const api = "gh:acme/api#5"
			f.planned(t, api, "README.md")
			f.reconcile(t)
			f.wantState(t, api, core.TicketInProgress, "")
			if notes := f.zoneNotes(t, api); len(notes) != 0 {
				t.Fatalf("zone notes of %s = %q; want none", api, notes)
			}
		})
	}
}

func TestOfTwoWaitingTicketsTheHigherPriorityStartsFirstThenTheOlder(t *testing.T) {
	t.Parallel()
	// In both cases C goes first: B comes first in the list the engine
	// reconciles, so only the rank starts C.
	for name, c := range map[string]struct {
		first, second string // the order of the plans: the first is older
		priority      map[string]string
	}{
		"priority": {first: refB, second: refC, priority: map[string]string{refC: "P1"}},
		"age":      {first: refC, second: refB},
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
			f.wantState(t, refC, core.TicketInProgress, "")
			f.wantState(t, refB, core.TicketPlanning, "waiting_zone")
			f.fire(t, refC, "pr_ready", "review_passed", "merged")
			f.reconcile(t)
			f.wantState(t, refB, core.TicketInProgress, "")
		})
	}
}

func TestInWarnModeBothTicketsAreInProgressAndTheJournalNotesTheOverlapOnce(t *testing.T) {
	t.Parallel()
	f := newZoneEngine(t, "warn")
	f.planned(t, refA, "a.go")
	f.reconcile(t)
	f.planned(t, refB, "a.go (new)")
	f.reconcile(t)
	f.reconcile(t)
	f.wantState(t, refA, core.TicketInProgress, "")
	f.wantState(t, refB, core.TicketInProgress, "")
	notes := f.zoneNotes(t, refB)
	if len(notes) != 1 || !strings.Contains(notes[0], refA) {
		t.Fatalf("zone notes of %s = %q; want one note that names %s", refB, notes, refA)
	}
}

func TestInOffModeZonesAreNotComparedNoHoldAndNoNote(t *testing.T) {
	t.Parallel()
	f := newZoneEngine(t, "off")
	f.planned(t, refA, "a.go")
	f.reconcile(t)
	f.planned(t, refB, "a.go (new)")
	f.reconcile(t)
	f.wantState(t, refB, core.TicketInProgress, "")
	if notes := f.zoneNotes(t, refB); len(notes) != 0 {
		t.Fatalf("zone notes of %s = %q; want none", refB, notes)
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

func TestAZoneExtendedAtACheckpointHoldsAnOverlappingTicketAtT4(t *testing.T) {
	t.Parallel()
	f := newZoneEngine(t, "serialize")
	f.planned(t, refA, "a.go")
	f.reconcile(t)
	f.extended(t, refA, "b.go")
	f.planned(t, refB, "b.go")
	f.reconcile(t)
	f.wantState(t, refB, core.TicketPlanning, "waiting_zone")
}

func TestAnExtensionOntoATicketInProgressHoldsTheLowerPriorityThenTheYoungerTicket(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		extends  string            // the ticket whose checkpoint extends its zone
		priority map[string]string // A's plan is older than B's
		held     string
	}{
		"the higher priority extends":       {extends: refA, priority: map[string]string{refA: "P1", refB: "P2"}, held: refB},
		"the lower priority extends":        {extends: refB, priority: map[string]string{refA: "P1", refB: "P2"}, held: refB},
		"the priority goes before the age":  {extends: refA, priority: map[string]string{refA: "P2", refB: "P1"}, held: refA},
		"at equal priority the older first": {extends: refA, held: refB},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newZoneEngine(t, "serialize")
			f.planned(t, refA, "a.go")
			f.reconcile(t)
			f.planned(t, refB, "b.go")
			f.reconcile(t)
			for r, p := range c.priority {
				if _, err := f.tickets.SetPriority(ctx, "human:alex", r, p); err != nil {
					t.Fatal(err)
				}
			}
			onto := map[string]string{refA: "b.go", refB: "a.go"}[c.extends]
			f.extended(t, c.extends, onto)
			f.reconcile(t)
			other := map[string]string{refA: refB, refB: refA}[c.held]
			f.wantState(t, c.held, core.TicketInProgress, "waiting_zone")
			f.wantState(t, other, core.TicketInProgress, "")
			f.reconcile(t)
			f.wantState(t, c.held, core.TicketInProgress, "waiting_zone")
			f.fire(t, other, "pr_ready", "review_passed", "merged")
			f.reconcile(t)
			f.wantState(t, c.held, core.TicketInProgress, "")
		})
	}
}

func TestInOffAndWarnModeAnExtensionOntoATicketInProgressStopsNothing(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"off", "warn"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			f := newZoneEngine(t, mode)
			f.planned(t, refA, "a.go")
			f.reconcile(t)
			f.planned(t, refB, "b.go")
			f.reconcile(t)
			f.extended(t, refA, "b.go")
			f.reconcile(t)
			f.wantState(t, refA, core.TicketInProgress, "")
			f.wantState(t, refB, core.TicketInProgress, "")
		})
	}
}

func TestASplitParentsPlanZoneHoldsNoTicket(t *testing.T) {
	t.Parallel()
	f := newZoneEngine(t, "serialize")
	f.split(t, refA, "gh:acme/web#21", "a.go")
	f.reconcile(t)
	f.wantState(t, refA, core.TicketInProgress, "")
	f.planned(t, refB, "a.go")
	f.reconcile(t)
	f.wantState(t, refB, core.TicketInProgress, "")
}

func TestATicketHeldByAZoneStartsWhenOnlyASplitParentOverlaps(t *testing.T) {
	t.Parallel()
	f := newZoneEngine(t, "serialize")
	f.split(t, refA, "gh:acme/web#21", "a.go")
	f.planned(t, refC, "a.go")
	f.reconcile(t)
	f.wantState(t, refC, core.TicketInProgress, "")
	f.planned(t, refB, "a.go")
	f.reconcile(t)
	f.wantState(t, refB, core.TicketPlanning, "waiting_zone")
	f.reconcile(t)
	f.wantState(t, refB, core.TicketPlanning, "waiting_zone")
	f.fire(t, refC, "cancel")
	f.reconcile(t)
	f.wantState(t, refB, core.TicketInProgress, "")
	f.wantState(t, refA, core.TicketInProgress, "")
}

func TestASplitParentIsNotStoppedByAZoneOverlap(t *testing.T) {
	t.Parallel()
	f := newZoneEngine(t, "serialize")
	f.planned(t, refC, "a.go")
	f.reconcile(t)
	f.wantState(t, refC, core.TicketInProgress, "")
	f.split(t, refA, "gh:acme/web#21", "a.go")
	f.reconcile(t)
	f.wantState(t, refA, core.TicketInProgress, "")
}
