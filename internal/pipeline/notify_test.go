package pipeline_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/sbraznikov/istari/internal/config"
	"github.com/sbraznikov/istari/internal/core"
	"github.com/sbraznikov/istari/internal/pipeline"
	"github.com/sbraznikov/istari/internal/tickets"
	"github.com/sbraznikov/istari/internal/tickets/journal"
	"github.com/sbraznikov/istari/internal/vcs"
)

// notifyFixture is a merge engine that also reads the commits of a merged
// pull request.
type notifyFixture struct {
	*mergeFixture
	commits     []vcs.Commit // the commits of the merged pull request
	humanMerged string       // the ticket whose pull request a human merged
	commitsErr  error        // what reading the commits answers; nil reads them
}

func newNotifyEngine(t *testing.T, defaults config.Defaults) *notifyFixture {
	t.Helper()
	m := newMergeEngine(t, defaults, nil)
	f := &notifyFixture{mergeFixture: m, commits: []vcs.Commit{
		{SHA: "1111111aaaa", Subject: "Add the page"},
		{SHA: "2222222bbbb", Subject: "Fix the page title"},
	}}
	gh := m.gh
	m.engine = pipeline.NewEngine(m.tasks, m.tickets, pipeline.EngineOptions{
		Defaults: defaults, Journal: m.journal, Log: m.store,
		Approval: gh.approval, Merge: gh.merge,
		Merged: func(_ context.Context, ref string) (bool, error) { return ref == f.humanMerged, nil },
		Checks: gh.checks, MainChecks: gh.mainChecks, Review: gh.review, Changes: gh.changesOf,
		MergedCommits: func(context.Context, string) ([]vcs.Commit, error) { return f.commits, f.commitsErr },
	})
	return f
}

// inProgress takes a ready ticket to in_progress after its planner published
// a plan with the zone; without a zone the planner published no plan.
func (f *notifyFixture) inProgress(t *testing.T, ref string, zone ...string) {
	t.Helper()
	f.readyTicket(t, ref)
	f.reconcile(t)
	if zone != nil {
		f.plan(t, ref, zone...)
	}
	f.finish(t, ref, "plan", "agent:planner-1")
	f.reconcile(t)
	if st := f.state(t, ref); st != core.TicketInProgress {
		t.Fatalf("%s is %s, want in_progress", ref, st)
	}
}

// plan publishes the planner's plan with the zone in the ticket's journal.
func (f *notifyFixture) plan(t *testing.T, ref string, zone ...string) {
	t.Helper()
	r, err := tickets.ParseRef(ref)
	if err != nil {
		t.Fatal(err)
	}
	plan := journal.Entry{Kind: journal.Plan, Actor: "agent:planner-1", Plan: &journal.PlanEntry{Summary: "the plan", Zone: zone}}
	if err := f.journal.Append(ctx, r, plan); err != nil {
		t.Fatal(err)
	}
}

// mergeNotes returns the ticket's journal notes about a merge into main.
func (f *notifyFixture) mergeNotes(t *testing.T, ref string) []string {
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
		if e.Kind == journal.Note && strings.HasPrefix(e.Text, pipeline.MergedNotePrefix) {
			notes = append(notes, e.Text)
		}
	}
	return notes
}

// mergeA brings ticket A to awaiting_approval and lets the merge stage merge
// its pull request, which changes the paths.
func (f *notifyFixture) mergeA(t *testing.T, paths ...string) {
	t.Helper()
	f.awaitingApprovalOf(t, refA)
	f.gh.changes.Paths = paths
	f.gh.approvedBy = "kim"
	f.reconcile(t)
	if st := f.state(t, refA); st != core.TicketDone {
		t.Fatalf("%s is %s, want done after the merge", refA, st)
	}
}

func TestAfterAMergeATicketInProgressWhoseZoneHasAMergedPathGetsTheMergedCommits(t *testing.T) {
	t.Parallel()
	f := newNotifyEngine(t, merging("after_approval"))
	f.inProgress(t, refB, "web/title.go", "web/page.go (new)")
	f.mergeA(t, "web/page.go", "web/menu.go")
	notes := f.mergeNotes(t, refB)
	if len(notes) != 1 {
		t.Fatalf("%s has the merge notes %q, want one", refB, notes)
	}
	for _, want := range []string{refA, "1111111aaaa", "Add the page", "2222222bbbb", "Fix the page title"} {
		if !strings.Contains(notes[0], want) {
			t.Errorf("the note %q does not name %q", notes[0], want)
		}
	}
}

func TestAfterAHumansMergeATicketInProgressWhoseZoneHasAMergedPathGetsTheMergedCommits(t *testing.T) {
	t.Parallel()
	f := newNotifyEngine(t, merging("manual"))
	f.inProgress(t, refB, "web/page.go")
	f.awaitingApprovalOf(t, refA)
	f.humanMerged = refA
	f.reconcile(t)
	if st := f.state(t, refA); st != core.TicketDone {
		t.Fatalf("%s is %s, want done after the human's merge", refA, st)
	}
	if notes := f.mergeNotes(t, refB); len(notes) != 1 || !strings.Contains(notes[0], "2222222bbbb Fix the page title") {
		t.Fatalf("%s has the merge notes %q, want one that names the commits", refB, notes)
	}
}

func TestAfterAMergeATicketWhoseZoneHasNoMergedPathGetsNoNote(t *testing.T) {
	t.Parallel()
	const (
		api      = "gh:acme/api#5"
		noPlan   = "gh:acme/web#14"
		planning = "gh:acme/web#15"
	)
	f := newNotifyEngine(t, merging("after_approval"))
	f.inProgress(t, refB, "web/page.go")
	f.inProgress(t, refC, "web/footer.go")
	f.inProgress(t, api, "web/page.go")
	f.inProgress(t, noPlan)
	f.readyTicket(t, planning)
	f.reconcile(t)
	f.plan(t, planning, "web/page.go")
	f.mergeA(t, "web/page.go")
	if st := f.state(t, planning); st != core.TicketPlanning {
		t.Fatalf("%s is %s, want planning", planning, st)
	}
	for _, other := range []string{refC, api, noPlan, planning} {
		if notes := f.mergeNotes(t, other); len(notes) != 0 {
			t.Errorf("%s has the merge notes %q, want none", other, notes)
		}
	}
	if notes := f.mergeNotes(t, refB); len(notes) != 1 {
		t.Errorf("%s has the merge notes %q, want one", refB, notes)
	}
}

func TestAMergeWhoseCommitsAreReadLaterNotesATicketOnce(t *testing.T) {
	t.Parallel()
	f := newNotifyEngine(t, merging("after_approval"))
	f.inProgress(t, refB, "web/page.go")
	f.awaitingApprovalOf(t, refA)
	f.gh.changes.Paths = []string{"web/page.go"}
	f.gh.approvedBy = "kim"
	f.commitsErr = errors.New("GitHub is down")
	all, err := f.tickets.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.engine.Reconcile(ctx, all); err == nil {
		t.Fatal("Reconcile: no error while the commits cannot be read")
	}
	if len(f.gh.merges) != 1 {
		t.Fatalf("merges = %v, want one", f.gh.merges)
	}
	f.commitsErr = nil
	f.reconcile(t) // the merge task is completed: T11 fires again
	f.reconcile(t)
	if st := f.state(t, refA); st != core.TicketDone {
		t.Fatalf("%s is %s, want done", refA, st)
	}
	if notes := f.mergeNotes(t, refB); len(notes) != 1 {
		t.Fatalf("%s has the merge notes %q, want one", refB, notes)
	}
}
