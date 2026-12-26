package main_test

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sbraznikov/istari/internal/tickets/github/githubtest"
)

// cleanReviewer submits a report without findings.
const cleanReviewer = `#!/bin/sh
[ "$1" = "--version" ] && { echo "0.0.0 (fake)"; exit 0; }
istari=%[1]q
log=%[2]q
if [ "$ISTARI_ROLE" = reviewer ]; then
  "$istari" review submit --file - >> "$log" 2>&1 <<'REPORT'
` + validReport + `
REPORT
  "$istari" complete "reviewed" >> "$log" 2>&1
fi
echo '{"type":"result","subtype":"success","is_error":false,"session_id":"s1","num_turns":1,"result":"ok","total_cost_usd":0.01,"usage":{"input_tokens":1,"output_tokens":1}}'
`

// approvalWait is a ticket recovered in awaiting_approval, whose pull
// request is at head h1 in a repository kim owns by CODEOWNERS, and a ticket
// that needs it, on a stepped daemon whose merge method is "merge".
type approvalWait struct {
	reviewed
	branch string
	depRef string
}

func newApprovalWait(t *testing.T) *approvalWait {
	t.Helper()
	return newApprovalWaitWith(t, "", nil)
}

// newApprovalWaitWith is newApprovalWait with extra appended to the config
// and setup run on the fake GitHub before the daemon starts.
func newApprovalWaitWith(t *testing.T, extra string, setup func(gh *githubtest.Server)) *approvalWait {
	t.Helper()
	return newApprovalWaitAgent(t, silentReviewer, extra, setup)
}

// newApprovalWaitAgent is newApprovalWaitWith whose claude is agent.
func newApprovalWaitAgent(t *testing.T, agent, extra string, setup func(gh *githubtest.Server)) *approvalWait {
	t.Helper()
	return newApprovalWaitIn(t, agent, fmt.Sprintf("[[project]]\nname = \"web\"\nrepo = %q\n", githubtest.Repo), extra, setup)
}

// newApprovalWaitIn is newApprovalWaitAgent whose config has project as its
// project block.
func newApprovalWaitIn(t *testing.T, agent, project, extra string, setup func(gh *githubtest.Server)) *approvalWait {
	t.Helper()
	w := &approvalWait{}
	w.reviewed = recoverIn(t, agent, "awaiting_approval", project, "[defaults.merge]\nmethod = \"merge\"\n"+extra, func(gh *githubtest.Server, pr int) {
		if setup != nil {
			setup(gh)
		}
		gh.SetFile(".github/CODEOWNERS", "* @kim\n")
		gh.SetHeadSHA(pr, "h1")
		gh.SetChecks("h1", githubtest.Check{Name: "test", Status: "completed", Conclusion: "success"}) // the merge queue merges a green head (spec 4.9)
		w.branch = gh.Issue(pr).Branch
		need := strings.Split(w.branch, "/")[1]
		body := strings.Replace(strings.SplitN(conforming, "\n", 2)[1], "- Needs: none", "- Needs: #"+need, 1)
		w.depRef = fmt.Sprintf("gh:%s#%d", githubtest.Repo, gh.Seed("Use rate limits", body, "alex"))
	})
	w.d.mustCLI(t, nil, "sync")
	w.d.step(t, "pipeline") // the recovered state's tasks and worktree
	if st := w.state(t, w.ref.String()); st != "awaiting_approval" {
		t.Fatalf("the recovered ticket is %s, want awaiting_approval\n%s", st, w.d.stderr)
	}
	return w
}

func (w *approvalWait) state(t *testing.T, ref string) string {
	t.Helper()
	var tk struct{ State string }
	w.d.mustCLI(t, &tk, "ticket", "show", ref)
	return tk.State
}

// worktree returns the ticket's workspace as istari lists it.
func (w *approvalWait) worktree(t *testing.T) (state, dir, branch string) {
	t.Helper()
	var list []struct{ Ticket, State, Branch, Dir string }
	w.d.mustCLI(t, &list, "workspace", "list")
	for _, ws := range list {
		if ws.Ticket == w.ref.String() {
			return ws.State, ws.Dir, ws.Branch
		}
	}
	t.Fatalf("workspace list = %+v, without %s", list, w.ref)
	return "", "", ""
}

func TestOptionalCIAfterApprovalMergesWithAbsentPendingOrFailedChecks(t *testing.T) {
	t.Parallel()
	for _, status := range []string{"absent", "pending", "failure"} {
		t.Run(status, func(t *testing.T) {
			t.Parallel()
			w := newApprovalWaitWith(t, "require_ci = false\n", nil)
			w.gh.SetChecks("h1")
			switch status {
			case "pending":
				w.gh.SetChecks("h1", githubtest.Check{Name: "test", Status: "in_progress"})
			case "failure":
				w.gh.SetChecks("h1", githubtest.Check{Name: "test", Status: "completed", Conclusion: "failure"})
			}
			w.gh.AddReview(w.pr, "kim", "APPROVED")
			w.d.step(t, "watch")
			w.d.step(t, "pipeline")
			if st := w.state(t, w.ref.String()); st != "done" || !w.gh.Issue(w.pr).Merged {
				t.Fatalf("optional %s CI: state %s, merged %v, want done and merged\n%s", status, st, w.gh.Issue(w.pr).Merged, w.d.stderr)
			}
		})
	}
}

