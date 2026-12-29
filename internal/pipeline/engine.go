package pipeline

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sbraznikov/istari/internal/config"
	"github.com/sbraznikov/istari/internal/core"
	"github.com/sbraznikov/istari/internal/store"
	"github.com/sbraznikov/istari/internal/tickets"
	"github.com/sbraznikov/istari/internal/tickets/journal"
	"github.com/sbraznikov/istari/internal/vcs"
)

// Files reads a repository's files on its default branch.
type Files interface {
	ReadFile(ctx context.Context, repo, path string) ([]byte, error)
}

// EngineOptions configures an Engine.
type EngineOptions struct {
	// Publish delivers a direct candidate; false keeps the target queue blocked.
	Publish func(ctx context.Context, ticket, review string) (bool, error)
	// DirectApproval returns the trusted approver of the current direct candidate.
	DirectApproval func(ctx context.Context, ticket string) (string, error)
	// DirectChanges reads the complete candidate diff for auto policy.
	DirectChanges func(ctx context.Context, ticket string) (vcs.Changes, error)
	// Rebuild constructs a checked candidate for a changed target in a new round.
	Rebuild func(ctx context.Context, ticket, implement string) (bool, error)
	// ResumeDelivery clears only a direct CI hold when the same SHA is green.
	ResumeDelivery func(ctx context.Context, tk core.Ticket) (bool, error)
	// DirectQueueKey identifies a remote repository and full target ref.
	DirectQueueKey func(repo, target string) string
	// ReconcilePublication checks an existing intent without pushing again.
	ReconcilePublication func(context.Context, core.Ticket) (handled, ready bool, err error)
	// DirectQueueBlocked retains ownership while published CI waits on a held ticket.
	DirectQueueBlocked func(ctx context.Context, ticket string) (bool, error)
	// ValidateDelivery checks the exact remote target before T3.
	ValidateDelivery func(context.Context, string, core.DeliverySettings) error
	Defaults         config.Defaults
	Files            Files // nil: every repository has the default pipeline
	Actor            string
	// NeedsRefine tells whether a new ticket falls short of the ticket
	// standard and needs the refiner (spec section 4.5); nil: no refining.
	NeedsRefine func(ctx context.Context, tk core.Ticket) (bool, error)
	// HasPlan tells whether a plan was submitted for the ticket (T4 needs
	// "the plan is published in the ticket"); nil: the plan task's
	// completion is enough.
	HasPlan func(ctx context.Context, ref string) (bool, error)
	// ResolvePlan finishes a pending split before ordinary advancement,
	// including while needs_input holds it; nil: no pending splits.
	ResolvePlan func(ctx context.Context, ref string) (bool, error)
	// Checks tells the CI state of a ticket's pull request (pending, success,
	// failure, or none: its head has had no checks for 10 minutes after
	// istari's last push, spec 4.3); ok is false while it has no state yet.
	// nil: CI is not watched.
	Checks func(ctx context.Context, ref string) (state string, ok bool)
	// MainChecks tells the CI state of the head of the main branch of a
	// ticket's repository, as the PR watch last read it; ok is false while
	// it has no state yet. Auto mode merges only on a green main (spec 4.8).
	// nil: the main branch is not watched and auto mode does not wait for it.
	MainChecks func(ctx context.Context, ref string) (main MainCI, ok bool)
	// Rerun is asked on red CI before a rework round: it reruns the failed
	// jobs of the head when the implementer answered them as not caused by
	// the change (spec 4.3). RerunStarted: verify waits for the new result
	// and starts no round; RerunRed: the answered head is red after its
	// rerun or refusal, so an unrelated round starts; RerunSpent: the head
	// was answered again after its reruns were used up, so the ticket is
	// held needs_input. nil: red CI always starts a review round.
	Rerun func(ctx context.Context, ref string) (core.RerunOutcome, error)
	// Spent tells whether the reruns of the pull request's head are used up
	// (spec 4.3). It changes nothing. Red checks then do not lift a
	// needs_input hold: it is the hold of a spent head, not of a head
	// without CI. nil: no head is spent.
	Spent func(ctx context.Context, ref string) (bool, error)
	// Ready marks a ticket's draft pull request ready for review; it is
	// called on green CI before T6 and must succeed for T6 to fire. nil: the
	// pull request is left as it is.
	Ready func(ctx context.Context, ref string) error
	// Review tells how many findings code accepted in the reviewer's report
	// of a review task; submitted is false while it has none (spec 7.6:
	// the verdict is code's). nil: the review task's completion passes.
	Review func(ctx context.Context, ref, task string) (findings int, submitted bool, err error)
	// Unpublished reports a PR head that has not passed pr open.
	Unpublished func(ctx context.Context, ref string) (bool, error)
	// Merged tells whether the PR watch saw the ticket's pull request merged:
	// a human may merge it before istari's own merge stage, and the ticket
	// then finishes through T11 (spec 4.8). nil: only istari merges.
	Merged func(ctx context.Context, ref string) (bool, error)
	// Conflict tells whether the PR watch saw GitHub report the ticket's
	// pull request in conflict with its base at istari's head; a ticket in
	// review or awaiting approval then returns for rework through T10 (spec
	// 4.8). nil: conflicts are not watched.
	Conflict func(ctx context.Context, ref string) (pr PRConflict, dirty bool, err error)
	// Approval tells who approved the ticket's pull request at its current
	// head with a GitHub review, a member listed in CODEOWNERS (spec 4.3);
	// "": nobody yet. nil: the approve stage is completed by hand.
	Approval func(ctx context.Context, ref string) (by string, err error)
	// Merge merges the ticket's pull request with the method (spec 4.8,
	// stage merge); an error that is vcs.ErrMergeRefused returns the ticket
	// through T10, any other is tried again on the next reconcile. nil: the
	// merge stage is completed by hand.
	Merge func(ctx context.Context, ref, method string) error
	// UpdateBranch brings the ticket's pull request up to date with the main
	// branch before the merge (spec 4.9, merge queue): it asks GitHub to merge
	// main into the branch when the branch is behind. current is true when the
	// head the PR watch reads already contains main, so its CI is a fresh run;
	// false after it asked for an update or while the watch has not read the
	// updated head. An error that is vcs.ErrMergeRefused is a conflict and
	// returns the ticket through T10. nil: the branch is merged as it is.
	UpdateBranch func(ctx context.Context, ref string) (current bool, err error)
	// Changes tells what the ticket's pull request changes at its head, for
	// the conditions of auto mode (spec 4.8). nil: auto mode merges nothing
	// without a human.
	Changes func(ctx context.Context, ref string) (vcs.Changes, error)
	// MergedCommits tells the commits of the ticket's merged pull request,
	// oldest first. With Changes, it tells the tickets in work whose change
	// zone the merge touched (spec 4.9). nil: no ticket is told.
	MergedCommits func(ctx context.Context, ref string) ([]vcs.Commit, error)
	// Released tells whether a repository has done_when = released (spec
	// 4.4): there a merge does not finish the ticket, it waits for a release
	// with the hold waiting_release (spec 4.1, T11). nil: no repository has.
	Released func(repo string) bool
	// MergeCommit tells the merge commit of the ticket's merged pull request,
	// "" when it is unknown. Release tells the tag of the oldest published
	// release of the repository that contains the commit sha, "" while there
	// is none. With both, a ticket that waits for a release is finished
	// (spec 4.1, T17; spec 4.4). nil: no ticket is.
	MergeCommit func(ctx context.Context, ref string) (string, error)
	Release     func(ctx context.Context, repo, sha string) (string, error)
	// Log is where the engine records the events of its decisions that are
	// no transition: a pull request auto mode leaves to a human. nil: none.
	Log store.Store
	// Journal is where the engine notes what it does not act on: a ticket
	// that got open needs after its pull request was opened (spec 4.1).
	// nil: nothing is noted.
	Journal *journal.Journal
	// CacheFor is how long a repository's pipeline file is kept; 0: a minute.
	CacheFor time.Duration
	Clock    func() time.Time
}

