package runner_test

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/sbraznikov/istari/internal/runner"
	"github.com/sbraznikov/istari/internal/store"
	"github.com/sbraznikov/istari/internal/tickets/journal"
)

func TestWithoutAPlanEachCriterionAndBothFindingsNeedCurrentEvidence(t *testing.T) {
	t.Parallel()
	f, _, prs := prFixture(t, "")
	ref := ticketRef(t, f)
	j := journal.New(nil, f.store, nil)
	review := journal.ReviewEntry{Task: "review1", Verdict: runner.VerdictChangesRequested, Findings: []string{"missing limit", "wrong error"}}
	if err := j.Append(ctx, ref, journal.Entry{Kind: journal.Review, Actor: "agent:reviewer-1", Review: &review}); err != nil {
		t.Fatal(err)
	}
	const body = "## Acceptance criteria\n- [ ] Limit bursts.\n- [ ] Report the error.\n"
	run := f.run
	run.Task = "rework"
	head := strings.TrimSpace(gitIn(t, run.Dir, "rev-parse", "HEAD"))
	done := journal.ItemEvidence{Status: "done", Evidence: "TestLimit"}
	first := journal.CompletionEvidence{Head: head, Items: map[string]journal.ItemEvidence{"criterion:1": done, "finding:1": done}}
	err := prs.RequireEvidence(ctx, run, ref, body, &first)
	if err == nil || !strings.Contains(err.Error(), "criterion:2") || !strings.Contains(err.Error(), "finding:2") || strings.Contains(err.Error(), "finding:1") {
		t.Fatalf("partial evidence: %v, want the second criterion and finding", err)
	}
	run.ID = "next-run"
	reopened, err := store.Open(filepath.Join(f.storeDir, "istari.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := reopened.Close(); err != nil {
			t.Error(err)
		}
	})
	cp := runner.NewCheckpoints(nil, journal.New(nil, reopened, nil), nil, "serialize")
	resumed := runner.NewPullRequests(cp, nil, nil, f.tickets)
	second := journal.CompletionEvidence{Head: head, Items: map[string]journal.ItemEvidence{"criterion:2": done, "finding:2": done}}
	for range 2 {
		if err := resumed.RequireEvidence(ctx, run, ref, body, &second); err != nil {
			t.Fatal(err)
		}
	}
	entries, err := j.Stored(ctx, ref)
	if err != nil || len(entries) != 3 || entries[2].Completion == nil || len(entries[2].Completion.Items) != 4 {
		t.Fatalf("journal entries %+v, error %v, want a review and two progress records", entries, err)
	}
	if err := resumed.RequireEvidence(ctx, run, ref, body+"- [ ] New criterion.\n", nil); err == nil {
		t.Fatal("changed criteria accepted old evidence")
	}
	gitIn(t, run.Dir, "commit", "--allow-empty", "-m", "change")
	if err := resumed.RequireEvidence(ctx, run, ref, body, &second); err == nil || !strings.Contains(err.Error(), "stale") {
		t.Fatalf("old submission: %v, want stale", err)
	}
	if err := resumed.RequireEvidence(ctx, run, ref, body, nil); err == nil {
		t.Fatal("new commit accepted stored evidence")
	}
}

func TestReviewerSeesTheLatestEvidenceForTheCandidate(t *testing.T) {
	t.Parallel()
	f, _, prs := prFixture(t, "")
	ref := ticketRef(t, f)
	head := strings.TrimSpace(gitIn(t, f.run.Dir, "rev-parse", "HEAD"))
	input := journal.CompletionEvidence{Head: head, Items: map[string]journal.ItemEvidence{"criterion:1": {Status: "done", Evidence: "TestBurst"}}}
	if err := prs.RequireEvidence(ctx, f.run, ref, "## Acceptance criteria\n- Limit bursts.", &input); err != nil {
		t.Fatal(err)
	}
	entries, err := journal.New(nil, f.store, nil).Stored(ctx, ref)
	if err != nil {
		t.Fatal(err)
	}
	brief := runner.Brief(runner.BriefInput{Role: "reviewer", Ref: f.run.Ticket, Journal: entries})
	if !strings.Contains(brief, head) || !strings.Contains(brief, "criterion:1 done") || !strings.Contains(brief, "TestBurst") {
		t.Fatalf("review brief lacks the completion evidence: %s", brief)
	}
}