func TestAfterApprovalAnOwnersApprovalOfTheHeadMergesAndFinishesTheTicket(t *testing.T) {
	t.Parallel()
	w := newApprovalWait(t)
	_, dir, branch := w.worktree(t)
	if !exists(dir) {
		t.Fatalf("the awaiting ticket has no worktree at %s", dir)
	}
	w.gh.AddReview(w.pr, "kim", "APPROVED")
	w.d.step(t, "watch")    // the watch sees the approval
	w.d.step(t, "pipeline") // istari merges, the ticket is done, its worktree goes
	if pr := w.gh.Issue(w.pr); !pr.Merged || pr.MergeMethod != "merge" {
		t.Fatalf("the pull request is merged %v with %q, want merged with the configured merge\n%s", pr.Merged, pr.MergeMethod, w.d.stderr)
	}
	if st := w.state(t, w.ref.String()); st != "done" {
		t.Fatalf("after istari's merge the ticket is %s, want done (T11)\n%s", st, w.d.stderr)
	}
	if !slices.Contains(w.gh.DeletedBranches(), w.branch) {
		t.Fatalf("deleted branches = %v, want the remote %s", w.gh.DeletedBranches(), w.branch)
	}
	if state, _, _ := w.worktree(t); state != "removed" || exists(dir) {
		t.Fatalf("the worktree is %s, its directory there: %v; want removed", state, exists(dir))
	}
	clone := filepath.Join(w.d.dataDir, "repos", "acme", "web.git")
	if out, err := exec.Command("git", "-C", clone, "branch", "--list", branch).Output(); err != nil || strings.TrimSpace(string(out)) != "" {
		t.Fatalf("the local branch %s: %q, %v; want gone", branch, out, err)
	}
	w.d.step(t, "pipeline") // the dependent's need is done: it starts (T3)
	if st := w.state(t, w.depRef); st != "planning" {
		t.Fatalf("the ticket that needs the merged one is %s, want planning\n%s", st, w.d.stderr)
	}
	w.d.mustCLI(t, nil, "sync")
	if i := w.gh.Issue(w.ref.Number); i.State != "closed" || i.StateReason != "completed" {
		t.Fatalf("the issue is %s/%s, want closed as completed", i.State, i.StateReason)
	}
}

// plannerBriefLogger logs the planner's brief and ends its run.
const plannerBriefLogger = `#!/bin/sh
[ "$1" = "--version" ] && { echo "0.0.0 (fake)"; exit 0; }
log=%[2]q
if [ "$ISTARI_ROLE" = planner ]; then
  printf 'BRIEF START\n%%s\nBRIEF END\n' "$*" >> "$log"
fi
echo '{"type":"result","subtype":"success","is_error":false,"session_id":"s1","num_turns":1,"result":"ok","total_cost_usd":0.01,"usage":{"input_tokens":1,"output_tokens":1}}'
`

func TestTheDependentStartsOnlyAfterItsHardNeedIsDoneAndItsBriefNamesTheMergeCommit(t *testing.T) {
	t.Parallel()
	w := newApprovalWaitAgent(t, plannerBriefLogger, "", nil)
	var dep struct{ State, Hold string }
	w.d.mustCLI(t, &dep, "ticket", "show", w.depRef)
	if dep.State != "ready" || dep.Hold != "waiting_dependency" {
		t.Fatalf("before its need is done the dependent ticket is %s, hold %q; want ready on waiting_dependency", dep.State, dep.Hold)
	}
	var runs []agentRun
	w.d.mustCLI(t, &runs, "run", "list")
	if len(runs) != 0 {
		t.Fatalf("runs = %+v before the need is done, want none", runs)
	}
	w.gh.AddReview(w.pr, "kim", "APPROVED")
	w.d.step(t, "watch")
	w.d.step(t, "pipeline") // istari merges the need at head h1
	w.d.step(t, "pipeline") // the dependent starts (T3), its planner runs
	if st := w.state(t, w.depRef); st != "planning" {
		t.Fatalf("after the merge of its need the dependent ticket is %s, want planning\n%s", st, w.d.stderr)
	}
	endedRuns(t, w.d, w.log, "planner", 1)
	out, err := os.ReadFile(w.log)
	if err != nil {
		t.Fatal(err)
	}
	briefs := strings.Split(string(out), "BRIEF START")
	brief := briefs[len(briefs)-1]
	if !strings.Contains(brief, "## Done needs") || !strings.Contains(brief, "- "+w.ref.String()+" Add rate limits: merge commit merge-h1") {
		t.Fatalf("the planner's brief does not name the done need %s with its merge commit merge-h1:\n%s", w.ref, brief)
	}
}