// Engine moves tickets through their pipeline (spec section 4.3): it starts
// a ready ticket (T3) and expands its pipeline into tasks with needs, and
// fires the ticket's transitions as the tasks of the stages complete.
type Engine struct {
	tasks   *core.Tasks
	tickets *core.Tickets
	opts    EngineOptions

	mu     sync.Mutex // the cache, the warnings already logged and mergedAt
	cache  map[string]cached
	warned map[string]bool
	// mergedAt is, per repository, the main head the PR watch had last read
	// when istari merged a pull request into it: until the watch reads the
	// new main head, auto mode knows nothing of its CI.
	mergedAt map[string]string

	states map[string]core.TicketState // of this reconcile's tickets
	batch  []core.Ticket               // this reconcile's tickets
	// waiting are this reconcile's tickets whose merge task is ready, per
	// repository: the merge queue (spec 4.9).
	waiting map[string][]queued
	// queue is, per repository, the ticket at the head of its merge queue: it
	// keeps its turn while it is in the queue.
	queue map[string]string
}

type cached struct {
	p   Pipeline
	err error
	at  time.Time
}

// NewEngine returns an engine.
func NewEngine(tasks *core.Tasks, tk *core.Tickets, opts EngineOptions) *Engine {
	if opts.Actor == "" {
		opts.Actor = "system"
	}
	if opts.CacheFor <= 0 {
		opts.CacheFor = time.Minute
	}
	if opts.Clock == nil {
		opts.Clock = time.Now
	}
	return &Engine{tasks: tasks, tickets: tk, opts: opts, cache: map[string]cached{}, mergedAt: map[string]string{}, queue: map[string]string{}}
}

// Load returns the repository's pipeline: its file, validated, or the default.
func (e *Engine) Load(ctx context.Context, repo string) (Pipeline, error) {
	e.mu.Lock()
	c, ok := e.cache[repo]
	e.mu.Unlock()
	if ok && e.opts.Clock().Sub(c.at) < e.opts.CacheFor {
		return c.p, c.err
	}
	p, err := e.read(ctx, repo)
	var fetch *fetchError
	if errors.As(err, &fetch) {
		return Pipeline{}, err // the tracker failed: ask again next time
	}
	e.mu.Lock()
	e.cache[repo] = cached{p: p, err: err, at: e.opts.Clock()}
	var fresh []string
	if err == nil {
		if e.warned == nil {
			e.warned = map[string]bool{}
		}
		for _, w := range p.Warnings() {
			if key := repo + " " + w; !e.warned[key] {
				e.warned[key] = true
				fresh = append(fresh, w)
			}
		}
	}
	e.mu.Unlock()
	for _, w := range fresh {
		log.Printf("istari: pipeline of %s: %s", repo, w)
	}
	return p, err
}

type fetchError struct{ err error }

func (f *fetchError) Error() string { return f.err.Error() }
func (f *fetchError) Unwrap() error { return f.err }

// read reads and validates a repository's pipeline.
func (e *Engine) read(ctx context.Context, repo string) (Pipeline, error) {
	p := Default()
	if e.opts.Files != nil {
		data, err := e.opts.Files.ReadFile(ctx, repo, Path)
		switch {
		case err == nil:
			if p, err = Parse(data); err != nil {
				return Pipeline{}, fmt.Errorf("%s: %w", repo, err)
			}
		case !errors.Is(err, tickets.ErrNotFound):
			return Pipeline{}, &fetchError{err}
		}
	}
	if err := p.Validate(); err != nil {
		return Pipeline{}, fmt.Errorf("%s: %w", repo, err)
	}
	if p.Delivery.TargetBranch != "" {
		if err := exec.CommandContext(ctx, "git", "check-ref-format", "refs/heads/"+p.Delivery.TargetBranch).Run(); err != nil {
			return Pipeline{}, fmt.Errorf("%s: delivery.target_branch %q is not a valid branch name: %w", repo, p.Delivery.TargetBranch, err)
		}
	}
	return p, nil
}

// taskID names a stage's task of a ticket's work in a round, so expanding
// twice creates nothing new: s_<ticket hash>_r<round><kind>_<stage>, the
// kind's marker empty in a review round (spec 4.3, 4.8). The hash changes
// with each reopen, so the tasks of a new work do not collide with the old
// ones (spec 4.1, T14).
func taskID(tk core.Ticket, round int, kind roundKind, stage string) string {
	return fmt.Sprintf("%s_r%d%s_%s", ticketPrefix(tk.Ref, tk.Reopens), round, kind, stage)
}

// roundKind is the marker that follows the round number in the task IDs of
// a round. Only review rounds count against max_review_rounds.
type roundKind string

const (
	reviewRound roundKind = ""
	// conflictRound repairs the main branch's movement (spec 4.8).
	conflictRound roundKind = "c"
	// unrelatedRound follows a red CI the implementer answered as not caused
	// by the change, after its rerun was red or refused (spec 4.3).
	unrelatedRound roundKind = "u"
	// replanRound follows a human's rejection of the plan's spec change: it
	// runs from plan on (spec 4.3).
	replanRound roundKind = "p"
)

// ticketPrefix starts the IDs of the tasks of the ticket's work after
// reopens reopens (T14, spec 4.1). The work before the first reopen keeps
// the prefix of the tasks made before reopens were counted.
func ticketPrefix(ref string, reopens int) string {
	key := ref
	if reopens > 0 {
		key = fmt.Sprintf("%s#reopen-%d", ref, reopens)
	}
	sum := sha256.Sum256([]byte(key))
	return "s_" + hex.EncodeToString(sum[:])[:10]
}

