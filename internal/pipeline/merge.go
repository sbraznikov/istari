package pipeline

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/sbraznikov/istari/internal/core"
	"github.com/sbraznikov/istari/internal/store"
	"github.com/sbraznikov/istari/internal/tickets"
	"github.com/sbraznikov/istari/internal/tickets/journal"
	"github.com/sbraznikov/istari/internal/vcs"
)

// Refusal is one condition of auto mode (spec 4.8) a pull request fails:
// the condition's name and why.
type Refusal struct {
	Condition string `json:"condition"`
	Reason    string `json:"reason"`
}

// MainCI is the CI state of the head of a repository's main branch: State
// is pending, success or failure, SHA the head it is of.
type MainCI struct {
	State string
	SHA   string
}

// The conditions of auto mode, as a Refusal names them.
const (
	CondSize         = "size"
	CondReview       = "review"
	CondCI           = "ci"
	CondIrreversible = "irreversible_paths"
	CondMergeDanger  = "merge_danger"
	CondLines        = "lines"
	CondFiles        = "files"
	CondAssumptions  = "assumptions"
)

// EventAutoMergeRefused records a pull request auto mode leaves to a human,
// once per head, with each condition it fails.
const EventAutoMergeRefused = "merge.auto_refused"

// EventAutoMergeWaited records a pull request that meets every condition of
// auto mode but waits for a green CI of the main head, once per head, main
// head and main state.
const EventAutoMergeWaited = "merge.auto_waited"

// mergeStage moves a ticket awaiting approval through the approve and merge
// stages (spec sections 4.3 and 4.8). In manual mode istari does neither: a
// human merges, and the PR watch's Merged finishes the ticket. Otherwise an
// approval of the head completes the approve task, and the merge task, once
// ready, puts the ticket in its repository's merge queue (mergeQueue). Only
// istari's own merge task fires T11 here: a round cut short before it made
// the merge task has merged nothing.
func (e *Engine) mergeStage(ctx context.Context, tk core.Ticket, r round, fire func(string) error) error {
	if m, ok := r.tasks[StageMerge]; ok && m.State == core.TaskCompleted {
		if tk.Delivery.Mode == "direct" {
			if e.opts.Publish == nil {
				return nil
			}
			confirmed, err := e.opts.Publish(ctx, tk.Ref, r.tasks["review"].ID)
			if err != nil || !confirmed {
				return err
			}
		}
		return e.finishMerged(ctx, tk.Ref, fire)
	}
	ref, err := tickets.ParseRef(tk.Ref)
	if err != nil {
		return err
	}
	s, err := e.SettingsOf(ctx, ref.Repo)
	if err != nil {
		return err
	}
	softOpen, err := e.softNeedsOpen(ctx, tk)
	if err != nil {
		return err
	}
	if s.Merge.Mode == MergeManual && tk.Delivery.Mode != "direct" {
		return nil
	}
	if review, ok := r.tasks["review"]; ok && r.done("review") && e.opts.Review != nil {
		findings, submitted, err := e.opts.Review(ctx, tk.Ref, review.ID)
		if errors.Is(err, ErrReviewHeadChanged) || (tk.Delivery.Mode == "direct" && err == nil && submitted && findings > 0) {
			return e.reviewRework(ctx, tk, fire)
		}
		if err != nil || !submitted {
			return err
		}
	}
	if tk.Delivery.Mode == "direct" {
		return e.directStage(ctx, tk, r, softOpen)
	}
	if s.Merge.Mode == MergeManual {
		return nil
	}
	if a, ok := approveTask(r); ok && a.State == core.TaskReady {
		approved, err := e.approve(ctx, tk, r, s.Merge, a)
		if err != nil || !approved {
			return err
		}
	}
	m, ok := r.tasks[StageMerge]
	if !ok || e.opts.Merge == nil {
		return nil
	}
	if m, err = e.tasks.Get(ctx, m.ID); err != nil || m.State != core.TaskReady {
		return err // the approval is not given yet
	}
	if softOpen {
		return nil // the merge task waits for the soft needs (spec 4.8)
	}
	e.waiting[ref.Repo] = append(e.waiting[ref.Repo], queued{tk: tk, repo: ref.Repo, method: s.Merge.Method, merge: m})
	return nil
}

