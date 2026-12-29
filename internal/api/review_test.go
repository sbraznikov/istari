package api_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/sbraznikov/istari/internal/api"
	"github.com/sbraznikov/istari/internal/core"
	"github.com/sbraznikov/istari/internal/harness"
	_ "github.com/sbraznikov/istari/internal/harness/codex"
	"github.com/sbraznikov/istari/internal/pipeline"
	"github.com/sbraznikov/istari/internal/runner"
	"github.com/sbraznikov/istari/internal/store"
	"github.com/sbraznikov/istari/internal/tickets"
	"github.com/sbraznikov/istari/internal/tickets/github"
	"github.com/sbraznikov/istari/internal/tickets/github/githubtest"
	"github.com/sbraznikov/istari/internal/tickets/journal"
	"github.com/sbraznikov/istari/internal/vcs"
)

func TestReviewSubmitReviewsTheRecordedCandidateWithoutAPullRequest(t *testing.T) {
	t.Parallel()
	f := newDirectReviewFixture(t)
	code, body := f.submit(t, candidateFinding)
	if code != http.StatusOK {
		t.Fatalf("review.submit = %d: %s, want 200", code, body)
	}
	var answer api.ReviewAnswer
	if err := json.Unmarshal([]byte(body), &answer); err != nil {
		t.Fatal(err)
	}
	if answer.Accepted != 1 || answer.Dropped != 0 {
		t.Fatalf("review.submit = %+v, want one accepted candidate finding", answer)
	}
	got := f.journalAPI(t)
	report, ok := journal.LatestReview(got.Entries)
	if !ok || report.Head != f.candidate.Candidate || report.Task != directTask("review") || len(report.Findings) != 1 {
		t.Fatalf("journal report = %+v, want candidate %s, review task and one finding", report, f.candidate.Candidate)
	}
	f.assertNoPR(t)
}

func TestDirectReviewChecksQuotesAgainstPermittedSourcesAtTheRecordedBase(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		axis     string
		kind     string
		source   string
		quote    string
		accepted int
	}{
		{"ticket", "spec", "missing", "ticket", "Candidate behavior is required.", 1},
		{"base spec", "spec", "wrong", "requirements.md", "base requirement", 1},
		{"main spec", "spec", "wrong", "requirements.md", "main requirement", 0},
		{"candidate spec", "spec", "wrong", "requirements.md", "candidate requirement", 0},
		{"base standard", "standards", "standard", "CODING_STANDARDS.md", "base standard", 1},
		{"main standard", "standards", "standard", "CODING_STANDARDS.md", "main standard", 0},
		{"candidate standard", "standards", "standard", "CODING_STANDARDS.md", "candidate standard", 0},
		{"base instructions", "standards", "smell", "instructions", "mysterious name: base baseline", 1},
		{"main instructions", "standards", "smell", "instructions", "mysterious name: main baseline", 0},
		{"candidate instructions", "standards", "smell", "instructions", "mysterious name: candidate baseline", 0},
		{"spec instructions", "spec", "wrong", "instructions", "mysterious name: base baseline", 0},
		{"standard ticket", "standards", "standard", "ticket", "Candidate behavior is required.", 0},
		{"nonstandard file", "standards", "standard", "requirements.md", "base requirement", 0},
		{"missing file", "spec", "wrong", "absent.md", "base requirement", 0},
		{"directory", "spec", "wrong", ".istari", "roles", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newDirectReviewFixture(t)
			finding := runner.Finding{Axis: tc.axis, Kind: tc.kind, Source: tc.source, Quote: tc.quote, File: "candidate.txt", Line: 1, Text: "Check the quoted requirement."}
			raw, err := json.Marshal(runner.ReviewResult{Standards: "Standards checked.", Spec: "Spec checked.", Findings: []runner.Finding{finding}})
			if err != nil {
				t.Fatal(err)
			}
			code, body := f.submit(t, string(raw))
			if code != http.StatusOK {
				t.Fatalf("review.submit = %d: %s, want 200", code, body)
			}
			var answer api.ReviewAnswer
			if err := json.Unmarshal([]byte(body), &answer); err != nil {
				t.Fatal(err)
			}
			if answer.Accepted != tc.accepted || answer.Dropped != 1-tc.accepted {
				t.Errorf("review.submit = %+v, want accepted %d", answer, tc.accepted)
			}
			latest, _ := journal.LatestReview(f.journalAPI(t).Entries)
			if tc.accepted == 0 && (len(latest.Dropped) != 1 || !strings.Contains(latest.Dropped[0], "dropped:")) {
				t.Errorf("discarded findings = %v, want finding and reason", latest.Dropped)
			}
		})
	}
}

const candidateFinding = `standards: No standards findings.
spec: One missing requirement.
findings:
  - axis: spec
    kind: missing
    file: candidate.txt
    line: 1
    source: ticket
    quote: Candidate behavior is required.
    text: The candidate omits the required behavior.
`

func TestDirectReviewAcceptsOnlyLocationsInTheCandidateDiff(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, file     string
		line, accepted int
	}{
		{"candidate line", "candidate.txt", 1, 1},
		{"context line", "context.txt", 2, 1},
		{"outside context", "context.txt", 1, 0},
		{"past end", "candidate.txt", 2, 0},
		{"unchanged file", "unchanged.txt", 1, 0},
		{"deleted file", "deleted.txt", 1, 0},
		{"source only", "source.txt", 1, 0},
		{"unknown file", "unknown.txt", 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newDirectReviewFixture(t)
			raw, err := json.Marshal(runner.ReviewResult{Standards: "Checked.", Spec: "Checked.", Findings: []runner.Finding{{Axis: "spec", Kind: "missing", File: tc.file, Line: tc.line, Source: "ticket", Quote: "Candidate behavior is required.", Text: "Missing behavior."}}})
			if err != nil {
				t.Fatal(err)
			}
			code, body := f.submit(t, string(raw))
			var answer api.ReviewAnswer
			if err := json.Unmarshal([]byte(body), &answer); err != nil || code != http.StatusOK {
				t.Fatalf("review.submit = %d: %s (%v)", code, body, err)
			}
			if answer.Accepted != tc.accepted || answer.Dropped != 1-tc.accepted {
				t.Errorf("review.submit = %+v, want accepted %d", answer, tc.accepted)
			}
		})
	}
}

