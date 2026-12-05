package main_test

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sbraznikov/istari/internal/api"
	"github.com/sbraznikov/istari/internal/runner"
	"github.com/sbraznikov/istari/internal/store"
	"github.com/sbraznikov/istari/internal/tickets/github/githubtest"
)

// waitingOf returns what ticket ref waits for (spec section 9), after it
// checks that the column WAITING of istari ticket list, the line "Waiting
// for" of istari ticket show and the field waiting of both with --json give
// the same value.
func waitingOf(t *testing.T, d *daemon, ref string) string {
	t.Helper()
	var shown struct{ Waiting string }
	d.mustCLI(t, &shown, "ticket", "show", ref)
	var listed []struct{ Ref, Waiting string }
	d.mustCLI(t, &listed, "ticket", "list")
	inList := "(not listed)"
	for _, tk := range listed {
		if tk.Ref == ref {
			inList = tk.Waiting
		}
	}
	if inList != shown.Waiting {
		t.Fatalf("ticket list --json gives %s the waiting %q, ticket show --json %q", ref, inList, shown.Waiting)
	}
	out, stderr, code := d.cli(t, "ticket", "show", ref)
	if code != 0 {
		t.Fatalf("ticket show %s: exit %d: %s", ref, code, stderr)
	}
	if want := "Waiting for: " + shown.Waiting + "\n"; !strings.Contains(out, want) {
		t.Fatalf("ticket show %s lacks the line %q:\n%s", ref, want, out)
	}
	out, stderr, code = d.cli(t, "ticket", "list")
	if code != 0 {
		t.Fatalf("ticket list: exit %d: %s", code, stderr)
	}
	lines := strings.Split(out, "\n")
	column := strings.Index(lines[0], "WAITING")
	if column < 0 {
		t.Fatalf("ticket list has no column WAITING:\n%s", out)
	}
	for _, line := range lines[1:] {
		if strings.HasPrefix(line, ref+" ") {
			if len(line) < column || strings.TrimSpace(line[column:]) != shown.Waiting {
				t.Fatalf("the column WAITING of ticket list for %s is not %q:\n%s", ref, shown.Waiting, out)
			}
			return shown.Waiting
		}
	}
	t.Fatalf("ticket list does not list %s:\n%s", ref, out)
	return ""
}

func TestATicketHeldForInputWaitsForItsOldestOpenQuestion(t *testing.T) {
	t.Parallel()
	d, _, n, _, _ := specApprovalHeld(t)
	ref := fmt.Sprintf("gh:%s#%d", githubtest.Repo, n)
	if got, want := waitingOf(t, d, ref), "hold: needs_input (spec approval: SPEC-TEXT: 4.3 says a feature file exists.)"; got != want {
		t.Fatalf("the ticket waits for %q, want %q", got, want)
	}
}

func TestATicketWaitsForItsOpenNeedsItsHoldAndNothingWhenFinished(t *testing.T) {
	t.Parallel()
	n := newNeededTicket(t)
	if got, want := waitingOf(t, n.d, n.depRef), fmt.Sprintf("hold: waiting_dependency (#%d)", n.need); got != want {
		t.Fatalf("the dependent ticket waits for %q, want %q", got, want)
	}
	if got, want := waitingOf(t, n.d, n.needRef), "hold: paused"; got != want {
		t.Fatalf("the paused ticket waits for %q, want %q", got, want)
	}
	n.d.mustCLI(t, nil, "ticket", "cancel", n.needRef)
	if got, want := waitingOf(t, n.d, n.needRef), "-"; got != want {
		t.Fatalf("the canceled ticket waits for %q, want %q", got, want)
	}
}

func TestATicketInVerifyWaitsForTheChecksThatStillRunAndTicketListAsksGitHubNothing(t *testing.T) {
	t.Parallel()
	d, gh, n, log := implementFixture(t, "test -f feature.txt", implementerOpens)
	ref := fmt.Sprintf("gh:%s#%d", githubtest.Repo, n)
	waitFor(t, d, log, "verify task after the pull request", func() bool { return taskState(t, d, ref, "verify") == "ready" })
	endedRuns(t, d, log, "implementer", 1)
	if got, want := waitingOf(t, d, ref), "verify: CI pending"; got != want {
		t.Fatalf("before the PR watch knows the checks the ticket waits for %q, want %q", got, want)
	}
	pr := findPull(gh)
	gh.SetHeadSHA(pr, "h1")
	gh.SetChecks("h1",
		githubtest.Check{Name: "lint", Status: "completed", Conclusion: "success"},
		githubtest.Check{Name: "race", Status: "in_progress"},
	)
	d.step(t, "watch")
	before := len(gh.Counted())
	if got, want := waitingOf(t, d, ref), "verify: CI pending (race)"; got != want {
		t.Fatalf("while race runs the ticket waits for %q, want %q", got, want)
	}
	if got := gh.Counted()[before:]; len(got) != 0 {
		t.Fatalf("ticket list and ticket show sent requests to GitHub: %v", got)
	}
}