// softNeedsOpen tells whether one of the ticket's soft needs is not done;
// the journal records once per such need that the merge waits for it (spec
// 4.8). A canceled soft need keeps the merge waiting until a human changes
// the needs.
func (e *Engine) softNeedsOpen(ctx context.Context, tk core.Ticket) (bool, error) {
	open := false
	for _, n := range tk.Soft {
		if e.state(ctx, n) == core.TicketDone {
			continue
		}
		open = true
		note := fmt.Sprintf("the merge of this ticket waits for its soft need %s: it is not done (spec 4.8)", n)
		if err := e.noteOnce(ctx, tk.Ref, note); err != nil {
			return false, err
		}
	}
	return open, nil
}

// queued is a ticket in the merge queue of its repository: its merge task
// is ready.
type queued struct {
	review string
	tk     core.Ticket
	repo   string
	method string
	merge  core.Task
}

// mergeQueue lets the head of each repository's merge queue go on to its
// merge (spec 4.9): the pull requests of one repository merge one at a time.
func (e *Engine) mergeQueue(ctx context.Context) error {
	if len(e.waiting) == 0 {
		return nil
	}
	priorities, err := e.tasks.TicketPriorities(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, repo := range slices.Sorted(maps.Keys(e.waiting)) {
		if owner := e.queue[repo]; owner != "" && e.opts.DirectQueueBlocked != nil && !slices.ContainsFunc(e.waiting[repo], func(q queued) bool { return q.tk.Ref == owner }) {
			blocked, err := e.opts.DirectQueueBlocked(ctx, owner)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			if blocked {
				continue
			}
		}
		head := e.headOf(repo, e.waiting[repo], priorities)
		if err := e.mergeHead(ctx, head); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", head.tk.Ref, err))
		}
	}
	return errors.Join(errs...)
}

// headOf returns the head of a repository's merge queue. The head keeps its
// turn while it is in the queue; otherwise the queue is ordered by priority,
// then by age (spec 4.9). priorities holds each ticket's effective priority
// (core.Tasks.TicketPriorities), as the scheduler hands out tasks by it.
func (e *Engine) headOf(repo string, in []queued, priorities map[string]string) queued {
	if i := slices.IndexFunc(in, func(q queued) bool { return q.tk.Ref == e.queue[repo] }); i >= 0 {
		return in[i]
	}
	head := slices.MinFunc(in, func(a, b queued) int {
		return cmp.Or(cmp.Compare(priorities[a.tk.Ref], priorities[b.tk.Ref]), a.tk.Updated.Compare(b.tk.Updated), cmp.Compare(a.tk.Ref, b.tk.Ref))
	})
	e.queue[repo] = head.tk.Ref
	return head
}

// mergeHead merges the pull request at the head of its repository's merge
// queue with the configured method and fires T11. First the branch is
// updated from main, and the merge waits for a complete green CI run on the
// updated head (spec 4.9).
func (e *Engine) mergeHead(ctx context.Context, q queued) error {
	if q.tk.Delivery.Mode == "direct" {
		done, err := e.opts.Publish(ctx, q.tk.Ref, q.review)
		if errors.Is(err, vcs.ErrTargetChanged) {
			return e.rebuildDelivery(ctx, q.tk)
		}
		if errors.Is(err, vcs.ErrMergeRefused) {
			return e.mergeRefused(ctx, q.tk, err.Error())
		}
		if err != nil || !done {
			return err
		}
		if err := e.complete(ctx, q.merge.ID); err != nil {
			return err
		}
		return e.finishMerged(ctx, q.tk.Ref, func(event string) error {
			_, err := e.tickets.Fire(ctx, e.opts.Actor, q.tk.Ref, event)
			return err
		})
	}
	s, err := e.SettingsOf(ctx, q.repo)
	if err != nil {
		return err
	}
	if e.opts.UpdateBranch != nil {
		current, err := e.opts.UpdateBranch(ctx, q.tk.Ref)
		switch {
		case errors.Is(err, vcs.ErrMergeRefused):
			return e.mergeRefused(ctx, q.tk, fmt.Sprintf("GitHub refused to update the pull request's branch from the main branch: %v", err))
		case err != nil || !current:
			return err
		}
	}
	if s.Merge.RequireCI && e.opts.Checks != nil {
		switch state, ok := e.opts.Checks(ctx, q.tk.Ref); {
		case ok && state == "failure":
			return e.mergeRefused(ctx, q.tk, "the CI of the pull request's head is red before the merge")
		case !ok || state != "success":
			return nil // the CI of the head runs or has no state yet
		}
	}
	switch err := e.opts.Merge(ctx, q.tk.Ref, q.method); {
	case errors.Is(err, vcs.ErrMergeRefused):
		return e.mergeRefused(ctx, q.tk, fmt.Sprintf("GitHub refused the merge of the pull request: %v", err))
	case err != nil:
		return err // GitHub's passing trouble: the next reconcile merges again
	}
	e.rememberMainAtMerge(ctx, q.tk.Ref, q.repo)
	if err := e.complete(ctx, q.merge.ID); err != nil {
		return err
	}
	return e.finishMerged(ctx, q.tk.Ref, func(event string) error {
		_, err := e.tickets.Fire(ctx, e.opts.Actor, q.tk.Ref, event) // T11
		return err
	})
}