func TestDirectReviewKeepsExactCandidatePathsWhenItChecksLocations(t *testing.T) {
	t.Parallel()
	for _, file := range []string{"two words.go", "имя.go", "tab\tname.go", "line\nname.go", " trailing .go "} {
		t.Run(file, func(t *testing.T) {
			t.Parallel()
			f := newDirectReviewFixture(t)
			for _, tc := range []struct{ line, accepted int }{{5, 1}, {1, 0}} {
				raw, err := json.Marshal(runner.ReviewResult{Standards: "Checked.", Spec: "Checked.", Findings: []runner.Finding{{Axis: "spec", Kind: "missing", File: file, Line: tc.line, Source: "ticket", Quote: "Candidate behavior is required.", Text: "Missing behavior."}}})
				if err != nil {
					t.Fatal(err)
				}
				code, body := f.submit(t, string(raw))
				var answer api.ReviewAnswer
				if err := json.Unmarshal([]byte(body), &answer); err != nil || code != http.StatusOK {
					t.Fatalf("review.submit = %d: %s (%v)", code, body, err)
				}
				if answer.Accepted != tc.accepted || answer.Dropped != 1-tc.accepted {
					t.Errorf("review.submit for %q:%d = %+v, want accepted %d", file, tc.line, answer, tc.accepted)
				}
			}
		})
	}
}

func TestDirectReviewRefusesAReportWhenItsPreparedIdentityChanges(t *testing.T) {
	t.Parallel()
	for _, change := range []string{"base", "candidate", "round", "missing identity"} {
		t.Run(change, func(t *testing.T) {
			t.Parallel()
			f := newDirectReviewFixture(t)
			if change == "missing identity" {
				rec, err := f.store.Get(context.Background(), "run", "review-run")
				if err != nil {
					t.Fatal(err)
				}
				var data map[string]any
				if err := json.Unmarshal(rec.Data, &data); err != nil {
					t.Fatal(err)
				}
				delete(data, "review_input")
				raw, err := json.Marshal(data)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := f.store.Append(context.Background(), store.Event{Type: "run.started", Actor: "system"}, store.Change{Kind: "run", ID: rec.ID, IfVersion: rec.Version, Data: raw}); err != nil {
					t.Fatal(err)
				}
			} else {
				candidate := f.candidate
				switch change {
				case "base":
					candidate.Base = f.git(t, f.dir, "rev-parse", "origin/main")
				case "candidate":
					candidate.Candidate = candidate.SourceHead
				case "round":
					candidate.Round = "different-implement"
				}
				if err := f.journal.Append(context.Background(), f.ref, journal.Entry{Kind: journal.Note, Actor: "system", Text: "Candidate changed", Candidate: &candidate}); err != nil {
					t.Fatal(err)
				}
			}
			code, body := f.submit(t, "standards: Clean.\nspec: Clean.\nfindings: []\n")
			if code == http.StatusOK {
				t.Fatalf("stale review.submit = %d: %s, want refusal", code, body)
			}
			if latest, ok := journal.LatestReview(f.journalAPI(t).Entries); ok {
				t.Errorf("stale review recorded = %+v, want no accepted report", latest)
			}
		})
	}
}

func TestReviewRepliesUseAcceptedFindingNumbersAndStableReferences(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		number   int
		reviewer bool
	}{
		{"first", 1, false}, {"second after discarded", 2, false},
		{"zero", 0, false}, {"negative", -1, false}, {"unknown", 3, false}, {"reviewer", 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newDirectReviewFixture(t)
			report := candidateFinding + `  - axis: spec
    kind: missing
    file: source.txt
    line: 1
    source: ticket
    quote: Candidate behavior is required.
    text: Discard this source-only finding.
  - axis: spec
    kind: wrong
    file: context.txt
    line: 5
    source: ticket
    quote: Candidate behavior is required.
    text: Second accepted finding.
`
			if code, body := f.submit(t, report); code != http.StatusOK {
				t.Fatalf("review.submit = %d: %s", code, body)
			}
			token, actor := "reply-token", "agent:implementer-2"
			if tc.reviewer {
				token, actor = "review-token", "agent:reviewer-1"
			} else {
				if err := runner.NewRuns(f.store, core.NewTasks(f.store, core.TaskOptions{}), nil).EndLeftRunning(context.Background(), "review ended"); err != nil {
					t.Fatal(err)
				}
				if err := core.NewTasks(f.store, core.TaskOptions{}).Complete(context.Background(), f.reviewLease); err != nil {
					t.Fatal(err)
				}
				f.addRun(t, "reply", "reply-implement", "implementer", "implementer-2", token, nil, nil)
			}
			code, body := f.call(t, "review.reply", token, api.ReviewReplyRequest{Actor: actor, Finding: tc.number, Text: "The full reply explains this finding.\nThe second line is retained."})
			valid := tc.number > 0 && tc.number < 3 && !tc.reviewer
			if !valid {
				if code == http.StatusOK {
					t.Fatalf("invalid reply = %d: %s, want refusal", code, body)
				}
				return
			}
			if code != http.StatusOK {
				t.Fatalf("review.reply = %d: %s, want 200", code, body)
			}
			entries := f.journalAPI(t).Entries
			latest, _ := journal.LatestReview(entries)
			reply := entries[len(entries)-1]
			if reply.Reply.ReportID != latest.ID || reply.Reply.FindingID != latest.Accepted[tc.number-1].ID || reply.Reply.Finding != tc.number || reply.Text != "The full reply explains this finding.\nThe second line is retained." {
				t.Errorf("reply = %+v, reference %+v, want stable reference to accepted finding %d and full text", reply, reply.Reply, tc.number)
			}
		})
	}
}

