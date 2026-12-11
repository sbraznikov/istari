package pipeline_test

import (
	"testing"

	"github.com/sbraznikov/istari/internal/core"
)

// A ticket that waits for a release is done once a published release
// contains its merge commit; the journal names the version (spec 4.1, T17;
// spec 4.4).
func TestAReleaseThatContainsTheMergeCommitFinishesTheTicketWithItsVersion(t *testing.T) {
	t.Parallel()
	f := newMergeEngine(t, merging("manual"), nil, doneWhenReleased)
	f.awaitingApproval(t)
	f.gh.humanMerge, f.gh.mergeCommit = true, "c0ffee"
	f.reconcile(t)
	waits := func(when string) {
		t.Helper()
		tk, err := f.tickets.Get(ctx, ref)
		if err != nil || tk.State != core.TicketAwaitingApproval || tk.Hold != core.HoldWaitingRelease {
			t.Fatalf("%s the ticket is %s/%q (%v), want awaiting_approval/waiting_release", when, tk.State, tk.Hold, err)
		}
	}
	waits("after the merge")
	f.reconcile(t)
	waits("before any release")
	f.gh.releases["0ld"] = "v1.0.0"
	f.reconcile(t)
	waits("after a release without the merge commit")

	f.gh.releases["c0ffee"] = "v1.1.0"
	f.reconcile(t)
	tk, err := f.tickets.Get(ctx, ref)
	if err != nil || tk.State != core.TicketDone || tk.Hold != "" {
		t.Fatalf("after the release the ticket is %s/%q (%v), want done without a hold", tk.State, tk.Hold, err)
	}
	if n := f.notesNaming(t, ref, "v1.1.0", "c0ffee"); n != 1 {
		t.Fatalf("journal notes naming the version v1.1.0 and the merge commit = %d, want 1", n)
	}
}