// mergeRefused returns a ticket the merge queue cannot merge (GitHub refused
// the update or the merge: a conflict, a red or missing required check; or
// the head's CI is red) for rework through T10 merge_failed (spec 4.8, 4.9):
// the journal names the reason, the round's open tasks end and a conflict
// round starts from implement. Code neither resolves it nor tries the merge
// again blindly.
func (e *Engine) mergeRefused(ctx context.Context, tk core.Ticket, reason string) error {
	note := reason + ". The ticket returns for rework (T10, merge_failed); a conflict round starts from implement (spec 4.8)"
	if err := e.noteOnce(ctx, tk.Ref, note); err != nil {
		return err
	}
	all, err := e.tasks.List(ctx) // the round as the approval left it
	if err != nil {
		return err
	}
	if err := e.nextRound(ctx, tk.Ref, e.opts.Actor, roundOf(tk, all), conflictRound); err != nil {
		return err
	}
	_, err = e.tickets.Fire(ctx, e.opts.Actor, tk.Ref, "merge_failed") // T10
	return err
}

// approveTask returns the round's approval given as a GitHub review.
func approveTask(r round) (core.Task, bool) {
	for _, t := range r.tasks {
		if t.Role == RoleGitHubReview {
			return t, true
		}
	}
	return core.Task{}, false
}

// approve completes the approve task when a CODEOWNERS member's review
// approves the pull request's current head (or, without a GitHub App, the
// author's istari gate approve of it, spec 4.3: Approval answers both), or in
// auto mode when the pull
// request meets every condition of spec 4.8, which skips the human. A pull
// request auto mode refuses waits for a human's approval as in
// after_approval. approved tells whether the task was completed.
func (e *Engine) approve(ctx context.Context, tk core.Ticket, r round, s MergeSettings, a core.Task) (approved bool, err error) {
	if s.Mode == MergeAuto {
		head, refused, err := e.autoRefusals(ctx, tk, r, s)
		switch {
		case errors.Is(err, errCIUnknown):
			// Undecided, not refused: a human may still approve.
		case err != nil:
			return false, err
		case len(refused) == 0:
			if !s.RequireCI {
				return true, e.complete(ctx, a.ID)
			}
			main, green := e.mainCI(ctx, tk.Ref)
			if green {
				return true, e.complete(ctx, a.ID)
			}
			// The CI of main runs or is red: the merge waits, unrefused,
			// and a human may still approve (spec 4.8).
			if err := e.waitAuto(ctx, tk.Ref, head, main); err != nil {
				return false, err
			}
		default:
			if err := e.refuseAuto(ctx, tk.Ref, head, refused); err != nil {
				return false, err
			}
		}
	}
	if e.opts.Approval == nil {
		return false, nil
	}
	by, err := e.opts.Approval(ctx, tk.Ref)
	if err != nil || by == "" {
		return false, err
	}
	return true, e.complete(ctx, a.ID)
}