func TestDirectReviewFindingsRequireOneReworkRoundDespiteAReply(t *testing.T) {
	t.Parallel()
	f := newDirectReviewFixture(t)
	if code, body := f.submit(t, candidateFinding); code != http.StatusOK {
		t.Fatalf("review.submit = %d: %s", code, body)
	}
	f.finishReview(t)
	f.addRun(t, "reply", "reply-implement", "implementer", "implementer-2", "reply-token", nil, nil)
	if code, body := f.call(t, "review.reply", "reply-token", api.ReviewReplyRequest{Actor: "agent:implementer-2", Finding: 1, Text: "This explanation does not authorize delivery."}); code != http.StatusOK {
		t.Fatalf("review.reply = %d: %s", code, body)
	}
	f.step(t)
	f.assertState(t, core.TicketInProgress)
	all, err := f.srv.Tasks().List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, task := range all {
		if pipeline.StageOf(task) == "implement" && pipeline.RoundOf(task) == 2 {
			count++
		}
	}
	if count != 1 {
		t.Errorf("rework tasks = %d, want one", count)
	}
	f.step(t)
	after, err := f.srv.Tasks().List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(after) != len(all) {
		t.Errorf("tasks after another step = %d, want %d", len(after), len(all))
	}
	f.assertNoPR(t)
}

func TestACleanDirectReviewAdvancesAfterVerificationWithoutAPullRequest(t *testing.T) {
	t.Parallel()
	f := newDirectReviewFixture(t)
	if code, body := f.submit(t, "standards: Clean.\nspec: Clean.\nfindings: []\n"); code != http.StatusOK {
		t.Fatalf("review.submit = %d: %s", code, body)
	}
	f.finishReview(t)
	f.step(t)
	f.assertState(t, core.TicketAwaitingApproval)
	f.step(t)
	f.assertState(t, core.TicketAwaitingApproval)
	transitions, err := f.store.Read(context.Background(), "", store.Filter{Ticket: ticketRef, TypePrefix: core.EventTicketTransitioned}, 0)
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, event := range transitions {
		if strings.Contains(string(event.Payload), "review_passed") {
			count++
		}
	}
	if count != 1 {
		t.Errorf("review_passed transitions = %d, want one", count)
	}
	f.assertNoPR(t)
	if target := f.git(t, f.dir, "rev-parse", "origin/dev"); target != f.candidate.Base {
		t.Errorf("target = %s, want unchanged base %s", target, f.candidate.Base)
	}
}

func TestDirectReviewCannotConsumeAnObsoleteOrIncompleteReport(t *testing.T) {
	t.Parallel()
	for _, state := range []string{"in_review", "awaiting_approval"} {
		t.Run(state, func(t *testing.T) {
			t.Parallel()
			for _, change := range []string{"base", "candidate", "round", "missing identity", "findings"} {
				t.Run(change, func(t *testing.T) {
					t.Parallel()
					f := newDirectReviewFixture(t)
					if code, body := f.submit(t, "standards: Clean.\nspec: Clean.\nfindings: []\n"); code != http.StatusOK {
						t.Fatalf("review.submit = %d: %s", code, body)
					}
					if state == "awaiting_approval" {
						f.finishReview(t)
						f.step(t)
						f.assertState(t, core.TicketAwaitingApproval)
					}
					if change == "missing identity" || change == "findings" {
						latest, _ := journal.LatestReview(f.journalAPI(t).Entries)
						if change == "missing identity" {
							latest.CandidateIdentity = journal.CandidateIdentity{}
						} else {
							latest.Findings = []string{"A finding still blocks delivery."}
							latest.Verdict = "changes_requested"
						}
						if err := f.journal.Append(context.Background(), f.ref, journal.Entry{Kind: journal.Review, Actor: "agent:reviewer-1", Review: &latest}); err != nil {
							t.Fatal(err)
						}
					} else {
						candidate := f.candidate
						switch change {
						case "base":
							candidate.Base = f.git(t, f.dir, "rev-parse", "origin/main")
						case "candidate":
							candidate.Candidate = candidate.SourceHead
						case "round":
							candidate.Round = "other-implement"
						}
						if err := f.journal.Append(context.Background(), f.ref, journal.Entry{Kind: journal.Note, Actor: "system", Text: "Candidate changed", Candidate: &candidate}); err != nil {
							t.Fatal(err)
						}
					}
					if state == "in_review" {
						code, body := f.call(t, "run.complete", "review-token", api.RunCompleteRequest{Actor: "agent:reviewer-1"})
						if change != "findings" && (code != http.StatusConflict || !strings.Contains(body, "current candidate")) {
							t.Errorf("obsolete completion = %d: %s, want invalid_state with guidance to review the current candidate", code, body)
						}
						if err := runner.NewRuns(f.store, f.srv.Tasks(), nil).EndLeftRunning(context.Background(), "review ended"); err != nil {
							t.Fatal(err)
						}
						if err := f.srv.Tasks().Complete(context.Background(), f.reviewLease); err != nil {
							t.Fatal(err)
						}
					}
					f.step(t)
					f.assertState(t, core.TicketInProgress)
					if len(f.journalAPI(t).Entries) < 2 {
						t.Error("journal lost stale report history")
					}
					f.assertNoPR(t)
				})
			}
		})
	}
}