// OfCurrentWork returns all without the tasks of tk's work before its last
// reopen: they do not count for the ticket (spec 4.1, T14).
func OfCurrentWork(tk core.Ticket, all []core.Task) []core.Task {
	if tk.Reopens == 0 {
		return all
	}
	earlier := make([]string, tk.Reopens)
	for reopens := range earlier {
		earlier[reopens] = ticketPrefix(tk.Ref, reopens) + "_"
	}
	return slices.DeleteFunc(slices.Clone(all), func(t core.Task) bool {
		return t.Ticket == tk.Ref && slices.ContainsFunc(earlier, func(p string) bool { return strings.HasPrefix(t.ID, p) })
	})
}

// StageOf returns the pipeline stage of a task the engine made, or "".
func StageOf(task core.Task) string {
	_, _, stage := parseID(task.ID)
	return stage
}

// InConflictRound reports whether a task the engine made belongs to a conflict
// round (spec 4.8): its review covers only the conflict resolution.
func InConflictRound(task core.Task) bool {
	_, kind, _ := parseID(task.ID)
	return kind == conflictRound
}

// RoundOf returns the review round of a task the engine made, or 0.
func RoundOf(task core.Task) int {
	round, _, _ := parseID(task.ID)
	return round
}

func parseID(id string) (round int, kind roundKind, stage string) {
	rest, ok := strings.CutPrefix(id, "s_")
	if !ok || len(rest) < 11 || rest[10] != '_' {
		return 0, reviewRound, ""
	}
	r, stage, ok := strings.Cut(rest[11:], "_")
	if !ok || !strings.HasPrefix(r, "r") {
		return 0, reviewRound, ""
	}
	r = r[1:]
	for _, k := range []roundKind{conflictRound, unrelatedRound, replanRound} {
		if n, cut := strings.CutSuffix(r, string(k)); cut {
			r, kind = n, k
			break
		}
	}
	round, err := strconv.Atoi(r)
	if err != nil {
		return 0, reviewRound, ""
	}
	return round, kind, stage
}

// round is a ticket's tasks of its latest round, by stage; kind is that
// round's kind, uncounted how many of the ticket's rounds were conflict,
// unrelated or replan rounds; others counts its tasks that the engine did not make.
type round struct {
	n         int
	kind      roundKind
	tasks     map[string]core.Task
	uncounted int
	others    int
}

// roundOf reads the latest round of tk's current work; the tasks of its
// work before the last reopen do not count (spec 4.1, T14).
func roundOf(tk core.Ticket, all []core.Task) round {
	r := round{tasks: map[string]core.Task{}}
	prefix := ticketPrefix(tk.Ref, tk.Reopens) + "_"
	uncounted := map[int]bool{}
	for _, t := range OfCurrentWork(tk, all) {
		if t.Ticket != tk.Ref {
			continue
		}
		if !strings.HasPrefix(t.ID, prefix) {
			r.others++
			continue
		}
		n, kind, stage := parseID(t.ID)
		if kind != reviewRound {
			uncounted[n] = true
		}
		switch {
		case n > r.n:
			r.n, r.kind, r.tasks = n, kind, map[string]core.Task{stage: t}
		case n == r.n:
			r.tasks[stage] = t
		}
	}
	r.uncounted = len(uncounted)
	return r
}

// done tells whether the engine's round exists and every one of the stages
// it has is completed. A ticket without the engine's tasks is not moved on.
func (r round) done(stages ...string) bool {
	if r.n == 0 {
		return false
	}
	for _, s := range stages {
		if t, ok := r.tasks[s]; ok && t.State != core.TaskCompleted {
			return false
		}
	}
	return true
}

// Reconcile moves every ticket as far as its tasks allow. It is idempotent.
func (e *Engine) Reconcile(ctx context.Context, all []core.Ticket) error {
	tasks, err := e.tasks.List(ctx)
	if err != nil {
		return err
	}
	e.states = map[string]core.TicketState{}
	e.batch = all
	for _, tk := range all {
		e.states[tk.Ref] = tk.State
	}
	e.waiting = map[string][]queued{}
	var recovering []string
	// Restore target ownership before considering any new delivery, including after a restart.
	for _, tk := range all {
		if tk.Delivery.Mode != "direct" || tk.State != core.TicketAwaitingApproval || e.opts.DirectQueueBlocked == nil {
			continue
		}
		blocked, err := e.opts.DirectQueueBlocked(ctx, tk.Ref)
		if err != nil {
			return err
		}
		if blocked {
			ref, err := tickets.ParseRef(tk.Ref)
			if err != nil {
				return err
			}
			recovering = append(recovering, e.deliveryKey(ref, tk))
		}
	}
	var errs []error
	for _, tk := range all {
		if err := e.reconcile(ctx, tk, tasks); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", tk.Ref, err))
		}
	}
	for _, key := range recovering {
		delete(e.waiting, key)
	}
	errs = append(errs, e.mergeQueue(ctx))
	return errors.Join(errs...)
}

// RecordDelivery saves the current selection for recovery (spec section 4.3).
func (e *Engine) RecordDelivery(ctx context.Context, tk core.Ticket) error {
	if tk.Delivery.Mode == "" || e.opts.Journal == nil {
		return nil
	}
	ref, err := tickets.ParseRef(tk.Ref)
	if err != nil {
		return err
	}
	entries, err := e.opts.Journal.Stored(ctx, ref)
	if err != nil {
		return err
	}
	if current := journal.Summarize(entries).Delivery; current != nil && (*current == tk.Delivery || current.Mode == "direct") {
		return nil
	}
	return e.opts.Journal.Append(ctx, ref, journal.Entry{Kind: journal.Note, Actor: e.opts.Actor, Text: "Delivery settings selected", Delivery: &tk.Delivery})
}