func TestATicketWithARedHeadWaitsForItsReworkRound(t *testing.T) {
	t.Parallel()
	d, gh, n, log := implementFixture(t, "test -f feature.txt", implementerOpens)
	ref := fmt.Sprintf("gh:%s#%d", githubtest.Repo, n)
	waitFor(t, d, log, "verify task after the pull request", func() bool { return taskState(t, d, ref, "verify") == "ready" })
	endedRuns(t, d, log, "implementer", 1)
	d.mustCLI(t, nil, "pause", "--all") // no run claims the rework task
	pr := findPull(gh)
	gh.SetHeadSHA(pr, "h1")
	gh.SetChecks("h1", githubtest.Check{Name: "race", Status: "completed", Conclusion: "failure", Log: "--- FAIL: TestRace"})
	d.step(t, "watch")
	d.step(t, "pipeline") // the red head starts a rework round
	waitFor(t, d, log, "ready implement task of the rework round", func() bool { return taskState(t, d, ref, "implementer") == "ready" })
	if got, want := waitingOf(t, d, ref), "verify: CI red, rework round"; got != want {
		t.Fatalf("after a red head the ticket waits for %q, want %q", got, want)
	}
}

func TestATicketWaitsForTheGitHubReviewOrItsMerge(t *testing.T) {
	t.Parallel()
	d := startDaemon(t, newDataDir(t)) //nolint:forbidigo // no project and no due timer: no loop pass decides the outcome
	approving, merging := "gh:acme/web#1", "gh:acme/web#2"
	createTicket(t, d, approving)
	createTicket(t, d, merging)
	d.createTaskOf(t, approving, "s_0123456789_r1_approve", "human")
	d.createTaskOf(t, merging, "s_9876543210_r1_merge", "merge")
	if got, want := waitingOf(t, d, approving), "approval: GitHub review"; got != want {
		t.Fatalf("with an open approve task the ticket waits for %q, want %q", got, want)
	}
	d.mustCLI(t, nil, "task", "claim", "s_9876543210_r1_merge", "--actor", "system")
	if got, want := waitingOf(t, d, merging), "merge: queued"; got != want {
		t.Fatalf("with an open merge task the ticket waits for %q, want %q", got, want)
	}
}

func TestATicketThatAutoModeRefusedWaitsWithTheFailedConditions(t *testing.T) {
	t.Parallel()
	r := recoverWith(t, cleanReviewer, "in_review", "[defaults.merge]\nmode = \"auto\"\n", func(gh *githubtest.Server, pr int) {
		gh.SetHeadSHA(pr, "h1")
		gh.SetChecks("h1", githubtest.Check{Name: "test", Status: "completed", Conclusion: "success"})
		gh.SetPullFiles(pr, githubtest.File{Path: "feature.txt", Additions: 1})
	})
	// No size label: auto mode refuses the size.
	r.d.mustCLI(t, nil, "sync")
	r.d.step(t, "watch")    // green CI
	r.d.step(t, "pipeline") // the review task
	r.d.waitForEvents(t, r.ref.String(), "task.completed", 1)
	r.d.step(t, "pipeline") // T8
	r.d.step(t, "pipeline") // auto: refused, the approve task waits for a human
	if got, want := waitingOf(t, r.d, r.ref.String()), "approval: auto-merge refused (size)"; got != want {
		events, _, _ := r.d.cli(t, "tail", "--ticket", r.ref.String())
		t.Fatalf("the refused ticket waits for %q, want %q\nevents:\n%s", got, want, events)
	}
	// A new head arrives while the approve task stays open: the refusal was
	// of h1, so it does not apply to h2 (spec 9, "auto mode refused the head").
	r.gh.SetHeadSHA(r.pr, "h2")
	r.gh.SetChecks("h2", githubtest.Check{Name: "test", Status: "in_progress"}) // the watch records a head with checks
	r.d.step(t, "watch")
	if got, want := waitingOf(t, r.d, r.ref.String()), "approval: GitHub review"; got != want {
		t.Fatalf("after a new head the ticket waits for %q, want %q", got, want)
	}
}

