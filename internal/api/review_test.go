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
	"testing"
	"time"

	"github.com/sbraznikov/istari/internal/api"
	"github.com/sbraznikov/istari/internal/core"
	"github.com/sbraznikov/istari/internal/runner"
	"github.com/sbraznikov/istari/internal/store"
	"github.com/sbraznikov/istari/internal/tickets"
	"github.com/sbraznikov/istari/internal/tickets/github"
	"github.com/sbraznikov/istari/internal/tickets/github/githubtest"
	"github.com/sbraznikov/istari/internal/tickets/journal"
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
	if !ok || report.Head != f.candidate.Candidate || report.Task != "review" || len(report.Findings) != 1 {
		t.Fatalf("journal report = %+v, want candidate %s, review task and one finding", report, f.candidate.Candidate)
	}
}

func TestDirectReviewChecksQuotesAgainstPermittedSourcesAtTheRecordedBase(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, axis, kind, source, quote string
		accepted                      int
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
		name, file string
		line, accepted int
	}{
		{"candidate line", "candidate.txt", 1, 1},
		{"context line", "context.txt", 2, 1},
		{"outside context", "context.txt", 1, 0},
		{"past end", "candidate.txt", 2, 0},
		{"unchanged file", "unchanged.txt", 1, 0},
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

type directReviewFixture struct {
	srv       *api.Server
	store     store.Store
	journal   *journal.Journal
	ref       tickets.Ref
	dir       string
	root      string
	candidate journal.CandidateEntry
}

func newDirectReviewFixture(t *testing.T) *directReviewFixture {
	t.Helper()
	ctx := context.Background()
	f := &directReviewFixture{store: withRuns(t), root: t.TempDir()}
	remote, seed := filepath.Join(f.root, "remote.git"), filepath.Join(f.root, "seed")
	f.git(t, f.root, "init", "--bare", "-b", "main", remote)
	f.git(t, f.root, "clone", remote, seed)
	f.dir = seed
	f.sources(t, "main")
	f.write(t, "unchanged.txt", "unchanged\n")
	f.write(t, "context.txt", "one\ntwo\nthree\nfour\nfive\nsix\nseven\neight\nnine\n")
	f.git(t, seed, "add", ".")
	f.git(t, seed, "commit", "-m", "main")
	f.git(t, seed, "push", "origin", "main")
	f.git(t, seed, "checkout", "-b", "dev")
	f.sources(t, "base")
	f.git(t, seed, "add", ".")
	f.git(t, seed, "commit", "-m", "base")
	f.git(t, seed, "push", "origin", "HEAD:dev")
	gh := githubtest.New(t)
	gh.Seed("Review candidate", "Candidate behavior is required.", "alex", "istari:in_review")
	tracker := github.New(github.Options{BaseURL: gh.URL, Token: gh.Token})
	tks := core.NewTickets(f.store, core.TicketOptions{})
	tk, err := tks.Recover(ctx, "system", core.NewTicket{Ref: ticketRef, Title: "Review candidate"}, core.TicketInReview, "")
	if err != nil {
		t.Fatal(err)
	}
	tk, err = tks.SelectDelivery(ctx, "system", tk.Ref, core.DeliverySettings{Mode: "direct", TargetBranch: "dev"})
	if err != nil {
		t.Fatal(err)
	}
	opts := runner.WorkspaceOptions{DataDir: t.TempDir(), Remote: func(string) string { return remote }}
	ws, err := runner.NewWorkspaces(f.store, opts).Ensure(ctx, tk)
	if err != nil {
		t.Fatal(err)
	}
	f.dir = ws.Dir
	base := f.git(t, f.dir, "rev-parse", "HEAD")
	f.sources(t, "candidate")
	f.write(t, "context.txt", "one\ntwo\nthree\nfour\nchanged\nsix\nseven\neight\nnine\n")
	f.write(t, "candidate.txt", "candidate change\n")
	f.git(t, f.dir, "add", ".")
	f.git(t, f.dir, "commit", "-m", "candidate")
	candidate := f.git(t, f.dir, "rev-parse", "HEAD")
	f.git(t, f.dir, "reset", "--hard", base)
	f.write(t, "source.txt", "source change\n")
	f.git(t, f.dir, "add", ".")
	f.git(t, f.dir, "commit", "-m", "source")
	f.candidate = journal.CandidateEntry{Mode: "direct", Target: "dev", Base: base, Candidate: candidate, SourceBranch: ws.Branch, SourceHead: f.git(t, f.dir, "rev-parse", "HEAD"), Round: "implement"}
	f.ref, err = tickets.ParseRef(ticketRef)
	if err != nil {
		t.Fatal(err)
	}
	f.journal = journal.New(tracker, f.store, nil)
	if err := f.journal.Append(ctx, f.ref, journal.Entry{Kind: journal.Note, Actor: "system", Text: "Candidate submitted", Candidate: &f.candidate}); err != nil {
		t.Fatal(err)
	}
	tasks := core.NewTasks(f.store, core.TaskOptions{})
	if _, err := tasks.Create(ctx, "system", core.NewTask{ID: "implement", Ticket: ticketRef, Role: "implementer"}); err != nil {
		t.Fatal(err)
	}
	lease, err := tasks.Claim(ctx, "agent:implementer-1", "implement")
	if err != nil {
		t.Fatal(err)
	}
	if err := tasks.Complete(ctx, lease); err != nil {
		t.Fatal(err)
	}
	if _, err := tasks.Create(ctx, "system", core.NewTask{ID: "review", Ticket: ticketRef, Role: "reviewer", Needs: []string{"implement"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := tasks.Claim(ctx, "agent:reviewer-1", "review"); err != nil {
		t.Fatal(err)
	}
	run := runner.Run{ID: "review-run", Task: "review", Ticket: ticketRef, Role: "reviewer", Profile: "reviewer-1", Dir: f.dir, State: runner.RunRunning, Started: time.Now()}
	raw, err := json.Marshal(run)
	if err != nil {
		t.Fatal(err)
	}
	var runData map[string]any
	if err := json.Unmarshal(raw, &runData); err != nil {
		t.Fatal(err)
	}
	runData["review_input"] = map[string]string{"base": base, "candidate": candidate, "round": "implement", "task": "review"}
	raw, err = json.Marshal(runData)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte("review-token"))
	if _, err := f.store.Append(ctx, store.Event{Type: "run.started", Actor: "system"}, store.Change{Kind: "run", ID: run.ID, Data: raw}, store.Change{Kind: "run_token", ID: hex.EncodeToString(sum[:]), Data: json.RawMessage(`{"run":"review-run"}`)}); err != nil {
		t.Fatal(err)
	}
	f.srv = api.NewServer(f.store, api.ServerOptions{Tracker: tracker, Workspaces: opts, Stepped: true})
	t.Cleanup(f.srv.Close)
	return f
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
