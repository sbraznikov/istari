package pipeline_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sbraznikov/istari/internal/config"
	"github.com/sbraznikov/istari/internal/core"
	"github.com/sbraznikov/istari/internal/pipeline"
	"github.com/sbraznikov/istari/internal/store"
	"github.com/sbraznikov/istari/internal/tickets"
	"github.com/sbraznikov/istari/internal/tickets/journal"
	"github.com/sbraznikov/istari/internal/vcs"
)

// github is what the merge stage asks of GitHub, as a test sets it.
type github struct {
	approvedBy string   // who approved the head; "": nobody
	merges     []string // the methods istari merged with
	asked      int      // how often the approval was asked
	humanMerge bool     // a human merged the pull request
	ci         string   // the head's CI state
	mainCI     string   // the CI state of the main head; "": none yet
	mainSHA    string   // the main head
	findings   int      // the review's accepted findings
	changes    vcs.Changes
	mergeErr   error    // what a merge answers; nil merges
	mergedRefs []string // the tickets whose pull request istari merged, in order
	// behind are the tickets whose pull request is behind the main branch;
	// a merge puts every other pull request behind.
	behind    map[string]bool
	updates   []string          // the tickets whose branch istari updated from main, in order
	updateErr error             // what an update of a branch behind main answers; nil updates
	headCI    map[string]string // the CI state of a ticket's updated head; none: ci
	// mergeCommit is the merge commit of every merged pull request.
	mergeCommit string
	// releases are the published releases: the commit each contains → its tag.
	releases map[string]string
}

func (g *github) mergeCommitOf(context.Context, string) (string, error) { return g.mergeCommit, nil }

func (g *github) release(_ context.Context, _, sha string) (string, error) {
	return g.releases[sha], nil
}

func (g *github) merged(context.Context, string) (bool, error) { return g.humanMerge, nil }

func (g *github) checks(_ context.Context, ref string) (string, bool) {
	if state, ok := g.headCI[ref]; ok {
		return state, state != ""
	}
	return g.ci, g.ci != ""
}

// updateBranch updates a pull request behind main: its new head's CI starts.
func (g *github) updateBranch(_ context.Context, ref string) (bool, error) {
	if !g.behind[ref] {
		return true, nil
	}
	if g.updateErr != nil {
		return false, g.updateErr
	}
	g.behind[ref] = false
	g.updates = append(g.updates, ref)
	g.headCI[ref] = "pending"
	return false, nil
}

func (g *github) mainChecks(context.Context, string) (pipeline.MainCI, bool) {
	return pipeline.MainCI{State: g.mainCI, SHA: g.mainSHA}, g.mainCI != ""
}

func (g *github) review(context.Context, string, string) (int, bool, error) {
	return g.findings, true, nil
}

func (g *github) changesOf(context.Context, string) (vcs.Changes, error) { return g.changes, nil }

func (g *github) approval(context.Context, string) (string, error) {
	g.asked++
	return g.approvedBy, nil
}

func (g *github) merge(_ context.Context, ref, method string) error {
	if g.mergeErr != nil {
		return g.mergeErr
	}
	g.merges = append(g.merges, method)
	g.mergedRefs = append(g.mergedRefs, ref)
	for other := range g.behind {
		g.behind[other] = other != ref
	}
	return nil
}

// mergeFixture is an engine whose merge stage talks to gh.
type mergeFixture struct {
	*engineFixture
	gh      *github
	journal *journal.Journal
}

// doneWhenReleased makes every repository one with done_when = released.
func doneWhenReleased(o *pipeline.EngineOptions) {
	o.Released = func(string) bool { return true }
}

func newMergeEngine(t *testing.T, defaults config.Defaults, repoFiles files, with ...func(*pipeline.EngineOptions)) *mergeFixture {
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
	gh := &github{ci: "success", mainCI: "success", mainSHA: "m1", changes: vcs.Changes{Head: "h1", Paths: []string{"web/page.go"}, Files: 1, Lines: 20},
		behind: map[string]bool{}, headCI: map[string]string{}, releases: map[string]string{}}
	j := journal.New(nil, s, nil)
	f := &engineFixture{store: s, tasks: core.NewTasks(s, core.TaskOptions{}), tickets: core.NewTickets(s, core.TicketOptions{})}
	opts := pipeline.EngineOptions{
		Defaults: defaults, Files: repoFiles, Journal: j, Log: s,
		Approval: gh.approval, Merge: gh.merge, Merged: gh.merged,
		Checks: gh.checks, MainChecks: gh.mainChecks, Review: gh.review, Changes: gh.changesOf,
		UpdateBranch: gh.updateBranch, MergeCommit: gh.mergeCommitOf, Release: gh.release,
	}
	for _, w := range with {
		w(&opts)
	}
	f.engine = pipeline.NewEngine(f.tasks, f.tickets, opts)
	return &mergeFixture{engineFixture: f, gh: gh, journal: j}
}

// awaitingApproval brings the ticket through plan, implement, verify and
// review to awaiting_approval.
func (f *mergeFixture) awaitingApproval(t *testing.T) {
	t.Helper()
	f.awaitingApprovalOf(t, ref)
}