func (e *Engine) reconcile(ctx context.Context, tk core.Ticket, all []core.Task) error {
	if err := e.RecordDelivery(ctx, tk); err != nil {
		return err
	}
	if tk.Delivery.Mode != "" && (tk.State == core.TicketPlanning || tk.State == core.TicketInProgress || tk.State == core.TicketInReview || tk.State == core.TicketAwaitingApproval) {
		ref, err := tickets.ParseRef(tk.Ref)
		if err != nil {
			return err
		}
		settings, err := e.SettingsOf(ctx, ref.Repo)
		if err != nil {
			return err
		}
		// PR tickets retain their selected mode when the repository adopts direct delivery (spec section 4.3).
		if tk.Delivery.Mode == "direct" && settings.Delivery != tk.Delivery {
			if e.opts.Journal != nil {
				entries, err := e.opts.Journal.Stored(ctx, ref)
				if err != nil {
					return err
				}
				id := "delivery-settings-change"
				if !slices.ContainsFunc(entries, func(en journal.Entry) bool { return en.Kind == journal.Question && en.ID == id }) {
					if err := e.opts.Journal.Append(ctx, ref, journal.Entry{Kind: journal.Question, ID: id, Actor: e.opts.Actor, Text: "Delivery settings changed. Restore the recorded settings or make an explicit human decision before replacement. Replacement requires a new candidate."}); err != nil {
						return err
					}
				}
			}
			_, err := e.tickets.SetHold(ctx, e.opts.Actor, tk.Ref, "needs_input")
			return err
		}
	}
	// Active tickets without a selection predate direct delivery (spec section 4.3).
	if tk.Delivery.Mode == "" && (tk.State == core.TicketPlanning || tk.State == core.TicketInProgress || tk.State == core.TicketInReview || tk.State == core.TicketAwaitingApproval) {
		var err error
		tk, err = e.tickets.SelectDelivery(ctx, e.opts.Actor, tk.Ref, core.DeliverySettings{Mode: "pull_request", TargetCITimeout: 30 * time.Minute})
		if err != nil {
			return err
		}
	}
	if e.opts.ResolvePlan != nil {
		if handled, err := e.opts.ResolvePlan(ctx, tk.Ref); handled || err != nil {
			return err
		}
	}
	all = OfCurrentWork(tk, all)
	if beforeReview(tk.State) && (tk.Hold == "" || tk.Hold == waitingDependency) {
		// T3 needs the tickets in needs completed, and so does the work
		// after it when needs appear later (spec 4.1). A ticket that waits
		// for them says so with the hold waiting_dependency, which goes when
		// they are done; a need that never will be (canceled) leaves the hold
		// for a human to change the needs.
		waiting := e.hardNeedOpen(ctx, tk)
		switch {
		case waiting && tk.Hold == "":
			_, err := e.tickets.SetHold(ctx, e.opts.Actor, tk.Ref, waitingDependency)
			return err
		case waiting:
			return nil
		case tk.Hold == waitingDependency && !e.childCanceled(ctx, tk):
			// A canceled child holds its parent the same way; that hold
			// waits for a human.
			if _, err := e.tickets.ClearHold(ctx, e.opts.Actor, tk.Ref, waitingDependency); err != nil {
				return err
			}
			tk.Hold = ""
		}
	}
	if (tk.State == core.TicketInReview || tk.State == core.TicketAwaitingApproval) && e.hardNeedOpen(ctx, tk) {
		// Its pull request is open: istari does not stop it, a human decides.
		if err := e.noteOnce(ctx, tk.Ref, lateNeeds); err != nil {
			return err
		}
	}
	if tk.Hold == "needs_input" {
		var lift bool
		var err error
		if tk.Delivery.Mode == "direct" && e.opts.ResumeDelivery != nil {
			lift, err = e.opts.ResumeDelivery(ctx, tk)
		} else {
			lift, err = e.checksAppeared(ctx, tk, all)
		}
		if err != nil || !lift {
			return err
		}
		if _, err := e.tickets.ClearHold(ctx, e.opts.Actor, tk.Ref, "needs_input"); err != nil {
			return err
		}
		tk.Hold = ""
	}
	if tk.Hold == waitingZone {
		// The hold goes when no ticket in progress overlaps any more (the
		// other one was merged or canceled, spec 4.1) and no overlapping
		// waiting ticket goes first. T4 then fires below.
		blocked, err := e.zoneBlocked(ctx, tk, all)
		if err != nil || blocked {
			return err
		}
		if _, err := e.tickets.ClearHold(ctx, e.opts.Actor, tk.Ref, waitingZone); err != nil {
			return err
		}
		tk.Hold = ""
	}
	if tk.Hold == core.HoldWaitingRelease {
		return e.released(ctx, tk)
	}
	if tk.Hold != "" {
		return nil
	}
	if tk.State != core.TicketDone && tk.State != core.TicketCanceled && exhausted(tk.Ref, all) {
		_, err := e.tickets.SetHold(ctx, e.opts.Actor, tk.Ref, "attempts_exhausted")
		return err
	}
	r := roundOf(tk, all)
	if tk.State == core.TicketPlanning && r.n == 0 && r.others > 0 {
		return nil // someone made this ticket's tasks by hand: they are theirs
	}
	r, err := e.refill(ctx, tk, r)
	if err != nil {
		return err
	}
	fire := func(trigger string) error {
		_, err := e.tickets.Fire(ctx, e.opts.Actor, tk.Ref, trigger)
		return err
	}
	switch tk.State {
	case core.TicketInProgress, core.TicketInReview, core.TicketAwaitingApproval:
		if tk.Delivery.Mode == "direct" {
			if tk.State == core.TicketAwaitingApproval && e.opts.ReconcilePublication != nil {
				handled, ready, err := e.opts.ReconcilePublication(ctx, tk)
				if err != nil {
					return err
				}
				if handled {
					if !ready {
						return nil
					}
					if a, ok := approveTask(r); ok && a.State == core.TaskReady {
						if err := e.complete(ctx, a.ID); err != nil {
							return err
						}
					}
					if m, ok := r.tasks[StageMerge]; ok && m.State != core.TaskCompleted {
						if err := e.complete(ctx, m.ID); err != nil {
							return err
						}
					}
					return e.finishMerged(ctx, tk.Ref, fire)
				}
			}
			break
		}
		if e.opts.Merged == nil {
			break
		}
		merged, err := e.opts.Merged(ctx, tk.Ref)
		if err != nil {
			return err
		}
		if merged {
			return e.finishMerged(ctx, tk.Ref, fire) // a human merged first
		}
	}
	if tk.State == core.TicketInReview || tk.State == core.TicketAwaitingApproval {
		if handled, err := e.conflict(ctx, tk, r); handled || err != nil {
			return err
		}
	}
	// Older daemons could complete implementation after a checkpoint
	// without updating the PR. Return that work to the implementer.
	if e.opts.Unpublished != nil && !r.done("review") && (tk.State == core.TicketInReview || (tk.State == core.TicketInProgress && r.done("implement"))) {
		stale, err := e.opts.Unpublished(ctx, tk.Ref)
		if err != nil {
			return err
		}
		if stale {
			return e.reviewRework(ctx, tk, fire)
		}
	}
	switch tk.State {
	case core.TicketNew:
		// A ticket below the standard gets a refine task; the refiner brings
		// it to the standard or asks. While it still falls short, the check is
		// repeated (after an answer, an edit or a failed run, spec 4.5) up to
		// maxRefines times; then it waits for a human.
		if e.opts.NeedsRefine == nil {
			return nil
		}
		done := 0
		for _, t := range all {
			if t.Ticket != tk.Ref || !strings.HasPrefix(StageOf(t), "refine-") {
				continue
			}
			if t.State != core.TaskCompleted && t.State != core.TaskFailed && t.State != core.TaskCanceled {
				return nil // a refine is under way
			}
			done++
		}
		needs, err := e.opts.NeedsRefine(ctx, tk)
		if err != nil || !needs {
			return err
		}
		if done >= maxRefines {
			_, err := e.tickets.SetHold(ctx, e.opts.Actor, tk.Ref, "attempts_exhausted")
			return err
		}
		_, err = e.tasks.Create(ctx, e.opts.Actor, core.NewTask{ID: taskID(tk, 0, reviewRound, fmt.Sprintf("refine-%d", done+1)), Ticket: tk.Ref, Project: tk.Project, Role: "refiner"})
		return err
	case core.TicketReady:
		// T3. Claims are what the slots and limits gate; starting gives the
		// ticket its worktree and its planner task (spec section 4.1). A
		// ticket whose pipeline is invalid does not start.
		ref, err := tickets.ParseRef(tk.Ref)
		if err != nil {
			return err
		}
		if _, err := e.Load(ctx, ref.Repo); err != nil {
			return err
		}
		settings, err := e.SettingsOf(ctx, ref.Repo)
		if err != nil {
			return err
		}
		if e.opts.ValidateDelivery != nil {
			if err := e.opts.ValidateDelivery(ctx, ref.Repo, settings.Delivery); err != nil {
				return err
			}
		}
		tk, err = e.tickets.SelectDelivery(ctx, e.opts.Actor, tk.Ref, settings.Delivery)
		if err != nil {
			return err
		}
		if err := e.RecordDelivery(ctx, tk); err != nil {
			return err
		}
		if err := fire("start"); err != nil {
			return err
		}
		tk.State = core.TicketPlanning
		return e.reconcile(ctx, tk, all)
	case core.TicketPlanning:
		if r.done("plan", PlanApproval) {
			// T4 needs a published plan, and a ticket above max_size reaches
			// in_progress only by a split (T5). Otherwise a human looks.
			planned := true
			if e.opts.HasPlan != nil {
				var err error
				if planned, err = e.opts.HasPlan(ctx, tk.Ref); err != nil {
					return err
				}
			}
			over, err := e.tooLarge(ctx, tk)
			if err != nil {
				return err
			}
			if !planned || over {
				_, err := e.tickets.SetHold(ctx, e.opts.Actor, tk.Ref, "needs_input")
				return err
			}
			held, err := e.zoneGate(ctx, tk, all)
			if err != nil || held {
				return err
			}
			if err := fire("plan_accepted"); err != nil { // T4
				return err
			}
			e.states[tk.Ref] = core.TicketInProgress // its zone now counts for the next tickets
		}
	case core.TicketInProgress:
		if held, err := e.zoneStop(ctx, tk, all); err != nil || held {
			return err
		}
		if tk.Delivery.Mode == "direct" && !r.done(StageVerify) {
			return e.verifyDelivery(ctx, tk, r, fire)
		}
		if r.done("review") && e.opts.Review != nil {
			findings, submitted, err := e.opts.Review(ctx, tk.Ref, r.tasks["review"].ID)
			if err != nil && !errors.Is(err, ErrReviewHeadChanged) {
				return err
			}
			if (submitted && findings > 0) || errors.Is(err, ErrReviewHeadChanged) {
				return e.reviewRework(ctx, tk, fire)
			}
		}
		// A dirty pull request gets no CI run: the conflict comes before
		// verify's "no CI" hold (spec 4.3, 4.8).
		if v, ok := r.tasks[StageVerify]; ok && v.State == core.TaskReady && len(tk.Children) == 0 {
			if handled, err := e.conflict(ctx, tk, r); handled || err != nil {
				return err
			}
		}
		if e.opts.Checks != nil && len(tk.Children) == 0 {
			state, ok := e.opts.Checks(ctx, tk.Ref)
			ref, err := tickets.ParseRef(tk.Ref)
			if err != nil {
				return err
			}
			s, err := e.SettingsOf(ctx, ref.Repo)
			if err != nil {
				return err
			}
			if ok || !s.Merge.RequireCI {
				return e.verify(ctx, tk, r, state)
			}
		}
		if len(tk.Children) > 0 {
			for _, c := range tk.Children {
				switch e.state(ctx, c) {
				case core.TicketDone:
				case core.TicketCanceled:
					// T12 needs every child done: a human decides what now.
					_, err := e.tickets.SetHold(ctx, e.opts.Actor, tk.Ref, waitingDependency)
					return err
				default:
					return nil
				}
			}
			return fire("children_done") // T12
		}
	case core.TicketInReview:
		if !r.done("review") {
			return nil
		}
		if e.opts.Review == nil {
			return fire("review_passed") // T8
		}
		return e.verdict(ctx, tk, r, fire)
	case core.TicketAwaitingApproval:
		return e.mergeStage(ctx, tk, r, fire)
	}
	return nil
}