// With done_when = released the merged need is done only after a release
// that contains its merge commit, and the dependent's brief names the
// release version (spec 4.1, T17; spec 4.4).
func TestWithDoneWhenReleasedTheNeedIsDoneAfterItsReleaseAndTheBriefNamesTheVersion(t *testing.T) {
	t.Parallel()
	project := fmt.Sprintf("[[project]]\nname = \"web\"\n\n  [[project.repos]]\n  repo = %q\n  done_when = \"released\"\n", githubtest.Repo)
	w := newApprovalWaitIn(t, plannerBriefLogger, project, "", nil)
	need := func(when, state, hold string) {
		t.Helper()
		var tk struct{ State, Hold string }
		w.d.mustCLI(t, &tk, "ticket", "show", w.ref.String())
		if tk.State != state || tk.Hold != hold {
			t.Fatalf("%s the need is %s, hold %q; want %s, hold %q\n%s", when, tk.State, tk.Hold, state, hold, w.d.stderr)
		}
	}
	w.gh.AddReview(w.pr, "kim", "APPROVED")
	w.d.step(t, "watch")
	w.d.step(t, "pipeline") // istari merges the need at head h1
	if !w.gh.Issue(w.pr).Merged {
		t.Fatalf("the pull request is not merged\n%s", w.d.stderr)
	}
	need("after the merge", "awaiting_approval", "waiting_release")
	w.d.mustCLI(t, nil, "sync")
	w.gh.HumanClose(w.ref.Number, "kim", "completed") // as "Closes #N" of the merged pull request does
	w.d.mustCLI(t, nil, "sync")
	w.d.mustCLI(t, nil, "sync")
	need("after the syncs", "awaiting_approval", "waiting_release")
	if i := w.gh.Issue(w.ref.Number); !slices.Contains(i.Labels, "istari:hold:waiting_release") || slices.ContainsFunc(i.Comments, func(c githubtest.Comment) bool { return strings.Contains(c.Body, "istari undid") }) {
		t.Fatalf("the issue has the labels %v and the comments %+v; want the hold label and no undo", i.Labels, i.Comments)
	}
	w.d.step(t, "pipeline")
	need("before a release", "awaiting_approval", "waiting_release")
	if st := w.state(t, w.depRef); st != "ready" {
		t.Fatalf("before the release of its need the dependent is %s, want ready", st)
	}

	w.gh.AddRelease(githubtest.Release{Tag: "v2.0.0", Commits: []string{"merge-h1"}})
	w.d.step(t, "pipeline") // the release has the merge commit: T17
	need("after the release", "done", "")
	w.d.step(t, "pipeline") // the dependent starts (T3), its planner runs
	if st := w.state(t, w.depRef); st != "planning" {
		t.Fatalf("after the release of its need the dependent is %s, want planning\n%s", st, w.d.stderr)
	}
	endedRuns(t, w.d, w.log, "planner", 1)
	out, err := os.ReadFile(w.log)
	if err != nil {
		t.Fatal(err)
	}
	briefs := strings.Split(string(out), "BRIEF START")
	if brief := briefs[len(briefs)-1]; !strings.Contains(brief, "- "+w.ref.String()+" Add rate limits: merge commit merge-h1, version v2.0.0") {
		t.Fatalf("the planner's brief does not name the need %s with its merge commit and version v2.0.0:\n%s", w.ref, brief)
	}
}

// A human finishes a ticket that waits for a release: after the merge closed
// its issue, they reopen it and close it as completed (spec 4.1, T16).
func TestAHumansCloseAfterAReopenFinishesATicketThatWaitsForARelease(t *testing.T) {
	t.Parallel()
	project := fmt.Sprintf("[[project]]\nname = \"web\"\n\n  [[project.repos]]\n  repo = %q\n  done_when = \"released\"\n", githubtest.Repo)
	w := newApprovalWaitIn(t, plannerBriefLogger, project, "", nil)
	need := func(when, state, hold string) {
		t.Helper()
		var tk struct{ State, Hold string }
		w.d.mustCLI(t, &tk, "ticket", "show", w.ref.String())
		if tk.State != state || tk.Hold != hold {
			t.Fatalf("%s the ticket is %s, hold %q; want %s, hold %q\n%s", when, tk.State, tk.Hold, state, hold, w.d.stderr)
		}
	}
	w.gh.SetPermission("kim", "write")
	w.gh.AddReview(w.pr, "kim", "APPROVED")
	w.d.step(t, "watch")
	w.d.step(t, "pipeline") // istari merges the ticket at head h1
	w.d.mustCLI(t, nil, "sync")
	w.gh.HumanClose(w.ref.Number, "kim", "completed") // as "Closes #N" of the merged pull request does
	w.d.mustCLI(t, nil, "sync")
	need("after the close of the merge", "awaiting_approval", "waiting_release")
	w.gh.HumanReopen(w.ref.Number, "kim")
	w.d.mustCLI(t, nil, "sync")
	need("after the reopen", "awaiting_approval", "waiting_release")
	w.gh.HumanClose(w.ref.Number, "kim", "completed")
	w.d.mustCLI(t, nil, "sync")
	need("after the human's close", "done", "")
	var events []struct {
		Actor   string
		Payload struct{ Trigger string }
	}
	w.d.mustCLI(t, &events, "tail", "--ticket", w.ref.String(), "--type", "ticket.transitioned")
	if last := events[len(events)-1]; last.Actor != "human:kim" || last.Payload.Trigger != "complete" {
		t.Fatalf("the last transition is %+v, want complete by human:kim (T16)", last)
	}
	if i := w.gh.Issue(w.ref.Number); i.State != "closed" || !slices.Contains(i.Labels, "istari:done") {
		t.Fatalf("the issue is %s with the labels %v; want closed with istari:done", i.State, i.Labels)
	}
}