// awaitingApprovalOf brings the ticket ref through plan, implement, verify
// and review to awaiting_approval.
func (f *mergeFixture) awaitingApprovalOf(t *testing.T, ref string) {
	t.Helper()
	f.readyTicket(t, ref)
	f.readyToAwaitingApproval(t, ref)
}

// readyToAwaitingApproval brings the ready ticket ref through plan,
// implement, verify and review to awaiting_approval.
func (f *mergeFixture) readyToAwaitingApproval(t *testing.T, ref string) {
	t.Helper()
	if _, err := f.tickets.SetSize(ctx, "agent:planner-1", ref, "S"); err != nil {
		t.Fatal(err)
	}
	f.reconcile(t)
	f.finish(t, ref, "plan", "agent:planner-1")
	f.reconcile(t)
	f.finish(t, ref, "implement", "agent:implementer-1")
	if _, err := f.tickets.Fire(ctx, "agent:implementer-1", ref, "pr_ready"); err != nil {
		t.Fatal(err)
	}
	f.finish(t, ref, pipeline.StageVerify, "system")
	f.reconcile(t)
	f.finish(t, ref, "review", "agent:reviewer-1")
	f.reconcile(t)
	if st := f.state(t, ref); st != core.TicketAwaitingApproval {
		t.Fatalf("the ticket is %s, want awaiting_approval", st)
	}
}

func merging(mode string) config.Defaults {
	return config.Defaults{Merge: config.Merge{Mode: mode, Method: "rebase", AutoMaxSize: "S",
		AutoMaxLines: map[string]int{"XS": 50, "S": 200}, AutoMaxFiles: map[string]int{"XS": 3, "S": 10}}}
}

func TestInAutoModeAPullRequestThatMeetsEveryConditionMergesWithoutAHuman(t *testing.T) {
	t.Parallel()
	f := newMergeEngine(t, merging("auto"), files{"acme/web": "[merge]\nirreversible_paths = [\"migrations/**\"]\n"})
	f.awaitingApproval(t)
	f.reconcile(t)
	if f.gh.asked != 0 {
		t.Fatalf("the approval was asked %d times, want none in auto mode", f.gh.asked)
	}
	if len(f.gh.merges) != 1 || f.gh.merges[0] != "rebase" {
		t.Fatalf("merges = %v, want one with rebase", f.gh.merges)
	}
	if st := f.state(t, ref); st != core.TicketDone {
		t.Fatalf("the ticket is %s, want done", st)
	}
}

// plannedWithSeams is the planner's plan and its seams entry without
// plan_gate; old gives the seams as the assumption a journal had before the
// seams entry had a kind of its own.
func plannedWithSeams(old bool) []journal.Entry {
	plan := journal.Entry{Kind: journal.Plan, Actor: "agent:planner-1", Plan: &journal.PlanEntry{Summary: "Cache layer", Seams: []string{"Cache.Get — catches a stale read; misses the eviction order"}}}
	seams := journal.Entry{Kind: journal.Seams, Actor: "agent:planner-1", Text: "Seams agreed by the planner, without a human: Cache.Get — catches a stale read; misses the eviction order"}
	if old {
		seams.Kind = journal.Assumption
	}
	return []journal.Entry{plan, seams}
}

func appendEntries(t *testing.T, f *mergeFixture, entries ...journal.Entry) {
	t.Helper()
	r, _ := tickets.ParseRef(ref)
	for _, e := range entries {
		if err := f.journal.Append(ctx, r, e); err != nil {
			t.Fatal(err)
		}
	}
}

func TestInAutoModeTheSeamsEntryOfThePlannerDoesNotBlockTheMerge(t *testing.T) {
	t.Parallel()
	for name, old := range map[string]bool{"seams entry": false, "journal from before the seams entry": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newMergeEngine(t, merging("auto"), nil)
			f.awaitingApproval(t)
			appendEntries(t, f, plannedWithSeams(old)...)
			f.reconcile(t)
			if len(f.gh.merges) != 1 || f.state(t, ref) != core.TicketDone {
				t.Fatalf("merges %v, ticket %s; want merged and done without a human", f.gh.merges, f.state(t, ref))
			}
		})
	}
}

// sizeChange is the planner's change of the size from XS to S; old gives it
// as the assumption a journal had before the size change had a kind of its
// own.
func sizeChange(old bool) journal.Entry {
	e := journal.Entry{Kind: journal.Size, Actor: "agent:planner-1", Text: "Size XS → S: the change zone has 4 files"}
	if old {
		e.Kind = journal.Assumption
	}
	return e
}

func TestInAutoModeASizeChangeDoesNotBlockTheMerge(t *testing.T) {
	t.Parallel()
	for name, old := range map[string]bool{"size entry": false, "journal from before the size entry": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newMergeEngine(t, merging("auto"), nil)
			f.awaitingApproval(t)
			appendEntries(t, f, append(plannedWithSeams(false), sizeChange(old))...)
			f.reconcile(t)
			if len(f.gh.merges) != 1 || f.state(t, ref) != core.TicketDone {
				t.Fatalf("merges %v, ticket %s; want merged and done without a human", f.gh.merges, f.state(t, ref))
			}
		})
	}
}

