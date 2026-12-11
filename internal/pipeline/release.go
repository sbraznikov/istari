package pipeline

import (
	"context"
	"fmt"
	"strings"

	"github.com/sbraznikov/istari/internal/core"
	"github.com/sbraznikov/istari/internal/tickets"
)

// ReleasedNotePrefix starts the journal note that names the version of a
// ticket's release (spec 4.4). The brief of a dependent ticket reads the
// version from it (ReleasedVersion).
const ReleasedNotePrefix = "released as "

// releasedNote is the journal note on the release that contains the
// ticket's merge commit.
func releasedNote(version, commit string) string {
	return fmt.Sprintf("%s%s: the release contains the merge commit %s, so the ticket is done (T17, spec 4.4)", ReleasedNotePrefix, version, commit)
}

// ReleasedVersion is the version a journal note of a release names, and
// whether the text is such a note. A git tag has no colon, so the version
// ends at the first one.
func ReleasedVersion(text string) (string, bool) {
	rest, ok := strings.CutPrefix(text, ReleasedNotePrefix)
	if !ok {
		return "", false
	}
	version, _, ok := strings.Cut(rest, ":")
	return version, ok && version != ""
}

// released finishes a ticket that waits for a release once a published
// release of its repository contains its merge commit: it notes the
// version in the journal, then fires T17 (spec 4.1, 4.4). Without such a
// release it does nothing; the next reconcile asks again.
func (e *Engine) released(ctx context.Context, tk core.Ticket) error {
	if e.opts.MergeCommit == nil || e.opts.Release == nil {
		return nil
	}
	ref, err := tickets.ParseRef(tk.Ref)
	if err != nil {
		return err
	}
	commit, err := e.opts.MergeCommit(ctx, tk.Ref)
	if err != nil || commit == "" {
		return err
	}
	version, err := e.opts.Release(ctx, ref.Repo, commit)
	if err != nil || version == "" {
		return err
	}
	if err := e.noteOnce(ctx, tk.Ref, releasedNote(version, commit)); err != nil {
		return err
	}
	_, err = e.tickets.Fire(ctx, e.opts.Actor, tk.Ref, core.TriggerReleased)
	return err
}
