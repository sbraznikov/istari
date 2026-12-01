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

// notifyMerged notes the commits of the ticket's merged pull request in the
// journal of each other ticket in work of the same repository whose change
// zone shares a path with the merged files (spec 4.9, post-merge
// notification). GitHub is asked only when such a ticket can exist; a merge
// without known commits notes nothing.
func (e *Engine) notifyMerged(ctx context.Context, merged string) error {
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
	for _, other := range e.batch {
		if zone, ok := zones[other.Ref]; ok && overlap(zone, changes.Paths) {
			if err := e.noteOnce(ctx, other.Ref, note); err != nil {
				return err
			}
		}
	}
	return nil
}

// zonesInWork returns the change zones of the other tickets of this
// reconcile in the merged ticket's repository that are in work and have a
// zone, by ticket. A zone path is relative to the ticket's repository.
func (e *Engine) zonesInWork(ctx context.Context, merged string) (map[string][]string, error) {
	own, err := tickets.ParseRef(merged)
	if err != nil {
		return nil, err
	}
	zones := map[string][]string{}
	for _, other := range e.batch {
		ref, err := tickets.ParseRef(other.Ref)
		if err != nil {
			return nil, err
		}
		if other.Ref == merged || ref.Repo != own.Repo || !inWork(e.state(ctx, other.Ref)) {
			continue
		}
		zone, err := e.zoneOf(ctx, other.Ref)
		if err != nil {
			return nil, err
		}
		if len(zone) > 0 {
			zones[other.Ref] = zone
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