func TestATicketThatAutoModeRefusedForTwoConditionsWaitsWithBothAndAsksGitHubNothing(t *testing.T) {
	t.Parallel()
	r := recoverWith(t, cleanReviewer, "in_review", "[defaults.merge]\nmode = \"auto\"\n", func(gh *githubtest.Server, pr int) {
		gh.SetHeadSHA(pr, "h1")
		gh.SetChecks("h1", githubtest.Check{Name: "test", Status: "completed", Conclusion: "success"})
		gh.SetPullFiles(pr, githubtest.File{Path: "feature.txt", Additions: 1})
		gh.SetFile(".istari/pipeline.toml", "[merge]\nirreversible_paths = [\"feature.txt\"]\n")
	})
	// No size label and a diff on an irreversible path: auto mode refuses both.
	r.d.mustCLI(t, nil, "sync")
	r.d.step(t, "watch")    // green CI
	r.d.step(t, "pipeline") // the review task
	r.d.waitForEvents(t, r.ref.String(), "task.completed", 1)
	r.d.step(t, "pipeline") // T8
	r.d.step(t, "pipeline") // auto: refused, the approve task waits for a human
	before := len(r.gh.Counted())
	if got, want := waitingOf(t, r.d, r.ref.String()), "approval: auto-merge refused (size, irreversible_paths)"; got != want {
		events, _, _ := r.d.cli(t, "tail", "--ticket", r.ref.String())
		t.Fatalf("the refused ticket waits for %q, want %q\nevents:\n%s", got, want, events)
	}
	if got := r.gh.Counted()[before:]; len(got) != 0 {
		t.Fatalf("ticket list and ticket show sent requests to GitHub: %v", got)
	}
}

func TestInAutoModeATicketWaitsForTheCIOfTheMainHeadAndMergesWhenItIsGreen(t *testing.T) {
	t.Parallel()
	r := recoverWith(t, cleanReviewer, "in_review", "[defaults.merge]\nmode = \"auto\"\n", func(gh *githubtest.Server, pr int) {
		gh.SetHeadSHA(pr, "h1")
		gh.SetChecks("h1", githubtest.Check{Name: "test", Status: "completed", Conclusion: "success"})
		gh.SetPullFiles(pr, githubtest.File{Path: "feature.txt", Additions: 1})
		gh.SetMainHead("m1")
		gh.SetChecks("m1", githubtest.Check{Name: "race", Status: "completed", Conclusion: "failure"})
	})
	r.gh.HumanAddLabel(r.ref.Number, "alex", "size:S")
	r.d.mustCLI(t, nil, "sync")
	r.d.step(t, "watch")    // green CI of the pull request, red CI of main
	r.d.step(t, "pipeline") // the review task
	r.d.waitForEvents(t, r.ref.String(), "task.completed", 1)
	r.d.step(t, "pipeline") // T8
	r.d.step(t, "pipeline") // auto: every condition is met, the merge waits for main
	if got, want := waitingOf(t, r.d, r.ref.String()), "approval: auto-merge waits for main CI (red)"; got != want {
		events, _, _ := r.d.cli(t, "tail", "--ticket", r.ref.String())
		t.Fatalf("with a red main the ticket waits for %q, want %q\nevents:\n%s", got, want, events)
	}
	if r.gh.Issue(r.pr).Merged {
		t.Fatal("the pull request merged while the CI of main is red")
	}
	r.gh.SetCheck("m1", "race", "in_progress", "") // a rerun of the main head
	r.d.step(t, "watch")
	r.d.step(t, "pipeline")
	if got, want := waitingOf(t, r.d, r.ref.String()), "approval: auto-merge waits for main CI (running)"; got != want {
		t.Fatalf("while the CI of main runs the ticket waits for %q, want %q", got, want)
	}
	if r.gh.Issue(r.pr).Merged {
		t.Fatal("the pull request merged while the CI of main runs")
	}
	r.gh.SetCheck("m1", "race", "completed", "success")
	r.d.step(t, "watch")
	r.d.step(t, "pipeline")
	var tk struct{ State string }
	r.d.mustCLI(t, &tk, "ticket", "show", r.ref.String())
	if tk.State != "done" || !r.gh.Issue(r.pr).Merged {
		events, _, _ := r.d.cli(t, "tail", "--ticket", r.ref.String())
		t.Fatalf("with a green main the ticket is %s, merged %v; want merged and done\nevents:\n%s", tk.State, r.gh.Issue(r.pr).Merged, events)
	}
}