// mainCI returns the CI state of the head of the main branch of the ticket's
// repository (empty while it has none yet) and whether its last run is
// complete and green. A main branch that is not watched counts as green.
// After istari merged into the repository, the main head the watch read
// before the merge has no state: its CI is not the CI of the new head.
func (e *Engine) mainCI(ctx context.Context, refText string) (main MainCI, green bool) {
	if e.opts.MainChecks == nil {
		return MainCI{}, true
	}
	ref, err := tickets.ParseRef(refText)
	if err != nil {
		return MainCI{}, false // no repository, no known main: the merge waits, and mergeStage reports the ref
	}
	main, ok := e.opts.MainChecks(ctx, refText)
	e.mu.Lock()
	before, mergedInto := e.mergedAt[ref.Repo]
	e.mu.Unlock()
	if !ok || mergedInto && main.SHA == before {
		return MainCI{}, false
	}
	return main, main.State == "success"
}

// rememberMainAtMerge remembers the main head the watch had last read when
// istari merged the ticket's pull request into repo.
func (e *Engine) rememberMainAtMerge(ctx context.Context, refText, repo string) {
	if e.opts.MainChecks == nil {
		return
	}
	main, _ := e.opts.MainChecks(ctx, refText)
	e.mu.Lock()
	defer e.mu.Unlock()
	e.mergedAt[repo] = main.SHA
}

// autoWaited is the payload of EventAutoMergeWaited.
type autoWaited struct {
	Head    string `json:"head"`
	Main    string `json:"main"`
	MainSHA string `json:"main_sha"`
}

// waitAuto records that the pull request at head waits for the CI of the
// main head, once per head, main head and main state.
func (e *Engine) waitAuto(ctx context.Context, refText, head string, main MainCI) error {
	if e.opts.Log == nil {
		return nil
	}
	payload, err := json.Marshal(autoWaited{Head: head, Main: main.State, MainSHA: main.SHA})
	if err != nil {
		return err
	}
	events, err := e.opts.Log.Read(ctx, "", store.Filter{Ticket: refText, TypePrefix: EventAutoMergeWaited}, 0)
	if err != nil {
		return err
	}
	if slices.ContainsFunc(events, func(ev store.Event) bool { return string(ev.Payload) == string(payload) }) {
		return nil
	}
	_, err = e.opts.Log.Append(ctx, store.Event{Type: EventAutoMergeWaited, At: e.opts.Clock().UTC(), Actor: e.opts.Actor, Ticket: refText, Payload: payload})
	return err
}

// complete claims and completes a task code performs.
func (e *Engine) complete(ctx context.Context, id string) error {
	lease, err := e.tasks.Claim(ctx, e.opts.Actor, id)
	if err != nil {
		return err
	}
	return e.tasks.Complete(ctx, lease)
}

// errCIUnknown: the head's CI has no state yet, so auto mode decides on a
// later reconcile instead of noting a refusal that would stand for the head.
var errCIUnknown = errors.New("CI has no state yet")