func TestAHumanCancellationAfterTheMergeStaysCanceledAfterARelease(t *testing.T) {
	t.Parallel()
	project := fmt.Sprintf("[[project]]\nname = \"web\"\n\n  [[project.repos]]\n  repo = %q\n  done_when = \"released\"\n", githubtest.Repo)
	w := newApprovalWaitIn(t, plannerBriefLogger, project, "", nil)
	w.gh.SetPermission("kim", "write")
	w.gh.AddReview(w.pr, "kim", "APPROVED")
	w.d.step(t, "watch")
	w.d.step(t, "pipeline")
	w.d.mustCLI(t, nil, "sync")
	w.gh.HumanClose(w.ref.Number, "kim", "not_planned")
	w.d.mustCLI(t, nil, "sync")
	w.d.step(t, "watch")
	for range 3 {
		w.d.mustCLI(t, nil, "sync")
	}
	w.gh.AddRelease(githubtest.Release{Tag: "v2.0.0", Commits: []string{"merge-h1"}})
	w.d.step(t, "pipeline")
	w.d.step(t, "pipeline")
	var tk struct{ State, Hold string }
	w.d.mustCLI(t, &tk, "ticket", "show", w.ref.String())
	if tk.State != "canceled" || tk.Hold != "" {
		t.Fatalf("after the release the ticket is %s/%q, want canceled without a hold", tk.State, tk.Hold)
	}
	if state := w.state(t, w.depRef); state != "ready" {
		t.Fatalf("dependent state = %s, want ready", state)
	}
}

func TestAnApprovedPullRequestBehindMainIsUpdatedAndMergesAfterTheFreshCIRun(t *testing.T) {
	t.Parallel()
	w := newApprovalWait(t)
	w.gh.SetBehind(w.pr, 1) // another pull request merged into main
	w.gh.AddReview(w.pr, "kim", "APPROVED")
	w.d.step(t, "watch")
	w.d.step(t, "pipeline") // approve completes; the merge queue updates the branch
	if got := w.gh.Updates(); !slices.Equal(got, []int{w.pr}) || w.gh.Issue(w.pr).Merged {
		t.Fatalf("updates %v, merged %v; want the branch updated from main and nothing merged\n%s", got, w.gh.Issue(w.pr).Merged, w.d.stderr)
	}
	updated := w.gh.Issue(w.pr).HeadSHA
	w.gh.SetChecks(updated, githubtest.Check{Name: "test", Status: "in_progress"})
	w.d.step(t, "watch")
	w.d.step(t, "pipeline")
	if w.gh.Issue(w.pr).Merged {
		t.Fatalf("istari merged %s while its CI runs", updated)
	}
	w.gh.SetCheck(updated, "test", "completed", "success")
	w.d.step(t, "watch")
	w.d.step(t, "pipeline")
	if pr := w.gh.Issue(w.pr); !pr.Merged || w.state(t, w.ref.String()) != "done" {
		t.Fatalf("with the updated head green: merged %v, ticket %s; want merged and done\n%s", pr.Merged, w.state(t, w.ref.String()), w.d.stderr)
	}
	if got := w.gh.Updates(); len(got) != 1 {
		t.Fatalf("updates = %v, want one", got)
	}
}

func TestAnApprovalOfAnOlderHeadMergesNothing(t *testing.T) {
	t.Parallel()
	w := newApprovalWait(t)
	w.gh.AddReview(w.pr, "kim", "APPROVED") // of h1
	w.gh.SetHeadSHA(w.pr, "h2")
	w.d.step(t, "watch")
	w.d.step(t, "pipeline")
	if pr := w.gh.Issue(w.pr); pr.Merged {
		t.Fatal("a review of an older head merged the pull request")
	}
	if st := w.state(t, w.ref.String()); st != "awaiting_approval" {
		t.Fatalf("the ticket is %s, want awaiting_approval", st)
	}
}

func TestAMergeGitHubRefusesReturnsTheTicketToInProgress(t *testing.T) {
	t.Parallel()
	for _, policy := range []string{"required", "optional"} {
		t.Run(policy, func(t *testing.T) {
			t.Parallel()
			testMergeRefusal(t, policy)
		})
	}
}

