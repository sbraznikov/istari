package api_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/sbraznikov/istari/internal/api"
	"github.com/sbraznikov/istari/internal/config"
	"github.com/sbraznikov/istari/internal/core"
	"github.com/sbraznikov/istari/internal/harness"
	"github.com/sbraznikov/istari/internal/pipeline"
	"github.com/sbraznikov/istari/internal/runner"
	"github.com/sbraznikov/istari/internal/store"
	"github.com/sbraznikov/istari/internal/tickets"
	"github.com/sbraznikov/istari/internal/tickets/github"
	"github.com/sbraznikov/istari/internal/tickets/github/githubtest"
	"github.com/sbraznikov/istari/internal/tickets/journal"
	"github.com/sbraznikov/istari/internal/vcs"
)

func TestDaemonPublishesAnAcceptedCandidateOnce(t *testing.T) {
	t.Parallel()
	for _, target := range []string{"main", "dev"} {
		t.Run(target, func(t *testing.T) { testPublication(t, target) })
	}
}
func testPublication(t *testing.T, target string) {
	f := newTargetReviewFixture(t, target, true)
	observed := observePublication(t, f)
	f.gh.SetStatus(f.candidate.Candidate, "failure")
	f.gh.SetPermission("alex", "write")
	f.gh.SetFile(".istari/pipeline.toml", "[delivery]\nmode = \"direct\"\ntarget_branch = \""+target+"\"\n[merge]\nmode = \"after_approval\"\nrequire_ci = false\n")
	if code, body := f.submit(t, "standards: Clean.\nspec: Clean.\nfindings: []\n"); code != http.StatusOK {
		t.Fatalf("review = %d: %s", code, body)
	}
	f.finishReview(t)
	f.step(t)
	f.step(t)
	f.assertState(t, core.TicketAwaitingApproval)
	if code, body := f.call(t, "gate.approve", "", api.TaskActRequest{Actor: "human:alex", ID: directTask("approve")}); code != http.StatusOK {
		t.Fatalf("approval = %d: %s, want 200", code, body)
	}
	f.step(t)
	f.step(t)
	f.assertState(t, core.TicketDone)
	remote := filepath.Join(f.root, "remote.git")
	if got := f.git(t, remote, "rev-parse", "refs/heads/"+target); got != f.candidate.Candidate {
		t.Fatalf("published SHA = %s, want %s", got, f.candidate.Candidate)
	}
	if got := f.git(t, remote, "rev-list", "--parents", "-n", "1", target); got != f.candidate.Candidate+" "+f.candidate.Base {
		t.Errorf("published parents = %s, want candidate and sole base", got)
	}
	if got := f.git(t, remote, "show", "-s", "--format=%B", target); !strings.Contains(got, "Ticket: "+ticketRef) {
		t.Errorf("published trailer missing: %s", got)
	}
	entries, err := f.journal.Stored(context.Background(), f.ref)
	if err != nil {
		t.Fatal(err)
	}
	if ci := journal.Summarize(entries).TargetCI; ci == nil || ci.Phase != "published" || ci.SHA != f.candidate.Candidate || ci.State != "failure" || ci.Held {
		t.Fatalf("optional CI = %+v", ci)
	}
	retained, err := f.journal.Read(context.Background(), f.ref)
	if err != nil || !reflect.DeepEqual(retained, entries) {
		t.Fatalf("tracker publication evidence differs from stored evidence: %v", err)
	}
	intent, confirmed := -1, -1
	for i, entry := range entries {
		if strings.Contains(entry.Text, "Delivery intent") {
			if intent >= 0 {
				t.Error("duplicate delivery intent")
			}
			intent = i
		}
		if strings.Contains(entry.Text, "Publication confirmed") {
			if confirmed >= 0 {
				t.Error("duplicate publication confirmation")
			}
			confirmed = i
		}
	}
	if intent < 0 || confirmed <= intent {
		t.Errorf("intent index = %d, confirmation index = %d, want ordered evidence", intent, confirmed)
	}
	proof := observed()
	if len(proof) != 2 || proof[0].head != f.candidate.Base || proof[0].published || proof[1].head != f.candidate.Candidate || !proof[1].published {
		t.Errorf("remote reads at journal writes = %+v, want base at intent and candidate at confirmation", proof)
	}
	for _, observation := range proof {
		if observation.err != nil || observation.merge == core.TaskCompleted {
			t.Errorf("publication evidence = %+v, want remote proof before merge completion", observation)
		}
	}
	f.assertNoPR(t)
}

type publicationObservation struct {
	head      string
	published bool
	merge     core.TaskState
	err       error
}

func observePublication(t *testing.T, f *directReviewFixture) func() []publicationObservation {
	t.Helper()
	remote, err := url.Parse(f.gh.URL)
	if err != nil {
		t.Fatal(err)
	}
	forward := httputil.NewSingleHostReverseProxy(remote)
	var mu sync.Mutex
	var observations []publicationObservation
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/comments") {
			raw, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(raw))
			var comment struct {
				Body string `json:"body"`
			}
			if json.Unmarshal(raw, &comment) == nil {
				entry, ok, err := journal.Parse(comment.Body)
				if ok && err == nil && entry.Publication != nil {
					cmd := exec.Command("git", "--git-dir", filepath.Join(f.root, "remote.git"), "rev-parse", "refs/heads/"+f.candidate.Target)
					cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1"}
					out, readErr := cmd.Output()
					task, taskErr := f.srv.Tasks().Get(r.Context(), directTask("merge"))
					mu.Lock()
					observations = append(observations, publicationObservation{head: strings.TrimSpace(string(out)), published: entry.Publication.Published != "", merge: task.State, err: errors.Join(readErr, taskErr)})
					mu.Unlock()
				}
			}
		}
		forward.ServeHTTP(w, r)
	}))
	t.Cleanup(proxy.Close)
	f.tracker = github.New(github.Options{BaseURL: proxy.URL, Token: f.gh.Token})
	f.journal = journal.New(f.tracker, f.store, nil)
	f.srv.Close()
	f.srv = api.NewServer(f.store, api.ServerOptions{Tracker: f.tracker, VCS: vcs.NewClient(f.gh.URL, vcs.StaticToken(f.gh.Token)), Workspaces: f.wsOpts, Stepped: true, Repos: []tickets.SyncRepo{{Repo: "acme/web", Project: "web"}}})
	t.Cleanup(f.srv.Close)
	return func() []publicationObservation {
		mu.Lock()
		defer mu.Unlock()
		return append([]publicationObservation(nil), observations...)
	}
}