func TestARebuiltDirectCandidateGetsACompleteReviewerBriefEvenInAConflictRound(t *testing.T) {
	// Not parallel: sets PATH to the test's Codex binary.
	f := newDirectReviewFixture(t)
	if err := runner.NewRuns(f.store, f.srv.Tasks(), nil).EndLeftRunning(context.Background(), "previous review ended"); err != nil {
		t.Fatal(err)
	}
	if err := f.srv.Tasks().Complete(context.Background(), f.reviewLease); err != nil {
		t.Fatal(err)
	}
	implement := strings.Replace(directTask("implement"), "_r1_", "_r2c_", 1)
	verify := strings.Replace(directTask("verify"), "_r1_", "_r2c_", 1)
	review := strings.Replace(directTask("review"), "_r1_", "_r2c_", 1)
	f.completeTask(t, implement, "implementer", []string{directTask("implement")})
	f.completeTask(t, verify, "ci", []string{implement})
	if _, err := f.srv.Tasks().Create(context.Background(), "system", core.NewTask{ID: review, Ticket: ticketRef, Role: "reviewer", Needs: []string{implement, verify}}); err != nil {
		t.Fatal(err)
	}
	f.candidate.Candidate = f.git(t, f.dir, "commit-tree", f.git(t, f.dir, "rev-parse", f.candidate.Candidate+"^{tree}"), "-p", f.candidate.Base, "-m", "rebuilt candidate")
	f.candidate.Round = implement
	for _, entry := range []journal.Entry{
		{Kind: journal.Plan, Actor: "agent:planner-1", Plan: &journal.PlanEntry{Summary: "Review all candidate files", Slices: []string{"Review the candidate."}, Zone: []string{"context.txt"}}},
		{Kind: journal.Note, Actor: "system", Text: "Rebuilt candidate", Candidate: &f.candidate},
	} {
		if err := f.journal.Append(context.Background(), f.ref, entry); err != nil {
			t.Fatal(err)
		}
	}
	f.step(t)
	brief, instructions, run := f.captureReviewer(t)
	for _, want := range []string{f.candidate.Base, f.candidate.Candidate, implement, "candidate.txt", "context.txt", "deleted.txt", "requirements.md", "CODING_STANDARDS.md", ".istari/roles/reviewer.md", "outside the plan's zone", "base-check", "two words.go", "имя.go", "tab\tname.go", "line\nname.go", " trailing .go "} {
		if !strings.Contains(brief, want) {
			t.Errorf("reviewer brief misses %q:\n%s", want, brief)
		}
	}
	if strings.Contains(brief, "Review only the conflict resolution") || strings.Contains(instructions, "main baseline") || !strings.Contains(instructions, "base baseline") {
		t.Errorf("reviewer instructions = %s, want complete review with base instructions", instructions)
	}
	if run.ReviewInput == nil || run.ReviewInput.Base != f.candidate.Base || run.ReviewInput.Candidate != f.candidate.Candidate || run.ReviewInput.Round != implement || run.Task != review {
		t.Errorf("durable review input = %+v, want rebuilt candidate and task %s", run, review)
	}
}

func TestTheReviewerKeepsAllLatestFindingsAndRepliesAfterLongJournalRecovery(t *testing.T) {
	// Not parallel: sets PATH to the test's Codex binary.
	f := newDirectReviewFixture(t)
	report := candidateFinding + `  - axis: spec
    kind: wrong
    file: context.txt
    line: 5
    source: ticket
    quote: Candidate behavior is required.
    text: The second accepted finding remains complete.
`
	if code, body := f.submit(t, report); code != http.StatusOK {
		t.Fatalf("review.submit = %d: %s", code, body)
	}
	f.finishReview(t)
	f.addRun(t, "reply", "reply-implement", "implementer", "implementer-2", "reply-token", nil, nil)
	for number, text := range []string{"First reply with all details.\nSecond line of the first reply.", "Second reply with different details."} {
		if code, body := f.call(t, "review.reply", "reply-token", api.ReviewReplyRequest{Actor: "agent:implementer-2", Finding: number + 1, Text: text}); code != http.StatusOK {
			t.Fatalf("review.reply = %d: %s", code, body)
		}
	}
	for range 20 {
		if err := f.journal.Append(context.Background(), f.ref, journal.Entry{Kind: journal.Comment, Actor: "human:alex", Text: strings.Repeat("Older journal detail. ", 1000)}); err != nil {
			t.Fatal(err)
		}
	}
	latest, _ := journal.LatestReview(f.journalAPI(t).Entries)
	f.restoreJournal(t)
	implement := strings.Replace(directTask("implement"), "_r1_", "_r2_", 1)
	verify := strings.Replace(directTask("verify"), "_r1_", "_r2_", 1)
	review := strings.Replace(directTask("review"), "_r1_", "_r2_", 1)
	f.completeTask(t, implement, "implementer", []string{directTask("implement")})
	f.completeTask(t, verify, "ci", []string{implement})
	if _, err := f.srv.Tasks().Create(context.Background(), "system", core.NewTask{ID: review, Ticket: ticketRef, Role: "reviewer", Needs: []string{implement, verify}}); err != nil {
		t.Fatal(err)
	}
	f.candidate.Round = implement
	if err := f.journal.Append(context.Background(), f.ref, journal.Entry{Kind: journal.Note, Actor: "system", Text: "Next candidate round", Candidate: &f.candidate}); err != nil {
		t.Fatal(err)
	}
	f.step(t)
	brief, _, _ := f.captureReviewer(t)
	for _, want := range []string{latest.ID, latest.Accepted[0].ID, latest.Accepted[1].ID, "candidate.txt:1", "context.txt:5", "Candidate behavior is required.", "The candidate omits the required behavior.", "The second accepted finding remains complete.", "First reply with all details.", "Second line of the first reply.", "Second reply with different details."} {
		if !strings.Contains(brief, want) {
			t.Errorf("reviewer brief misses %q after recovery", want)
		}
	}
	first, second := strings.Index(brief, "**Finding 1**"), strings.Index(brief, "**Finding 2**")
	if first < 0 || second < first || !strings.Contains(brief[first:second], "First reply with all details.") || strings.Contains(brief[first:second], "Second reply with different details.") {
		t.Error("reviewer brief did not put each reply beside its finding")
	}
	state := f.journalAPI(t).WorkState
	if len(state.Findings) != 2 || state.Verdict != "changes_requested" {
		t.Errorf("work state = %+v, want both findings and changes_requested", state)
	}
}