func TestAfterApprovalAnOwnersApprovalOfTheHeadMergesWithTheMethod(t *testing.T) {
	t.Parallel()
	f := newMergeEngine(t, merging("after_approval"), nil)
	f.awaitingApproval(t)
	f.gh.approvedBy = "kim"
	f.reconcile(t)
	if len(f.gh.merges) != 1 || f.gh.merges[0] != "rebase" {
		t.Fatalf("merges = %v, want one with the configured method rebase", f.gh.merges)
	}
	if st := f.state(t, ref); st != core.TicketDone {
		t.Fatalf("after the merge the ticket is %s, want done (T11)", st)
	}
	for _, stage := range []string{"approve", pipeline.StageMerge} {
		if task := f.stage(t, ref, stage); task.State != core.TaskCompleted {
			t.Fatalf("%s is %s, want completed", stage, task.State)
		}
	}
}

func TestInAutoModeEachFailedConditionLeavesThePullRequestToAHumanNamingIt(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		condition string
		fails     func(t *testing.T, f *mergeFixture)
		reason    string
	}{
		{pipeline.CondSize, func(t *testing.T, f *mergeFixture) {
			if _, err := f.tickets.SetSize(ctx, "human:alex", ref, "M"); err != nil {
				t.Fatal(err)
			}
		}, "the ticket is M, larger than auto_max_size S"},
		{pipeline.CondSize, func(t *testing.T, f *mergeFixture) {
			// The planner's size change is no assumption, but its new size still counts.
			if _, err := f.tickets.SetSize(ctx, "agent:planner-1", ref, "M"); err != nil {
				t.Fatal(err)
			}
			appendEntries(t, f, journal.Entry{Kind: journal.Size, Actor: "agent:planner-1", Text: "Size S → M: the change zone has 11 files"})
		}, "the ticket is M, larger than auto_max_size S"},
		{pipeline.CondReview, func(_ *testing.T, f *mergeFixture) { f.gh.findings = 1 }, "the review left open findings (1)"},
		{pipeline.CondCI, func(_ *testing.T, f *mergeFixture) { f.gh.ci = "failure" }, `CI is "failure", not green`},
		{pipeline.CondIrreversible, func(_ *testing.T, f *mergeFixture) {
			// The description says the change is reversible: it cannot relax what code finds.
			f.gh.changes.Paths = []string{"web/page.go", "migrations/2026/001.sql"}
			f.gh.changes.MergeDanger = "Two-way door; blast radius: none."
		}, "the diff touches migrations/2026/001.sql, an irreversible path (migrations/**)"},
		{pipeline.CondMergeDanger, func(_ *testing.T, f *mergeFixture) {
			f.gh.changes.MergeDanger = "One-way door; blast radius: data."
		}, "the Merge Danger section calls the change a one-way door"},
		{pipeline.CondLines, func(_ *testing.T, f *mergeFixture) { f.gh.changes.Lines = 201 }, "the diff changes 201 lines, more than the 200 of size S"},
		{pipeline.CondFiles, func(_ *testing.T, f *mergeFixture) { f.gh.changes.Files = 11 }, "the diff changes 11 files, more than the 10 of size S"},
		{pipeline.CondAssumptions, func(t *testing.T, f *mergeFixture) {
			// The seams and the size change, new and old form, do not count;
			// the agent's assumptions do, also one with the text of a size change.
			appendEntries(t, f, append(append(plannedWithSeams(true), plannedWithSeams(false)...),
				sizeChange(true), sizeChange(false),
				journal.Entry{Kind: journal.Assumption, Actor: "agent:implementer-1", Text: "Size XS → S: the agent's own guess"},
				journal.Entry{Kind: journal.Assumption, Actor: "agent:implementer-1", Text: "the cache keeps an hour"})...)
		}, "assumptions recorded during the work await a human's verification (2)"},
	} {
		t.Run(tc.condition, func(t *testing.T) {
			t.Parallel()
			f := newMergeEngine(t, merging("auto"), files{"acme/web": "[merge]\nirreversible_paths = [\"migrations/**\"]\n"})
			f.awaitingApproval(t)
			tc.fails(t, f)
			f.reconcile(t)
			f.reconcile(t)
			if len(f.gh.merges) != 0 {
				t.Fatalf("merges = %v, want none: the pull request waits for a human", f.gh.merges)
			}
			if st := f.state(t, ref); st != core.TicketAwaitingApproval {
				t.Fatalf("the ticket is %s, want awaiting_approval", st)
			}
			var notes []string
			r, _ := tickets.ParseRef(ref)
			entries, _ := f.journal.Stored(ctx, r)
			for _, en := range entries {
				if en.Kind == journal.Note && strings.HasPrefix(en.Text, "auto-merge refused") {
					notes = append(notes, en.Text)
				}
			}
			if len(notes) != 1 || !strings.Contains(notes[0], "at h1: "+tc.reason+". ") {
				t.Fatalf("notes = %q, want one naming %q at h1", notes, tc.reason)
			}
			events, _ := f.store.Read(ctx, "", store.Filter{Ticket: ref, TypePrefix: pipeline.EventAutoMergeRefused}, 0)
			if len(events) != 1 {
				t.Fatalf("%d %s events, want one", len(events), pipeline.EventAutoMergeRefused)
			}
			var payload struct {
				Head    string
				Refused []pipeline.Refusal
			}
			if err := json.Unmarshal(events[0].Payload, &payload); err != nil {
				t.Fatal(err)
			}
			if payload.Head != "h1" || len(payload.Refused) != 1 || payload.Refused[0] != (pipeline.Refusal{Condition: tc.condition, Reason: tc.reason}) {
				t.Fatalf("event = %+v, want only %s at h1", payload, tc.condition)
			}
			f.gh.approvedBy = "kim" // a human approves, as in after_approval
			f.gh.ci = "success"     // the merge queue merges only a head with green CI (spec 4.9)
			f.reconcile(t)
			if len(f.gh.merges) != 1 || f.state(t, ref) != core.TicketDone {
				t.Fatalf("after a human's approval: merges %v, ticket %s; want merged and done", f.gh.merges, f.state(t, ref))
			}
		})
	}
}