func TestInAutoModeACancelledCIRunOfTheMainHeadMakesTheMergeWaitAsARedOne(t *testing.T) {
	t.Parallel()
	r := recoverWith(t, cleanReviewer, "in_review", "[defaults.merge]\nmode = \"auto\"\n", func(gh *githubtest.Server, pr int) {
		gh.SetHeadSHA(pr, "h1")
		gh.SetChecks("h1", githubtest.Check{Name: "test", Status: "completed", Conclusion: "success"})
		gh.SetPullFiles(pr, githubtest.File{Path: "feature.txt", Additions: 1})
		gh.SetMainHead("m1")
		gh.SetChecks("m1", githubtest.Check{Name: "race", Status: "completed", Conclusion: "cancelled"})
	})
	r.gh.HumanAddLabel(r.ref.Number, "alex", "size:S")
	r.d.mustCLI(t, nil, "sync")
	r.d.step(t, "watch")    // green CI of the pull request, cancelled CI of main
	r.d.step(t, "pipeline") // the review task
	r.d.waitForEvents(t, r.ref.String(), "task.completed", 1)
	r.d.step(t, "pipeline") // T8
	r.d.step(t, "pipeline") // auto: every condition is met, the merge waits for main
	events, _, _ := r.d.cli(t, "tail", "--ticket", r.ref.String())
	if got, want := waitingOf(t, r.d, r.ref.String()), "approval: auto-merge waits for main CI (red)"; got != want {
		t.Fatalf("with a cancelled main run the ticket waits for %q, want %q\nevents:\n%s", got, want, events)
	}
	if r.gh.Issue(r.pr).Merged {
		t.Fatal("the pull request merged while the CI run of main is cancelled")
	}
	if strings.Contains(events, "merge.auto_refused") {
		t.Fatalf("auto mode refused the merge for a cancelled main run; want a wait\nevents:\n%s", events)
	}
}

func TestInAutoModeAFailedReadOfTheMainHeadGivesItsCauseInTheWaitingValue(t *testing.T) {
	t.Parallel()
	r := recoverWith(t, cleanReviewer, "in_review", "[defaults.merge]\nmode = \"auto\"\n", func(gh *githubtest.Server, pr int) {
		gh.SetHeadSHA(pr, "h1")
		gh.SetChecks("h1", githubtest.Check{Name: "test", Status: "completed", Conclusion: "success"})
		gh.SetPullFiles(pr, githubtest.File{Path: "feature.txt", Additions: 1})
		gh.FailMainHead("boom")
	})
	r.gh.HumanAddLabel(r.ref.Number, "alex", "size:S")
	r.d.mustCLI(t, nil, "sync")
	r.d.stepStatus(t, "watch") // green CI of the pull request; the read of main fails, and the step reports it
	r.d.step(t, "pipeline")    // the review task
	r.d.waitForEvents(t, r.ref.String(), "task.completed", 1)
	r.d.step(t, "pipeline") // T8
	r.d.step(t, "pipeline") // auto: every condition is met, the merge waits for main
	before := len(r.gh.Counted())
	got := waitingOf(t, r.d, r.ref.String())
	if want := "approval: auto-merge waits for main CI (read failed: "; !strings.HasPrefix(got, want) || !strings.Contains(got, "boom") || !strings.HasSuffix(got, ")") {
		events, _, _ := r.d.cli(t, "tail", "--ticket", r.ref.String())
		t.Fatalf("with a failed read of main the ticket waits for %q, want %q with the cause boom\nevents:\n%s", got, want+"…boom…)", events)
	}
	if got := r.gh.Counted()[before:]; len(got) != 0 {
		t.Fatalf("ticket list and ticket show sent requests to GitHub: %v", got)
	}
	if r.gh.Issue(r.pr).Merged {
		t.Fatal("the pull request merged while the CI of main is not known")
	}
}

func TestThePRWatchReadsTheMainHeadOnlyWhenATicketWaitsForAnAutoMerge(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, mode, state string
		reads             bool
	}{
		{"after_approval mode, a ticket in review", "after_approval", "in_review", false},
		{"auto mode, a ticket in progress", "auto", "in_progress", false},
		{"auto mode, a ticket in review", "auto", "in_review", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := recoverWith(t, cleanReviewer, tc.state, fmt.Sprintf("[defaults.merge]\nmode = %q\n", tc.mode), func(gh *githubtest.Server, pr int) {
				gh.SetHeadSHA(pr, "h1")
				gh.SetChecks("h1", githubtest.Check{Name: "test", Status: "in_progress"})
				gh.SetMainHead("m1")
				gh.SetChecks("m1", githubtest.Check{Name: "race", Status: "completed", Conclusion: "success"})
			})
			before := len(r.gh.Counted())
			r.d.step(t, "watch")
			read := slices.Contains(r.gh.Counted()[before:], "POST /graphql")
			recorded := len(r.d.eventTypes(t, r.ref.String(), "vcs.main_checks_read")) > 0
			if read != tc.reads || recorded != tc.reads {
				t.Fatalf("the watch step read the main head %v and recorded it %v, want %v\nrequests: %v", read, recorded, tc.reads, r.gh.Counted()[before:])
			}
		})
	}
}