const waitingDependency = "waiting_dependency"

// lateNeeds is the journal note on a ticket that got open hard needs after
// its pull request was opened. Its text stays as older journals have it, so
// that noteOnce finds it there.
const lateNeeds = "this ticket got open needs after its pull request was opened; it is not held waiting_dependency (spec 4.1): a human decides whether it waits"

// hardNeedOpen tells whether one of the ticket's hard needs is not done. A
// soft need does not count: only the merge waits for it (spec 4.4).
func (e *Engine) hardNeedOpen(ctx context.Context, tk core.Ticket) bool {
	return slices.ContainsFunc(tk.Needs, func(n string) bool {
		return !slices.Contains(tk.Soft, n) && e.state(ctx, n) != core.TicketDone
	})
}

// PRConflict is the PR watch's reading of a ticket's pull request that
// GitHub reports in conflict with its base: the pull request's number and
// the head GitHub judged.
type PRConflict struct {
	PR   int
	Head string
}

// conflictNote is the journal note on a ticket whose pull request GitHub
// reports in conflict with main. GitHub names no files: the implement run
// journals those the merge finds. A ticket in in_progress gets its conflict
// round without a transition.
func conflictNote(c PRConflict, inProgress bool) string {
	what := "the ticket returns for rework (T10, merge_failed)"
	if inProgress {
		what = "the ticket gets a conflict round in in_progress; no CI runs on this head, and it is not held as a repository without CI"
	}
	return fmt.Sprintf("pull request #%d is in conflict with the main branch at %s: %s. "+
		"The implement run merges the main branch and resolves the conflict first; the review of this round looks only at the conflict resolution (spec 4.8)", c.PR, c.Head, what)
}