// autoRefusals checks the conditions of auto mode at once (spec 4.8) and
// returns the head they were checked at and each one the pull request fails.
func (e *Engine) autoRefusals(ctx context.Context, tk core.Ticket, r round, s MergeSettings) (head string, out []Refusal, err error) {
	refuse := func(cond, format string, args ...any) {
		out = append(out, Refusal{Condition: cond, Reason: fmt.Sprintf(format, args...)})
	}
	sizes := core.Sizes()
	switch {
	case tk.Size == "":
		refuse(CondSize, "the ticket has no size")
	case slices.Index(sizes, tk.Size) > slices.Index(sizes, s.AutoMaxSize):
		refuse(CondSize, "the ticket is %s, larger than auto_max_size %s", tk.Size, s.AutoMaxSize)
	}
	switch review, ok := r.tasks["review"]; {
	case !ok:
		refuse(CondReview, "the round has no agent review")
	case e.opts.Review != nil:
		findings, submitted, err := e.opts.Review(ctx, tk.Ref, review.ID)
		if err != nil {
			return "", nil, err
		}
		if findings > 0 {
			refuse(CondReview, "the review left open findings (%d)", findings)
		}
		if !submitted {
			refuse(CondReview, "the round has no submitted agent review")
		}
	}
	if s.RequireCI && tk.Delivery.Mode != "direct" {
		if e.opts.Checks == nil {
			refuse(CondCI, "CI is not watched")
		} else if state, ok := e.opts.Checks(ctx, tk.Ref); !ok {
			return "", nil, errCIUnknown
		} else if state != "success" {
			refuse(CondCI, "CI is %q, not green", state)
		}
	}
	readChanges := e.opts.Changes
	if tk.Delivery.Mode == "direct" {
		readChanges = e.opts.DirectChanges
	}
	if readChanges == nil {
		refuse(CondIrreversible, "the diff is not read")
		return "", out, nil
	}
	changes, err := readChanges(ctx, tk.Ref)
	if err != nil {
		return "", nil, err
	}
	for _, p := range changes.Paths {
		for _, pattern := range s.IrreversiblePaths {
			if globMatch(strings.Split(pattern, "/"), strings.Split(p, "/")) {
				refuse(CondIrreversible, "the diff touches %s, an irreversible path (%s)", p, pattern)
				break
			}
		}
	}
	if danger := strings.ToLower(changes.MergeDanger); strings.Contains(danger, "one-way") || strings.Contains(danger, "one way") {
		refuse(CondMergeDanger, "the Merge Danger section calls the change a one-way door")
	}
	if limit := s.AutoMaxLines[tk.Size]; limit > 0 && changes.Lines > limit {
		refuse(CondLines, "the diff changes %d lines, more than the %d of size %s", changes.Lines, limit, tk.Size)
	}
	if limit := s.AutoMaxFiles[tk.Size]; limit > 0 && changes.Files > limit {
		refuse(CondFiles, "the diff changes %d files, more than the %d of size %s", changes.Files, limit, tk.Size)
	}
	n, err := e.assumptions(ctx, tk.Ref)
	if err != nil {
		return "", nil, err
	}
	if n > 0 {
		refuse(CondAssumptions, "assumptions recorded during the work await a human's verification (%d)", n)
	}
	return changes.Head, out, nil
}

// assumptions counts the assumptions in the ticket's journal: none is
// verified by a human yet, so each blocks auto-merge (spec 7.7). The
// planner's seams entry and a size change of the refiner or the planner,
// also in an old journal's form, are not assumptions (spec 4.8).
func (e *Engine) assumptions(ctx context.Context, refText string) (int, error) {
	entries, err := e.entries(ctx, refText)
	if err != nil {
		return 0, err
	}
	return len(journal.Assumptions(entries)), nil
}

// entries returns the ticket's journal; none without a journal.
func (e *Engine) entries(ctx context.Context, refText string) ([]journal.Entry, error) {
	if e.opts.Journal == nil {
		return nil, nil
	}
	ref, err := tickets.ParseRef(refText)
	if err != nil {
		return nil, err
	}
	return e.opts.Journal.Stored(ctx, ref)
}

// autoRefusedAt starts the journal note on a pull request auto mode leaves
// to a human at head.
func autoRefusedAt(head string) string {
	return fmt.Sprintf("auto-merge refused at %s: ", head)
}

// refuseAuto notes in the journal, and records as an event, each condition
// the pull request fails, once per head.
func (e *Engine) refuseAuto(ctx context.Context, refText, head string, refused []Refusal) error {
	entries, err := e.entries(ctx, refText)
	if err != nil || e.opts.Journal == nil {
		return err
	}
	if slices.ContainsFunc(entries, func(en journal.Entry) bool {
		return en.Kind == journal.Note && strings.HasPrefix(en.Text, autoRefusedAt(head))
	}) {
		return nil
	}
	reasons := make([]string, len(refused))
	for i, f := range refused {
		reasons[i] = f.Reason
	}
	text := autoRefusedAt(head) + strings.Join(reasons, "; ") + ". The pull request waits for a human's approval as in after_approval (spec 4.8)"
	if err := e.noteOnce(ctx, refText, text); err != nil {
		return err
	}
	if e.opts.Log == nil {
		return nil
	}
	payload, err := json.Marshal(map[string]any{"head": head, "refused": refused})
	if err != nil {
		return err
	}
	_, err = e.opts.Log.Append(ctx, store.Event{Type: EventAutoMergeRefused, At: e.opts.Clock().UTC(), Actor: e.opts.Actor, Ticket: refText, Payload: payload})
	return err
}