func TestDaemonRebuildsAChangedBaseAndRequiresNewReviewAndApproval(t *testing.T) {
	t.Parallel()
	f := newDirectReviewFixture(t)
	f.gh.SetPermission("alex", "write")
	f.gh.SetFile(".istari/pipeline.toml", "[delivery]\nmode = \"direct\"\ntarget_branch = \"dev\"\n[merge]\nmode = \"after_approval\"\nrequire_ci = false\n")
	f.candidate.Results = &journal.CheckpointEntry{Commit: f.candidate.Candidate, Checks: map[string]string{"full": "green"}}
	if err := f.journal.Append(context.Background(), f.ref, journal.Entry{Kind: journal.Note, Actor: "system", Text: "Candidate checks passed", Candidate: &f.candidate}); err != nil {
		t.Fatal(err)
	}
	if code, body := f.submit(t, "standards: Clean.\nspec: Clean.\nfindings: []\n"); code != http.StatusOK {
		t.Fatalf("review = %d: %s", code, body)
	}
	f.finishReview(t)
	f.step(t)
	f.step(t)
	if code, body := f.call(t, "gate.approve", "", api.TaskActRequest{Actor: "human:alex", ID: directTask("approve")}); code != http.StatusOK {
		t.Fatalf("approval = %d: %s", code, body)
	}
	first := addAcceptedPublication(t, f, "gh:acme/web#2", "dev")
	if _, err := f.srv.Tickets().SetPriority(context.Background(), "human:alex", "gh:acme/web#2", "P0"); err != nil {
		t.Fatal(err)
	}
	f.step(t)
	base := first.Candidate
	f.step(t)
	f.step(t)
	entries, err := f.journal.Stored(context.Background(), f.ref)
	if err != nil {
		t.Fatal(err)
	}
	candidate := journal.Summarize(entries).Candidate
	if candidate.Base != base || candidate.Candidate == f.candidate.Candidate || candidate.Round == f.candidate.Round || candidate.Results == nil || candidate.Results.Red || candidate.Results.Commit != candidate.Candidate {
		t.Fatalf("rebuilt candidate = %+v, want fresh identity and checks on %s", candidate, base)
	}
	remote := filepath.Join(f.root, "remote.git")
	if got := f.git(t, remote, "rev-parse", "dev"); got != base {
		t.Fatalf("target before fresh review = %s, want %s", got, base)
	}
	all, err := f.srv.Tasks().List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var review, approve string
	for _, task := range all {
		if pipeline.RoundOf(task) != 2 {
			continue
		}
		switch pipeline.StageOf(task) {
		case "review":
			review = task.ID
		case "approve":
			approve = task.ID
		}
	}
	lease, err := f.srv.Tasks().Claim(context.Background(), "agent:reviewer-2", review)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(runner.Run{ID: "rebuilt-review", Task: review, Ticket: ticketRef, Role: "reviewer", Profile: "reviewer-2", Dir: f.dir, State: runner.RunRunning, ReviewInput: &journal.CandidateIdentity{Base: candidate.Base, Candidate: candidate.Candidate, Round: candidate.Round}})
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte("rebuilt-token"))
	if _, err := f.store.Append(context.Background(), store.Event{Type: "run.started", Actor: "system"}, store.Change{Kind: "run", ID: "rebuilt-review", Data: raw}, store.Change{Kind: "run_token", ID: hex.EncodeToString(sum[:]), Data: json.RawMessage(`{"run":"rebuilt-review"}`)}); err != nil {
		t.Fatal(err)
	}
	if code, body := f.call(t, "review.submit", "rebuilt-token", api.ReviewSubmitRequest{Actor: "agent:reviewer-2", Report: "standards: Clean.\nspec: Clean.\nfindings: []\n"}); code != http.StatusOK {
		t.Fatalf("rebuilt review = %d: %s", code, body)
	}
	if err := f.srv.Tasks().Complete(context.Background(), lease); err != nil {
		t.Fatal(err)
	}
	f.step(t)
	f.step(t)
	if got := f.git(t, remote, "rev-parse", "dev"); got != base {
		t.Fatalf("target before fresh approval = %s, want %s", got, base)
	}
	if code, body := f.call(t, "gate.approve", "", api.TaskActRequest{Actor: "human:alex", ID: approve}); code != http.StatusOK {
		t.Fatalf("new approval = %d: %s", code, body)
	}
	f.step(t)
	f.assertState(t, core.TicketDone)
	if got := f.git(t, remote, "rev-parse", "dev"); got != candidate.Candidate {
		t.Fatalf("target = %s, want rebuilt candidate %s", got, candidate.Candidate)
	}
	if got := f.git(t, remote, "show", "dev:source.txt"); got != "source change" {
		t.Errorf("second ticket content = %q, want source change", got)
	}
	if got := f.git(t, remote, "show", "dev:first-ticket.txt"); got != "first ticket change" {
		t.Errorf("first ticket content = %q, want first ticket change", got)
	}
}