func TestInAutoModeAHeadWhoseCIHasNoStateYetWaitsUnrefused(t *testing.T) {
	t.Parallel()
	f := newMergeEngine(t, merging("auto"), nil)
	f.awaitingApproval(t)
	f.gh.ci = "" // e.g. the watch has not polled the head since a restart
	f.reconcile(t)
	f.reconcile(t)
	if len(f.gh.merges) != 0 {
		t.Fatalf("merges = %v, want none while CI has no state", f.gh.merges)
	}
	if events, _ := f.store.Read(ctx, "", store.Filter{Ticket: ref, TypePrefix: pipeline.EventAutoMergeRefused}, 0); len(events) != 0 {
		t.Fatalf("%d %s events, want none: an unknown CI state is no reason", len(events), pipeline.EventAutoMergeRefused)
	}
	f.gh.ci = "success"
	f.reconcile(t)
	if len(f.gh.merges) != 1 || f.state(t, ref) != core.TicketDone {
		t.Fatalf("with CI green: merges %v, ticket %s; want merged and done", f.gh.merges, f.state(t, ref))
	}
}

func TestInAutoModeAPullRequestWaitsUnrefusedUntilTheCIOfTheMainHeadIsGreen(t *testing.T) {
	t.Parallel()
	for name, mainCI := range map[string]string{"red": "failure", "running": "pending", "no state yet": ""} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newMergeEngine(t, merging("auto"), nil)
			f.awaitingApproval(t)
			f.gh.mainCI = mainCI
			f.reconcile(t)
			f.reconcile(t)
			if len(f.gh.merges) != 0 {
				t.Fatalf("merges = %v, want none while the CI of main is %q", f.gh.merges, mainCI)
			}
			if a := f.stage(t, ref, "approve"); a.State != core.TaskReady {
				t.Fatalf("approve is %s, want ready: the merge waits", a.State)
			}
			if events, _ := f.store.Read(ctx, "", store.Filter{Ticket: ref, TypePrefix: pipeline.EventAutoMergeRefused}, 0); len(events) != 0 {
				t.Fatalf("%d %s events, want none: the CI of main is no refusal", len(events), pipeline.EventAutoMergeRefused)
			}
			f.gh.mainCI = "success"
			f.reconcile(t)
			if len(f.gh.merges) != 1 || f.state(t, ref) != core.TicketDone {
				t.Fatalf("with main green: merges %v, ticket %s; want merged and done", f.gh.merges, f.state(t, ref))
			}
		})
	}
}

func TestInAutoModeAWaitForTheMainHeadIsRecordedOncePerHeadMainAndState(t *testing.T) {
	t.Parallel()
	f := newMergeEngine(t, merging("auto"), nil)
	f.awaitingApproval(t)
	f.gh.mainCI = "pending"
	f.reconcile(t)
	f.reconcile(t)
	f.gh.mainCI = "failure"
	f.reconcile(t)
	f.reconcile(t)
	events, _ := f.store.Read(ctx, "", store.Filter{Ticket: ref, TypePrefix: pipeline.EventAutoMergeWaited}, 0)
	want := []string{
		`{"head":"h1","main":"pending","main_sha":"m1"}`,
		`{"head":"h1","main":"failure","main_sha":"m1"}`,
	}
	if len(events) != len(want) {
		t.Fatalf("%d %s events, want %d", len(events), pipeline.EventAutoMergeWaited, len(want))
	}
	for i, ev := range events {
		if string(ev.Payload) != want[i] {
			t.Fatalf("event %d = %s, want %s", i, ev.Payload, want[i])
		}
	}
}

