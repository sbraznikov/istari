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
	ticketpkg "github.com/sbraznikov/istari/internal/tickets"
	"github.com/sbraznikov/istari/internal/tickets/github"
	"github.com/sbraznikov/istari/internal/tickets/github/githubtest"
	"github.com/sbraznikov/istari/internal/tickets/journal"
)

func TestDeliverySubmitRecordsASquashCandidateWithoutAPullRequest(t *testing.T) {
	t.Parallel()
	testDeliverySubmit(t, deliveryScenario{})
}

func TestDeliverySubmitAcceptsATargetWithoutMainAncestry(t *testing.T) {
	t.Parallel()
	testDeliverySubmit(t, deliveryScenario{checkName: "orphan"})
}

func TestDeliverySubmitIntegratesAnAdvancedTargetWithoutChangingTheSource(t *testing.T) {
	t.Parallel()
	testDeliverySubmit(t, deliveryScenario{advance: true})
}

func TestDeliverySubmitIntegratesAnAdvancedTargetWithoutUserGitConfiguration(t *testing.T) {
	// Not parallel: disables the process environment's Git configuration.
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "user.useConfigOnly")
	t.Setenv("GIT_CONFIG_VALUE_0", "true")
	t.Setenv("GIT_COMMITTER_NAME", "")
	t.Setenv("GIT_COMMITTER_EMAIL", "")
	testDeliverySubmit(t, deliveryScenario{advance: true})
}

func TestDeliverySubmitRefusesConflictsWithoutChangingTheSourceOrTarget(t *testing.T) {
	t.Parallel()
	testDeliverySubmit(t, deliveryScenario{advance: true, conflict: true})
}

func TestDeliverySubmitRunsFullChecksOnTheCandidate(t *testing.T) {
	t.Parallel()
	testDeliverySubmit(t, deliveryScenario{full: true})
}

func TestDeliverySubmitReadsFinalChecksFromTheTargetBase(t *testing.T) {
	t.Parallel()
	testDeliverySubmit(t, deliveryScenario{full: true, checkName: "target"})
}

func TestDeliverySubmitRecordsFailedFinalChecksWithoutAdvancingImplementation(t *testing.T) {
	t.Parallel()
	testDeliverySubmit(t, deliveryScenario{full: true, fail: true})
}

func TestDeliverySubmitPreservesRedFirstFailureForUnchangedContent(t *testing.T) {
	t.Parallel()
	for _, state := range []string{"red-first", "red-first-committed"} {
		t.Run(state, func(t *testing.T) {
			t.Parallel()
			testDeliverySubmit(t, deliveryScenario{full: true, checkName: state})
		})
	}
}

func TestDeliverySubmitDiagnosesARedSuiteAtTheRecordedTargetBase(t *testing.T) {
	t.Parallel()
	testDeliverySubmit(t, deliveryScenario{full: true, baseline: "green"})
}

func TestDeliverySubmitHoldsAndYieldsImplementationWhenTheBaseFailsTwice(t *testing.T) {
	t.Parallel()
	testDeliverySubmit(t, deliveryScenario{full: true, baseline: "red"})
}

func TestDeliverySubmitRetriesABaselineFailureBeforeHoldingTheTicket(t *testing.T) {
	t.Parallel()
	testDeliverySubmit(t, deliveryScenario{full: true, baseline: "flaky"})
}

type deliveryScenario struct {
	recover bool

	checkName string

	forbidden string

	missing    bool
	completion string

	advance  bool
	conflict bool
	full     bool
	fail     bool
	baseline string
}

func TestDeliverySubmitRestoresCandidatesFromTheTrackerAndRemote(t *testing.T) {
	t.Parallel()
	testDeliverySubmit(t, deliveryScenario{recover: true, full: true})
}

func TestDeliverySubmitFallsBackToTestWithoutFull(t *testing.T) {
	t.Parallel()
	testDeliverySubmit(t, deliveryScenario{full: true, checkName: "test"})
}

func TestDeliverySubmitRunsTestPlaceholdersWithoutSliceFiles(t *testing.T) {
	t.Parallel()
	testDeliverySubmit(t, deliveryScenario{full: true, checkName: "placeholder"})
}

func TestDeliveryOperationsEnforceModeAndRole(t *testing.T) {
	t.Parallel()
	for _, operation := range []string{"pr mode", "reviewer", "pr.open"} {
		t.Run(operation, func(t *testing.T) {
			t.Parallel()
			testDeliverySubmit(t, deliveryScenario{forbidden: operation})
		})
	}
}

