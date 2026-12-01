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
// journal of each other ticket in work whose change zone shares a path with
// the merged files (spec 4.9, post-merge notification).
func (e *Engine) notifyMerged(ctx context.Context, merged string) error {
	if e.opts.Changes == nil || e.opts.MergedCommits == nil {
		return nil
	}
	changes, err := e.opts.Changes(ctx, merged)
	if err != nil {
		return err
	}
	commits, err := e.opts.MergedCommits(ctx, merged)
	if err != nil {
		return err
	}
	own, err := tickets.ParseRef(merged)
	if err != nil {
		return err
	}
	for _, other := range e.batch {
		ref, err := tickets.ParseRef(other.Ref)
		if err != nil {
			return err
		}
		if other.Ref == merged || ref.Repo != own.Repo || !inWork(e.state(ctx, other.Ref)) {
			continue // a zone path is relative to the ticket's repository
		}
		zone, err := e.zoneOf(ctx, other.Ref)
		if err != nil {
			return err
		}
		if !overlap(zone, changes.Paths) {
			continue
		}
		if err := e.noteOnce(ctx, other.Ref, mergedNote(merged, commits)); err != nil {
			return err
		}
	}
	return nil
}

// inWork tells whether a ticket in the state has a branch a merge into the
// main branch can make stale.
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