func TestInAutoModeAPullRequestWaitsForTheCIOfTheMainHeadThatAnIstariMergeMade(t *testing.T) {
	t.Parallel()
	const other = "gh:acme/web#2"
	f := newMergeEngine(t, merging("auto"), nil)
	f.awaitingApprovalOf(t, ref)
	f.awaitingApprovalOf(t, other)
	f.reconcile(t)
	f.reconcile(t) // the watch has not read the new main head yet
	if len(f.gh.merges) != 1 {
		t.Fatalf("merges = %v, want one: the other pull request waits for the CI of the new main head", f.gh.merges)
	}
	f.gh.mainSHA, f.gh.mainCI = "m2", "pending"
	f.reconcile(t)
	if len(f.gh.merges) != 1 {
		t.Fatalf("merges = %v, want one while the CI of the new main head runs", f.gh.merges)
	}
	f.gh.mainCI = "success"
	f.reconcile(t)
	if len(f.gh.merges) != 2 || f.state(t, ref) != core.TicketDone || f.state(t, other) != core.TicketDone {
		t.Fatalf("with the new main head green: merges %v, tickets %s and %s; want both merged and done", f.gh.merges, f.state(t, ref), f.state(t, other))
	}
}

func TestInAutoModeAHumanApprovalMergesWhileTheCIOfTheMainHeadIsRed(t *testing.T) {
	t.Parallel()
	f := newMergeEngine(t, merging("auto"), nil)
	f.awaitingApproval(t)
	f.gh.mainCI = "failure"
	f.reconcile(t)
	f.gh.approvedBy = "kim"
	f.reconcile(t)
	if len(f.gh.merges) != 1 || f.state(t, ref) != core.TicketDone {
		t.Fatalf("after a human's approval: merges %v, ticket %s; want merged and done", f.gh.merges, f.state(t, ref))
	}
}

func TestAMergeGitHubRefusesReturnsTheTicketThroughT10Once(t *testing.T) {
	t.Parallel()
	f := newMergeEngine(t, merging("after_approval"), nil)
	f.awaitingApproval(t)
	f.gh.approvedBy = "kim"
	f.gh.mergeErr = fmt.Errorf("%w: github: PUT /repos/acme/web/pulls/7/merge: 405 Required status check \"test\" is expected.", vcs.ErrMergeRefused)
	f.reconcile(t)
	f.reconcile(t)
	if st := f.state(t, ref); st != core.TicketInProgress {
		t.Fatalf("after the refused merge the ticket is %s, want in_progress (T10)", st)
	}
	impl := f.stage(t, ref, "implement")
	if !strings.Contains(impl.ID, "_r2c_") || impl.State != core.TaskReady {
		t.Fatalf("implement = %s (%s), want round 2's conflict round, ready", impl.ID, impl.State)
	}
	var notes []string
	r, _ := tickets.ParseRef(ref)
	entries, _ := f.journal.Stored(ctx, r)
	for _, en := range entries {
		if en.Kind == journal.Note && strings.Contains(en.Text, "refused the merge") {
			notes = append(notes, en.Text)
		}
	}
	if len(notes) != 1 || !strings.Contains(notes[0], `Required status check "test" is expected.`) || !strings.Contains(notes[0], "merge_failed") {
		t.Fatalf("notes = %q, want one naming GitHub's reason and T10", notes)
	}
	transitions, _ := f.store.Read(ctx, "", store.Filter{Ticket: ref, TypePrefix: "ticket.transitioned"}, 0)
	failed := 0
	for _, ev := range transitions {
		if strings.Contains(string(ev.Payload), "merge_failed") {
			failed++
		}
	}
	if failed != 1 {
		t.Fatalf("T10 fired %d times, want once", failed)
	}
}

func TestAMergeMetByAnOutageIsTriedAgainOnTheNextReconcile(t *testing.T) {
	t.Parallel()
	f := newMergeEngine(t, merging("after_approval"), nil)
	f.awaitingApproval(t)
	f.gh.approvedBy = "kim"
	f.gh.mergeErr = errors.New("github: PUT /repos/acme/web/pulls/7/merge: 502 Bad Gateway")
	all, _ := f.tickets.List(ctx)
	if err := f.engine.Reconcile(ctx, all); err == nil {
		t.Fatal("Reconcile hid the failed merge")
	}
	if st := f.state(t, ref); st != core.TicketAwaitingApproval {
		t.Fatalf("after the outage the ticket is %s, want awaiting_approval", st)
	}
	f.gh.mergeErr = nil
	f.reconcile(t)
	if len(f.gh.merges) != 1 || f.state(t, ref) != core.TicketDone {
		t.Fatalf("on the next reconcile: merges %v, ticket %s; want merged and done", f.gh.merges, f.state(t, ref))
	}
}

func TestAPipelineWhoseMergeTableIsMistypedDoesNotStartTheTicket(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, table, key string }{
		{"irreversible_paths not a list", "irreversible_paths = \"migrations/**\"\n", "irreversible_paths"},
		{"an unknown mode", "mode = \"yolo\"\n", "mode"},
		{"an unknown method", "method = \"octopus\"\n", "method"},
		{"an unknown size", "auto_max_size = \"XL\"\n", "auto_max_size"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newMergeEngine(t, merging("auto"), files{"acme/web": "[merge]\n" + tc.table})
			f.readyTicket(t, ref)
			all, _ := f.tickets.List(ctx)
			if err := f.engine.Reconcile(ctx, all); err == nil || !strings.Contains(err.Error(), "merge."+tc.key) {
				t.Fatalf("Reconcile = %v, want an error naming merge.%s", err, tc.key)
			}
			if st := f.state(t, ref); st != core.TicketReady {
				t.Fatalf("the ticket is %s, want ready: its pipeline is invalid", st)
			}
		})
	}
}