// conflict starts a conflict round when the ticket's pull request is in
// conflict with main (spec 4.8): the round's open tasks end, a conflict round
// starts at implement and the journal notes it once per head. A ticket in
// review or awaiting approval returns for rework by T10; a ticket in
// in_progress, which waits in verify, is there already and no transition
// fires. A head whose conflict was handled already is left to the rest of
// the pipeline. handled tells whether the conflict took the ticket.
func (e *Engine) conflict(ctx context.Context, tk core.Ticket, r round) (handled bool, err error) {
	if e.opts.Conflict == nil || r.n == 0 { // a ticket without the engine's tasks is not moved on
		return false, nil
	}
	pr, dirty, err := e.opts.Conflict(ctx, tk.Ref)
	if err != nil {
		return false, err
	}
	inProgress := tk.State == core.TicketInProgress
	impl, ok := r.tasks["implement"]
	started := !inProgress && r.kind == conflictRound && ok && impl.State != core.TaskCompleted // by a reconcile that did not get to T10
	note := conflictNote(pr, inProgress)
	if !started {
		if !dirty {
			return false, nil
		}
		seen, err := e.noted(ctx, tk.Ref, note)
		if err != nil || seen {
			return false, err
		}
		if err := e.nextRound(ctx, tk.Ref, e.opts.Actor, r, conflictRound); err != nil {
			return false, err
		}
	}
	if dirty {
		if err := e.noteOnce(ctx, tk.Ref, note); err != nil {
			return false, err
		}
	}
	if inProgress {
		return true, nil
	}
	_, err = e.tickets.Fire(ctx, e.opts.Actor, tk.Ref, "merge_failed")
	return true, err
}

// noteOnce adds a note to the ticket's journal unless it has it already, so
// the engine's reconciles stay idempotent.
func (e *Engine) noteOnce(ctx context.Context, ref, text string) error {
	has, err := e.noted(ctx, ref, text)
	if err != nil || has || e.opts.Journal == nil {
		return err
	}
	r, err := tickets.ParseRef(ref)
	if err != nil {
		return err
	}
	return e.opts.Journal.Append(ctx, r, journal.Entry{Kind: journal.Note, Actor: e.opts.Actor, Text: text})
}

// noted tells whether the ticket's journal has the note; false without a
// journal.
func (e *Engine) noted(ctx context.Context, ref, text string) (bool, error) {
	entries, err := e.entries(ctx, ref)
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(entries, func(en journal.Entry) bool { return en.Kind == journal.Note && en.Text == text }), nil
}

// childCanceled tells whether one of the ticket's children is canceled.
func (e *Engine) childCanceled(ctx context.Context, tk core.Ticket) bool {
	return slices.ContainsFunc(tk.Children, func(c string) bool { return e.state(ctx, c) == core.TicketCanceled })
}

// beforeReview tells whether a ticket in state has no pull request under
// review yet: an open need holds it (spec 4.1).
func beforeReview(state core.TicketState) bool {
	return state == core.TicketReady || state == core.TicketPlanning || state == core.TicketInProgress
}

// refill expands the ticket's latest round again with the stages it was made
// with and returns it read anew. expand skips the tasks that exist, so a whole
// round stays as it is; a round a daemon stopped making between two creates
// gets its missing stages, which round.done would read as completed. A ticket
// in planning gets its first round so; one past planning without tasks was
// recovered from the tracker (istari recover) and gets the stages of its
// state on. A ticket with tasks made by hand in its first round, or with
// children, is not filled.
func (e *Engine) refill(ctx context.Context, tk core.Ticket, r round) (round, error) {
	if len(tk.Children) > 0 {
		return r, nil
	}
	n, kind := 1, reviewRound
	var from func(TaskSpec) bool
	switch {
	case tk.State == core.TicketPlanning && r.n <= 1 && r.kind == reviewRound && r.others == 0:
		// the whole pipeline
	case tk.State == core.TicketPlanning && r.kind == replanRound:
		n, kind = r.n, r.kind // the whole pipeline again, as Replan made it
	case resumeFrom(tk.State) == nil:
		return r, nil
	case r.n > 1 || r.kind != reviewRound:
		// A later round runs from implement on, as nextRound made it.
		n, kind, from = r.n, r.kind, fromImplement()
	case r.others == 0:
		from = resumeFrom(tk.State)
	default:
		return r, nil
	}
	if err := e.expand(ctx, tk, n, kind, from); err != nil {
		return r, err
	}
	tasks, err := e.tasks.List(ctx)
	if err != nil {
		return r, err
	}
	return roundOf(tk, tasks), nil
}

// fromImplement keeps the stages from implement on, in pipeline order.
func fromImplement() func(TaskSpec) bool {
	started := false
	return func(spec TaskSpec) bool {
		started = started || spec.Stage == "implement"
		return started
	}
}

// resumeFrom tells, for a ticket past planning, the stages its state still
// has ahead, in pipeline order: in_progress from the implementer's stage,
// in_review after verify, awaiting_approval after the reviewer's. nil: the
// state has no stages to resume.
func resumeFrom(state core.TicketState) func(TaskSpec) bool {
	// after starts at the first stage behind the last one that is.
	after := func(is func(TaskSpec) bool) func(TaskSpec) bool {
		seen := false
		return func(s TaskSpec) bool {
			if is(s) {
				seen = true
				return false
			}
			return seen
		}
	}
	var starts func(TaskSpec) bool
	switch state {
	case core.TicketInProgress:
		starts = func(s TaskSpec) bool { return s.Role == "implementer" }
	case core.TicketInReview:
		starts = after(func(s TaskSpec) bool { return s.Stage == StageVerify })
	case core.TicketAwaitingApproval:
		starts = after(func(s TaskSpec) bool { return s.Role == "reviewer" })
	default:
		return nil
	}
	started := false
	return func(s TaskSpec) bool {
		started = started || starts(s)
		return started
	}
}

// maxRefines bounds how often a ticket below the standard is refined.
const maxRefines = 3

// exhausted tells whether a task of the ticket has used up its attempts
// (task.attempts_exhausted, spec 4.1): it holds the ticket until a human
// retries it. Refine tasks are bounded by maxRefines instead.
func exhausted(ref string, all []core.Task) bool {
	return slices.ContainsFunc(all, func(t core.Task) bool {
		return t.Ticket == ref && t.State == core.TaskFailed && t.Attempts >= t.MaxAttempts && !strings.HasPrefix(StageOf(t), "refine-")
	})
}

// checksAppeared tells whether the ticket's needs_input hold is the hold of a
// pull request without CI that code clears itself (spec 4.3): the ticket waits
// in verify, no question is open, and its head now has checks. Red checks
// lift the hold only while the head's reruns are not used up: a spent head is
// held needs_input with red checks too, and that hold waits for a human.
func (e *Engine) checksAppeared(ctx context.Context, tk core.Ticket, all []core.Task) (bool, error) {
	if tk.State != core.TicketInProgress || e.opts.Checks == nil || len(tk.Children) > 0 {
		return false, nil
	}
	if v, ok := roundOf(tk, all).tasks[StageVerify]; !ok || v.State != core.TaskReady {
		return false, nil
	}
	switch state, ok := e.opts.Checks(ctx, tk.Ref); {
	case !ok || (state != "success" && state != "pending" && state != "failure"):
		return false, nil
	case state == "failure" && e.opts.Spent != nil:
		if spent, err := e.opts.Spent(ctx, tk.Ref); err != nil || spent {
			return false, err
		}
	}
	entries, err := e.entries(ctx, tk.Ref)
	if err != nil {
		return false, err
	}
	return len(journal.Summarize(entries).OpenQuestions) == 0, nil
}

