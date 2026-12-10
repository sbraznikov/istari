package pipeline

import (
	"context"
	"fmt"
	"strings"

	"github.com/sbraznikov/istari/internal/core"
	"github.com/sbraznikov/istari/internal/tickets"
	"github.com/sbraznikov/istari/internal/vcs"
)

// MergedNotePrefix starts the journal note on a ticket in work whose change
// zone a merge into the main branch touched. The Runner updates the
// ticket's branch from the main branch at the next checkpoint after such a
// note (spec 4.9).
const MergedNotePrefix = "main changed in this ticket's change zone: "

// finishMerged fires T11 for the ticket after it tells the tickets in work
// of the merge. A failed notification fires nothing, so the next reconcile
// tries both again. In a repository with done_when = released the ticket
// waits for a release instead (spec 4.1).
func (e *Engine) finishMerged(ctx context.Context, ref string, fire func(string) error) error {
	if err := e.NotifyMerged(ctx, ref); err != nil {
		return err
	}
	waits, err := e.awaitsRelease(ref)
	if err != nil {
		return err
	}
	if !waits {
		return fire("merged") // T11
	}
	_, err = e.tickets.AwaitRelease(ctx, e.opts.Actor, ref)
	return err
}

// awaitsRelease tells whether a merge of the ticket's pull request waits for
// a release: its repository has done_when = released (spec 4.4).
func (e *Engine) awaitsRelease(ref string) (bool, error) {
	if e.opts.Released == nil {
		return false, nil
	}
	r, err := tickets.ParseRef(ref)
	if err != nil {
		return false, err
	}
	return e.opts.Released(r.Repo), nil
}

// NotifyMerged notes the commits of the ticket's merged pull request in the
// journal of each other ticket in work of the same repository whose change
// zone shares a path with the merged files (spec 4.9, post-merge
// notification). Every T11 calls it first: the engine's and the Syncer's.
// GitHub is asked only when such a ticket exists; a merge without known
// commits notes nothing. A ticket gets the note once.
func (e *Engine) NotifyMerged(ctx context.Context, merged string) error {
	if e.opts.Changes == nil || e.opts.MergedCommits == nil {
		return nil
	}
	zones, err := e.zonesInWork(ctx, merged)
	if err != nil || len(zones) == 0 {
		return err
	}
	commits, err := e.opts.MergedCommits(ctx, merged)
	if err != nil || len(commits) == 0 {
		return err
	}
	changes, err := e.opts.Changes(ctx, merged)
	if err != nil {
		return err
	}
	note := mergedNote(merged, commits)
	for _, z := range zones {
		if overlap(z.paths, changes.Paths) {
			if err := e.noteOnce(ctx, z.ref, note); err != nil {
				return err
			}
		}
	}
	return nil
}

// zone is the change zone of a ticket; a path is relative to the ticket's
// repository.
type zone struct {
	ref   string
	paths []string
}

// zonesInWork returns the change zones of the other tickets in work in the
// merged ticket's repository that have a zone. It reads the tickets from
// the store, not from a reconcile: the Syncer calls it too.
func (e *Engine) zonesInWork(ctx context.Context, merged string) ([]zone, error) {
	own, err := tickets.ParseRef(merged)
	if err != nil {
		return nil, err
	}
	all, err := e.tickets.List(ctx)
	if err != nil {
		return nil, err
	}
	var zones []zone
	for _, other := range all {
		ref, err := tickets.ParseRef(other.Ref)
		if err != nil {
			return nil, err
		}
		if other.Ref == merged || ref.Repo != own.Repo || !inWork(other.State) {
			continue
		}
		paths, err := e.zoneOf(ctx, other.Ref)
		if err != nil {
			return nil, err
		}
		if len(paths) > 0 {
			zones = append(zones, zone{ref: other.Ref, paths: paths})
		}
	}
	return zones, nil
}

// inWork tells whether a ticket in the state has a branch that a merge into
// the main branch can make stale.
func inWork(s core.TicketState) bool {
	switch s {
	case core.TicketInProgress, core.TicketInReview, core.TicketAwaitingApproval:
		return true
	}
	return false
}

// mergedNote is the journal note on the commits of the merged ticket's pull
// request.
func mergedNote(merged string, commits []vcs.Commit) string {
	lines := make([]string, len(commits))
	for i, c := range commits {
		lines[i] = c.SHA + " " + c.Subject
	}
	return fmt.Sprintf("%s%s was merged with the commits %s. The branch is updated from the main branch at the next checkpoint (spec 4.9)",
		MergedNotePrefix, merged, strings.Join(lines, "; "))
}