func TestPullRequestReviewStillValidatesTheTrackedHeadAndPublishesItsReport(t *testing.T) {
	t.Parallel()
	for _, stale := range []bool{false, true} {
		name := "current head"
		if stale {
			name = "stale head"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newDirectReviewFixture(t, "pull_request")
			client := vcs.NewClient(f.gh.URL, vcs.StaticToken(f.gh.Token))
			pr, err := client.OpenPullRequest(context.Background(), vcs.NewPullRequest{Repo: "acme/web", Ticket: ticketRef, Head: f.candidate.SourceBranch, Base: "main", Title: "Review candidate"})
			if err != nil {
				t.Fatal(err)
			}
			f.gh.SetHeadSHA(pr.Number, f.candidate.SourceHead)
			watch := vcs.NewWatcher(client, f.store, vcs.WatcherOptions{})
			if err := watch.Track(context.Background(), ticketRef, "acme/web", pr); err != nil {
				t.Fatal(err)
			}
			if err := watch.Pushed(context.Background(), ticketRef, f.candidate.SourceHead); err != nil {
				t.Fatal(err)
			}
			if stale {
				f.gh.SetHeadSHA(pr.Number, f.candidate.Candidate)
			}
			code, body := f.submit(t, strings.Replace(candidateFinding, "candidate.txt", "source.txt", 1))
			if stale {
				if code == http.StatusOK || len(f.gh.Issue(pr.Number).Reviews) != 0 {
					t.Fatalf("stale PR review = %d: %s, want refusal without publication", code, body)
				}
				if _, ok := journal.LatestReview(f.journalAPI(t).Entries); ok {
					t.Error("stale PR report was recorded")
				}
				return
			}
			if code != http.StatusOK {
				t.Fatalf("PR review.submit = %d: %s, want 200", code, body)
			}
			published := f.gh.Issue(pr.Number).Reviews
			if len(published) != 1 || !strings.Contains(published[0].Body, "## Standards") || !strings.Contains(published[0].Body, "## Spec") || !strings.Contains(published[0].Body, "source.txt:1") {
				t.Errorf("published PR reviews = %+v, want both axes and the source finding", published)
			}
			latest, ok := journal.LatestReview(f.journalAPI(t).Entries)
			if !ok || latest.Head != f.candidate.SourceHead || latest.Task != directTask("review") || latest.Candidate != "" || len(latest.Findings) != 1 {
				t.Errorf("PR journal report = %+v, want tracked source head and one finding", latest)
			}
		})
	}
}

func TestANewReviewRoundCannotReuseAnAncestorImplementCandidate(t *testing.T) {
	t.Parallel()
	f := newDirectReviewFixture(t)
	if err := runner.NewRuns(f.store, f.srv.Tasks(), nil).EndLeftRunning(context.Background(), "previous review ended"); err != nil {
		t.Fatal(err)
	}
	if err := f.srv.Tasks().Complete(context.Background(), f.reviewLease); err != nil {
		t.Fatal(err)
	}
	implement := strings.Replace(directTask("implement"), "_r1_", "_r2_", 1)
	review := strings.Replace(directTask("review"), "_r1_", "_r2_", 1)
	f.completeTask(t, implement, "implementer", []string{directTask("implement")})
	f.addRun(t, "new-review", review, "reviewer", "reviewer-2", "new-token", []string{implement}, &journal.CandidateIdentity{Base: f.candidate.Base, Candidate: f.candidate.Candidate, Round: f.candidate.Round})
	code, body := f.call(t, "review.submit", "new-token", api.ReviewSubmitRequest{Actor: "agent:reviewer-2", Report: "standards: Clean.\nspec: Clean.\nfindings: []\n"})
	if code == http.StatusOK {
		t.Fatalf("ancestor candidate report = %d: %s, want refusal for the current implement round", code, body)
	}
}

func TestACleanDirectReportDoesNotReplaceVerification(t *testing.T) {
	t.Parallel()
	f := newDirectReviewFixture(t)
	if err := runner.NewRuns(f.store, f.srv.Tasks(), nil).EndLeftRunning(context.Background(), "previous review ended"); err != nil {
		t.Fatal(err)
	}
	if err := f.srv.Tasks().Complete(context.Background(), f.reviewLease); err != nil {
		t.Fatal(err)
	}
	implement := strings.Replace(directTask("implement"), "_r1_", "_r2_", 1)
	verify := strings.Replace(directTask("verify"), "_r1_", "_r2_", 1)
	review := strings.Replace(directTask("review"), "_r1_", "_r2_", 1)
	f.completeTask(t, implement, "implementer", []string{directTask("implement")})
	if _, err := f.srv.Tasks().Create(context.Background(), "system", core.NewTask{ID: verify, Ticket: ticketRef, Role: "ci", Needs: []string{implement}}); err != nil {
		t.Fatal(err)
	}
	f.candidate.Round = implement
	if err := f.journal.Append(context.Background(), f.ref, journal.Entry{Kind: journal.Note, Actor: "system", Text: "Current candidate", Candidate: &f.candidate}); err != nil {
		t.Fatal(err)
	}
	lease := f.addRun(t, "new-review", review, "reviewer", "reviewer-2", "new-token", []string{implement}, &journal.CandidateIdentity{Base: f.candidate.Base, Candidate: f.candidate.Candidate, Round: implement})
	if code, body := f.call(t, "review.submit", "new-token", api.ReviewSubmitRequest{Actor: "agent:reviewer-2", Report: "standards: Clean.\nspec: Clean.\nfindings: []\n"}); code != http.StatusOK {
		t.Fatalf("review.submit = %d: %s", code, body)
	}
	if code, body := f.call(t, "run.complete", "new-token", api.RunCompleteRequest{Actor: "agent:reviewer-2"}); code != http.StatusOK {
		t.Fatalf("review completion = %d: %s", code, body)
	}
	if err := runner.NewRuns(f.store, f.srv.Tasks(), nil).EndLeftRunning(context.Background(), "review ended"); err != nil {
		t.Fatal(err)
	}
	if err := f.srv.Tasks().Complete(context.Background(), lease); err != nil {
		t.Fatal(err)
	}
	f.step(t)
	f.assertState(t, core.TicketInReview)
	f.assertNoPR(t)
}