func TestATicketWaitsForTheAgentThatHoldsItsTaskOrForAFreeSlot(t *testing.T) {
	t.Parallel()
	d := startDaemon(t, newDataDir(t)) //nolint:forbidigo // no project and no due timer: no loop pass decides the outcome
	ref := "gh:acme/web#1"
	createTicket(t, d, ref)
	// The IDs have the form of the pipeline's tasks: s_<hash>_r<round>_<stage>.
	d.createTaskOf(t, ref, "s_0123456789_r1_review", "reviewer")
	if got, want := waitingOf(t, d, ref), "review: queued"; got != want {
		t.Fatalf("with a ready review task the ticket waits for %q, want %q", got, want)
	}
	d.createTaskOf(t, ref, "s_0123456789_r1_implement", "implementer")
	d.mustCLI(t, nil, "task", "claim", "s_0123456789_r1_implement", "--actor", "agent:implementer-1")
	if got, want := waitingOf(t, d, ref), "agent: implementer-1 (implement)"; got != want {
		t.Fatalf("with a claimed implement task the ticket waits for %q, want %q", got, want)
	}
}

// appendEvent appends e to the log of the daemon's data directory, as the
// runner of the daemon does.
func appendEvent(t *testing.T, dataDir string, e store.Event) {
	t.Helper()
	s, err := store.Open(filepath.Join(dataDir, api.DatabaseName))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close() //nolint:errcheck // only read back through the daemon
	if _, err := s.Append(context.Background(), e); err != nil {
		t.Fatal(err)
	}
}

func TestATicketWhoseRunIsInACheckWaitsForTheCheckUntilItEnds(t *testing.T) {
	t.Parallel()
	dataDir := newDataDir(t)
	d := startDaemon(t, dataDir) //nolint:forbidigo // no project and no due timer: no loop pass decides the outcome
	ref := "gh:acme/web#1"
	createTicket(t, d, ref)
	task := "s_0123456789_r1_implement"
	d.createTaskOf(t, ref, task, "implementer")
	d.mustCLI(t, nil, "task", "claim", task, "--actor", "agent:implementer-1")
	check := func(typ, payload string, at time.Time) {
		appendEvent(t, dataDir, store.Event{Type: typ, At: at, Actor: "system", Project: "web", Ticket: ref, Task: task, Run: "r_1", Payload: json.RawMessage(payload)})
	}
	started := time.Now().Add(-3*time.Minute - 10*time.Second)
	check(runner.EventCheckStarted, `{"check":"typecheck","moment":"checkpoint"}`, started.Add(-5*time.Second))
	check(runner.EventCheckEnded, `{"check":"typecheck","moment":"checkpoint","result":"green","took":4}`, started.Add(-time.Second))
	check(runner.EventCheckStarted, `{"check":"flaky","moment":"checkpoint"}`, started)
	if got, want := waitingOf(t, d, ref), "checkpoint: flaky running 3m"; got != want {
		t.Fatalf("with flaky running the ticket waits for %q, want %q", got, want)
	}
	check(runner.EventCheckEnded, `{"check":"flaky","moment":"checkpoint","result":"red","took":190}`, time.Now())
	check(runner.EventCheckStarted, `{"check":"full","moment":"pr"}`, time.Now().Add(-45*time.Second))
	// The daemon reads its own clock a moment later: allow up to 10 seconds.
	got := waitingOf(t, d, ref)
	var secs int
	if _, err := fmt.Sscanf(got, "pr open: full running %ds", &secs); err != nil || secs < 45 || secs > 55 || got != fmt.Sprintf("pr open: full running %ds", secs) {
		t.Fatalf("with full running at pr open the ticket waits for %q, want %q", got, "pr open: full running 45s")
	}
	check(runner.EventCheckEnded, `{"check":"full","moment":"pr","result":"green","took":45}`, time.Now())
	if got, want := waitingOf(t, d, ref), "agent: implementer-1 (implement)"; got != want {
		t.Fatalf("after the checks ended the ticket waits for %q, want %q", got, want)
	}
}