func TestAfterApprovalWithoutAnApprovalNothingIsMerged(t *testing.T) {
	t.Parallel()
	f := newMergeEngine(t, merging("after_approval"), nil)
	f.awaitingApproval(t)
	f.reconcile(t)
	f.reconcile(t)
	if len(f.gh.merges) != 0 {
		t.Fatalf("merges = %v, want none without an approval", f.gh.merges)
	}
	if st := f.state(t, ref); st != core.TicketAwaitingApproval {
		t.Fatalf("the ticket is %s, want awaiting_approval", st)
	}
}

func TestInManualModeIstariNeitherAsksNorMergesAndAHumansMergeFinishesTheTicket(t *testing.T) {
	t.Parallel()
	f := newMergeEngine(t, merging("manual"), nil)
	f.awaitingApproval(t)
	f.gh.approvedBy = "kim"
	f.reconcile(t)
	if f.gh.asked != 0 || len(f.gh.merges) != 0 {
		t.Fatalf("manual mode: approval asked %d times, merges %v; want neither", f.gh.asked, f.gh.merges)
	}
	if st := f.state(t, ref); st != core.TicketAwaitingApproval {
		t.Fatalf("the ticket is %s, want awaiting_approval until the human merges", st)
	}
	f.gh.humanMerge = true
	f.reconcile(t)
	if st := f.state(t, ref); st != core.TicketDone {
		t.Fatalf("after the human's merge the ticket is %s, want done (T11)", st)
	}
}

// In a repository with done_when = released neither istari's merge nor a
// human's finishes the ticket: it keeps its state, waits for a release with
// the hold waiting_release and has no open tasks (spec 4.1, T11).
func TestAMergeInARepositoryDoneWhenReleasedWaitsForARelease(t *testing.T) {
	t.Parallel()
	for name, merge := range map[string]func(f *mergeFixture){
		"istari's merge":  func(f *mergeFixture) { f.gh.approvedBy = "kim" },
		"a human's merge": func(f *mergeFixture) { f.gh.humanMerge = true },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newMergeEngine(t, merging("after_approval"), nil, doneWhenReleased)
			f.awaitingApproval(t)
			merge(f)
			f.reconcile(t)
			f.reconcile(t)
			tk, err := f.tickets.Get(ctx, ref)
			if err != nil || tk.State != core.TicketAwaitingApproval || tk.Hold != core.HoldWaitingRelease {
				t.Fatalf("after the merge the ticket is %s/%q (%v), want awaiting_approval/waiting_release", tk.State, tk.Hold, err)
			}
			all, err := f.tasks.List(ctx)
			if err != nil {
				t.Fatal(err)
			}
			for _, task := range all {
				if task.Ticket == ref && !slices.Contains([]core.TaskState{core.TaskCompleted, core.TaskFailed, core.TaskCanceled}, task.State) {
					t.Errorf("task %s is %s, want no open task", task.ID, task.State)
				}
			}
		})
	}
}

// notesNaming counts the journal notes of ref that contain each of says.
func (f *mergeFixture) notesNaming(t *testing.T, ref string, says ...string) int {
	t.Helper()
	r, err := tickets.ParseRef(ref)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := f.journal.Stored(ctx, r)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, e := range entries {
		if e.Kind == journal.Note && !slices.ContainsFunc(says, func(s string) bool { return !strings.Contains(e.Text, s) }) {
			n++
		}
	}
	return n
}

func TestAnOpenSoftNeedKeepsTheMergeWaitingInEveryMergeMode(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"after_approval", "auto", "manual"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			const need = "gh:acme/web#2"
			f := newMergeEngine(t, merging(mode), nil)
			if _, err := f.tickets.Create(ctx, "human:alex", need, "web"); err != nil {
				t.Fatal(err)
			}
			f.readyTicket(t, ref)
			if _, err := f.tickets.SetNeeds(ctx, "system", ref, []string{need}, []string{need}); err != nil {
				t.Fatal(err)
			}
			f.gh.approvedBy = "kim"
			f.readyToAwaitingApproval(t, ref)
			f.reconcile(t)
			f.reconcile(t)
			if len(f.gh.merges) != 0 || f.state(t, ref) != core.TicketAwaitingApproval {
				t.Fatalf("with an open soft need: merges %v, ticket %s; want no merge, awaiting_approval", f.gh.merges, f.state(t, ref))
			}
			if mode != "manual" {
				if m := f.stage(t, ref, pipeline.StageMerge); m.State != core.TaskReady {
					t.Fatalf("the merge task is %s, want ready: the approve stage goes on, the merge waits", m.State)
				}
			}
			if n := f.notesNaming(t, ref, "soft need", need); n != 1 {
				t.Fatalf("%d journal notes name the soft need %s, want one", n, need)
			}

			for _, tr := range []string{"accept", "start", "plan_accepted", "pr_ready", "review_passed", "merged"} {
				if _, err := f.tickets.Fire(ctx, "system", need, tr); err != nil {
					t.Fatal(err)
				}
			}
			f.reconcile(t)
			if mode == "manual" {
				if len(f.gh.merges) != 0 {
					t.Fatalf("manual mode: merges %v, want none: a human merges", f.gh.merges)
				}
				return
			}
			if len(f.gh.merges) != 1 || f.state(t, ref) != core.TicketDone {
				t.Fatalf("after the soft need is done: merges %v, ticket %s; want merged and done", f.gh.merges, f.state(t, ref))
			}
		})
	}
}