// verify follows CI once the implementer is done (spec 4.3, stage verify):
// green ends the pull request's draft, completes the verify task and fires
// T6; red starts a rework round; no CI holds the ticket needs_input.
func (e *Engine) verify(ctx context.Context, tk core.Ticket, r round, state string) error {
	v, ok := r.tasks[StageVerify]
	if !ok || v.State != core.TaskReady { // the implementer is not done, or it was handled
		return nil
	}
	ref, err := tickets.ParseRef(tk.Ref)
	if err != nil {
		return err
	}
	s, err := e.SettingsOf(ctx, ref.Repo)
	if err != nil {
		return err
	}
	if !s.Merge.RequireCI {
		// Optional CI completes verification without changing the watched status (spec 4.8).
		state = "success"
	}
	switch state {
	case "success":
		if e.opts.Ready != nil {
			// Until it is marked ready, T6 waits: the next reconcile retries.
			if err := e.opts.Ready(ctx, tk.Ref); err != nil {
				return fmt.Errorf("mark the pull request ready: %w", err)
			}
		}
		lease, err := e.tasks.Claim(ctx, e.opts.Actor, v.ID)
		if err != nil {
			return err
		}
		if err := e.tasks.Complete(ctx, lease); err != nil {
			return err
		}
		_, err = e.tickets.Fire(ctx, e.opts.Actor, tk.Ref, "pr_ready") // T6
		return err
	case "failure":
		// A rerun is no round: verify waits for its result. Its red result,
		// or a refused rerun, starts an unrelated round, which does not count
		// toward max_review_rounds; a head whose reruns are used up opens no
		// further round on it.
		if e.opts.Rerun != nil {
			switch outcome, err := e.opts.Rerun(ctx, tk.Ref); {
			case err != nil || outcome == core.RerunStarted:
				return err
			case outcome == core.RerunSpent:
				_, err := e.tickets.SetHold(ctx, e.opts.Actor, tk.Ref, "needs_input")
				return err
			case outcome == core.RerunRed:
				return e.nextRound(ctx, tk.Ref, e.opts.Actor, r, unrelatedRound)
			}
		}
		// The red CI is handled once: the next round's verify waits for its
		// implementer, and a round that leaves CI red unanswered counts
		// toward max_review_rounds.
		err := e.RequestChanges(ctx, tk.Ref, e.opts.Actor)
		if ce := (*core.Error)(nil); errors.As(err, &ce) && ce.Code == core.CodeLimitReached {
			return nil // the ticket is held for a human
		}
		return err
	case "none":
		// No CI: a human adds it, merges by hand or cancels; the ticket
		// does not wait silently.
		_, err := e.tickets.SetHold(ctx, e.opts.Actor, tk.Ref, "needs_input")
		return err
	}
	return nil
}

// ErrReviewHeadChanged reports that the saved report belongs to an obsolete head.
var ErrReviewHeadChanged = errors.New("pipeline: review head changed")

// verdict computes the review's verdict from the accepted report (spec
// sections 4.1 and 7.6): any accepted finding returns the ticket for rework
// (T7) while rounds are left, else it is held; none passes it once CI is
// green (T8). Without a report there is no verdict: a reviewer cannot
// complete its task without one.
func (e *Engine) verdict(ctx context.Context, tk core.Ticket, r round, fire func(string) error) error {
	findings, submitted, err := e.opts.Review(ctx, tk.Ref, r.tasks["review"].ID)
	switch {
	case err != nil && !errors.Is(err, ErrReviewHeadChanged):
		return err
	case !submitted && !errors.Is(err, ErrReviewHeadChanged):
		return nil
	case findings > 0 || errors.Is(err, ErrReviewHeadChanged):
		return e.reviewRework(ctx, tk, fire)
	}
	if tk.Delivery.Mode == "direct" {
		if !r.done(StageVerify) {
			return nil
		}
		return fire("review_passed") // T8; direct verification precedes approval (spec 4.3).
	}
	ref, err := tickets.ParseRef(tk.Ref)
	if err != nil {
		return err
	}
	s, err := e.SettingsOf(ctx, ref.Repo)
	if err != nil {
		return err
	}
	if s.Merge.RequireCI && e.opts.Checks != nil {
		if state, ok := e.opts.Checks(ctx, tk.Ref); !ok || state != "success" {
			return nil
		}
	}
	return fire("review_passed") // T8
}

// reviewRework starts one round for findings or an obsolete report (spec 4.2).
func (e *Engine) reviewRework(ctx context.Context, tk core.Ticket, fire func(string) error) error {
	if err := e.RequestChanges(ctx, tk.Ref, e.opts.Actor); err != nil {
		if ce := (*core.Error)(nil); errors.As(err, &ce) && ce.Code == core.CodeLimitReached {
			return nil // the ticket is held for a human
		}
		return err
	}
	switch tk.State {
	case core.TicketInReview:
		return fire("changes_requested") // T7
	case core.TicketAwaitingApproval:
		return fire("merge_failed") // T10
	default:
		return nil // early review already runs in in_progress
	}
}

// tooLarge tells whether a ticket is larger than its pipeline's max_size.
func (e *Engine) tooLarge(ctx context.Context, tk core.Ticket) (bool, error) {
	if tk.Size == "" {
		return false, nil
	}
	ref, err := tickets.ParseRef(tk.Ref)
	if err != nil {
		return false, err
	}
	s, err := e.SettingsOf(ctx, ref.Repo)
	if err != nil {
		return false, err
	}
	return slices.Index(core.Sizes(), tk.Size) > slices.Index(core.Sizes(), s.MaxSize), nil
}

// SettingsOf returns the settings of a repository's pipeline.
func (e *Engine) SettingsOf(ctx context.Context, repo string) (Settings, error) {
	p, err := e.Load(ctx, repo)
	if err != nil {
		return Settings{}, err
	}
	return p.Settings(e.opts.Defaults), nil
}

// state returns a ticket's state, from this reconcile or the store.
func (e *Engine) state(ctx context.Context, ref string) core.TicketState {
	if st, ok := e.states[ref]; ok {
		return st
	}
	if tk, err := e.tickets.Get(ctx, ref); err == nil {
		return tk.State
	}
	return ""
}