func (f *directReviewFixture) restoreJournal(t *testing.T) {
	t.Helper()
	f.git(t, f.dir, "push", "origin", f.candidate.SourceBranch)
	f.git(t, f.dir, "push", "origin", f.candidate.Candidate+":refs/heads/istari/candidate/recovery")
	f.srv.Close()
	f.store = withRuns(t)
	f.journal = journal.New(f.tracker, f.store, nil)
	if err := f.journal.Restore(context.Background(), f.ref); err != nil {
		t.Fatal(err)
	}
	f.wsOpts.DataDir = t.TempDir()
	f.srv = api.NewServer(f.store, api.ServerOptions{Tracker: f.tracker, Workspaces: f.wsOpts, Stepped: true, Repos: []tickets.SyncRepo{{Repo: "acme/web", Project: "web"}}})
	t.Cleanup(f.srv.Close)
	if _, err := f.srv.Tickets().Recover(context.Background(), "system", core.NewTicket{Ref: ticketRef, Title: "Review candidate"}, core.TicketInReview, ""); err != nil {
		t.Fatal(err)
	}
	tk, err := f.srv.Tickets().SelectDelivery(context.Background(), "system", ticketRef, core.DeliverySettings{Mode: "direct", TargetBranch: "dev", TargetCITimeout: 30 * time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	ws, err := runner.NewWorkspaces(f.store, f.wsOpts).Ensure(context.Background(), tk)
	if err != nil {
		t.Fatal(err)
	}
	f.dir = ws.Dir
	f.completeTask(t, directTask("implement"), "implementer", nil)
	f.completeTask(t, directTask("verify"), "ci", []string{directTask("implement")})
	f.completeTask(t, directTask("review"), "reviewer", []string{directTask("implement"), directTask("verify")})
}

func (f *directReviewFixture) completeTask(t *testing.T, id, role string, needs []string) {
	t.Helper()
	if _, err := f.srv.Tasks().Create(context.Background(), "system", core.NewTask{ID: id, Ticket: ticketRef, Role: role, Needs: needs}); err != nil {
		t.Fatal(err)
	}
	lease, err := f.srv.Tasks().Claim(context.Background(), "system", id)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.srv.Tasks().Complete(context.Background(), lease); err != nil {
		t.Fatal(err)
	}
}

func (f *directReviewFixture) captureReviewer(t *testing.T) (string, string, runner.Run) {
	t.Helper()
	dir := t.TempDir()
	briefPath, argsPath, ready := filepath.Join(dir, "brief"), filepath.Join(dir, "args"), filepath.Join(dir, "ready")
	pipe := filepath.Join(dir, "stop")
	if err := syscall.Mkfifo(pipe, 0o600); err != nil {
		t.Fatal(err)
	}
	keepOpen, err := os.OpenFile(pipe, os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := keepOpen.Close(); err != nil {
			t.Error(err)
		}
	})
	quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'" }
	script := "#!/bin/sh\ncat > " + quote(briefPath) + "\nprintf '%s\\n' \"$@\" > " + quote(argsPath) + "\nprintf '%s\\n' '{\"type\":\"thread.started\",\"thread_id\":\"review\"}'\nprintf ready > " + quote(ready) + "\nread -r stop < " + quote(pipe) + "\n"
	if err := os.WriteFile(filepath.Join(dir, "codex"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CODEX_HOME", t.TempDir())
	f.srv.Close()
	f.srv = api.NewServer(f.store, api.ServerOptions{Tracker: f.tracker, Workspaces: f.wsOpts, Stepped: true, Repos: []tickets.SyncRepo{{Repo: "acme/web", Project: "web"}}, Runner: runner.RunnerOptions{DataDir: t.TempDir(), Poll: time.Millisecond, Slots: []runner.Slot{{Profile: "reviewer-2", Role: "reviewer", Harness: harness.Profile{Harness: "codex"}}}}})
	t.Cleanup(f.srv.Close)
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Go(func() { f.srv.Runner().Run(ctx) })
	t.Cleanup(func() { cancel(); wg.Wait() })
	deadline := time.NewTimer(30 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		if _, err := os.Stat(ready); err == nil {
			break
		}
		select {
		case <-deadline.C:
			t.Fatal("reviewer harness did not receive its input in 30 seconds")
		case <-tick.C:
		}
	}
	cancel()
	wg.Wait()
	brief, err := os.ReadFile(briefPath)
	if err != nil {
		t.Fatal(err)
	}
	args, err := os.ReadFile(argsPath)
	if err != nil {
		t.Fatal(err)
	}
	runs, err := f.srv.Runner().Runs().List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, run := range runs {
		if run.Profile == "reviewer-2" {
			return string(brief), string(args), run
		}
	}
	t.Fatal("captured reviewer run is not in the store")
	return "", "", runner.Run{}
}

func (f *directReviewFixture) finishReview(t *testing.T) {
	t.Helper()
	if code, body := f.call(t, "run.complete", "review-token", api.RunCompleteRequest{Actor: "agent:reviewer-1"}); code != http.StatusOK {
		t.Fatalf("review completion = %d: %s, want 200", code, body)
	}
	if err := runner.NewRuns(f.store, f.srv.Tasks(), nil).EndLeftRunning(context.Background(), "review ended"); err != nil {
		t.Fatal(err)
	}
	if err := f.srv.Tasks().Complete(context.Background(), f.reviewLease); err != nil {
		t.Fatal(err)
	}
}

func (f *directReviewFixture) step(t *testing.T) {
	t.Helper()
	if err := f.srv.Step(context.Background(), api.LoopPipeline); err != nil {
		t.Fatal(err)
	}
}

func (f *directReviewFixture) assertState(t *testing.T, want core.TicketState) {
	t.Helper()
	tk, err := f.srv.Tickets().Get(context.Background(), ticketRef)
	if err != nil {
		t.Fatal(err)
	}
	if tk.State != want || tk.Hold != "" {
		t.Fatalf("ticket = %s, hold %s, want %s without a hold", tk.State, tk.Hold, want)
	}
}

func (f *directReviewFixture) assertNoPR(t *testing.T) {
	t.Helper()
	for _, request := range f.gh.Counted() {
		if strings.Contains(request, "/pulls") {
			t.Errorf("direct review called the PR API: %s", request)
		}
	}
}

func (f *directReviewFixture) addRun(t *testing.T, id, task, role, profile, token string, needs []string, input *journal.CandidateIdentity) core.Lease {
	t.Helper()
	ctx := context.Background()
	tasks := core.NewTasks(f.store, core.TaskOptions{})
	if _, err := tasks.Get(ctx, task); err != nil {
		if _, err := tasks.Create(ctx, "system", core.NewTask{ID: task, Ticket: ticketRef, Role: role, Needs: needs}); err != nil {
			t.Fatal(err)
		}
	}
	lease, err := tasks.Claim(ctx, "agent:"+profile, task)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(runner.Run{ID: id, Task: task, Ticket: ticketRef, Role: role, Profile: profile, Dir: f.dir, State: runner.RunRunning, Started: time.Now(), ReviewInput: input})
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(token))
	ref, err := json.Marshal(map[string]string{"run": id})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.Append(ctx, store.Event{Type: "run.started", Actor: "system"}, store.Change{Kind: "run", ID: id, Data: raw}, store.Change{Kind: "run_token", ID: hex.EncodeToString(sum[:]), Data: ref}); err != nil {
		t.Fatal(err)
	}
	return lease
}

func (f *directReviewFixture) call(t *testing.T, operation, token string, value any) (int, string) {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/"+operation, strings.NewReader(string(raw)))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	f.srv.ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

type directReviewFixture struct {
	srv       *api.Server
	store     store.Store
	journal   *journal.Journal
	tracker   *github.Provider
	gh        *githubtest.Server
	ref       tickets.Ref
	dir       string
	root      string
	candidate journal.CandidateEntry

	reviewLease core.Lease
	wsOpts      runner.WorkspaceOptions
}

func newDirectReviewFixture(t *testing.T, modes ...string) *directReviewFixture {
	return newTargetReviewFixture(t, "dev", false, modes...)
}
func newTargetReviewFixture(t *testing.T, target string, submit bool, modes ...string) *directReviewFixture {
	t.Helper()
	ctx := context.Background()
	f := &directReviewFixture{store: withRuns(t), root: t.TempDir()}
	remote, seed := filepath.Join(f.root, "remote.git"), filepath.Join(f.root, "seed")
	f.git(t, f.root, "init", "--bare", "-b", "main", remote)
	f.git(t, f.root, "clone", remote, seed)
	f.dir = seed
	f.sources(t, "main")
	f.write(t, "unchanged.txt", "unchanged\n")
	f.write(t, "deleted.txt", "deleted by the candidate\n")
	f.write(t, "context.txt", "one\ntwo\nthree\nfour\nfive\nsix\nseven\neight\nnine\n")
	for _, file := range []string{"two words.go", "имя.go", "tab\tname.go", "line\nname.go", " trailing .go "} {
		f.write(t, file, "one\ntwo\nthree\nfour\nfive\nsix\nseven\neight\nnine\n")
	}
	f.git(t, seed, "add", ".")
	f.git(t, seed, "commit", "-m", "main")
	f.git(t, seed, "push", "origin", "main")
	f.git(t, seed, "checkout", "-b", "dev")
	f.sources(t, "base")
	f.git(t, seed, "add", ".")
	f.git(t, seed, "commit", "-m", "base")
	f.git(t, seed, "push", "origin", "HEAD:dev")
	gh := githubtest.New(t)
	f.gh = gh
	state := core.TicketInReview
	if submit {
		state = core.TicketInProgress
		gh.Seed("Review candidate", checkedSplitBody, "alex", "istari:in_progress")
	} else {
		gh.Seed("Review candidate", "Candidate behavior is required.", "alex", "istari:in_review")
	}
	gh.SetFile(".istari/pipeline.toml", "[delivery]\nmode = \"direct\"\ntarget_branch = \""+target+"\"\n[merge]\nmode = \"after_approval\"\n")
	tracker := github.New(github.Options{BaseURL: gh.URL, Token: gh.Token})
	f.tracker = tracker
	tks := core.NewTickets(f.store, core.TicketOptions{})
	tk, err := tks.Recover(ctx, "system", core.NewTicket{Ref: ticketRef, Title: "Review candidate"}, state, "")
	if err != nil {
		t.Fatal(err)
	}
	settings := core.DeliverySettings{Mode: "direct", TargetBranch: target, TargetCITimeout: 30 * time.Minute}
	if len(modes) > 0 {
		settings = core.DeliverySettings{Mode: modes[0], TargetCITimeout: 30 * time.Minute}
	}
	tk, err = tks.SelectDelivery(ctx, "system", tk.Ref, settings)
	if err != nil {
		t.Fatal(err)
	}
	opts := runner.WorkspaceOptions{DataDir: t.TempDir(), Remote: func(string) string { return remote }}
	f.wsOpts = opts
	ws, err := runner.NewWorkspaces(f.store, opts).Ensure(ctx, tk)
	if err != nil {
		t.Fatal(err)
	}
	f.dir = ws.Dir
	if submit {
		f.ref, err = tickets.ParseRef(ticketRef)
		if err != nil {
			t.Fatal(err)
		}
		f.journal = journal.New(tracker, f.store, nil)
		f.srv = api.NewServer(f.store, api.ServerOptions{Tracker: tracker, VCS: vcs.NewClient(gh.URL, vcs.StaticToken(gh.Token)), Workspaces: opts, Stepped: true, Repos: []tickets.SyncRepo{{Repo: "acme/web", Project: "web"}}})
		t.Cleanup(f.srv.Close)
		if tk.Delivery.Mode == "direct" {
			f.submitImplementation(t)
		}
		return f
	}
	base := f.git(t, f.dir, "rev-parse", "HEAD")
	f.sources(t, "candidate")
	if err := os.Remove(filepath.Join(f.dir, "deleted.txt")); err != nil {
		t.Fatal(err)
	}
	f.write(t, "context.txt", "one\ntwo\nthree\nfour\nchanged\nsix\nseven\neight\nnine\n")
	for _, file := range []string{"two words.go", "имя.go", "tab\tname.go", "line\nname.go", " trailing .go "} {
		f.write(t, file, "one\ntwo\nthree\nfour\nchanged\nsix\nseven\neight\nnine\n")
	}
	f.write(t, "candidate.txt", "candidate change\n")
	f.git(t, f.dir, "add", ".")
	f.git(t, f.dir, "commit", "-m", "candidate")
	candidate := f.git(t, f.dir, "rev-parse", "HEAD")
	f.git(t, f.dir, "reset", "--hard", base)
	f.write(t, "source.txt", "source change\n")
	f.git(t, f.dir, "add", ".")
	f.git(t, f.dir, "commit", "-m", "source")
	f.candidate = journal.CandidateEntry{Mode: "direct", Target: target, Base: base, Candidate: candidate, SourceBranch: ws.Branch, SourceHead: f.git(t, f.dir, "rev-parse", "HEAD"), Round: directTask("implement")}
	f.ref, err = tickets.ParseRef(ticketRef)
	if err != nil {
		t.Fatal(err)
	}
	f.journal = journal.New(tracker, f.store, nil)
	if err := f.journal.Append(ctx, f.ref, journal.Entry{Kind: journal.Note, Actor: "system", Text: "Candidate submitted", Candidate: &f.candidate}); err != nil {
		t.Fatal(err)
	}
	tasks := core.NewTasks(f.store, core.TaskOptions{})
	if _, err := tasks.Create(ctx, "system", core.NewTask{ID: directTask("implement"), Ticket: ticketRef, Role: "implementer"}); err != nil {
		t.Fatal(err)
	}
	lease, err := tasks.Claim(ctx, "agent:implementer-1", directTask("implement"))
	if err != nil {
		t.Fatal(err)
	}
	if err := tasks.Complete(ctx, lease); err != nil {
		t.Fatal(err)
	}
	if _, err := tasks.Create(ctx, "system", core.NewTask{ID: directTask("verify"), Ticket: ticketRef, Role: "ci", Needs: []string{directTask("implement")}}); err != nil {
		t.Fatal(err)
	}
	verified, err := tasks.Claim(ctx, "system", directTask("verify"))
	if err != nil {
		t.Fatal(err)
	}
	if err := tasks.Complete(ctx, verified); err != nil {
		t.Fatal(err)
	}
	if _, err := tasks.Create(ctx, "system", core.NewTask{ID: directTask("review"), Ticket: ticketRef, Role: "reviewer", Needs: []string{directTask("implement"), directTask("verify")}}); err != nil {
		t.Fatal(err)
	}
	f.reviewLease, err = tasks.Claim(ctx, "agent:reviewer-1", directTask("review"))
	if err != nil {
		t.Fatal(err)
	}
	run := runner.Run{ID: "review-run", Task: directTask("review"), Ticket: ticketRef, Role: "reviewer", Profile: "reviewer-1", Dir: f.dir, State: runner.RunRunning, Started: time.Now(), ReviewInput: &journal.CandidateIdentity{Base: base, Candidate: candidate, Round: directTask("implement")}}
	raw, err := json.Marshal(run)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte("review-token"))
	if _, err := f.store.Append(ctx, store.Event{Type: "run.started", Actor: "system"}, store.Change{Kind: "run", ID: run.ID, Data: raw}, store.Change{Kind: "run_token", ID: hex.EncodeToString(sum[:]), Data: json.RawMessage(`{"run":"review-run"}`)}); err != nil {
		t.Fatal(err)
	}
	f.srv = api.NewServer(f.store, api.ServerOptions{Tracker: tracker, VCS: vcs.NewClient(gh.URL, vcs.StaticToken(gh.Token)), Workspaces: opts, Stepped: true, Repos: []tickets.SyncRepo{{Repo: "acme/web", Project: "web"}}})
	t.Cleanup(f.srv.Close)
	return f
}

func directTask(stage string) string {
	sum := sha256.Sum256([]byte(ticketRef))
	return "s_" + hex.EncodeToString(sum[:])[:10] + "_r1_" + stage
}

func (f *directReviewFixture) git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=test", "-c", "user.email=test@example.com", "-C", dir}, args...)...)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + f.root, "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1"}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (f *directReviewFixture) write(t *testing.T, name, text string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(f.dir, name), []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

func (f *directReviewFixture) sources(t *testing.T, version string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(f.dir, ".istari", "roles"), 0o755); err != nil {
		t.Fatal(err)
	}
	f.write(t, "CODING_STANDARDS.md", version+" standard\n")
	f.write(t, "requirements.md", version+" requirement\n")
	f.write(t, ".istari/roles/reviewer.md", "mysterious name: "+version+" baseline\n")
	f.write(t, ".istari/pipeline.toml", "[checks."+version+"]\nrun = \"echo "+version+"-check\"\nat = [\"pr\"]\n")
}

func (f *directReviewFixture) submit(t *testing.T, report string) (int, string) {
	t.Helper()
	raw, err := json.Marshal(api.ReviewSubmitRequest{Actor: "agent:reviewer-1", Report: report})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/review.submit", strings.NewReader(string(raw)))
	req.Header.Set("Authorization", "Bearer review-token")
	rec := httptest.NewRecorder()
	f.srv.ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

func (f *directReviewFixture) journalAPI(t *testing.T) api.TicketJournal {
	t.Helper()
	code, body := post(t, f.srv, "ticket.journal", `{"ref":"gh:acme/web#1"}`)
	if code != http.StatusOK {
		t.Fatalf("ticket.journal = %d: %s", code, body)
	}
	var got api.TicketJournal
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatal(err)
	}
	return got
}