func TestWithASoftNeedBothTicketsRunAndTheDependentMergesAfterTheNeed(t *testing.T) {
	t.Parallel()
	const need = "gh:acme/web#2"
	f := newMergeEngine(t, merging("after_approval"), nil)
	f.gh.approvedBy = "kim"
	f.readyTicket(t, need)
	f.readyTicket(t, ref)
	if _, err := f.tickets.SetNeeds(ctx, "system", ref, []string{need}, []string{need}); err != nil {
		t.Fatal(err)
	}
	f.reconcile(t)
	if a, b := f.state(t, need), f.state(t, ref); a != core.TicketPlanning || b != core.TicketPlanning {
		t.Fatalf("after one reconcile the need is %s and the dependent %s; want both planning (T3)", a, b)
	}

	f.readyToAwaitingApproval(t, ref)
	f.reconcile(t)
	if len(f.gh.mergedRefs) != 0 || f.state(t, ref) != core.TicketAwaitingApproval {
		t.Fatalf("before the need is done: merged %v, dependent %s; want no merge, awaiting_approval", f.gh.mergedRefs, f.state(t, ref))
	}

	f.readyToAwaitingApproval(t, need)
	f.reconcile(t)
	if !slices.Equal(f.gh.mergedRefs, []string{need}) || f.state(t, need) != core.TicketDone {
		t.Fatalf("merged %v, need %s; want the need merged first and done", f.gh.mergedRefs, f.state(t, need))
	}
	f.reconcile(t)
	if !slices.Equal(f.gh.mergedRefs, []string{need, ref}) || f.state(t, ref) != core.TicketDone {
		t.Fatalf("merged %v, dependent %s; want the dependent merged after the need and done", f.gh.mergedRefs, f.state(t, ref))
	}
}

func TestACanceledSoftNeedKeepsTheMergeWaiting(t *testing.T) {
	t.Parallel()
	const need = "gh:acme/web#2"
	f := newMergeEngine(t, merging("after_approval"), nil)
	if _, err := f.tickets.Create(ctx, "human:alex", need, "web"); err != nil {
		t.Fatal(err)
	}
	f.readyTicket(t, ref)
	if _, err := f.tickets.SetNeeds(ctx, "system", ref, []string{need}, []string{need}); err != nil {
		t.Fatal(err)
	}
	f.gh.approvedBy = "kim"
	f.readyToAwaitingApproval(t, ref)
	if _, err := f.tickets.Fire(ctx, "system", need, "cancel"); err != nil {
		t.Fatal(err)
	}
	f.reconcile(t)
	f.reconcile(t)
	if len(f.gh.merges) != 0 || f.state(t, ref) != core.TicketAwaitingApproval {
		t.Fatalf("with a canceled soft need: merges %v, ticket %s; want no merge until a human changes the needs", f.gh.merges, f.state(t, ref))
	}
}

func TestTwoApprovedPullRequestsMergeOneAfterAnotherEachAfterAFreshCIRun(t *testing.T) {
	t.Parallel()
	const other = "gh:acme/web#2"
	f := newMergeEngine(t, merging("after_approval"), nil)
	f.awaitingApprovalOf(t, ref)
	f.awaitingApprovalOf(t, other)
	f.gh.approvedBy = "kim"
	f.gh.behind[ref], f.gh.behind[other] = true, true // main moved since both were opened
	f.reconcile(t)
	if want := []string{ref}; !slices.Equal(f.gh.updates, want) || len(f.gh.mergedRefs) != 0 {
		t.Fatalf("first reconcile: updated %v, merged %v; want %v updated from main and nothing merged", f.gh.updates, f.gh.mergedRefs, want)
	}
	f.reconcile(t) // the updated head's CI runs
	if len(f.gh.mergedRefs) != 0 || len(f.gh.updates) != 1 {
		t.Fatalf("while the CI of the updated head runs: updated %v, merged %v; want neither more", f.gh.updates, f.gh.mergedRefs)
	}
	f.gh.headCI[ref] = "success"
	f.reconcile(t)
	if want := []string{ref}; !slices.Equal(f.gh.mergedRefs, want) || f.state(t, ref) != core.TicketDone {
		t.Fatalf("with the updated head green: merged %v, ticket %s; want %v and done", f.gh.mergedRefs, f.state(t, ref), want)
	}
	f.reconcile(t)
	if want := []string{ref, other}; !slices.Equal(f.gh.updates, want) || len(f.gh.mergedRefs) != 1 {
		t.Fatalf("after the first merge: updated %v, merged %v; want %v updated and one merge", f.gh.updates, f.gh.mergedRefs, want)
	}
	f.gh.headCI[other] = "success"
	f.reconcile(t)
	if want := []string{ref, other}; !slices.Equal(f.gh.mergedRefs, want) || f.state(t, other) != core.TicketDone {
		t.Fatalf("with the second updated head green: merged %v, ticket %s; want %v and done", f.gh.mergedRefs, f.state(t, other), want)
	}
}

