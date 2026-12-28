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
	f.git(t, seed, "commit", "--allow-empty", "-m", "base")
	f.git(t, seed, "push", "origin", "main")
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
	if _, err := tasks.Create(ctx, "system", core.NewTask{ID: "review", Ticket: ticketRef, Role: "reviewer"}); err != nil {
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