func testMergeRefusal(t *testing.T, policy string) {
	t.Helper()
	setting := ""
	if policy == "optional" {
		setting = "require_ci = false\n"
	}
	w := newApprovalWaitWith(t, setting, nil)
	if policy == "optional" {
		w.gh.SetChecks("h1")
	}
	w.gh.RefuseMerge(w.pr, 405, `Required status check "test" is expected.`)
	w.gh.AddReview(w.pr, "kim", "APPROVED")
	w.d.step(t, "watch")
	w.d.step(t, "pipeline")
	if st := w.state(t, w.ref.String()); st != "in_progress" {
		t.Fatalf("after a refused merge the ticket is %s, want in_progress (T10)\n%s", st, w.d.stderr)
	}
	if w.gh.Issue(w.pr).Merged {
		t.Fatal("GitHub refused the merge, but the pull request is merged")
	}
	var notes []struct{ Payload struct{ Text string } }
	w.d.mustCLI(t, &notes, "tail", "--ticket", w.ref.String(), "--type", "journal.note")
	if !slices.ContainsFunc(notes, func(n struct{ Payload struct{ Text string } }) bool {
		return strings.Contains(n.Payload.Text, `Required status check "test" is expected.`)
	}) {
		t.Fatalf("journal notes = %+v, want one naming GitHub's reason", notes)
	}
}

// gate is a task as istari gate list shows it.
type gate struct{ ID, Ticket, Role string }

// approveGate returns the approve gate of the ticket istari gate list shows,
// "" when it shows none.
func (w *approvalWait) approveGate(t *testing.T) string {
	t.Helper()
	var gates []gate
	w.d.mustCLI(t, &gates, "gate", "list")
	for _, g := range gates {
		if g.Ticket == w.ref.String() && g.Role == "github_review" {
			return g.ID
		}
	}
	return ""
}

// The fake seeds the pull request as bob, standing in for the gh user istari
// opens pull requests as without a GitHub App; with write access and no
// trusted list set, bob is trusted (spec 4.5).
func TestWithoutAGitHubAppThePullRequestsTrustedAuthorApprovesWithGateApprove(t *testing.T) {
	t.Parallel()
	w := newApprovalWait(t)
	w.gh.SetPermission("bob", "write")
	id := w.approveGate(t)
	if id == "" {
		t.Fatalf("gate list shows no approve gate of %s awaiting approval\n%s", w.ref, w.d.stderr)
	}
	w.d.mustCLI(t, nil, "gate", "approve", id, "--actor", "human:bob")
	w.d.step(t, "watch")    // the watch reads the green CI of h1
	w.d.step(t, "pipeline") // the approval at h1 completes approve; istari merges
	if pr := w.gh.Issue(w.pr); !pr.Merged {
		t.Fatalf("after the author's gate approve the pull request is not merged\n%s", w.d.stderr)
	}
	if st := w.state(t, w.ref.String()); st != "done" {
		t.Fatalf("the ticket is %s, want done (T11)\n%s", st, w.d.stderr)
	}
	var approved []struct {
		Actor   string
		Payload struct{ By, Head string }
	}
	w.d.mustCLI(t, &approved, "tail", "--ticket", w.ref.String(), "--type", "gate.approved")
	if len(approved) != 1 || approved[0].Actor != "human:bob" || approved[0].Payload.By != "bob" || approved[0].Payload.Head != "h1" {
		t.Fatalf("gate.approved events = %+v, want one by bob at h1", approved)
	}
	var notes []struct{ Payload struct{ Text string } }
	w.d.mustCLI(t, &notes, "tail", "--ticket", w.ref.String(), "--type", "journal.note")
	if !slices.ContainsFunc(notes, func(n struct{ Payload struct{ Text string } }) bool {
		return strings.Contains(n.Payload.Text, "human:bob approved") && strings.Contains(n.Payload.Text, "h1")
	}) {
		t.Fatalf("journal notes = %+v, want one naming bob and h1", notes)
	}
}

func TestAPushAfterTheAuthorsGateApprovalVoidsItAndTheGateShowsAgain(t *testing.T) {
	t.Parallel()
	w := newApprovalWait(t)
	w.gh.SetPermission("bob", "write")
	id := w.approveGate(t)
	w.d.mustCLI(t, nil, "gate", "approve", id, "--actor", "human:bob") // at h1
	w.gh.SetHeadSHA(w.pr, "h2")
	w.d.step(t, "watch")
	w.d.step(t, "pipeline")
	if pr := w.gh.Issue(w.pr); pr.Merged {
		t.Fatal("an approval of h1 merged the pull request at h2")
	}
	if st := w.state(t, w.ref.String()); st != "awaiting_approval" {
		t.Fatalf("the ticket is %s, want awaiting_approval", st)
	}
	if again := w.approveGate(t); again != id {
		t.Fatalf("gate list shows %q after the push, want the approve gate %s again", again, id)
	}
}

// A refused gate approve: the exit is not 0 and stderr names code and what.
func (w *approvalWait) refusedApprove(t *testing.T, actor string, want ...string) {
	t.Helper()
	id := w.approveGate(t)
	if id == "" {
		t.Fatalf("gate list shows no approve gate of %s", w.ref)
	}
	_, stderr, code := w.d.cli(t, "gate", "approve", id, "--actor", actor)
	if code == 0 {
		t.Fatalf("gate approve by %s passed, want refused", actor)
	}
	for _, s := range want {
		if !strings.Contains(stderr, s) {
			t.Fatalf("gate approve by %s: %q, want it to contain %q", actor, stderr, s)
		}
	}
	if w.d.step(t, "pipeline"); w.gh.Issue(w.pr).Merged {
		t.Fatalf("a refused gate approve by %s merged the pull request", actor)
	}
}