func TestAConflictOrRedCIInTheMergeQueueReturnsTheTicketThroughT10AndTheNextOneMerges(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		fails func(t *testing.T, f *mergeFixture)
		note  string
	}{
		{"conflict", func(_ *testing.T, f *mergeFixture) {
			f.gh.updateErr = fmt.Errorf("%w: github: PUT /repos/acme/web/pulls/1/update-branch: 422 merge conflict between base and head", vcs.ErrMergeRefused)
		}, "merge conflict between base and head"},
		{"red CI", func(t *testing.T, f *mergeFixture) {
			f.reconcile(t) // the update
			f.gh.headCI[ref] = "failure"
		}, "the CI of the pull request's head is red"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			const other = "gh:acme/web#2"
			f := newMergeEngine(t, merging("after_approval"), nil)
			f.awaitingApprovalOf(t, ref)
			f.awaitingApprovalOf(t, other)
			f.gh.approvedBy = "kim"
			f.gh.behind[ref] = true
			tc.fails(t, f)
			f.reconcile(t)
			f.reconcile(t)
			if st := f.state(t, ref); st != core.TicketInProgress {
				t.Fatalf("the ticket is %s, want in_progress (T10)", st)
			}
			if impl := f.stage(t, ref, "implement"); !strings.Contains(impl.ID, "_r2c_") || impl.State != core.TaskReady {
				t.Fatalf("implement = %s (%s), want round 2's conflict round, ready", impl.ID, impl.State)
			}
			if want := []string{other}; !slices.Equal(f.gh.mergedRefs, want) || f.state(t, other) != core.TicketDone {
				t.Fatalf("merged %v, the next ticket %s; want %v merged and done", f.gh.mergedRefs, f.state(t, other), want)
			}
			transitions, _ := f.store.Read(ctx, "", store.Filter{Ticket: ref, TypePrefix: "ticket.transitioned"}, 0)
			failed := 0
			for _, ev := range transitions {
				if strings.Contains(string(ev.Payload), "merge_failed") {
					failed++
				}
			}
			r, _ := tickets.ParseRef(ref)
			entries, _ := f.journal.Stored(ctx, r)
			notes := 0
			for _, en := range entries {
				if en.Kind == journal.Note && strings.Contains(en.Text, tc.note) && strings.Contains(en.Text, "merge_failed") {
					notes++
				}
			}
			if failed != 1 || notes != 1 {
				t.Fatalf("T10 fired %d times with %d journal notes naming %q, want once each", failed, notes, tc.note)
			}
		})
	}
}

func TestTheMergeQueueMergesOnePullRequestOfARepositoryAtATimeByPriority(t *testing.T) {
	t.Parallel()
	const urgent = "gh:acme/web#2"
	f := newMergeEngine(t, merging("after_approval"), nil)
	f.awaitingApprovalOf(t, ref)
	f.awaitingApprovalOf(t, urgent)
	if _, err := f.tickets.SetPriority(ctx, "human:kim", urgent, "P1"); err != nil {
		t.Fatal(err)
	}
	f.gh.approvedBy = "kim"
	f.reconcile(t)
	if want := []string{urgent}; !slices.Equal(f.gh.mergedRefs, want) {
		t.Fatalf("after one reconcile istari merged %v, want %v: the P1 ticket first, one at a time", f.gh.mergedRefs, want)
	}
	if st := f.state(t, ref); st != core.TicketAwaitingApproval {
		t.Fatalf("the P2 ticket is %s, want awaiting_approval in the queue", st)
	}
	f.reconcile(t)
	if want := []string{urgent, ref}; !slices.Equal(f.gh.mergedRefs, want) || f.state(t, ref) != core.TicketDone {
		t.Fatalf("on the next reconcile: merged %v, ticket %s; want %v and done", f.gh.mergedRefs, f.state(t, ref), want)
	}
}

func TestTheMergeQueueOrdersATicketByThePriorityItInheritsFromATicketThatNeedsIt(t *testing.T) {
	t.Parallel()
	const other, waiter = "gh:acme/web#2", "gh:acme/web#3"
	f := newMergeEngine(t, merging("after_approval"), nil)
	f.awaitingApprovalOf(t, ref)
	f.awaitingApprovalOf(t, other)
	for k, p := range map[string]string{ref: "P3", other: "P2"} {
		if _, err := f.tickets.SetPriority(ctx, "human:kim", k, p); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.tickets.Create(ctx, "human:kim", waiter, "web"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.tickets.SetPriority(ctx, "human:kim", waiter, "P0"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.tickets.SetNeeds(ctx, "system", waiter, []string{ref}, nil); err != nil {
		t.Fatal(err)
	}
	f.gh.approvedBy = "kim"
	f.reconcile(t)
	if want := []string{ref}; !slices.Equal(f.gh.mergedRefs, want) {
		t.Fatalf("after one reconcile istari merged %v, want %v: the P3 ticket a P0 ticket needs goes as P0 (spec 4.9)", f.gh.mergedRefs, want)
	}
}
