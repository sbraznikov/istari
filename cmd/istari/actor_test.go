package main_test

import (
	"testing"
)

// With no --actor, a human acts as human:<tracker login>, the login gh
// gives, and not as the local user name (spec section 2, #320).
func TestGateApproveWithNoActorActsAsTheTrackerLogin(t *testing.T) {
	t.Parallel()
	w := newApprovalWait(t)
	w.gh.SetPermission("bob", "write")
	id := w.approveGate(t)
	if id == "" {
		t.Fatalf("gate list shows no approve gate of %s awaiting approval\n%s", w.ref, w.d.stderr)
	}
	asBob := []string{"PATH=" + fakeGHAs(t, "unused", "bob")}
	if _, stderr, code := istariEnv(t, t.TempDir(), w.d.config, asBob, "gate", "approve", id); code != 0 {
		t.Fatalf("gate approve with no --actor: exit %d: %s", code, stderr)
	}
	var approved []struct{ Actor string }
	w.d.mustCLI(t, &approved, "tail", "--ticket", w.ref.String(), "--type", "gate.approved")
	if len(approved) != 1 || approved[0].Actor != "human:bob" {
		t.Fatalf("gate.approved events = %+v, want one by human:bob", approved)
	}
}