func TestDirectCompletionRequiresRequirementEvidence(t *testing.T) {
	t.Parallel()
	testDeliverySubmit(t, deliveryScenario{completion: "missing evidence"})
}

func TestDirectCompletionAcceptsACheckedCandidateWithEvidenceWithoutAPullRequest(t *testing.T) {
	t.Parallel()
	testDeliverySubmit(t, deliveryScenario{completion: "success"})
}

func TestDirectCompletionRefusesChangedSourceAndIncompleteEvidence(t *testing.T) {
	t.Parallel()
	for _, state := range []string{"dirty", "stale", "incomplete", "round"} {
		t.Run(state, func(t *testing.T) {
			t.Parallel()
			testDeliverySubmit(t, deliveryScenario{completion: state})
		})
	}
}

func TestDirectCompletionRequiresASubmittedCandidate(t *testing.T) {
	t.Parallel()
	testDeliverySubmit(t, deliveryScenario{missing: true})
}

func testDeliverySubmit(t *testing.T, scenario deliveryScenario) {
	t.Helper()
	ctx := context.Background()
	root := t.TempDir()
	git := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "user.name=test", "-c", "user.email=test@example.com", "-C", dir}, args...)...)
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + root, "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0"}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	remote, seed := filepath.Join(root, "remote.git"), filepath.Join(root, "seed")
	git(root, "init", "--bare", "-b", "main", remote)
	git(root, "clone", remote, seed)
	git(seed, "commit", "--allow-empty", "-m", "main")
	artifact := filepath.Join(root, "checked")
	if scenario.full {
		if err := os.MkdirAll(filepath.Join(seed, ".istari"), 0o755); err != nil {
			t.Fatal(err)
		}
		config := "[checks]\nfull = \"git rev-parse HEAD > '" + artifact + "'; pwd >> '" + artifact + "'\"\n"
		if scenario.checkName == "test" {
			config = strings.Replace(config, "full =", "test =", 1)
		}
		if scenario.checkName == "placeholder" {
			config = "[checks]\ntest = \"echo {files}\"\n"
		}
		if strings.HasPrefix(scenario.checkName, "red-first") {
			config = "[checks]\ntest = \"echo {files}\"\nfull = \"true\"\n"
		}
		if scenario.baseline != "" {
			config = "[checks]\nfull = \"test ! -f second\"\n"
			if scenario.baseline == "green" {
				config = "[checks]\nfull = \"test ! -f main-only && test ! -f second\"\n"
				if err := os.WriteFile(filepath.Join(seed, "main-only"), []byte("main fails"), 0o644); err != nil {
					t.Fatal(err)
				}
				git(seed, "add", "main-only")
			}
			if scenario.baseline == "red" {
				config = "[checks]\nfull = \"echo checked >> '" + artifact + "'; echo baseline-failed; exit 1\"\n"
			}
			if scenario.baseline == "flaky" {
				command := "if test -f '" + artifact + ".retry'; then exit 0; fi; if test -f '" + artifact + "'; then touch '" + artifact + ".retry'; else touch '" + artifact + "'; fi; exit 1"
				config = "[checks]\nfull = \"" + command + "\"\n"
			}
		}
		for _, moment := range []string{"pr", "delivery", "both"} {
			at := `"` + moment + `"`
			if moment == "both" {
				at = `"pr", "delivery"`
			}
			config += "[checks." + moment + "]\nrun = \"echo checked >> '" + artifact + "." + moment + "'\"\nat = [" + at + "]\n"
		}
		config += "[checks.checkpoint]\nrun = \"echo checked >> '" + artifact + ".checkpoint'\"\nat = [\"checkpoint\"]\n"
		if scenario.fail {
			config += "[checks.reject]\nrun = \"echo final-check-failed; exit 1\"\nat = [\"delivery\"]\n"
		}
		if err := os.WriteFile(filepath.Join(seed, ".istari", "pipeline.toml"), []byte(config), 0o644); err != nil {
			t.Fatal(err)
		}
		git(seed, "add", ".istari/pipeline.toml")
		git(seed, "commit", "-m", "checks")
	}
	git(seed, "push", "origin", "main")
	if scenario.checkName == "orphan" {
		git(seed, "checkout", "--orphan", "dev")
	} else {
		git(seed, "checkout", "-b", "dev")
	}
	git(seed, "commit", "--allow-empty", "-m", "dev")
	if scenario.checkName == "target" {
		data, err := os.ReadFile(filepath.Join(seed, ".istari", "pipeline.toml"))
		if err != nil {
			t.Fatal(err)
		}
		config := string(data) + "[checks.target]\nrun = \"echo target > '" + artifact + ".target'\"\nat = [\"delivery\"]\n"
		if err := os.WriteFile(filepath.Join(seed, ".istari", "pipeline.toml"), []byte(config), 0o644); err != nil {
			t.Fatal(err)
		}
		git(seed, "add", ".istari/pipeline.toml")
		git(seed, "commit", "-m", "target checks")
	}
	if scenario.baseline == "green" {
		if err := os.Remove(filepath.Join(seed, "main-only")); err != nil {
			t.Fatal(err)
		}
		git(seed, "add", "-u")
		git(seed, "commit", "-m", "target baseline passes")
	}
	base := git(seed, "rev-parse", "HEAD")
	git(seed, "push", "origin", "dev")
	s := withRuns(t)
	gh := githubtest.New(t)
	gh.Seed("Direct ticket", checkedSplitBody, "alex", "istari:in_progress")
	tracker := github.New(github.Options{BaseURL: gh.URL, Token: gh.Token})
	tickets := core.NewTickets(s, core.TicketOptions{})
	tk, err := tickets.Recover(ctx, "system", core.NewTicket{Ref: ticketRef, Title: "Direct ticket"}, core.TicketInProgress, "")
	if err != nil {
		t.Fatal(err)
	}
	settings := core.DeliverySettings{Mode: "direct", TargetBranch: "dev"}
	if scenario.forbidden == "pr mode" {
		settings = core.DeliverySettings{Mode: "pull_request"}
	}
	tk, err = tickets.SelectDelivery(ctx, "system", tk.Ref, settings)
	if err != nil {
		t.Fatal(err)
	}
	if scenario.recover {
		ref, err := ticketpkg.ParseRef(ticketRef)
		if err != nil {
			t.Fatal(err)
		}
		if err := journal.New(tracker, s, nil).Append(ctx, ref, journal.Entry{Kind: journal.Note, Actor: "system", Text: "Delivery settings selected", Delivery: &settings}); err != nil {
			t.Fatal(err)
		}
	}
	opts := runner.WorkspaceOptions{DataDir: t.TempDir(), Remote: func(string) string { return remote }}
	ws, err := runner.NewWorkspaces(s, opts).Ensure(ctx, tk)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"first", "second"} {
		if err := os.WriteFile(filepath.Join(ws.Dir, name), []byte(name), 0o644); err != nil {
			t.Fatal(err)
		}
		git(ws.Dir, "add", name)
		git(ws.Dir, "commit", "-m", name)
	}
	if strings.HasPrefix(scenario.checkName, "red-first") {
		if err := os.WriteFile(filepath.Join(ws.Dir, "passing_test.sh"), []byte("true\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if scenario.checkName == "red-first-committed" {
			git(ws.Dir, "add", "passing_test.sh")
			git(ws.Dir, "commit", "-m", "add passing test")
		}
	}
	source := git(ws.Dir, "rev-parse", "HEAD")
	if scenario.advance {
		name := "target"
		if scenario.conflict {
			name = "first"
		}
		if err := os.WriteFile(filepath.Join(seed, name), []byte("target change"), 0o644); err != nil {
			t.Fatal(err)
		}
		git(seed, "add", name)
		git(seed, "commit", "-m", "advance target")
		base = git(seed, "rev-parse", "HEAD")
		git(seed, "push", "origin", "dev")
	}
	tasks := core.NewTasks(s, core.TaskOptions{})
	if _, err := tasks.Create(ctx, "system", core.NewTask{ID: "implement", Ticket: ticketRef, Role: "implementer"}); err != nil {
		t.Fatal(err)
	}
	lease, err := tasks.Claim(ctx, "agent:implementer-1", "implement")
	if err != nil {
		t.Fatal(err)
	}
	run := runner.Run{ID: "run", Task: "implement", Ticket: ticketRef, Role: "implementer", Profile: "implementer-1", Dir: ws.Dir, State: runner.RunRunning, Started: time.Now()}
	if scenario.forbidden == "reviewer" {
		run.Role = "reviewer"
	}
	raw, err := json.Marshal(run)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte("token"))
	if _, err := s.Append(ctx, store.Event{Type: "run.started", Actor: "system"}, store.Change{Kind: "run", ID: run.ID, Data: raw}, store.Change{Kind: "run_token", ID: hex.EncodeToString(sum[:]), Data: json.RawMessage(`{"run":"run"}`)}); err != nil {
		t.Fatal(err)
	}
	srv := api.NewServer(s, api.ServerOptions{Tracker: tracker, Workspaces: opts})
	t.Cleanup(srv.Close)
	if scenario.missing {
		req := httptest.NewRequest(http.MethodPost, "/v1/run.complete", strings.NewReader(`{"actor":"agent:implementer-1"}`))
		req.Header.Set("Authorization", "Bearer token")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusConflict {
			t.Fatalf("completion without a candidate = %d: %s", rec.Code, rec.Body)
		}
		return
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/delivery.submit", strings.NewReader(`{"actor":"agent:implementer-1"}`))
	if scenario.forbidden == "pr.open" {
		req = httptest.NewRequest(http.MethodPost, "/v1/pr.open", strings.NewReader(`{"actor":"agent:implementer-1","title":"Direct ticket","body":"## Summary\n\nWork.\n\n## Evidence\n\nTests.\n\n## Merge Danger\n\ntwo-way, repository"}`))
	}
	req.Header.Set("Authorization", "Bearer token")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if scenario.forbidden != "" {
		want := http.StatusConflict
		if scenario.forbidden == "reviewer" {
			want = http.StatusForbidden
		}
		if rec.Code != want {
			t.Fatalf("forbidden operation = %d: %s, want %d", rec.Code, rec.Body, want)
		}
		if scenario.forbidden == "pr.open" && !strings.Contains(rec.Body.String(), "direct") {
			t.Fatalf("direct PR refusal = %s", rec.Body)
		}
		return
	}
	if strings.HasPrefix(scenario.checkName, "red-first") {
		if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "verify_red") {
			t.Fatalf("red-first submission = %d: %s", rec.Code, rec.Body)
		}
		ref, err := ticketpkg.ParseRef(ticketRef)
		if err != nil {
			t.Fatal(err)
		}
		j := journal.New(tracker, s, nil)
		before, err := j.Stored(ctx, ref)
		if err != nil {
			t.Fatal(err)
		}
		repeat := httptest.NewRequest(http.MethodPost, "/v1/delivery.submit", strings.NewReader(`{"actor":"agent:implementer-1"}`))
		repeat.Header.Set("Authorization", "Bearer token")
		response := httptest.NewRecorder()
		srv.ServeHTTP(response, repeat)
		if response.Code != http.StatusConflict || !strings.Contains(response.Body.String(), "verify_red") {
			t.Fatalf("unchanged red-first submission = %d: %s", response.Code, response.Body)
		}
		after, err := j.Stored(ctx, ref)
		if err != nil {
			t.Fatal(err)
		}
		if len(after) != len(before) {
			t.Errorf("journal entries = %d, want %d", len(after), len(before))
		}
		checkpoint := after[len(after)-1].Checkpoint
		if checkpoint == nil || !checkpoint.Red || checkpoint.Checks["verify_red"] != "red" || checkpoint.Content == "" {
			t.Fatalf("saved red-first result = %+v", checkpoint)
		}
		if refs := git(remote, "for-each-ref", "refs/heads/istari/candidates"); refs != "" {
			t.Errorf("candidate refs = %s, want none", refs)
		}
		task, err := tasks.Get(ctx, "implement")
		if err != nil {
			t.Fatal(err)
		}
		if task.State != core.TaskClaimed {
			t.Errorf("implementation state = %s, want claimed", task.State)
		}
		return
	}
	if scenario.baseline != "" {
		if rec.Code == http.StatusOK {
			t.Fatalf("red suite submission = %d: %s", rec.Code, rec.Body)
		}
		ref, err := ticketpkg.ParseRef(ticketRef)
		if err != nil {
			t.Fatal(err)
		}
		entries, err := journal.New(tracker, s, nil).Stored(ctx, ref)
		if err != nil {
			t.Fatal(err)
		}
		var last *journal.CandidateEntry
		for _, entry := range entries {
			if entry.Candidate != nil {
				last = entry.Candidate
			}
		}
		want := "green"
		if scenario.baseline == "flaky" {
			if _, err := os.Stat(artifact + ".retry"); err != nil {
				t.Fatalf("baseline retry: %v", err)
			}
		}
		if scenario.baseline == "red" {
			want = "red"
			ticket, err := tickets.Get(ctx, ticketRef)
			if err != nil {
				t.Fatal(err)
			}
			if ticket.Hold != "needs_input" {
				t.Errorf("ticket hold = %s, want needs_input", ticket.Hold)
			}
			task, err := tasks.Get(ctx, "implement")
			if err != nil {
				t.Fatal(err)
			}
			if task.State == core.TaskCompleted {
				t.Errorf("task state = %s, want incomplete", task.State)
			}
			request := httptest.NewRequest(http.MethodPost, "/v1/run.show", strings.NewReader(`{"id":"run"}`))
			request.Header.Set("Authorization", "Bearer token")
			response := httptest.NewRecorder()
			srv.ServeHTTP(response, request)
			var yielded runner.Run
			if err := json.Unmarshal(response.Body.Bytes(), &yielded); err != nil {
				t.Fatal(err)
			}
			if response.Code != http.StatusOK || yielded.Yielded == "" {
				t.Fatalf("yielded run = %d: %s", response.Code, response.Body)
			}
		}
		if last == nil || last.Results == nil || last.Results.Main == nil || last.Results.Main.Commit != base || last.Results.Main.Result != want {
			t.Fatalf("base diagnosis = %+v", last)
		}
		if want == "green" {
			ticket, err := tickets.Get(ctx, ticketRef)
			if err != nil {
				t.Fatal(err)
			}
			if ticket.Hold != "" {
				t.Errorf("ticket hold = %s, want none", ticket.Hold)
			}
		}
		if scenario.baseline == "red" {
			if last.Results.Main.Output != "baseline-failed" {
				t.Errorf("base output = %q, want baseline-failed", last.Results.Main.Output)
			}
			data, err := os.ReadFile(artifact)
			if err != nil {
				t.Fatal(err)
			}
			if string(data) != "checked\nchecked\nchecked\n" {
				t.Fatalf("initial suite runs = %q, want candidate and two baseline runs", data)
			}
			unhold := httptest.NewRequest(http.MethodPost, "/v1/ticket.unhold", strings.NewReader(`{"actor":"human:alex","ref":"`+ticketRef+`","reason":"needs_input"}`))
			cleared := httptest.NewRecorder()
			srv.ServeHTTP(cleared, unhold)
			if cleared.Code != http.StatusOK {
				t.Fatalf("unhold = %d: %s", cleared.Code, cleared.Body)
			}
			repeat := httptest.NewRequest(http.MethodPost, "/v1/delivery.submit", strings.NewReader(`{"actor":"agent:implementer-1"}`))
			repeat.Header.Set("Authorization", "Bearer token")
			response := httptest.NewRecorder()
			srv.ServeHTTP(response, repeat)
			if response.Code != http.StatusConflict {
				t.Fatalf("repeat red submission = %d: %s", response.Code, response.Body)
			}
			data, err = os.ReadFile(artifact)
			if err != nil {
				t.Fatal(err)
			}
			if string(data) != "checked\nchecked\nchecked\nchecked\n" {
				t.Errorf("repeat suite runs = %q, want one new candidate run", data)
			}
		}
		return
	}
	if scenario.fail {
		if rec.Code == http.StatusOK {
			t.Fatalf("failed checks submission = %d: %s", rec.Code, rec.Body)
		}
		ref, err := ticketpkg.ParseRef(ticketRef)
		if err != nil {
			t.Fatal(err)
		}
		entries, err := journal.New(tracker, s, nil).Stored(ctx, ref)
		if err != nil {
			t.Fatal(err)
		}
		last := entries[len(entries)-1].Candidate
		if last == nil || last.Results == nil || !last.Results.Red || last.Results.Failures["reject"] != "final-check-failed" {
			t.Fatalf("failed candidate = %+v", last)
		}
		task, err := tasks.Get(ctx, "implement")
		if err != nil {
			t.Fatal(err)
		}
		if task.State != core.TaskClaimed {
			t.Errorf("implementation state = %s, want claimed", task.State)
		}
		completion := httptest.NewRequest(http.MethodPost, "/v1/run.complete", strings.NewReader(`{"actor":"agent:implementer-1","evidence":{"head":"`+source+`","items":{"criterion:1":{"status":"done","evidence":"checked"}}}}`))
		completion.Header.Set("Authorization", "Bearer token")
		blocked := httptest.NewRecorder()
		srv.ServeHTTP(blocked, completion)
		if blocked.Code != http.StatusConflict || !strings.Contains(blocked.Body.String(), "delivery submit") {
			t.Fatalf("failed candidate completion = %d: %s", blocked.Code, blocked.Body)
		}
		repeat := httptest.NewRequest(http.MethodPost, "/v1/delivery.submit", strings.NewReader(`{"actor":"agent:implementer-1"}`))
		repeat.Header.Set("Authorization", "Bearer token")
		response := httptest.NewRecorder()
		srv.ServeHTTP(response, repeat)
		if response.Code != http.StatusConflict {
			t.Fatalf("repeat failed submission = %d: %s", response.Code, response.Body)
		}
		data, err := os.ReadFile(artifact + ".delivery")
		if err != nil {
			t.Fatal(err)
		}
		if string(data) != "checked\n" {
			t.Errorf("unchanged failed candidate checks = %q, want one run", data)
		}
		return
	}
	if scenario.conflict {
		if rec.Code == http.StatusOK {
			t.Fatalf("conflicting submission = %d: %s", rec.Code, rec.Body)
		}
		if refs := git(remote, "for-each-ref", "refs/heads/istari/candidates"); refs != "" {
			t.Errorf("candidate refs = %s, want none", refs)
		}
		if head := git(ws.Dir, "rev-parse", "HEAD"); head != source {
			t.Errorf("source = %s, want %s", head, source)
		}
		if status := git(ws.Dir, "status", "--porcelain"); status != "" {
			t.Errorf("source status = %s, want clean", status)
		}
		if target := git(remote, "rev-parse", "refs/heads/dev"); target != base {
			t.Errorf("target = %s, want %s", target, base)
		}
		return
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("submit = %d: %s", rec.Code, rec.Body)
	}
	var got journal.CandidateEntry
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Mode != "direct" || got.Target != "dev" || got.Base != base || got.SourceBranch != ws.Branch || got.SourceHead != source || got.Candidate == "" || got.Round != "implement" {
		t.Fatalf("submission = %+v", got)
	}
	for _, value := range []string{base, got.Candidate, "direct", "dev"} {
		if !strings.Contains(gh.Issue(1).Body, value) {
			t.Errorf("work state does not contain %s", value)
		}
	}
	if scenario.checkName == "placeholder" {
		if got.Results == nil || got.Results.Checks["test"] != "green" || len(got.Results.Durations) == 0 {
			t.Fatalf("placeholder check results = %+v", got.Results)
		}
	} else if scenario.full {
		data, err := os.ReadFile(artifact)
		if err != nil {
			t.Fatal(err)
		}
		lines := strings.Fields(string(data))
		if len(lines) != 2 || lines[0] != got.Candidate || lines[1] == ws.Dir {
			t.Fatalf("checked head and directory = %s", data)
		}
		if scenario.checkName == "target" {
			data, err := os.ReadFile(artifact + ".target")
			if err != nil || string(data) != "target\n" {
				t.Fatalf("target check = %q, %v, want target", data, err)
			}
		}
		for _, moment := range []string{"pr", "delivery", "both", "checkpoint"} {
			data, err := os.ReadFile(artifact + "." + moment)
			if err != nil {
				t.Fatal(err)
			}
			if string(data) != "checked\n" {
				t.Errorf("%s check output = %q, want one execution", moment, data)
			}
		}
	}
	if parents := git(remote, "rev-list", "--parents", "-n", "1", got.Ref); parents != got.Candidate+" "+base {
		t.Fatalf("candidate parents = %s", parents)
	}
	if !scenario.advance {
		if tree := git(remote, "rev-parse", got.Ref+"^{tree}"); tree != git(ws.Dir, "rev-parse", "HEAD^{tree}") {
			t.Fatalf("candidate tree = %s", tree)
		}
	}
	if scenario.advance {
		for _, name := range []string{"target", "first", "second"} {
			if content := git(remote, "show", got.Ref+":"+name); content == "" {
				t.Errorf("candidate file %s is empty", name)
			}
		}
		if head := git(ws.Dir, "rev-parse", "HEAD"); head != source {
			t.Errorf("source = %s, want %s", head, source)
		}
		if status := git(ws.Dir, "status", "--porcelain"); status != "" {
			t.Errorf("source status = %s, want clean", status)
		}
		if target := git(remote, "rev-parse", "refs/heads/dev"); target != base {
			t.Errorf("target = %s, want %s", target, base)
		}
	}
	if message := git(remote, "show", "-s", "--format=%B", got.Ref); !strings.Contains(message, "Ticket: "+ticketRef) {
		t.Fatalf("message = %s", message)
	}
	ref, err := ticketpkg.ParseRef(ticketRef)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := journal.New(tracker, s, nil).Stored(ctx, ref)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(entries)
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{source, got.Candidate, base, ws.Branch, "checkpoint"} {
		if !strings.Contains(string(encoded), value) {
			t.Errorf("journal does not contain %s: %s", value, encoded)
		}
	}
	if scenario.recover {
		before := len(gh.Issue(1).Comments)
		f := recoverSplit(t, gh, gh.URL)
		restoredTicket, err := f.tickets.Get(ctx, ticketRef)
		if err != nil {
			t.Fatal(err)
		}
		opts.DataDir = t.TempDir()
		restoredWorkspace, err := runner.NewWorkspaces(f.store, opts).Ensure(ctx, restoredTicket)
		if err != nil {
			t.Fatal(err)
		}
		if object := git(restoredWorkspace.Dir, "rev-parse", "refs/remotes/origin/"+strings.TrimPrefix(got.Ref, "refs/heads/")); object != got.Candidate {
			t.Fatalf("restored candidate = %s, want %s", object, got.Candidate)
		}
		if _, err := f.tasks.Create(ctx, "system", core.NewTask{ID: "implement", Ticket: ticketRef, Role: "implementer"}); err != nil {
			t.Fatal(err)
		}
		if _, err := f.tasks.Claim(ctx, "agent:implementer-1", "implement"); err != nil {
			t.Fatal(err)
		}
		run.Dir = restoredWorkspace.Dir
		raw, err := json.Marshal(run)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.store.Append(ctx, store.Event{Type: "run.started", Actor: "system"}, store.Change{Kind: "run", ID: run.ID, Data: raw}, store.Change{Kind: "run_token", ID: hex.EncodeToString(sum[:]), Data: json.RawMessage(`{"run":"run"}`)}); err != nil {
			t.Fatal(err)
		}
		restoredServer := api.NewServer(f.store, api.ServerOptions{Tracker: tracker, Workspaces: opts})
		t.Cleanup(restoredServer.Close)
		req := httptest.NewRequest(http.MethodPost, "/v1/delivery.submit", strings.NewReader(`{"actor":"agent:implementer-1"}`))
		req.Header.Set("Authorization", "Bearer token")
		rec := httptest.NewRecorder()
		restoredServer.ServeHTTP(rec, req)
		var candidate journal.CandidateEntry
		if err := json.Unmarshal(rec.Body.Bytes(), &candidate); err != nil {
			t.Fatal(err)
		}
		if rec.Code != http.StatusOK || candidate.Candidate != got.Candidate || len(gh.Issue(1).Comments) != before {
			t.Fatalf("restored submission = %d: %s; comments = %d, want %d", rec.Code, rec.Body, len(gh.Issue(1).Comments), before)
		}
		if err := os.WriteFile(filepath.Join(restoredWorkspace.Dir, "third"), []byte("third"), 0o644); err != nil {
			t.Fatal(err)
		}
		req = httptest.NewRequest(http.MethodPost, "/v1/delivery.submit", strings.NewReader(`{"actor":"agent:implementer-1"}`))
		req.Header.Set("Authorization", "Bearer token")
		updated := httptest.NewRecorder()
		restoredServer.ServeHTTP(updated, req)
		var fresh journal.CandidateEntry
		if err := json.Unmarshal(updated.Body.Bytes(), &fresh); err != nil {
			t.Fatal(err)
		}
		if updated.Code != http.StatusOK || fresh.SourceHead == source || fresh.Candidate == got.Candidate {
			t.Fatalf("changed source submission = %d: %s", updated.Code, updated.Body)
		}
		if old := git(remote, "rev-parse", got.Ref); old != got.Candidate {
			t.Errorf("previous candidate = %s, want %s", old, got.Candidate)
		}
		data, err := os.ReadFile(artifact)
		if err != nil {
			t.Fatal(err)
		}
		if lines := strings.Fields(string(data)); len(lines) != 2 || lines[0] != fresh.Candidate {
			t.Errorf("fresh candidate checks = %s", data)
		}
		return
	}
	if scenario.completion != "" {
		completionToken := "token"
		if scenario.completion == "round" {
			if err := tasks.Complete(ctx, lease); err != nil {
				t.Fatal(err)
			}
			if _, err := tasks.Create(ctx, "system", core.NewTask{ID: "next", Ticket: ticketRef, Role: "implementer"}); err != nil {
				t.Fatal(err)
			}
			if _, err := tasks.Claim(ctx, "agent:implementer-1", "next"); err != nil {
				t.Fatal(err)
			}
			next := run
			next.ID, next.Task = "next-run", "next"
			raw, err := json.Marshal(next)
			if err != nil {
				t.Fatal(err)
			}
			completionToken = "next-token"
			sum := sha256.Sum256([]byte(completionToken))
			if _, err := s.Append(ctx, store.Event{Type: "run.started", Actor: "system"}, store.Change{Kind: "run", ID: next.ID, Data: raw}, store.Change{Kind: "run_token", ID: hex.EncodeToString(sum[:]), Data: json.RawMessage(`{"run":"next-run"}`)}); err != nil {
				t.Fatal(err)
			}
		}
		body := `{"actor":"agent:implementer-1"}`
		want := http.StatusConflict
		if scenario.completion == "dirty" || scenario.completion == "stale" {
			if err := os.WriteFile(filepath.Join(ws.Dir, "changed"), []byte("changed"), 0o644); err != nil {
				t.Fatal(err)
			}
			if scenario.completion == "stale" {
				git(ws.Dir, "add", "changed")
				git(ws.Dir, "commit", "-m", "change after submission")
			}
		}
		if scenario.completion == "success" {
			want = http.StatusOK
		}
		if scenario.completion != "missing evidence" {
			body = `{"actor":"agent:implementer-1","evidence":{"head":"` + source + `","items":{"criterion:1":{"status":"done","evidence":"candidate contains the feature"}}}}`
		}
		if scenario.completion == "incomplete" {
			body = `{"actor":"agent:implementer-1","evidence":{"head":"` + source + `","items":{"criterion:1":{"status":"open","evidence":"still needs work"}}}}`
		}
		req := httptest.NewRequest(http.MethodPost, "/v1/run.complete", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+completionToken)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("completion = %d: %s, want %d", rec.Code, rec.Body, want)
		}
		if want == http.StatusOK {
			repeat := httptest.NewRequest(http.MethodPost, "/v1/run.complete", strings.NewReader(body))
			repeat.Header.Set("Authorization", "Bearer token")
			response := httptest.NewRecorder()
			srv.ServeHTTP(response, repeat)
			if response.Code != http.StatusOK {
				t.Fatalf("repeat completion = %d: %s", response.Code, response.Body)
			}
			mutation := httptest.NewRequest(http.MethodPost, "/v1/delivery.submit", strings.NewReader(`{"actor":"agent:implementer-1"}`))
			mutation.Header.Set("Authorization", "Bearer token")
			blocked := httptest.NewRecorder()
			srv.ServeHTTP(blocked, mutation)
			if blocked.Code != http.StatusConflict {
				t.Fatalf("submission after completion = %d: %s", blocked.Code, blocked.Body)
			}
		}
		return
	}
	if !scenario.advance && !scenario.full {
		req := httptest.NewRequest(http.MethodPost, "/v1/delivery.submit", strings.NewReader(`{"actor":"agent:implementer-1"}`))
		req.Header.Set("Authorization", "Bearer token")
		repeated := httptest.NewRecorder()
		srv.ServeHTTP(repeated, req)
		if repeated.Code != http.StatusOK {
			t.Fatalf("repeat submission = %d: %s", repeated.Code, repeated.Body)
		}
		var candidate struct{ Candidate string }
		if err := json.Unmarshal(repeated.Body.Bytes(), &candidate); err != nil {
			t.Fatal(err)
		}
		if candidate.Candidate != got.Candidate {
			t.Errorf("repeat candidate = %s, want %s", candidate.Candidate, got.Candidate)
		}
	}
}