// expand creates the tasks of round n of the kind; from, if set, keeps only
// those stages (a new review round starts at implement).
func (e *Engine) expand(ctx context.Context, tk core.Ticket, n int, kind roundKind, from func(TaskSpec) bool, after ...string) error {
	ref, err := tickets.ParseRef(tk.Ref)
	if err != nil {
		return err
	}
	p, err := e.Load(ctx, ref.Repo)
	if err != nil {
		return err
	}
	s := p.Settings(e.opts.Defaults)
	specs := p.Expand(s)
	kept := map[string]bool{}
	for _, spec := range specs {
		if from == nil || from(spec) {
			kept[spec.Stage] = true
		}
	}
	for _, spec := range specs {
		if !kept[spec.Stage] {
			continue
		}
		var needs []string
		for _, need := range spec.Needs {
			if kept[need] {
				needs = append(needs, taskID(tk, n, kind, need))
			}
		}
		if len(needs) == 0 {
			needs = append(needs, after...) // the round's first tasks wait for what came before
		}
		id := taskID(tk, n, kind, spec.Stage)
		if _, err := e.tasks.Get(ctx, id); err == nil {
			continue // an earlier reconcile made it
		}
		if _, err := e.tasks.Create(ctx, e.opts.Actor, core.NewTask{
			ID: id, Ticket: tk.Ref, Project: tk.Project, Role: spec.Role, Needs: needs, MaxAttempts: s.MaxAttempts,
		}); err != nil {
			return err
		}
	}
	return nil
}

// RequestChanges starts the next review round (spec section 4.3): the open
// tasks of the round end, and a new round runs from implement on. After
// max_review_rounds rounds the ticket is held instead.
// Conflict rounds (spec 4.8), unrelated rounds and replan rounds (spec 4.3)
// do not count: they repair the main branch's movement, follow CI the change
// did not break or a rejected spec change, not review findings.
func (e *Engine) RequestChanges(ctx context.Context, refText, actor string) error {
	r, limitErr := e.reviewRoundLeft(ctx, refText)
	if used, ok := errors.AsType[*core.Error](limitErr); ok && used.Code == core.CodeLimitReached {
		if _, err := e.tickets.SetHold(ctx, actor, refText, "attempts_exhausted"); err != nil {
			return err
		}
	}
	if limitErr != nil {
		return limitErr
	}
	return e.nextRound(ctx, refText, actor, r, reviewRound)
}

// ReviewRoundLeft tells whether the ticket may have one more review round:
// a ticket that has used up max_review_rounds and the rounds humans granted
// gets limit_reached. It changes nothing (spec 4.3, istari gate reject).
func (e *Engine) ReviewRoundLeft(ctx context.Context, refText string) error {
	_, err := e.reviewRoundLeft(ctx, refText)
	return err
}

// reviewRoundLeft returns the ticket's current round, and limit_reached when
// the ticket has no review round left.
func (e *Engine) reviewRoundLeft(ctx context.Context, refText string) (round, error) {
	ref, err := tickets.ParseRef(refText)
	if err != nil {
		return round{}, err
	}
	s, err := e.SettingsOf(ctx, ref.Repo)
	if err != nil {
		return round{}, err
	}
	all, err := e.tasks.List(ctx)
	if err != nil {
		return round{}, err
	}
	tk, err := e.tickets.Get(ctx, refText)
	if err != nil {
		return round{}, err
	}
	r := roundOf(tk, all)
	if reviews, limit := r.n-r.uncounted, reviewLimit(s, tk); limit > 0 && reviews >= limit {
		return r, &core.Error{Code: core.CodeLimitReached, Message: fmt.Sprintf("%s has had %d review rounds, the max_review_rounds of its pipeline and the rounds humans granted", refText, reviews)}
	}
	return r, nil
}

// reviewLimit is how many review rounds a ticket may have: max_review_rounds
// and the rounds humans granted it (spec 7.6). Zero means no limit.
func reviewLimit(s Settings, tk core.Ticket) int {
	if s.MaxReviewRounds <= 0 {
		return 0
	}
	return s.MaxReviewRounds + tk.GrantedRounds
}

// GrantRound grants a ticket held attempts_exhausted, whose review rounds
// reached its limit, one more review round (spec 7.6) and returns that
// round's number. A ticket with rounds left, not held so, or held because a
// task used up its attempts gets nothing: granted is false. So retry grants
// before it restarts the failed tasks.
func (e *Engine) GrantRound(ctx context.Context, refText, actor, reason string) (next int, granted bool, err error) {
	ref, err := tickets.ParseRef(refText)
	if err != nil {
		return 0, false, err
	}
	s, err := e.SettingsOf(ctx, ref.Repo)
	if err != nil {
		return 0, false, err
	}
	tk, err := e.tickets.Get(ctx, refText)
	if err != nil {
		return 0, false, err
	}
	all, err := e.tasks.List(ctx)
	if err != nil {
		return 0, false, err
	}
	r := roundOf(tk, all)
	if limit := reviewLimit(s, tk); tk.Hold != "attempts_exhausted" || limit == 0 || r.n-r.uncounted < limit || exhausted(refText, OfCurrentWork(tk, all)) {
		return 0, false, nil
	}
	if _, err := e.tickets.GrantRound(ctx, actor, refText, reason, r.n+1); err != nil {
		return 0, false, err
	}
	return r.n + 1, true, nil
}

// Replan starts a replan round after a human rejected the spec change of the
// ticket's plan (spec 4.3): the open tasks of the latest round end, and a new
// round runs from plan on. A replan round does not count against
// max_review_rounds. A latest round that is a replan round whose plan is not
// yet done is the replan already: Replan makes only what is missing of it.
func (e *Engine) Replan(ctx context.Context, refText, actor string) error {
	all, err := e.tasks.List(ctx)
	if err != nil {
		return err
	}
	tk, err := e.tickets.Get(ctx, refText)
	if err != nil {
		return err
	}
	r := roundOf(tk, all)
	if plan, ok := r.tasks["plan"]; r.kind == replanRound && ok && plan.State != core.TaskCompleted {
		return e.expand(ctx, tk, r.n, replanRound, nil)
	}
	tk, err = e.endRound(ctx, refText, actor, r)
	if err != nil {
		return err
	}
	return e.expand(ctx, tk, r.n+1, replanRound, nil)
}

// endRound cancels the open tasks of round r and returns the ticket.
func (e *Engine) endRound(ctx context.Context, refText, actor string, r round) (core.Ticket, error) {
	tk, err := e.tickets.Get(ctx, refText)
	if err != nil {
		return core.Ticket{}, err
	}
	for _, t := range r.tasks {
		if !slices.Contains([]core.TaskState{core.TaskCompleted, core.TaskFailed, core.TaskCanceled}, t.State) {
			if err := e.tasks.Cancel(ctx, actor, t.ID); err != nil {
				return core.Ticket{}, err
			}
		}
	}
	return tk, nil
}

// nextRound ends the open tasks of round r and starts the next one, of the
// kind, from implement on.
func (e *Engine) nextRound(ctx context.Context, refText, actor string, r round, kind roundKind) error {
	tk, err := e.endRound(ctx, refText, actor, r)
	if err != nil {
		return err
	}
	// The rework needs the work it reworks (spec 4.3): the round's
	// implement task, when it was done.
	var after []string
	if impl, ok := r.tasks["implement"]; ok && impl.State == core.TaskCompleted {
		after = []string{impl.ID}
	}
	return e.expand(ctx, tk, r.n+1, kind, fromImplement(), after...)
}