func addAcceptedPublication(t *testing.T, f *directReviewFixture, ticket, target string) journal.CandidateEntry {
	t.Helper()
	ctx := context.Background()
	f.gh.Seed("First ticket", "First ticket change.", "alex", "istari:awaiting_approval")
	tk, err := f.srv.Tickets().Recover(ctx, "system", core.NewTicket{Ref: ticket, Title: "First ticket"}, core.TicketAwaitingApproval, "")
	if err != nil {
		t.Fatal(err)
	}
	tk, err = f.srv.Tickets().SelectDelivery(ctx, "system", tk.Ref, core.DeliverySettings{Mode: "direct", TargetBranch: target, TargetCITimeout: 30 * time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	ws, err := runner.NewWorkspaces(f.store, f.wsOpts).Ensure(ctx, tk)
	if err != nil {
		t.Fatal(err)
	}
	base := f.git(t, ws.Dir, "rev-parse", "HEAD")
	if err := os.WriteFile(filepath.Join(ws.Dir, "first-ticket.txt"), []byte("first ticket change\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	f.git(t, ws.Dir, "add", ".")
	f.git(t, ws.Dir, "commit", "-m", "First ticket\n\nTicket: "+ticket)
	head := f.git(t, ws.Dir, "rev-parse", "HEAD")
	sum := sha256.Sum256([]byte(ticket))
	id := "s_" + hex.EncodeToString(sum[:])[:10] + "_r1_"
	candidate := journal.CandidateEntry{Mode: "direct", Target: target, Base: base, Candidate: head, SourceBranch: ws.Branch, SourceHead: head, Round: id + "implement", Results: &journal.CheckpointEntry{Commit: head, Checks: map[string]string{"full": "green"}}}
	ref, err := tickets.ParseRef(ticket)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.journal.Append(ctx, ref, journal.Entry{Kind: journal.Note, Actor: "system", Text: "Checked candidate", Candidate: &candidate}); err != nil {
		t.Fatal(err)
	}
	previous := ""
	for _, stage := range []struct{ name, role string }{{"implement", "implementer"}, {"verify", "ci"}, {"review", "reviewer"}, {"approve", "github_review"}, {"merge", "merge"}} {
		var needs []string
		if previous != "" {
			needs = []string{previous}
		}
		if _, err := f.srv.Tasks().Create(ctx, "system", core.NewTask{ID: id + stage.name, Ticket: ticket, Role: stage.role, Needs: needs}); err != nil {
			t.Fatal(err)
		}
		previous = id + stage.name
		if stage.name == "approve" || stage.name == "merge" {
			continue
		}
		lease, err := f.srv.Tasks().Claim(ctx, "system", previous)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.srv.Tasks().Complete(ctx, lease); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.journal.Append(ctx, ref, journal.Entry{Kind: journal.Review, Actor: "agent:reviewer", Review: &journal.ReviewEntry{CandidateIdentity: journal.CandidateIdentity{Base: base, Candidate: head, Round: candidate.Round}, Task: id + "review", Head: head, Verdict: "passed", Standards: "Clean.", Spec: "Clean."}}); err != nil {
		t.Fatal(err)
	}
	if code, body := f.call(t, "gate.approve", "", api.TaskActRequest{Actor: "human:alex", ID: id + "approve"}); code != http.StatusOK {
		t.Fatalf("first ticket approval = %d: %s", code, body)
	}
	return candidate
}

func reviewedPublication(t *testing.T) *directReviewFixture {
	t.Helper()
	f := newDirectReviewFixture(t)
	f.gh.SetPermission("alex", "write")
	f.gh.SetFile(".istari/pipeline.toml", "[delivery]\nmode = \"direct\"\ntarget_branch = \"dev\"\n[merge]\nmode = \"after_approval\"\nrequire_ci = false\n")
	f.candidate.Results = &journal.CheckpointEntry{Commit: f.candidate.Candidate, Checks: map[string]string{"full": "green"}}
	f.candidate.Ref = "refs/heads/istari/candidates/1/" + f.candidate.Candidate
	f.git(t, f.dir, "push", "origin", f.candidate.Candidate+":"+f.candidate.Ref)
	if err := f.journal.Append(context.Background(), f.ref, journal.Entry{Kind: journal.Note, Actor: "system", Text: "Candidate checks passed", Candidate: &f.candidate}); err != nil {
		t.Fatal(err)
	}
	if code, body := f.submit(t, "standards: Clean.\nspec: Clean.\nfindings: []\n"); code != http.StatusOK {
		t.Fatalf("review = %d: %s", code, body)
	}
	f.finishReview(t)
	f.step(t)
	f.step(t)
	return f
}

func approvedPublication(t *testing.T) *directReviewFixture {
	t.Helper()
	f := reviewedPublication(t)
	if code, body := f.call(t, "gate.approve", "", api.TaskActRequest{Actor: "human:alex", ID: directTask("approve")}); code != http.StatusOK {
		t.Fatalf("approval = %d: %s", code, body)
	}
	return f
}

func TestDirectGatesRequireTrustedHumansWithAGitHubApp(t *testing.T) {
	t.Parallel()
	f := reviewedPublication(t)
	f.srv.Close()
	f.srv = api.NewServer(f.store, api.ServerOptions{Tracker: f.tracker, VCS: vcs.NewClient(f.gh.URL, vcs.StaticToken(f.gh.Token)), GitHubApp: true, Workspaces: f.wsOpts, Stepped: true, Repos: []tickets.SyncRepo{{Repo: "acme/web", Project: "web"}}})
	t.Cleanup(f.srv.Close)
	code, body := f.call(t, "gate.list", "", api.Empty{})
	if code != http.StatusOK || !strings.Contains(body, directTask("approve")) {
		t.Fatalf("direct gates = %d: %s, want direct approve task", code, body)
	}
	f.gh.SetPermission("outsider", "read")
	if code, body := f.call(t, "gate.approve", "", api.TaskActRequest{Actor: "human:outsider", ID: directTask("approve")}); code == http.StatusOK {
		t.Fatalf("untrusted approval = %d: %s, want refusal", code, body)
	}
	if code, body := f.call(t, "gate.approve", "", api.TaskActRequest{Actor: "human:alex", ID: directTask("approve")}); code != http.StatusOK {
		t.Fatalf("trusted App approval = %d: %s", code, body)
	}
	f.step(t)
	f.assertState(t, core.TicketDone)
}

func TestDirectCompletionWaitsForAReleaseThatContainsThePublishedSHA(t *testing.T) {
	t.Parallel()
	f := approvedPublication(t)
	f.srv.Close()
	f.srv = api.NewServer(f.store, api.ServerOptions{Tracker: f.tracker, VCS: vcs.NewClient(f.gh.URL, vcs.StaticToken(f.gh.Token)), Workspaces: f.wsOpts, Stepped: true, Repos: []tickets.SyncRepo{{Repo: "acme/web", Project: "web", Released: true}}})
	t.Cleanup(f.srv.Close)
	f.step(t)
	tk, err := f.srv.Tickets().Get(context.Background(), ticketRef)
	if err != nil {
		t.Fatal(err)
	}
	if tk.State == core.TicketDone || tk.Hold != core.HoldWaitingRelease {
		t.Fatalf("release state = %s/%s, want waiting_release", tk.State, tk.Hold)
	}
	f.gh.HumanClose(1, "alex", "completed")
	if err := f.srv.Step(context.Background(), api.LoopSync); err != nil {
		t.Fatal(err)
	}
	tk, err = f.srv.Tickets().Get(context.Background(), ticketRef)
	if err != nil {
		t.Fatal(err)
	}
	if tk.State == core.TicketDone || tk.Hold != core.HoldWaitingRelease {
		t.Fatalf("closed release state = %s/%s, want waiting_release", tk.State, tk.Hold)
	}
	f.gh.AddRelease(githubtest.Release{Tag: "v1.2.3", Commits: []string{f.candidate.Candidate}})
	f.step(t)
	f.assertState(t, core.TicketDone)
	f.assertNoPR(t)
}

func TestDaemonRecordsRebuildConflictsAndRetainsWork(t *testing.T) {
	t.Parallel()
	f := approvedPublication(t)
	seed := filepath.Join(f.root, "seed")
	if err := os.WriteFile(filepath.Join(seed, "source.txt"), []byte("concurrent change\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	f.git(t, seed, "add", ".")
	f.git(t, seed, "commit", "-m", "concurrent source")
	f.git(t, seed, "push", "origin", "HEAD:dev")
	base := f.git(t, seed, "rev-parse", "HEAD")
	f.step(t)
	f.step(t)
	f.assertState(t, core.TicketInProgress)
	entries, err := f.journal.Stored(context.Background(), f.ref)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, entry := range entries {
		if strings.Contains(entry.Text, "Integration conflict") && strings.Contains(entry.Text, "source.txt") {
			found = true
		}
	}
	if !found {
		t.Error("journal does not name the integration conflict path source.txt")
	}
	remote := filepath.Join(f.root, "remote.git")
	if got := f.git(t, remote, "rev-parse", "dev"); got != base {
		t.Errorf("target = %s, want unchanged %s", got, base)
	}
	if got := f.git(t, remote, "rev-parse", f.candidate.Ref); got != f.candidate.Candidate {
		t.Errorf("retained candidate = %s, want %s", got, f.candidate.Candidate)
	}
	if got := f.git(t, f.dir, "rev-parse", "HEAD"); got != f.candidate.SourceHead {
		t.Errorf("source = %s, want unchanged %s", got, f.candidate.SourceHead)
	}
}

func TestDirectConflictReworkStartsAgainstTheConfiguredTarget(t *testing.T) {
	// Not parallel: sets PATH and CODEX_HOME for the controlled harness.
	f := approvedPublication(t)
	seed := filepath.Join(f.root, "seed")
	if err := os.WriteFile(filepath.Join(seed, "source.txt"), []byte("target change\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	f.git(t, seed, "add", ".")
	f.git(t, seed, "commit", "-m", "target conflict")
	f.git(t, seed, "push", "origin", "HEAD:dev")
	f.step(t)
	dir := t.TempDir()
	ready, conflicts, pipe := filepath.Join(dir, "ready"), filepath.Join(dir, "conflicts"), filepath.Join(dir, "stop")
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
	script := "#!/bin/sh\ncat >/dev/null\ngit diff --name-only --diff-filter=U > " + quote(conflicts) + "\nprintf '%s\\n' '{\"type\":\"thread.started\",\"thread_id\":\"conflict\"}'\necho ready > " + quote(ready) + "\nread -r stop < " + quote(pipe) + "\n"
	if err := os.WriteFile(filepath.Join(dir, "codex"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CODEX_HOME", t.TempDir())
	f.srv.Close()
	f.srv = api.NewServer(f.store, api.ServerOptions{Tracker: f.tracker, Workspaces: f.wsOpts, Stepped: true, Repos: []tickets.SyncRepo{{Repo: "acme/web", Project: "web"}}, Runner: runner.RunnerOptions{DataDir: t.TempDir(), Poll: time.Millisecond, Slots: []runner.Slot{{Profile: "implementer-2", Role: "implementer", Harness: harness.Profile{Harness: "codex"}}}}})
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
			t.Fatal("implementer did not start in 30 seconds")
		case <-tick.C:
		}
	}
	data, err := os.ReadFile(conflicts)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "source.txt\n" {
		t.Errorf("rework conflict paths = %q, want source.txt", data)
	}
	cancel()
	wg.Wait()
}

func TestDaemonPreservesAProtectionRefusalWithoutRepeatingThePush(t *testing.T) {
	t.Parallel()
	f := approvedPublication(t)
	remote := filepath.Join(f.root, "remote.git")
	log := filepath.Join(f.root, "receive-count")
	hook := "#!/bin/sh\necho attempt >> '" + log + "'\necho 'protected target requires human action' >&2\nexit 1\n"
	if err := os.WriteFile(filepath.Join(remote, "hooks", "pre-receive"), []byte(hook), 0o755); err != nil {
		t.Fatal(err)
	}
	f.step(t)
	f.step(t)
	tk, err := f.srv.Tickets().Get(context.Background(), ticketRef)
	if err != nil {
		t.Fatal(err)
	}
	if tk.Hold != "needs_input" || tk.State == core.TicketDone {
		t.Errorf("protection refusal = %s, hold %s, want needs_input without success", tk.State, tk.Hold)
	}
	if got := f.git(t, remote, "rev-parse", "dev"); got != f.candidate.Base {
		t.Errorf("protected target = %s, want %s", got, f.candidate.Base)
	}
	data, err := os.ReadFile(log)
	if err != nil || string(data) != "attempt\n" {
		t.Errorf("push attempts = %q, %v, want one", data, err)
	}
	entries, err := f.journal.Stored(context.Background(), f.ref)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, entry := range entries {
		if strings.Contains(entry.Text, "protected target requires human action") {
			found = true
		}
	}
	if !found {
		t.Error("journal does not retain the remote protection error")
	}
	if err := os.Remove(filepath.Join(remote, "hooks", "pre-receive")); err != nil {
		t.Fatal(err)
	}
	if _, err := f.srv.Tickets().ClearHold(context.Background(), "human:alex", ticketRef, "needs_input"); err != nil {
		t.Fatal(err)
	}
	f.step(t)
	f.assertState(t, core.TicketDone)
	if got := f.git(t, remote, "rev-parse", "dev"); got != f.candidate.Candidate {
		t.Errorf("human retry = %s, want retained %s", got, f.candidate.Candidate)
	}
}

func TestDaemonBlocksPublicationOnAcceptedFindingsDespiteAReply(t *testing.T) {
	t.Parallel()
	f := approvedPublication(t)
	report := journal.ReviewEntry{CandidateIdentity: journal.CandidateIdentity{Base: f.candidate.Base, Candidate: f.candidate.Candidate, Round: f.candidate.Round}, ID: "late-report", Task: directTask("review"), Head: f.candidate.Candidate, Verdict: "changes_requested", Findings: []string{"The candidate needs a correction."}, Accepted: []journal.ReviewFinding{{ID: "late-report/finding:1", Finding: journal.Finding{Axis: "spec", Kind: "missing", File: "candidate.txt", Line: 1, Source: "ticket", Quote: "Candidate behavior is required.", Text: "The candidate needs a correction."}}}}
	if err := f.journal.Append(context.Background(), f.ref, journal.Entry{Kind: journal.Review, Actor: "agent:reviewer", Review: &report}); err != nil {
		t.Fatal(err)
	}
	f.addRun(t, "late-reply", "late-reply-implement", "implementer", "implementer-2", "late-reply-token", nil, nil)
	if code, body := f.call(t, "review.reply", "late-reply-token", api.ReviewReplyRequest{Actor: "agent:implementer-2", Finding: 1, Text: "The reply does not resolve an accepted finding."}); code != http.StatusOK {
		t.Fatalf("finding reply = %d: %s", code, body)
	}
	f.step(t)
	f.assertState(t, core.TicketInProgress)
	if got := f.git(t, filepath.Join(f.root, "remote.git"), "rev-parse", "dev"); got != f.candidate.Base {
		t.Errorf("target with findings = %s, want unchanged %s", got, f.candidate.Base)
	}
}

func TestDaemonBlocksFailedRebuildChecksAndRecordsTheirOutput(t *testing.T) {
	t.Parallel()
	f := approvedPublication(t)
	seed := filepath.Join(f.root, "seed")
	if err := os.WriteFile(filepath.Join(seed, ".istari", "pipeline.toml"), []byte("[checks]\nfull = \"if test -f source.txt; then echo rebuild-check-failed; exit 1; fi\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	f.git(t, seed, "add", ".")
	f.git(t, seed, "commit", "-m", "target checks")
	f.git(t, seed, "push", "origin", "HEAD:dev")
	base := f.git(t, seed, "rev-parse", "HEAD")
	f.step(t)
	f.step(t)
	f.assertState(t, core.TicketInProgress)
	entries, err := f.journal.Stored(context.Background(), f.ref)
	if err != nil {
		t.Fatal(err)
	}
	candidate := journal.Summarize(entries).Candidate
	if candidate.Base != base || candidate.Results == nil || !candidate.Results.Red || candidate.Results.Failures["full"] != "rebuild-check-failed" || candidate.Results.Main == nil || candidate.Results.Main.Commit != base || candidate.Results.Main.Result != "green" {
		t.Fatalf("failed rebuild = %+v, want red candidate and green recorded base", candidate)
	}
	if got := f.git(t, filepath.Join(f.root, "remote.git"), "rev-parse", "dev"); got != base {
		t.Errorf("target after failed checks = %s, want unchanged %s", got, base)
	}
}

func TestDirectGatePolicyRequiresAHumanOrEveryAutoCondition(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, mode, size, extra string
		automatic               bool
	}{
		{"manual", "manual", "XS", "", false},
		{"approval", "after_approval", "XS", "", false},
		{"auto", "auto", "XS", "", true},
		{"size", "auto", "L", "", false},
		{"paths", "auto", "XS", "irreversible_paths = [\"candidate.txt\"]\n", false},
		{"lines", "auto", "XS", "", false},
		{"files", "auto", "XS", "", false},
		{"assumption", "auto", "XS", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newDirectReviewFixture(t)
			defaults := config.Default().Defaults
			defaults.Merge.AutoMaxLines = map[string]int{"XS": 1000}
			defaults.Merge.AutoMaxFiles = map[string]int{"XS": 100}
			if tc.name == "lines" {
				defaults.Merge.AutoMaxLines["XS"] = 1
			}
			if tc.name == "files" {
				defaults.Merge.AutoMaxFiles["XS"] = 1
			}
			f.srv.Close()
			f.srv = api.NewServer(f.store, api.ServerOptions{Defaults: defaults, Tracker: f.tracker, VCS: vcs.NewClient(f.gh.URL, vcs.StaticToken(f.gh.Token)), Workspaces: f.wsOpts, Stepped: true, Repos: []tickets.SyncRepo{{Repo: "acme/web", Project: "web"}}})
			t.Cleanup(f.srv.Close)
			f.gh.SetPermission("alex", "write")
			config := "[delivery]\nmode = \"direct\"\ntarget_branch = \"dev\"\n[merge]\nmode = \"" + tc.mode + "\"\nrequire_ci = false\nauto_max_size = \"XS\"\n"
			f.gh.SetFile(".istari/pipeline.toml", config+tc.extra)
			if _, err := f.srv.Tickets().SetSize(context.Background(), "human:alex", ticketRef, tc.size); err != nil {
				t.Fatal(err)
			}
			f.candidate.Results = &journal.CheckpointEntry{Commit: f.candidate.Candidate, Checks: map[string]string{"full": "green"}}
			if err := f.journal.Append(context.Background(), f.ref, journal.Entry{Kind: journal.Note, Actor: "system", Text: "Candidate checks passed", Candidate: &f.candidate}); err != nil {
				t.Fatal(err)
			}
			if tc.name == "assumption" {
				if err := f.journal.Append(context.Background(), f.ref, journal.Entry{Kind: journal.Assumption, Actor: "agent:implementer", Text: "A human must verify this assumption."}); err != nil {
					t.Fatal(err)
				}
			}
			if code, body := f.submit(t, "standards: Clean.\nspec: Clean.\nfindings: []\n"); code != http.StatusOK {
				t.Fatalf("review = %d: %s", code, body)
			}
			f.finishReview(t)
			f.step(t)
			f.step(t)
			if tc.automatic {
				f.assertState(t, core.TicketDone)
				return
			}
			f.assertState(t, core.TicketAwaitingApproval)
			if code, body := f.call(t, "gate.approve", "", api.TaskActRequest{Actor: "human:alex", ID: directTask("approve")}); code != http.StatusOK {
				t.Fatalf("human approval = %d: %s", code, body)
			}
			f.step(t)
			f.assertState(t, core.TicketDone)
		})
	}
}

func TestDaemonRechecksSoftNeedsAddedAfterApproval(t *testing.T) {
	t.Parallel()
	f := approvedPublication(t)
	need := "gh:acme/web#2"
	if _, err := f.srv.Tickets().Recover(context.Background(), "system", core.NewTicket{Ref: need, Title: "Soft need"}, core.TicketInProgress, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := f.srv.Tickets().SetNeeds(context.Background(), "system", ticketRef, []string{need}, []string{need}); err != nil {
		t.Fatal(err)
	}
	f.step(t)
	f.assertState(t, core.TicketAwaitingApproval)
	if got := f.git(t, filepath.Join(f.root, "remote.git"), "rev-parse", "dev"); got != f.candidate.Base {
		t.Fatalf("target with soft need = %s, want %s", got, f.candidate.Base)
	}
	if _, err := f.srv.Tickets().Fire(context.Background(), "human:alex", need, "complete"); err != nil {
		t.Fatal(err)
	}
	f.step(t)
	f.assertState(t, core.TicketDone)
}

func TestDaemonRechecksSoftNeedsAddedAfterTheFinalFetch(t *testing.T) {
	// Not parallel: sets the process environment's PATH for a Git barrier.
	f := approvedPublication(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	need := "gh:acme/web#2"
	if _, err := f.srv.Tickets().Recover(ctx, "system", core.NewTicket{Ref: need, Title: "Soft need"}, core.TicketInProgress, ""); err != nil {
		t.Fatal(err)
	}
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	ready, pipe := filepath.Join(dir, "ready"), filepath.Join(dir, "resume")
	if err := syscall.Mkfifo(pipe, 0o600); err != nil {
		t.Fatal(err)
	}
	resume, err := os.OpenFile(pipe, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := resume.Close(); err != nil {
			t.Error(err)
		}
	}()
	quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'" }
	// Pause only the candidate fetch in Publish, after Git has fetched its objects.
	script := "#!/bin/sh\n" + quote(git) + " \"$@\" || exit $?\ncase \"$*\" in\n*\"fetch --no-tags \"*\" " + f.candidate.Candidate + "\")\necho ready > " + quote(ready) + "\nread -r resume < " + quote(pipe) + "\n;;\nesac\n"
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	originalPath := os.Getenv("PATH")
	t.Setenv("PATH", dir+string(os.PathListSeparator)+originalPath)
	done := make(chan error, 1)
	var wg sync.WaitGroup
	wg.Go(func() { done <- f.srv.Step(ctx, api.LoopPipeline) })
	defer func() { cancel(); wg.Wait() }()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		if _, err := os.Stat(ready); err == nil {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("publication step ended before the final fetch barrier: %v", err)
		case <-ctx.Done():
			t.Fatal("publication did not reach the final fetch barrier in 30 seconds")
		case <-tick.C:
		}
	}
	if _, err := f.srv.Tickets().SetNeeds(ctx, "system", ticketRef, []string{need}, []string{need}); err != nil {
		t.Fatal(err)
	}
	if _, err := resume.WriteString("resume\n"); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", originalPath)
	f.assertState(t, core.TicketAwaitingApproval)
	remote := filepath.Join(f.root, "remote.git")
	if got := f.git(t, remote, "rev-parse", "dev"); got != f.candidate.Base {
		t.Fatalf("target with late soft need = %s, want %s", got, f.candidate.Base)
	}
	if _, err := f.srv.Tickets().Fire(ctx, "human:alex", need, "complete"); err != nil {
		t.Fatal(err)
	}
	f.step(t)
	f.assertState(t, core.TicketDone)
	if got := f.git(t, remote, "rev-parse", "dev"); got != f.candidate.Candidate {
		t.Errorf("target after soft need completed = %s, want %s", got, f.candidate.Candidate)
	}
}

func TestDaemonRetainsHoldsSetAfterApproval(t *testing.T) {
	t.Parallel()
	for _, hold := range []string{"paused", "needs_input", "attempts_exhausted"} {
		t.Run(hold, func(t *testing.T) {
			t.Parallel()
			f := approvedPublication(t)
			if _, err := f.srv.Tickets().SetHold(context.Background(), "human:alex", ticketRef, hold); err != nil {
				t.Fatal(err)
			}
			f.step(t)
			f.step(t)
			tk, err := f.srv.Tickets().Get(context.Background(), ticketRef)
			if err != nil {
				t.Fatal(err)
			}
			if tk.Hold != hold || tk.State == core.TicketDone {
				t.Errorf("held ticket = %s/%s, want hold %s", tk.State, tk.Hold, hold)
			}
			if got := f.git(t, filepath.Join(f.root, "remote.git"), "rev-parse", "dev"); got != f.candidate.Base {
				t.Errorf("held target = %s, want %s", got, f.candidate.Base)
			}
			if _, err := f.srv.Tickets().ClearHold(context.Background(), "human:alex", ticketRef, hold); err != nil {
				t.Fatal(err)
			}
			f.step(t)
			f.assertState(t, core.TicketDone)
		})
	}
}

func TestDaemonBlocksAnExhaustedBudgetBeforeRebuild(t *testing.T) {
	t.Parallel()
	f := approvedPublication(t)
	record, err := f.store.Get(context.Background(), "run", "review-run")
	if err != nil {
		t.Fatal(err)
	}
	var run runner.Run
	if err := json.Unmarshal(record.Data, &run); err != nil {
		t.Fatal(err)
	}
	run.Usage.CostUSD = 2
	raw, err := json.Marshal(run)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.Append(context.Background(), store.Event{Type: "run.ended", Actor: "system"}, store.Change{Kind: "run", ID: record.ID, IfVersion: record.Version, Data: raw}); err != nil {
		t.Fatal(err)
	}
	f.srv.Close()
	f.srv = api.NewServer(f.store, api.ServerOptions{Tracker: f.tracker, VCS: vcs.NewClient(f.gh.URL, vcs.StaticToken(f.gh.Token)), Workspaces: f.wsOpts, Runner: runner.RunnerOptions{Budgets: map[string]float64{"M": 1}}, Stepped: true, Repos: []tickets.SyncRepo{{Repo: "acme/web", Project: "web"}}})
	t.Cleanup(f.srv.Close)
	seed := filepath.Join(f.root, "seed")
	f.git(t, seed, "commit", "--allow-empty", "-m", "target advanced")
	f.git(t, seed, "push", "origin", "HEAD:dev")
	base := f.git(t, seed, "rev-parse", "HEAD")
	f.step(t)
	f.step(t)
	tk, err := f.srv.Tickets().Get(context.Background(), ticketRef)
	if err != nil {
		t.Fatal(err)
	}
	if tk.Hold != "budget_exceeded" {
		t.Fatalf("budget hold = %s, want budget_exceeded", tk.Hold)
	}
	entries, err := f.journal.Stored(context.Background(), f.ref)
	if err != nil {
		t.Fatal(err)
	}
	if c := journal.Summarize(entries).Candidate; c.Candidate != f.candidate.Candidate {
		t.Errorf("candidate = %s, want no rebuild of %s", c.Candidate, f.candidate.Candidate)
	}
	if got := f.git(t, filepath.Join(f.root, "remote.git"), "rev-parse", "dev"); got != base {
		t.Errorf("target = %s, want unchanged %s", got, base)
	}
}

func TestAgentTokensCannotPublishTargetsCandidatesOrHumanApprovals(t *testing.T) {
	t.Parallel()
	f := newDirectReviewFixture(t)
	if err := runner.NewRuns(f.store, f.srv.Tasks(), nil).EndLeftRunning(context.Background(), "review ended"); err != nil {
		t.Fatal(err)
	}
	if err := f.srv.Tasks().Complete(context.Background(), f.reviewLease); err != nil {
		t.Fatal(err)
	}
	f.addRun(t, "publisher", "publisher-implement", "implementer", "implementer-2", "publisher-token", nil, nil)
	for _, target := range []string{"dev", "refs/heads/dev", "istari/candidates/1/" + f.candidate.Candidate} {
		for _, force := range []bool{false, true} {
			code, body := f.call(t, "vcs.push", "publisher-token", api.PushRequest{Actor: "human:alex", Branch: target, Force: force})
			if code == http.StatusOK {
				t.Fatalf("agent push to %s, force %v = %d: %s, want refusal", target, force, code, body)
			}
		}
	}
	if code, body := f.call(t, "gate.approve", "publisher-token", api.TaskActRequest{Actor: "human:alex", ID: directTask("approve")}); code != http.StatusForbidden {
		t.Errorf("agent human approval = %d: %s, want forbidden", code, body)
	}
	if got := f.git(t, filepath.Join(f.root, "remote.git"), "rev-parse", "dev"); got != f.candidate.Base {
		t.Errorf("agent target = %s, want unchanged %s", got, f.candidate.Base)
	}
}

func TestDaemonRequiresExactBaseCIAndRetainsItsDeadline(t *testing.T) {
	t.Parallel()
	for _, state := range []string{"success", "failure", "pending", "absent"} {
		t.Run(state, func(t *testing.T) {
			t.Parallel()
			f := approvedPublication(t)
			f.gh.SetFile(".istari/pipeline.toml", "[delivery]\nmode = \"direct\"\ntarget_branch = \"dev\"\n[merge]\nmode = \"after_approval\"\nrequire_ci = true\n")
			now := time.Date(2026, 12, 29, 1, 0, 0, 0, time.UTC)
			f.srv.Close()
			f.srv = api.NewServer(f.store, api.ServerOptions{Clock: func() time.Time { return now }, Tracker: f.tracker, VCS: vcs.NewClient(f.gh.URL, vcs.StaticToken(f.gh.Token)), Workspaces: f.wsOpts, Stepped: true, Repos: []tickets.SyncRepo{{Repo: "acme/web", Project: "web"}}})
			t.Cleanup(f.srv.Close)
			if state != "absent" {
				f.gh.SetStatus(f.candidate.Base, state)
			}
			f.gh.SetStatus(f.candidate.Candidate, "success")
			f.step(t)
			if state == "success" {
				f.assertState(t, core.TicketDone)
				return
			}
			now = now.Add(31 * time.Minute)
			f.step(t)
			tk, err := f.srv.Tickets().Get(context.Background(), ticketRef)
			if err != nil {
				t.Fatal(err)
			}
			if tk.Hold != "needs_input" {
				t.Fatalf("base CI hold = %s, want needs_input", tk.Hold)
			}
			entries, err := f.journal.Stored(context.Background(), f.ref)
			if err != nil {
				t.Fatal(err)
			}
			raw, err := json.Marshal(entries)
			if err != nil {
				t.Fatal(err)
			}
			for _, want := range []string{"target_ci", "deadline", f.candidate.Base, "base"} {
				if !strings.Contains(string(raw), want) {
					t.Errorf("CI evidence lacks %s", want)
				}
			}
			if got := f.git(t, filepath.Join(f.root, "remote.git"), "rev-parse", "dev"); got != f.candidate.Base {
				t.Errorf("target without base CI = %s, want %s", got, f.candidate.Base)
			}
			f.gh.SetStatus(f.candidate.Base, "success")
			f.step(t)
			f.assertState(t, core.TicketDone)
		})
	}
}

func TestDaemonBlocksTheTargetQueueUntilPublishedCIGoesGreen(t *testing.T) {
	t.Parallel()
	for _, state := range []string{"failure", "cancelled", "pending", "absent"} {
		t.Run(state, func(t *testing.T) {
			t.Parallel()
			f := approvedPublication(t)
			second := addAcceptedPublication(t, f, "gh:acme/web#2", "dev")
			if _, err := f.srv.Tickets().SetPriority(context.Background(), "human:alex", ticketRef, "P0"); err != nil {
				t.Fatal(err)
			}
			f.gh.SetFile(".istari/pipeline.toml", "[delivery]\nmode = \"direct\"\ntarget_branch = \"dev\"\n[merge]\nmode = \"after_approval\"\nrequire_ci = true\n")
			now := time.Date(2026, 12, 29, 1, 0, 0, 0, time.UTC)
			f.srv.Close()
			f.srv = api.NewServer(f.store, api.ServerOptions{Clock: func() time.Time { return now }, Tracker: f.tracker, VCS: vcs.NewClient(f.gh.URL, vcs.StaticToken(f.gh.Token)), Workspaces: f.wsOpts, Stepped: true, Repos: []tickets.SyncRepo{{Repo: "acme/web", Project: "web"}}})
			t.Cleanup(f.srv.Close)
			f.gh.SetStatus(f.candidate.Base, "success")
			if state == "failure" || state == "cancelled" {
				f.gh.SetChecks(f.candidate.Candidate, githubtest.Check{Name: "target suite", Status: "completed", Conclusion: state, Log: "published-check-failed"})
			}
			if state == "pending" {
				f.gh.SetStatus(f.candidate.Candidate, "pending")
			}
			remote := filepath.Join(f.root, "remote.git")
			log := filepath.Join(f.root, "published-count")
			if err := os.WriteFile(filepath.Join(remote, "hooks", "pre-receive"), []byte("#!/bin/sh\necho push >> '"+log+"'\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			f.step(t)
			f.srv.Close()
			f.srv = api.NewServer(f.store, api.ServerOptions{Clock: func() time.Time { return now }, Tracker: f.tracker, VCS: vcs.NewClient(f.gh.URL, vcs.StaticToken(f.gh.Token)), Workspaces: f.wsOpts, Stepped: true, Repos: []tickets.SyncRepo{{Repo: "acme/web", Project: "web"}}})
			t.Cleanup(f.srv.Close)
			now = now.Add(31 * time.Minute)
			f.step(t)
			f.step(t)
			tk, err := f.srv.Tickets().Get(context.Background(), ticketRef)
			if err != nil {
				t.Fatal(err)
			}
			if tk.State == core.TicketDone || tk.Hold != "needs_input" {
				t.Fatalf("published CI state = %s/%s, want needs_input", tk.State, tk.Hold)
			}
			ref, err := tickets.ParseRef("gh:acme/web#2")
			if err != nil {
				t.Fatal(err)
			}
			entries, err := f.journal.Stored(context.Background(), ref)
			if err != nil {
				t.Fatal(err)
			}
			if c := journal.Summarize(entries).Candidate; c.Candidate != second.Candidate {
				t.Errorf("blocked queue rebuilt %s, want retained %s", c.Candidate, second.Candidate)
			}
			f.gh.SetChecks(f.candidate.Candidate)
			f.gh.SetStatus(f.candidate.Candidate, "success")
			f.step(t)
			f.assertState(t, core.TicketDone)
			data, err := os.ReadFile(log)
			if err != nil || string(data) != "push\n" {
				t.Errorf("target pushes = %q, %v, want one", data, err)
			}
			if got := f.git(t, remote, "rev-parse", "dev"); got != f.candidate.Candidate {
				t.Errorf("published target = %s, want %s", got, f.candidate.Candidate)
			}
		})
	}
}

func TestDaemonReconcilesAnUncertainPushWithoutPublishingAgain(t *testing.T) {
	t.Parallel()
	for _, accepted := range []bool{false, true} {
		t.Run(fmt.Sprint(accepted), func(t *testing.T) {
			t.Parallel()
			f := approvedPublication(t)
			c := f.candidate
			operation := "delivery-uncertain-1"
			intent := journal.PublicationEntry{CandidateIdentity: journal.CandidateIdentity{Base: c.Base, Candidate: c.Candidate, Round: c.Round}, Operation: operation, Target: "refs/heads/dev", Approval: "alex", Review: directTask("review"), Checks: c.Results}
			if err := f.journal.Append(context.Background(), f.ref, journal.Entry{Kind: journal.Note, Actor: "system", Text: "Delivery intent", Publication: &intent}); err != nil {
				t.Fatal(err)
			}
			if accepted {
				f.git(t, f.dir, "push", "origin", c.Candidate+":refs/heads/dev")
				seed := filepath.Join(f.root, "seed")
				f.git(t, seed, "fetch", "origin", "dev")
				f.git(t, seed, "checkout", "-B", "dev", "FETCH_HEAD")
				f.git(t, seed, "commit", "--allow-empty", "-m", "later remote work")
				f.git(t, seed, "push", "origin", "HEAD:dev")
			}
			remote := filepath.Join(f.root, "remote.git")
			log := filepath.Join(f.root, "unexpected-push")
			if err := os.WriteFile(filepath.Join(remote, "hooks", "pre-receive"), []byte("#!/bin/sh\necho unexpected >> '"+log+"'\nexit 1\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			if accepted {
				f.srv.Close()
				ctx := context.Background()
				f.store = withRuns(t)
				ts := core.NewTickets(f.store, core.TicketOptions{})
				if _, err := ts.Recover(ctx, "system", core.NewTicket{Ref: ticketRef, Title: "Recovered", Project: "web"}, core.TicketAwaitingApproval, ""); err != nil {
					t.Fatal(err)
				}
				if _, err := ts.SelectDelivery(ctx, "system", ticketRef, core.DeliverySettings{Mode: "direct", TargetBranch: "dev", TargetCITimeout: 30 * time.Minute}); err != nil {
					t.Fatal(err)
				}
				f.journal = journal.New(f.tracker, f.store, nil)
				if err := f.journal.Restore(ctx, f.ref); err != nil {
					t.Fatal(err)
				}
				f.srv = api.NewServer(f.store, api.ServerOptions{Tracker: f.tracker, VCS: vcs.NewClient(f.gh.URL, vcs.StaticToken(f.gh.Token)), Workspaces: f.wsOpts, Stepped: true, Repos: []tickets.SyncRepo{{Repo: "acme/web", Project: "web"}}})
				t.Cleanup(f.srv.Close)
			}
			f.step(t)
			f.step(t)
			if _, err := os.Stat(log); !os.IsNotExist(err) {
				t.Errorf("uncertain push was repeated: %v", err)
			}
			if accepted {
				f.assertState(t, core.TicketDone)
				return
			}
			tk, err := f.srv.Tickets().Get(context.Background(), ticketRef)
			if err != nil {
				t.Fatal(err)
			}
			if tk.State == core.TicketDone || tk.Hold != "needs_input" {
				t.Errorf("unknown outcome = %s/%s, want needs_input", tk.State, tk.Hold)
			}
		})
	}
}

func TestIssueClosureCannotCompleteUnconfirmedDirectDelivery(t *testing.T) {
	t.Parallel()
	f := approvedPublication(t)
	if _, err := f.srv.Tickets().SetHold(context.Background(), "human:alex", ticketRef, "paused"); err != nil {
		t.Fatal(err)
	}
	if err := f.srv.Step(context.Background(), api.LoopSync); err != nil {
		t.Fatal(err)
	}
	f.gh.HumanClose(1, "alex", "completed")
	if err := f.srv.Step(context.Background(), api.LoopSync); err != nil {
		t.Fatal(err)
	}
	tk, err := f.srv.Tickets().Get(context.Background(), ticketRef)
	if err != nil {
		t.Fatal(err)
	}
	if tk.State == core.TicketDone || tk.Hold != "paused" {
		t.Fatalf("closed direct ticket = %s/%s, want retained paused delivery", tk.State, tk.Hold)
	}
	entries, err := f.journal.Stored(context.Background(), f.ref)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, entry := range entries {
		if strings.Contains(entry.Text, "closure") && strings.Contains(entry.Text, "publication") {
			found = true
		}
	}
	if !found {
		t.Error("journal does not record closure separately from publication")
	}
}

func TestABlockedTargetDoesNotBlockAnotherTargetInTheSameRemote(t *testing.T) {
	t.Parallel()
	f := approvedPublication(t)
	f.git(t, f.dir, "push", "origin", f.candidate.Base+":refs/heads/release")
	f.gh.SetFile(".istari/pipeline.toml", "[delivery]\nmode = \"direct\"\ntarget_branch = \"dev\"\n[merge]\nmode = \"after_approval\"\nrequire_ci = true\n")
	now := time.Date(2026, 12, 29, 1, 0, 0, 0, time.UTC)
	f.srv.Close()
	f.srv = api.NewServer(f.store, api.ServerOptions{Clock: func() time.Time { return now }, Tracker: f.tracker, VCS: vcs.NewClient(f.gh.URL, vcs.StaticToken(f.gh.Token)), Workspaces: f.wsOpts, Stepped: true, Repos: []tickets.SyncRepo{{Repo: "acme/web", Project: "web"}}})
	t.Cleanup(f.srv.Close)
	f.gh.SetStatus(f.candidate.Base, "success")
	f.gh.SetStatus(f.candidate.Candidate, "failure")
	f.step(t)
	f.gh.SetFile(".istari/pipeline.toml", "[delivery]\nmode = \"direct\"\ntarget_branch = \"release\"\n[merge]\nmode = \"after_approval\"\nrequire_ci = true\n")
	now = now.Add(2 * time.Minute)
	second := addAcceptedPublication(t, f, "gh:acme/web#2", "release")
	f.gh.SetStatus(second.Candidate, "success")
	f.step(t)
	remote := filepath.Join(f.root, "remote.git")
	if got := f.git(t, remote, "rev-parse", "dev"); got != f.candidate.Candidate {
		t.Errorf("blocked target = %s, want %s", got, f.candidate.Candidate)
	}
	if got := f.git(t, remote, "rev-parse", "release"); got != second.Candidate {
		t.Errorf("independent target = %s, want %s", got, second.Candidate)
	}
}

func TestDaemonRestoresComponentLinksBeforeDirectPublication(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"package", "python release", "python extras", "python marker", "python extras and marker", "python source override", "python source list override", "python marker branch last", "python marker branch first", "python stale release", "submodule", "relative submodule", "restored relative submodule", "path"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			f := newDirectReviewFixture(t)
			ctx := context.Background()
			componentRemote, seed := filepath.Join(f.root, "component.git"), filepath.Join(f.root, "component-seed")
			f.git(t, f.root, "init", "--bare", "-b", "main", componentRemote)
			f.git(t, f.root, "clone", componentRemote, seed)
			if err := os.WriteFile(filepath.Join(seed, "package.json"), []byte(`{"name":"component","version":"1.2.3"}`), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(seed, "go.mod"), []byte("module github.com/acme/component\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(seed, "pyproject.toml"), []byte("[project]\nname = \"acme-component\"\nversion = \"1.2.3\"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			f.git(t, seed, "add", ".")
			f.git(t, seed, "commit", "-m", "component main")
			f.git(t, seed, "push", "origin", "main")
			componentMain := f.git(t, seed, "rev-parse", "HEAD")
			primaryRemote := filepath.Join(f.root, "remote.git")
			f.wsOpts.Remote = func(repo string) string {
				if repo == "acme/component" {
					return componentRemote
				}
				return primaryRemote
			}
			f.wsOpts.Projects = map[string][]string{"web": {"acme/web", "acme/component"}}
			component, err := f.srv.Tickets().Recover(ctx, "system", core.NewTicket{Ref: "gh:acme/component#2", Title: "Component"}, core.TicketInProgress, "")
			if err != nil {
				t.Fatal(err)
			}
			spaces := runner.NewWorkspaces(f.store, f.wsOpts)
			ws, err := spaces.Ensure(ctx, component)
			if err != nil {
				t.Fatal(err)
			}
			f.git(t, ws.Dir, "commit", "--allow-empty", "-m", "component branch")
			componentHead := f.git(t, ws.Dir, "rev-parse", "HEAD")
			f.git(t, ws.Dir, "push", "origin", "HEAD:"+ws.Branch)
			if _, err := f.srv.Tickets().Fire(ctx, "human:alex", component.Ref, "complete"); err != nil {
				t.Fatal(err)
			}
			if _, err := f.srv.Tickets().SetNeeds(ctx, "system", ticketRef, []string{component.Ref}, []string{component.Ref}); err != nil {
				t.Fatal(err)
			}
			switch kind {
			case "package":
				f.write(t, "package.json", `{"dependencies":{"component":"github:acme/component#`+ws.Branch+`"}}`)
			case "python release", "python extras", "python marker", "python extras and marker", "python source override", "python source list override", "python marker branch last", "python marker branch first", "python stale release":
				version := "1.2.3"
				if kind == "python stale release" {
					version = "1.2.2"
				}
				name := "acme-component"
				if kind == "python extras" || kind == "python extras and marker" {
					name += "[fast]"
				}
				if kind == "python marker" || kind == "python extras and marker" {
					version += "; python_version >= '3.10'"
				}
				manifest := "[project]\ndependencies = [\"" + name + "==" + version + "\"]\n"
				if kind == "python marker branch last" || kind == "python marker branch first" {
					release := "\"acme-component==1.2.3; sys_platform == 'darwin'\""
					branch := "\"acme-component @ git+https://github.com/acme/component.git@" + ws.Branch + "; sys_platform == 'linux'\""
					if kind == "python marker branch first" {
						release, branch = branch, release
					}
					manifest = "[project]\ndependencies = [" + release + ", " + branch + "]\n"
				}
				if kind == "python source override" {
					manifest += "[tool.uv.sources]\nacme-component = { git = \"https://github.com/acme/component.git\", branch = \"" + ws.Branch + "\" }\n"
				}
				if kind == "python source list override" {
					manifest += "[tool.uv.sources]\nacme-component = [{ index = \"pypi\", marker = \"sys_platform == 'darwin'\" }, { git = \"https://github.com/acme/component.git\", branch = \"" + ws.Branch + "\", marker = \"sys_platform == 'linux'\" }]\n"
				}
				f.write(t, "pyproject.toml", manifest)
				if err := journal.New(nil, f.store, nil).Append(ctx, tickets.Ref{Provider: "gh", Repo: "acme/component", Number: 2}, journal.Entry{Kind: journal.Note, Actor: "system", Text: "released as v1.2.3: component release"}); err != nil {
					t.Fatal(err)
				}
			case "submodule", "relative submodule", "restored relative submodule":
				remote := componentRemote
				if kind != "submodule" {
					remote = "../component.git"
				}
				f.write(t, ".gitmodules", "[submodule \"component\"]\npath = component\nurl = "+remote+"\n")
				if err := os.Mkdir(filepath.Join(f.dir, "component"), 0o755); err != nil {
					t.Fatal(err)
				}
				head := componentHead
				if kind == "restored relative submodule" {
					head = componentMain
				}
				f.git(t, f.dir, "update-index", "--add", "--cacheinfo", "160000,"+head+",component")
			case "path":
				f.write(t, "go.mod", "module github.com/acme/web\nrequire github.com/acme/component v1.2.3\nreplace github.com/acme/component => ../component\n")
			}
			f.git(t, f.dir, "add", ".")
			f.git(t, f.dir, "commit", "-m", "component link")
			f.candidate.SourceHead = f.git(t, f.dir, "rev-parse", "HEAD")
			f.candidate.Candidate = f.git(t, f.dir, "commit-tree", "HEAD^{tree}", "-p", f.candidate.Base, "-m", "Integrate ticket\n\nTicket: "+ticketRef)
			f.candidate.Results = &journal.CheckpointEntry{Commit: f.candidate.Candidate, Checks: map[string]string{"full": "green"}}
			if err := f.journal.Append(ctx, f.ref, journal.Entry{Kind: journal.Note, Actor: "system", Text: "Checked linked candidate", Candidate: &f.candidate}); err != nil {
				t.Fatal(err)
			}
			record, err := f.store.Get(ctx, "run", "review-run")
			if err != nil {
				t.Fatal(err)
			}
			var run runner.Run
			if err := json.Unmarshal(record.Data, &run); err != nil {
				t.Fatal(err)
			}
			run.ReviewInput = &journal.CandidateIdentity{Base: f.candidate.Base, Candidate: f.candidate.Candidate, Round: f.candidate.Round}
			raw, err := json.Marshal(run)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.store.Append(ctx, store.Event{Type: "run.started", Actor: "system"}, store.Change{Kind: "run", ID: record.ID, IfVersion: record.Version, Data: raw}); err != nil {
				t.Fatal(err)
			}
			f.srv.Close()
			f.srv = api.NewServer(f.store, api.ServerOptions{Tracker: f.tracker, VCS: vcs.NewClient(f.gh.URL, vcs.StaticToken(f.gh.Token)), Workspaces: f.wsOpts, Stepped: true, Repos: []tickets.SyncRepo{{Repo: "acme/web", Project: "web"}, {Repo: "acme/component", Project: "web"}}})
			t.Cleanup(f.srv.Close)
			f.gh.SetPermission("alex", "write")
			f.gh.SetFile(".istari/pipeline.toml", "[delivery]\nmode = \"direct\"\ntarget_branch = \"dev\"\n[merge]\nmode = \"after_approval\"\nrequire_ci = false\n")
			if code, body := f.submit(t, "standards: Clean.\nspec: Clean.\nfindings: []\n"); code != http.StatusOK {
				t.Fatalf("review = %d: %s", code, body)
			}
			f.finishReview(t)
			f.step(t)
			f.step(t)
			if code, body := f.call(t, "gate.approve", "", api.TaskActRequest{Actor: "human:alex", ID: directTask("approve")}); code != http.StatusOK {
				t.Fatalf("approval = %d: %s", code, body)
			}
			f.step(t)
			f.step(t)
			if kind == "path" || kind == "python release" || kind == "python extras" || kind == "python marker" || kind == "python extras and marker" || kind == "restored relative submodule" {
				f.assertState(t, core.TicketDone)
				if got := f.git(t, primaryRemote, "rev-parse", "dev"); got != f.candidate.Candidate {
					t.Errorf("published target = %s, want %s", got, f.candidate.Candidate)
				}
				return
			}
			if got := f.git(t, primaryRemote, "rev-parse", "dev"); got != f.candidate.Base {
				t.Errorf("target with unrestored %s link = %s, want unchanged %s", kind, got, f.candidate.Base)
			}
			if kind == "submodule" || kind == "relative submodule" {
				entries, err := f.journal.Stored(ctx, f.ref)
				if err != nil {
					t.Fatal(err)
				}
				c := journal.Summarize(entries).Candidate
				if c.Candidate == f.candidate.Candidate || c.Round == f.candidate.Round || c.Results == nil || c.Results.Red {
					t.Fatalf("restored candidate = %+v, journal %+v, want fresh identity and checks", c, entries)
				}
				if got := f.git(t, f.dir, "ls-tree", c.Candidate, "component"); !strings.Contains(got, componentMain) {
					t.Errorf("restored gitlink = %s, want component main %s", got, componentMain)
				}
			}
		})
	}
}

func (f *directReviewFixture) submitImplementation(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	f.write(t, "source.txt", "tested change\n")
	f.git(t, f.dir, "add", "source.txt")
	f.git(t, f.dir, "commit", "-m", "Implement ticket")
	source := f.git(t, f.dir, "rev-parse", "HEAD")
	lease := f.addRun(t, "implement-run", directTask("implement"), "implementer", "implementer-1", "impl-token", nil, nil)
	code, body := f.call(t, "delivery.submit", "impl-token", map[string]string{"actor": "agent:implementer-1"})
	if code != http.StatusOK {
		t.Fatalf("submit %d %s", code, body)
	}
	if err := json.Unmarshal([]byte(body), &f.candidate); err != nil {
		t.Fatal(err)
	}
	if f.candidate.Results == nil || len(f.candidate.Results.Checks) == 0 || f.candidate.Results.Red {
		t.Fatalf("missing checks %s", body)
	}
	code, body = f.call(t, "run.complete", "impl-token", map[string]any{"actor": "agent:implementer-1", "evidence": map[string]any{"head": source, "items": map[string]any{"criterion:1": map[string]string{"status": "done", "evidence": "candidate contains source.txt"}}}})
	if code != http.StatusOK {
		t.Fatalf("complete %d %s", code, body)
	}
	if err := runner.NewRuns(f.store, f.srv.Tasks(), nil).EndLeftRunning(ctx, "implementation ended"); err != nil {
		t.Fatal(err)
	}
	if err := f.srv.Tasks().Complete(ctx, lease); err != nil {
		t.Fatal(err)
	}
	f.step(t)
	f.assertState(t, core.TicketInReview)
	c := f.candidate
	f.reviewLease = f.addRun(t, "review-run", directTask("review"), "reviewer", "reviewer-1", "review-token", []string{directTask("implement"), directTask("verify")}, &journal.CandidateIdentity{Base: c.Base, Candidate: c.Candidate, Round: c.Round})
}