func TestAGateApproveByAMemberNotTrustedIsRefusedNamingWhoMayApprove(t *testing.T) {
	t.Parallel()
	w := newApprovalWait(t) // bob reads only: not trusted without a trusted list
	w.refusedApprove(t, "human:bob", "not_trusted", "trusted are the members with write access to "+githubtest.Repo)
}

func TestAGateApproveByATrustedMemberWhoIsNotTheAuthorPointsToAGitHubReview(t *testing.T) {
	t.Parallel()
	w := newApprovalWait(t)
	w.gh.SetPermission("alex", "write")
	w.refusedApprove(t, "human:alex", "bob opened the pull request, not alex", "approve it there")
}

func TestWithAGitHubAppGateApproveOnTheApproveTaskIsRefusedPointingToTheGitHubReview(t *testing.T) {
	t.Parallel()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	pemPath := filepath.Join(t.TempDir(), "app.pem")
	if err := os.WriteFile(pemPath, pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}), 0o600); err != nil {
		t.Fatal(err)
	}
	app := fmt.Sprintf("\n[github_app]\napp_id = 4242\nprivate_key = %q\n", pemPath)
	w := newApprovalWaitWith(t, app, func(gh *githubtest.Server) { gh.EnableApp(4242, &key.PublicKey, 77) })
	w.gh.SetPermission("bob", "write")
	if id := w.approveGate(t); id != "" {
		t.Fatalf("with a GitHub App gate list shows the approve gate %s, want none", id)
	}
	var tasks []gate
	w.d.mustCLI(t, &tasks, "task", "list")
	id := ""
	for _, task := range tasks {
		if task.Ticket == w.ref.String() && task.Role == "github_review" {
			id = task.ID
		}
	}
	_, stderr, code := w.d.cli(t, "gate", "approve", id, "--actor", "human:bob")
	if code == 0 || !strings.Contains(stderr, "GitHub review from a member listed in CODEOWNERS") {
		t.Fatalf("gate approve with a GitHub App: exit %d, %q; want refused, pointing to the GitHub review", code, stderr)
	}
}

func TestOptionalCIAutoModeRequiresASubmittedAgentReview(t *testing.T) {
	t.Parallel()
	r := recoverWith(t, silentReviewer, "awaiting_approval", "[defaults.merge]\nmode = \"auto\"\nrequire_ci = false\n", func(gh *githubtest.Server, pr int) {
		gh.SetHeadSHA(pr, "h1")
		gh.SetChecks("h1")
		gh.SetPullFiles(pr, githubtest.File{Path: "feature.txt", Additions: 1})
	})
	r.gh.HumanAddLabel(r.ref.Number, "alex", "size:S")
	r.d.mustCLI(t, nil, "sync")
	r.d.step(t, "watch")
	r.d.step(t, "pipeline")
	r.d.step(t, "pipeline")
	var tk struct{ State string }
	r.d.mustCLI(t, &tk, "ticket", "show", r.ref.String())
	if tk.State != "awaiting_approval" || r.gh.Issue(r.pr).Merged {
		t.Fatalf("without a report: state %s, merged %v, want awaiting_approval and unmerged\n%s", tk.State, r.gh.Issue(r.pr).Merged, r.d.stderr)
	}
}

func TestOptionalCIAutoModeMergesWithoutChecksOrAHumanReview(t *testing.T) {
	t.Parallel()
	for _, status := range []string{"absent", "pending", "failure"} {
		t.Run(status, func(t *testing.T) {
			t.Parallel()
			testOptionalCIAutoMerge(t, status)
		})
	}
}

func testOptionalCIAutoMerge(t *testing.T, status string) {
	t.Helper()
	r := recoverWith(t, cleanReviewer, "in_review", "[defaults.merge]\nmode = \"auto\"\nrequire_ci = false\n", func(gh *githubtest.Server, pr int) {
		gh.SetHeadSHA(pr, "h1")
		gh.SetChecks("h1")
		switch status {
		case "pending":
			gh.SetChecks("h1", githubtest.Check{Name: "test", Status: "in_progress"})
		case "failure":
			gh.SetChecks("h1", githubtest.Check{Name: "test", Status: "completed", Conclusion: "failure"})
		}
		gh.SetPullFiles(pr, githubtest.File{Path: "feature.txt", Additions: 1})
	})
	r.gh.HumanAddLabel(r.ref.Number, "alex", "size:S")
	r.d.mustCLI(t, nil, "sync")
	r.d.step(t, "watch")
	r.d.step(t, "pipeline")
	for deadline := time.Now().Add(30 * time.Second); len(r.d.eventTypes(t, r.ref.String(), "task.completed")) == 0; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the review did not complete\ndaemon:\n%s", r.d.stderr)
		}
	}
	r.d.step(t, "pipeline")
	r.d.step(t, "pipeline")
	var tk struct{ State string }
	r.d.mustCLI(t, &tk, "ticket", "show", r.ref.String())
	if tk.State != "done" || !r.gh.Issue(r.pr).Merged {
		t.Fatalf("optional CI: state %s, merged %v, want done and merged\n%s", tk.State, r.gh.Issue(r.pr).Merged, r.d.stderr)
	}
}

func TestInAutoModeAPullRequestThatMeetsEveryConditionMergesWithoutAHumanReview(t *testing.T) {
	t.Parallel()
	r := recoverWith(t, cleanReviewer, "in_review", "[defaults.merge]\nmode = \"auto\"\n", func(gh *githubtest.Server, pr int) {
		gh.SetHeadSHA(pr, "h1")
		gh.SetChecks("h1", githubtest.Check{Name: "test", Status: "completed", Conclusion: "success"})
		gh.SetPullFiles(pr, githubtest.File{Path: "feature.txt", Additions: 1})
	})
	r.gh.HumanAddLabel(r.ref.Number, "alex", "size:S")
	r.d.mustCLI(t, nil, "sync")
	r.d.step(t, "watch")    // green CI
	r.d.step(t, "pipeline") // the review task
	for deadline := time.Now().Add(30 * time.Second); len(r.d.eventTypes(t, r.ref.String(), "task.completed")) == 0; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			out, _ := os.ReadFile(r.log)
			t.Fatalf("the review did not complete\nagent log:\n%s\ndaemon:\n%s", out, r.d.stderr)
		}
	}
	r.d.step(t, "pipeline") // T8
	r.d.step(t, "pipeline") // auto: approve skipped, merged
	var tk struct{ State, Size string }
	r.d.mustCLI(t, &tk, "ticket", "show", r.ref.String())
	if tk.State != "done" || !r.gh.Issue(r.pr).Merged {
		events, _, _ := r.d.cli(t, "tail", "--ticket", r.ref.String())
		t.Fatalf("the ticket (size %q) is %s, merged %v; want merged and done without a human\nevents:\n%s\ndaemon:\n%s", tk.Size, tk.State, r.gh.Issue(r.pr).Merged, events, r.d.stderr)
	}
	if reviews := r.gh.Issue(r.pr).Reviews; slices.ContainsFunc(reviews, func(rv githubtest.Review) bool { return rv.State == "APPROVED" }) {
		t.Fatalf("reviews = %+v, want no approval", reviews)
	}
}

// approveTask returns the ticket's ready approve task.
func (h *humanMerge) approveTask(t *testing.T) task {
	t.Helper()
	all := h.tasks(t)
	i := slices.IndexFunc(all, func(tk task) bool { return tk.Role == "github_review" && tk.State == "ready" })
	if i < 0 {
		t.Fatalf("tasks = %+v, want a ready approve task\n%s", all, h.d.stderr)
	}
	return all[i]
}

// bob opened the pull request, so GitHub refuses his "Request changes";
// istari gate reject returns the ticket for rework in its place (T9).
func TestAHumansGateRejectReturnsTheTicketForReworkFromImplement(t *testing.T) {
	t.Parallel()
	h := recoveredWithPullRequest(t, "awaiting_approval")
	h.gh.SetPermission("bob", "write")
	approve, before := h.approveTask(t), h.tasks(t)
	h.d.mustCLI(t, nil, "gate", "reject", approve.ID, "main does not build", "--actor", "human:bob")
	if st, tr := h.state(t), h.lastTrigger(t); st != "in_progress" || tr != "changes_requested" {
		t.Fatalf("after gate reject the ticket is %s by %q, want in_progress by changes_requested (T9)\n%s", st, tr, h.evidence(t))
	}
	after := h.tasks(t)
	if i := slices.IndexFunc(after, func(tk task) bool { return tk.ID == approve.ID }); after[i].State != "canceled" {
		t.Errorf("the approve task is %s, want canceled", after[i].State)
	}
	if !slices.ContainsFunc(after, func(tk task) bool {
		return tk.Role == "implementer" && (tk.State == "ready" || tk.State == "claimed") && !slices.ContainsFunc(before, func(b task) bool { return b.ID == tk.ID })
	}) {
		t.Errorf("tasks = %+v, want a new open implement task", after)
	}
	var gates []task
	h.d.mustCLI(t, &gates, "gate", "list")
	if slices.ContainsFunc(gates, func(g task) bool { return g.ID == approve.ID }) {
		t.Errorf("gate list = %+v, want no approve gate after gate reject", gates)
	}
	var notes []struct {
		Actor   string
		Payload struct{ Text string }
	}
	h.d.mustCLI(t, &notes, "tail", "--ticket", h.ref, "--type", "journal.note")
	if !slices.ContainsFunc(notes, func(n struct {
		Actor   string
		Payload struct{ Text string }
	}) bool {
		return n.Actor == "human:bob" && n.Payload.Text == "returned for rework at the approve gate: main does not build"
	}) {
		t.Errorf("journal notes = %+v, want bob's with the reason", notes)
	}
}

// briefLogger logs the implementer's brief and ends its run.
const briefLogger = `#!/bin/sh
[ "$1" = "--version" ] && { echo "0.0.0 (fake)"; exit 0; }
log=%[2]q
if [ "$ISTARI_ROLE" = implementer ]; then
  printf 'BRIEF START\n%%s\nBRIEF END\n' "$*" >> "$log"
fi
echo '{"type":"result","subtype":"success","is_error":false,"session_id":"s1","num_turns":1,"result":"ok","total_cost_usd":0.01,"usage":{"input_tokens":1,"output_tokens":1}}'
`

func TestTheNextImplementersBriefAfterGateRejectListsTheReason(t *testing.T) {
	t.Parallel()
	r := recoverWith(t, briefLogger, "awaiting_approval", "", nil)
	r.gh.SetPermission("bob", "write")
	r.d.step(t, "pipeline") // the approve task of the recovered ticket
	var all []task
	r.d.mustCLI(t, &all, "task", "list")
	i := slices.IndexFunc(all, func(tk task) bool { return tk.Role == "github_review" && tk.State == "ready" })
	if i < 0 {
		t.Fatalf("tasks = %+v, want a ready approve task", all)
	}
	r.d.mustCLI(t, nil, "gate", "reject", all[i].ID, "main does not build", "--actor", "human:bob")
	r.d.step(t, "pipeline")
	endedRuns(t, r.d, r.log, "implementer", 1)
	out, _ := os.ReadFile(r.log)
	briefs := strings.Split(string(out), "BRIEF START")
	if brief := briefs[len(briefs)-1]; !strings.Contains(brief, "returned for rework at the approve gate: main does not build") {
		t.Fatalf("the implementer's brief lacks the reason:\n%s", brief)
	}
}

// refusedReject asserts a refused gate reject of the task id: the exit code
// is code, stderr names want, and the ticket still awaits approval at its
// open approve task.
func (h *humanMerge) refusedReject(t *testing.T, code int, want string, args ...string) {
	t.Helper()
	approve := h.approveTask(t)
	_, stderr, got := h.d.cli(t, append([]string{"gate", "reject"}, args...)...)
	if got != code || !strings.Contains(stderr, want) {
		t.Fatalf("gate reject %q: exit %d %q, want exit %d with %q", args, got, stderr, code, want)
	}
	if st := h.state(t); st != "awaiting_approval" {
		t.Fatalf("after a refused gate reject the ticket is %s, want awaiting_approval\n%s", st, h.evidence(t))
	}
	if still := h.approveTask(t); still.ID != approve.ID {
		t.Fatalf("after a refused gate reject the approve task is %s, want %s", still.ID, approve.ID)
	}
}

func TestAGateRejectByAnAgentIsRefusedHumanOnly(t *testing.T) {
	t.Parallel()
	h := recoveredWithPullRequest(t, "awaiting_approval")
	h.refusedReject(t, 1, "human_only", h.approveTask(t).ID, "main does not build", "--actor", "agent:implementer-1")
}

func TestAGateRejectByAMemberNotTrustedIsRefused(t *testing.T) {
	t.Parallel()
	h := recoveredWithPullRequest(t, "awaiting_approval") // bob reads only
	h.refusedReject(t, 1, "not_trusted", h.approveTask(t).ID, "main does not build", "--actor", "human:bob")
}

func TestAGateRejectOfATaskThatIsNotTheOpenApproveTaskIsRefused(t *testing.T) {
	t.Parallel()
	h := recoveredWithPullRequest(t, "awaiting_approval")
	h.gh.SetPermission("bob", "write")
	all := h.tasks(t)
	i := slices.IndexFunc(all, func(tk task) bool { return tk.Role != "github_review" })
	if i < 0 {
		t.Fatalf("tasks = %+v, want a task that is not the approve task", all)
	}
	h.refusedReject(t, 1, "invalid_state", all[i].ID, "main does not build", "--actor", "human:bob")
}

// Round 1 is a review round: with max_review_rounds = 1 the ticket has used
// up its rounds, and gate reject grants none.
func TestAGateRejectWhenTheReviewRoundsAreUsedUpIsRefusedAndChangesNothing(t *testing.T) {
	t.Parallel()
	h := recoveredWithPullRequestAndConfig(t, "awaiting_approval", "\n[defaults]\nmax_review_rounds = 1\n")
	h.gh.SetPermission("bob", "write")
	h.refusedReject(t, 1, "limit_reached", h.approveTask(t).ID, "main does not build", "--actor", "human:bob")
	var tk struct{ Hold string }
	h.d.mustCLI(t, &tk, "ticket", "show", h.ref)
	if tk.Hold != "" {
		t.Errorf("after a refused gate reject the hold is %q, want none", tk.Hold)
	}
	var notes []struct{ Actor string }
	h.d.mustCLI(t, &notes, "tail", "--ticket", h.ref, "--type", "journal.note")
	if slices.ContainsFunc(notes, func(n struct{ Actor string }) bool { return n.Actor == "human:bob" }) {
		t.Errorf("journal notes = %+v, want no note of a refused gate reject", notes)
	}
}

func TestAGateRejectWithoutAReasonIsAUsageError(t *testing.T) {
	t.Parallel()
	h := recoveredWithPullRequest(t, "awaiting_approval")
	h.gh.SetPermission("bob", "write")
	h.refusedReject(t, 2, "needs a reason", h.approveTask(t).ID, " ", "--actor", "human:bob")
}
