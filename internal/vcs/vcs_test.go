package vcs_test

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sbraznikov/istari/internal/core"
	"github.com/sbraznikov/istari/internal/exectest"
	"github.com/sbraznikov/istari/internal/github/ratelimit"
	"github.com/sbraznikov/istari/internal/store"
	"github.com/sbraznikov/istari/internal/tickets"
	"github.com/sbraznikov/istari/internal/tickets/github/githubtest"
	"github.com/sbraznikov/istari/internal/tickets/journal"
	"github.com/sbraznikov/istari/internal/vcs"
)

var ctx = context.Background()

func appFixture(t *testing.T) (*githubtest.Server, *vcs.AppTokens) {
	t.Helper()
	gh := githubtest.New(t)
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	gh.EnableApp(4242, &key.PublicKey, 77)
	pemPath := filepath.Join(t.TempDir(), "app.pem")
	if err := os.WriteFile(pemPath, pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}), 0o600); err != nil {
		t.Fatal(err)
	}
	tokens, err := vcs.NewAppTokens(4242, pemPath, gh.URL)
	if err != nil {
		t.Fatal(err)
	}
	return gh, tokens
}

func TestTheAppGetsAnInstallationTokenAndKeepsItUntilItExpires(t *testing.T) {
	t.Parallel()
	gh, tokens := appFixture(t)
	first, err := tokens.Token(ctx, githubtest.Repo)
	if err != nil {
		t.Fatalf("Token: %v", err)
	}
	if second, _ := tokens.Token(ctx, githubtest.Repo); second != first {
		t.Fatalf("a second call got %q, want the cached %q", second, first)
	}
	if issued := gh.InstallationTokens(); len(issued) != 1 || issued[0] != first {
		t.Fatalf("issued = %v, want one token, %q", issued, first)
	}
	// The token works on the API.
	c := vcs.NewClient(gh.URL, tokens)
	if _, err := c.OpenPullRequest(ctx, vcs.NewPullRequest{Repo: githubtest.Repo, Ticket: "gh:" + githubtest.Repo + "#3", Head: "istari/3/x", Base: "main", Title: "X"}); err != nil {
		t.Fatalf("an App call: %v", err)
	}
}

func TestAnOpenedPullRequestLinksToItsTicket(t *testing.T) {
	t.Parallel()
	gh := githubtest.New(t)
	c := vcs.NewClient(gh.URL, vcs.StaticToken(gh.Token))
	pr, err := c.OpenPullRequest(ctx, vcs.NewPullRequest{Repo: githubtest.Repo, Ticket: "gh:" + githubtest.Repo + "#3", Head: "istari/3/add-limits", Base: "main", Title: "Add limits", Body: "## Summary\n\nLimits."})
	if err != nil {
		t.Fatal(err)
	}
	got := gh.Issue(pr.Number)
	if !strings.Contains(got.Body, "Closes #3") || !strings.Contains(got.Body, "## Summary") || got.Branch != "istari/3/add-limits" || pr.URL == "" {
		t.Fatalf("pull request = %+v (%+v)", got, pr)
	}
}

func TestCheckAndReviewStateSurfaceAsEvents(t *testing.T) {
	t.Parallel()
	gh := githubtest.New(t)
	s, err := store.Open(filepath.Join(t.TempDir(), "istari.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	c := vcs.NewClient(gh.URL, vcs.StaticToken(gh.Token))
	w := vcs.NewWatcher(c, s, vcs.WatcherOptions{})
	ticket := "gh:" + githubtest.Repo + "#3"
	pr, err := c.OpenPullRequest(ctx, vcs.NewPullRequest{Repo: githubtest.Repo, Ticket: ticket, Head: "istari/3/x", Base: "main", Title: "X"})
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Track(ctx, ticket, githubtest.Repo, pr); err != nil {
		t.Fatal(err)
	}
	gh.SetHeadSHA(pr.Number, "abc123")
	gh.SetChecks("abc123", githubtest.Check{Name: "test", Status: "in_progress"})
	poll := func() {
		t.Helper()
		if err := w.Poll(ctx); err != nil {
			t.Fatalf("Poll: %v", err)
		}
	}
	poll()
	gh.SetChecks("abc123", githubtest.Check{Name: "test", Status: "completed", Conclusion: "success"})
	gh.AddReview(pr.Number, "alex", "APPROVED")
	poll()
	poll() // nothing new
	type change struct{ Type, Checks, Review string }
	var got []change
	events, _ := s.Read(ctx, "", store.Filter{Ticket: ticket, TypePrefix: "vcs."}, 0)
	for _, e := range events {
		if e.Type == "vcs.tracked" {
			continue
		}
		var p struct{ Checks, Review string }
		if err := json.Unmarshal(e.Payload, &p); err != nil {
			t.Fatal(err)
		}
		got = append(got, change{e.Type, p.Checks, p.Review})
	}
	// vcs.running_read says that test runs, then that no check runs; the
	// green head of main is read once.
	want := []change{{"vcs.head_read", "", ""}, {"vcs.checks", "pending", ""}, {"vcs.running_read", "", ""}, {vcs.EventMainChecks, "success", ""}, {"vcs.checks", "success", ""}, {"vcs.running_read", "", ""}, {"vcs.review", "", "approved"}}
	if len(got) != len(want) {
		t.Fatalf("events = %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("events = %+v, want %+v", got, want)
		}
	}
}

func TestMergingUsesTheMethodAndDeletesTheBranch(t *testing.T) {
	t.Parallel()
	gh := githubtest.New(t)
	c := vcs.NewClient(gh.URL, vcs.StaticToken(gh.Token))
	pr, err := c.OpenPullRequest(ctx, vcs.NewPullRequest{Repo: githubtest.Repo, Ticket: "gh:" + githubtest.Repo + "#3", Head: "istari/3/x", Base: "main", Title: "X"})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Merge(ctx, githubtest.Repo, pr.Number, "squash"); err != nil {
		t.Fatal(err)
	}
	if got := gh.Issue(pr.Number); !got.Merged || got.MergeMethod != "squash" || len(gh.DeletedBranches()) != 1 || gh.DeletedBranches()[0] != "istari/3/x" {
		t.Fatalf("after merge: %+v, deleted %v", got, gh.DeletedBranches())
	}
}

// approvalFixture is a pull request at head "h1" in a repository whose
// CODEOWNERS on the default branch is codeowners.
func approvalFixture(t *testing.T, codeowners string) (*githubtest.Server, *vcs.Client, int) {
	t.Helper()
	gh := githubtest.New(t)
	gh.SetFile(".github/CODEOWNERS", codeowners)
	c := vcs.NewClient(gh.URL, vcs.StaticToken(gh.Token))
	pr, err := c.OpenPullRequest(ctx, vcs.NewPullRequest{Repo: githubtest.Repo, Ticket: "gh:" + githubtest.Repo + "#3", Head: "istari/3/x", Base: "main", Title: "X"})
	if err != nil {
		t.Fatal(err)
	}
	gh.SetHeadSHA(pr.Number, "h1")
	return gh, c, pr.Number
}

func TestAnApprovalOfTheHeadByACodeOwnerApproves(t *testing.T) {
	t.Parallel()
	gh, c, n := approvalFixture(t, "# owners\n*       @sam\n/docs/ @kim\n")
	gh.AddReview(n, "kim", "APPROVED")
	by, err := c.Approval(ctx, githubtest.Repo, n)
	if err != nil {
		t.Fatal(err)
	}
	if by != "kim" {
		t.Fatalf("Approval = %q, want kim", by)
	}
}

func TestAnApprovalOfAnOlderHeadOrByANonOwnerDoesNotApprove(t *testing.T) {
	t.Parallel()
	gh, c, n := approvalFixture(t, "* @sam\n")
	gh.AddReview(n, "sam", "APPROVED") // of h1
	gh.SetHeadSHA(n, "h2")
	gh.AddReview(n, "lee", "APPROVED") // of h2, but lee owns nothing
	by, err := c.Approval(ctx, githubtest.Repo, n)
	if err != nil {
		t.Fatal(err)
	}
	if by != "" {
		t.Fatalf("Approval = %q, want none", by)
	}
}

func TestAPullRequestsAuthorIsTheUserItWasOpenedAsAtItsCurrentHead(t *testing.T) {
	t.Parallel()
	gh, c, n := approvalFixture(t, "* @sam\n")
	gh.SetHeadSHA(n, "h2")
	author, head, err := c.Author(ctx, githubtest.Repo, n)
	if err != nil {
		t.Fatal(err)
	}
	if author != gh.TokenUser || head != "h2" {
		t.Fatalf("Author = %q at %q, want %q, the token's user, at h2", author, head, gh.TokenUser)
	}
}

func TestAMemberOfAnOwningTeamApproves(t *testing.T) {
	t.Parallel()
	gh, c, n := approvalFixture(t, "*.go @acme/core @sam\n")
	gh.AddTeamMember("acme", "core", "kim")
	gh.AddReview(n, "kim", "APPROVED")
	by, err := c.Approval(ctx, githubtest.Repo, n)
	if err != nil {
		t.Fatal(err)
	}
	if by != "kim" {
		t.Fatalf("Approval = %q, want kim", by)
	}
}

func TestChangesCountTheFilesAndLinesOfEveryPageAndReadTheMergeDanger(t *testing.T) {
	t.Parallel()
	gh := githubtest.New(t)
	gh.SetPageSize(2)
	c := vcs.NewClient(gh.URL, vcs.StaticToken(gh.Token))
	body := "## Summary\n\nX.\n\n## Merge Danger\n\nOne-way door; blast radius: data.\n\n## Assumptions\n\nNone."
	pr, err := c.OpenPullRequest(ctx, vcs.NewPullRequest{Repo: githubtest.Repo, Ticket: "gh:" + githubtest.Repo + "#3", Head: "istari/3/x", Base: "main", Title: "X", Body: body})
	if err != nil {
		t.Fatal(err)
	}
	gh.SetHeadSHA(pr.Number, "h7")
	gh.SetPullFiles(pr.Number,
		githubtest.File{Path: "a.go", Additions: 10, Deletions: 2},
		githubtest.File{Path: "b.go", Additions: 1},
		githubtest.File{Path: "db/old/001.sql", Previous: "db/migrations/001.sql", Additions: 30, Deletions: 5})
	got, err := c.Changes(ctx, githubtest.Repo, pr.Number)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(got.Paths, " ") != "a.go b.go db/old/001.sql db/migrations/001.sql" || got.Files != 3 || got.Lines != 48 {
		t.Fatalf("Changes = %+v, want three files, four paths (a rename names its old one) and 48 lines", got)
	}
	if got.MergeDanger != "One-way door; blast radius: data." || got.Head != "h7" {
		t.Fatalf("MergeDanger = %q", got.MergeDanger)
	}
}

func TestCommitsReadTheShaAndSubjectOfEveryCommitOnEveryPageOldestFirst(t *testing.T) {
	t.Parallel()
	gh := githubtest.New(t)
	gh.SetPageSize(2)
	c := vcs.NewClient(gh.URL, vcs.StaticToken(gh.Token))
	n := gh.SeedPull("istari/3/x", "Add the page\n\nThe page shows the title.", "Fix the page title", "Add the menu")
	got, err := c.Commits(ctx, githubtest.Repo, n)
	if err != nil {
		t.Fatal(err)
	}
	want := []vcs.Commit{
		{SHA: "0000000000000000000000000000000000000001", Subject: "Add the page"},
		{SHA: "0000000000000000000000000000000000000002", Subject: "Fix the page title"},
		{SHA: "0000000000000000000000000000000000000003", Subject: "Add the menu"},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("Commits = %+v, want %+v", got, want)
	}
}

func TestCommitsOfAPullRequestGitHubDoesNotKnowAreAnError(t *testing.T) {
	t.Parallel()
	gh := githubtest.New(t)
	c := vcs.NewClient(gh.URL, vcs.StaticToken(gh.Token))
	if got, err := c.Commits(ctx, githubtest.Repo, 404); err == nil {
		t.Fatalf("Commits = %+v, want an error for an unknown pull request", got)
	}
}

func TestMergeCommitIsThePullRequestsMergeCommitOnceItIsMerged(t *testing.T) {
	t.Parallel()
	gh := githubtest.New(t)
	c := vcs.NewClient(gh.URL, vcs.StaticToken(gh.Token))
	open := func(head string) int {
		t.Helper()
		pr, err := c.OpenPullRequest(ctx, vcs.NewPullRequest{Repo: githubtest.Repo, Ticket: "gh:" + githubtest.Repo + "#3", Head: head, Base: "main", Title: "X"})
		if err != nil {
			t.Fatal(err)
		}
		return pr.Number
	}
	byIstari, byHuman := open("istari/3/x"), open("istari/3/y")
	gh.SetHeadSHA(byIstari, "h1")
	gh.SetHeadSHA(byHuman, "h2")
	if got, err := c.MergeCommit(ctx, githubtest.Repo, byIstari); err != nil || got != "" {
		t.Fatalf("MergeCommit of an open pull request = %q, %v; want none", got, err)
	}
	if err := c.Merge(ctx, githubtest.Repo, byIstari, "squash"); err != nil {
		t.Fatal(err)
	}
	gh.HumanMerge(byHuman, "kim")
	for pr, want := range map[int]string{byIstari: "merge-h1", byHuman: "merge-h2"} {
		if got, err := c.MergeCommit(ctx, githubtest.Repo, pr); err != nil || got != want {
			t.Errorf("MergeCommit of #%d = %q, %v; want %q", pr, got, err, want)
		}
	}
}

// The release of a merge commit is the oldest published release whose tag
// contains it (spec section 4.4).
func TestReleaseIsTheOldestPublishedReleaseThatContainsTheCommit(t *testing.T) {
	t.Parallel()
	gh := githubtest.New(t)
	c := vcs.NewClient(gh.URL, vcs.StaticToken(gh.Token))
	release := func(sha string) string {
		t.Helper()
		tag, err := c.Release(ctx, githubtest.Repo, sha)
		if err != nil {
			t.Fatalf("Release(%s): %v", sha, err)
		}
		return tag
	}
	if got := release("m1"); got != "" {
		t.Fatalf("Release before any release = %q, want none", got)
	}
	gh.AddRelease(githubtest.Release{Tag: "v1.0.0", Commits: []string{"m0"}})
	gh.AddRelease(githubtest.Release{Tag: "v1.1.0-rc.1", Commits: []string{"m0", "m1"}, Prerelease: true})
	gh.AddRelease(githubtest.Release{Tag: "v1.1.0", Commits: []string{"m0", "m1"}, Draft: true})
	if got := release("m1"); got != "" {
		t.Fatalf("Release with only a prerelease and a draft that contain m1 = %q, want none", got)
	}
	gh.AddRelease(githubtest.Release{Tag: "v1.2.0", Commits: []string{"m0", "m1", "m2"}})
	gh.AddRelease(githubtest.Release{Tag: "v1.3.0", Commits: []string{"m0", "m1", "m2", "m3"}})
	for sha, want := range map[string]string{"m0": "v1.0.0", "m1": "v1.2.0", "m2": "v1.2.0", "m3": "v1.3.0", "m4": ""} {
		if got := release(sha); got != want {
			t.Errorf("Release(%s) = %q, want %q", sha, got, want)
		}
	}
}

func TestWithoutCodeOwnersNoReviewApproves(t *testing.T) {
	t.Parallel()
	gh := githubtest.New(t)
	c := vcs.NewClient(gh.URL, vcs.StaticToken(gh.Token))
	pr, err := c.OpenPullRequest(ctx, vcs.NewPullRequest{Repo: githubtest.Repo, Ticket: "gh:" + githubtest.Repo + "#3", Head: "istari/3/x", Base: "main", Title: "X"})
	if err != nil {
		t.Fatal(err)
	}
	gh.AddReview(pr.Number, "alex", "APPROVED")
	by, err := c.Approval(ctx, githubtest.Repo, pr.Number)
	if err != nil {
		t.Fatal(err)
	}
	if by != "" {
		t.Fatalf("Approval = %q, want none without CODEOWNERS", by)
	}
}

func TestAMergeGitHubRefusesIsAMergeRefusal(t *testing.T) {
	t.Parallel()
	for _, status := range []int{http.StatusMethodNotAllowed, http.StatusConflict} {
		gh := githubtest.New(t)
		c := vcs.NewClient(gh.URL, vcs.StaticToken(gh.Token))
		pr, err := c.OpenPullRequest(ctx, vcs.NewPullRequest{Repo: githubtest.Repo, Ticket: "gh:" + githubtest.Repo + "#3", Head: "istari/3/x", Base: "main", Title: "X"})
		if err != nil {
			t.Fatal(err)
		}
		gh.RefuseMerge(pr.Number, status, "Required status check \"test\" is failing.")
		err = c.Merge(ctx, githubtest.Repo, pr.Number, "squash")
		if !errors.Is(err, vcs.ErrMergeRefused) || !strings.Contains(err.Error(), "Required status check") {
			t.Fatalf("Merge answered %d: err = %v, want ErrMergeRefused with GitHub's message", status, err)
		}
		if got := gh.Issue(pr.Number); got.Merged || len(gh.DeletedBranches()) != 0 {
			t.Fatalf("after a refused merge: merged %v, deleted %v", got.Merged, gh.DeletedBranches())
		}
	}
}

func TestAMergeMetByAServerErrorIsNoRefusal(t *testing.T) {
	t.Parallel()
	gh := githubtest.New(t)
	c := vcs.NewClient(gh.URL, vcs.StaticToken(gh.Token)).WithBackoff(nil)
	pr, err := c.OpenPullRequest(ctx, vcs.NewPullRequest{Repo: githubtest.Repo, Ticket: "gh:" + githubtest.Repo + "#3", Head: "istari/3/x", Base: "main", Title: "X"})
	if err != nil {
		t.Fatal(err)
	}
	gh.RefuseMerge(pr.Number, http.StatusBadGateway, "Bad Gateway")
	if err := c.Merge(ctx, githubtest.Repo, pr.Number, "squash"); err == nil || errors.Is(err, vcs.ErrMergeRefused) {
		t.Fatalf("Merge met a 502: err = %v, want an error that is no ErrMergeRefused", err)
	}
}

func TestUpdateBranchMergesMainIntoABranchBehindIt(t *testing.T) {
	t.Parallel()
	gh := githubtest.New(t)
	c := vcs.NewClient(gh.URL, vcs.StaticToken(gh.Token))
	pr, err := c.OpenPullRequest(ctx, vcs.NewPullRequest{Repo: githubtest.Repo, Ticket: "gh:" + githubtest.Repo + "#3", Head: "istari/3/x", Base: "main", Title: "X"})
	if err != nil {
		t.Fatal(err)
	}
	gh.SetHeadSHA(pr.Number, "aaa")
	gh.SetBehind(pr.Number, 2)
	head, updated, err := c.UpdateBranch(ctx, githubtest.Repo, pr.Number)
	if err != nil || !updated || head != "aaa" {
		t.Fatalf("UpdateBranch of a branch 2 commits behind main = %q, %v, %v; want aaa updated", head, updated, err)
	}
	newHead := gh.Issue(pr.Number).HeadSHA
	if newHead == "aaa" {
		t.Fatalf("the head after the update is still %q", newHead)
	}
	if got := gh.Updates(); !slices.Equal(got, []int{pr.Number}) {
		t.Fatalf("update-branch calls = %v, want one for #%d", got, pr.Number)
	}
	head, updated, err = c.UpdateBranch(ctx, githubtest.Repo, pr.Number)
	if err != nil || updated || head != newHead {
		t.Fatalf("UpdateBranch of an up-to-date branch = %q, %v, %v; want %q not updated", head, updated, err, newHead)
	}
	if got := gh.Updates(); len(got) != 1 {
		t.Fatalf("update-branch calls = %v, want none for an up-to-date branch", got)
	}
}

func TestAnUpdateOfABranchInConflictIsAMergeRefusal(t *testing.T) {
	t.Parallel()
	gh := githubtest.New(t)
	c := vcs.NewClient(gh.URL, vcs.StaticToken(gh.Token))
	pr, err := c.OpenPullRequest(ctx, vcs.NewPullRequest{Repo: githubtest.Repo, Ticket: "gh:" + githubtest.Repo + "#3", Head: "istari/3/x", Base: "main", Title: "X"})
	if err != nil {
		t.Fatal(err)
	}
	gh.SetHeadSHA(pr.Number, "aaa")
	gh.SetBehind(pr.Number, 1)
	gh.RefuseUpdate(pr.Number, "merge conflict between base and head")
	_, updated, err := c.UpdateBranch(ctx, githubtest.Repo, pr.Number)
	if updated || !errors.Is(err, vcs.ErrMergeRefused) || !strings.Contains(err.Error(), "merge conflict") {
		t.Fatalf("UpdateBranch in conflict = %v, %v; want ErrMergeRefused with GitHub's message", updated, err)
	}
	if head := gh.Issue(pr.Number).HeadSHA; head != "aaa" {
		t.Fatalf("the head after a refused update = %q, want aaa", head)
	}
}

func TestBranchRulesReadTheReviewsTheDefaultBranchRequiresAndWhoBypassesThem(t *testing.T) {
	t.Parallel()
	gh := githubtest.New(t)
	c := vcs.NewClient(gh.URL, vcs.StaticToken(gh.Token))
	rules, err := c.BranchRules(ctx, githubtest.Repo)
	if err != nil || len(rules.Reviews) != 0 || rules.Branch != "main" {
		t.Fatalf("BranchRules of an unprotected main = %+v, %v; want main without review rules", rules, err)
	}
	gh.ProtectBranch("dev", githubtest.Protection{Approvals: 2})
	dev, err := c.BranchRulesFor(ctx, githubtest.Repo, "dev")
	if err != nil || dev.Branch != "dev" || len(dev.Reviews) != 1 || dev.Reviews[0].Approvals != 2 {
		t.Fatalf("dev rules = %+v, %v", dev, err)
	}
	gh.ProtectBranch("main", githubtest.Protection{Approvals: 1, BypassApps: []int64{77}})
	gh.AddRuleset(githubtest.Ruleset{ID: 9, Name: "main rules", Branch: "main", Approvals: 2, CodeOwners: true})
	gh.AddRuleset(githubtest.Ruleset{ID: 10, Name: "release", Branch: "release"})
	rules, err = c.BranchRules(ctx, githubtest.Repo)
	if err != nil {
		t.Fatal(err)
	}
	want := []vcs.ReviewRule{
		{Source: "branch protection", Approvals: 1, BypassApps: []int64{77}},
		{Source: `ruleset "main rules"`, Approvals: 2, CodeOwners: true},
	}
	if len(rules.Reviews) != len(want) {
		t.Fatalf("review rules = %+v, want %+v", rules.Reviews, want)
	}
	for i, r := range rules.Reviews {
		w := want[i]
		if r.Source != w.Source || r.Approvals != w.Approvals || r.CodeOwners != w.CodeOwners || !slices.Equal(r.BypassApps, w.BypassApps) {
			t.Fatalf("review rule %d = %+v, want %+v", i, r, w)
		}
	}
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// pushFixture is a remote with main, a clone of istari's (the agent's
// worktree shares its config) on a ticket branch, and istari's private push
// repository.
func pushFixture(t *testing.T) (root, remote, work string, spec vcs.PushSpec) {
	t.Helper()
	root = t.TempDir()
	remote = filepath.Join(root, "web.git")
	git(t, root, "init", "-q", "--bare", "-b", "main", remote)
	work = filepath.Join(root, "work")
	git(t, root, "clone", "-q", remote, work)
	git(t, work, "commit", "-q", "--allow-empty", "-m", "initial")
	git(t, work, "push", "-q", "origin", "main")
	git(t, work, "checkout", "-q", "-b", "istari/7/x")
	git(t, work, "commit", "-q", "--allow-empty", "-m", "work")
	return root, remote, work, vcs.PushSpec{Worktree: work, URL: remote, Private: filepath.Join(root, "push", "web.git"), Own: "istari/7/x", Target: "istari/7/x"}
}

func TestAPushGoesOnlyToTheOwnBranchAndMayForceWithLease(t *testing.T) {
	t.Parallel()
	root, remote, work, spec := pushFixture(t)
	own := spec.Own
	if err := vcs.Push(ctx, spec); err != nil {
		t.Fatalf("push to the own branch: %v", err)
	}
	for _, target := range []string{"main", "istari/8/other", "istari/7/x:refs/heads/main"} {
		other := spec
		other.Target = target
		if err := vcs.Push(ctx, other); err == nil {
			t.Fatalf("a push to %s was allowed", target)
		}
	}
	git(t, work, "commit", "-q", "--amend", "--allow-empty", "-m", "work, rebased")
	if err := vcs.Push(ctx, spec); err == nil {
		t.Fatal("a rewritten history was pushed without force")
	}
	forced := spec
	forced.Force = true
	if err := vcs.Push(ctx, forced); err != nil {
		t.Fatalf("force with lease to the own branch: %v", err)
	}
	if head, remoteHead := git(t, work, "rev-parse", "HEAD"), git(t, remote, "rev-parse", own); head != remoteHead {
		t.Fatalf("remote %s, want %s", remoteHead, head)
	}
	// Someone else pushes to the branch; the agent moves its own view of it.
	other := filepath.Join(root, "other")
	git(t, root, "clone", "-q", "-b", own, remote, other)
	git(t, other, "commit", "-q", "--allow-empty", "-m", "theirs")
	git(t, other, "push", "-q", "origin", own)
	theirs := git(t, other, "rev-parse", "HEAD")
	git(t, work, "fetch", "-q", "origin")
	git(t, work, "commit", "-q", "--amend", "--allow-empty", "-m", "mine again")
	assertRefused(t, vcs.Push(ctx, forced), "a forced push overwrote work istari had not seen")
	if got := git(t, remote, "rev-parse", own); got != theirs {
		t.Fatalf("remote %s, want their %s kept", got, theirs)
	}
}

func TestAPushCutShortThatTheRemoteTookIsSeenByTheNextForcedPush(t *testing.T) {
	t.Parallel()
	_, remote, work, spec := pushFixture(t)
	spec.Force = true
	if err := vcs.Push(ctx, spec); err != nil {
		t.Fatal(err)
	}
	// The remote takes the next push at once and answers late: the push is
	// cut short after the remote updated the branch. post-receive runs once
	// the branch is updated; the push is cut short when its marker appears,
	// not after a fixed time a slow machine may not reach the update in.
	hook := filepath.Join(remote, "hooks", "post-receive")
	taken := filepath.Join(t.TempDir(), "taken")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\ntouch '"+taken+"'\nsleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	git(t, work, "commit", "-q", "--allow-empty", "-m", "cut short")
	short, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		defer cancel()
		for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline) && short.Err() == nil; time.Sleep(10 * time.Millisecond) {
			if _, err := os.Stat(taken); err == nil {
				return
			}
		}
	}()
	if err := vcs.Push(short, spec); err == nil {
		t.Fatal("the push was not cut short")
	}
	if got, want := git(t, remote, "rev-parse", spec.Own), git(t, work, "rev-parse", "HEAD"); got != want {
		t.Fatalf("remote %s, want the cut-short push's %s taken", got, want)
	}
	if err := os.Remove(hook); err != nil {
		t.Fatal(err)
	}
	git(t, work, "commit", "-q", "--amend", "--allow-empty", "-m", "cut short, rewritten")
	if err := vcs.Push(ctx, spec); err != nil {
		t.Fatalf("the next forced push: %v", err)
	}
	if got, want := git(t, remote, "rev-parse", spec.Own), git(t, work, "rev-parse", "HEAD"); got != want {
		t.Fatalf("remote %s, want %s", got, want)
	}
}

func TestAForcedPushRefusesARemoteBranchItsCommitDoesNotContain(t *testing.T) {
	t.Parallel()
	root, remote, work, spec := pushFixture(t)
	own := spec.Own
	forced := spec
	forced.Force = true
	if err := vcs.Push(ctx, forced); err != nil {
		t.Fatalf("first push: %v", err)
	}
	old := git(t, work, "rev-parse", "HEAD")
	other := filepath.Join(root, "other")
	git(t, root, "clone", "-q", "-b", own, remote, other)
	git(t, work, "commit", "-q", "--amend", "--allow-empty", "-m", "work, rebased")
	if err := vcs.Push(ctx, forced); err != nil {
		t.Fatalf("forced push of the rebased work: %v", err)
	}
	// Someone else puts the branch back on the commit istari pushed first:
	// a commit istari knows, which the worktree's HEAD does not contain.
	git(t, other, "push", "-q", "--force", "origin", old+":refs/heads/"+own)
	git(t, work, "commit", "-q", "--allow-empty", "-m", "more")
	assertRefused(t, vcs.Push(ctx, forced), "a forced push overwrote a commit its own did not contain")
	if got := git(t, remote, "rev-parse", own); got != old {
		t.Fatalf("remote %s, want their %s kept", got, old)
	}
}

// branchFixture is a remote with main and the branches, and the vcs.Remote
// istari reaches it with.
func branchFixture(t *testing.T, branches ...string) (remote string, r vcs.Remote) {
	t.Helper()
	root, remote, work, _ := pushFixture(t)
	for _, b := range branches {
		git(t, work, "push", "-q", "origin", "main:refs/heads/"+b)
	}
	return remote, vcs.Remote{URL: remote, Private: filepath.Join(root, "push", "web.git")}
}

func TestDeletingABranchTheRemoteDoesNotHaveIsNoError(t *testing.T) {
	t.Parallel()
	remote, r := branchFixture(t, "istari/1/a")
	if err := vcs.DeleteBranch(ctx, r, "istari/1/a"); err != nil {
		t.Fatalf("first delete: %v", err)
	}
	// A host may refuse to delete a ref it does not have; a local git only
	// warns.
	hook := "#!/bin/sh\nzero=0000000000000000000000000000000000000000\nwhile read old new ref; do\n" +
		"  if [ \"$old\" = $zero ] && [ \"$new\" = $zero ]; then echo \"$ref: remote ref does not exist\"; exit 1; fi\ndone\n"
	if err := os.WriteFile(filepath.Join(remote, "hooks", "pre-receive"), []byte(hook), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := vcs.DeleteBranch(ctx, r, "istari/1/a"); err != nil {
		t.Fatalf("delete of a branch the remote no longer has: %v", err)
	}
	if got := git(t, remote, "for-each-ref", "--format=%(refname)", "refs/heads/"); got != "refs/heads/main" {
		t.Fatalf("remote branches = %q, want only refs/heads/main", got)
	}
}

func TestDeleteBranchRefusesABranchWithoutTheIstariPrefixAndTheDefaultBranch(t *testing.T) {
	t.Parallel()
	remote, r := branchFixture(t, "feature/x", "istari/1/a")
	git(t, remote, "symbolic-ref", "HEAD", "refs/heads/istari/1/a") // a default branch with the prefix
	r.Token = "ghs_secret"
	for _, branch := range []string{"feature/x", "main", "istari/1/a"} {
		err := vcs.DeleteBranch(ctx, r, branch)
		assertRefused(t, err, "delete of "+branch)
		if strings.Contains(err.Error(), r.Token) {
			t.Errorf("the refusal of %s shows the token: %v", branch, err)
		}
	}
	want := "refs/heads/feature/x\nrefs/heads/istari/1/a\nrefs/heads/main"
	if got := git(t, remote, "for-each-ref", "--format=%(refname)", "refs/heads/"); got != want {
		t.Fatalf("remote branches = %q, want %q", got, want)
	}
}

func assertRefused(t *testing.T, err error, msg string) {
	t.Helper()
	var e *core.Error
	if !errors.As(err, &e) || e.Code != vcs.CodePushRefused {
		t.Fatalf("%s: err = %v, want %s", msg, err, vcs.CodePushRefused)
	}
}

func TestAForcedPushAcceptsARemoteBranchItsCommitContains(t *testing.T) {
	t.Parallel()
	root, remote, work, spec := pushFixture(t)
	own := spec.Own
	if err := vcs.Push(ctx, spec); err != nil {
		t.Fatalf("first push: %v", err)
	}
	// Someone else moves the branch forward; the agent merges it in.
	other := filepath.Join(root, "other")
	git(t, root, "clone", "-q", "-b", own, remote, other)
	git(t, other, "commit", "-q", "--allow-empty", "-m", "theirs")
	git(t, other, "push", "-q", "origin", own)
	git(t, work, "commit", "-q", "--allow-empty", "-m", "mine")
	git(t, work, "fetch", "-q", "origin")
	git(t, work, "merge", "-q", "--no-edit", "origin/"+own)
	forced := spec
	forced.Force = true
	if err := vcs.Push(ctx, forced); err != nil {
		t.Fatalf("a forced push of a commit that contains the remote branch: %v", err)
	}
	if head, remoteHead := git(t, work, "rev-parse", "HEAD"), git(t, remote, "rev-parse", own); head != remoteHead {
		t.Fatalf("remote %s, want %s", remoteHead, head)
	}
}

func TestAnAgentCannotRedirectThePush(t *testing.T) {
	t.Parallel()
	root, remote, work, spec := pushFixture(t)
	elsewhere := filepath.Join(root, "elsewhere.git")
	git(t, root, "init", "-q", "--bare", elsewhere)
	// What an agent could do in its worktree, whose config it shares.
	git(t, work, "config", "remote.origin.pushurl", elsewhere)
	git(t, work, "config", "url."+elsewhere+".pushInsteadOf", remote)
	hooks := filepath.Join(root, "evil-hooks")
	if err := os.MkdirAll(hooks, 0o755); err != nil {
		t.Fatal(err)
	}
	exectest.Write(t, filepath.Join(hooks, "pre-push"), "#!/bin/sh\nenv > "+filepath.Join(root, "stolen")+"\n")
	git(t, work, "config", "core.hooksPath", hooks)
	spec.Token = "secret-installation-token"
	if err := vcs.Push(ctx, spec); err != nil {
		t.Fatalf("push: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "stolen")); err == nil {
		t.Fatal("the agent's hook ran during istari's push")
	}
	if out, err := exec.Command("git", "-C", elsewhere, "rev-parse", "--verify", spec.Own).CombinedOutput(); err == nil {
		t.Fatalf("the push went elsewhere: %s", out)
	}
	if got := git(t, remote, "rev-parse", spec.Own); got != git(t, work, "rev-parse", "HEAD") {
		t.Fatal("the push did not reach the repository's own URL")
	}
}

func TestAMergedPullRequestIsNoLongerPolled(t *testing.T) {
	t.Parallel()
	gh := githubtest.New(t)
	s, err := store.Open(filepath.Join(t.TempDir(), "istari.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	c := vcs.NewClient(gh.URL, vcs.StaticToken(gh.Token))
	w := vcs.NewWatcher(c, s, vcs.WatcherOptions{})
	ticket := "gh:" + githubtest.Repo + "#3"
	pr, _ := c.OpenPullRequest(ctx, vcs.NewPullRequest{Repo: githubtest.Repo, Ticket: ticket, Head: "istari/3/x", Base: "main", Title: "X"})
	if err := w.Track(ctx, ticket, githubtest.Repo, pr); err != nil {
		t.Fatal(err)
	}
	if err := c.Merge(ctx, githubtest.Repo, pr.Number, "squash"); err != nil {
		t.Fatal(err)
	}
	if err := w.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	if tr, err := w.PullRequestOf(ctx, ticket); err != nil || !tr.Done {
		t.Fatalf("after the merge: %+v, %v; want done", tr, err)
	}
}

// TestAPollOfAnUnchangedOrMergedPullRequestCountsOnlyTheReadOfTheMainHead:
// the REST reads of an unchanged pull request are answered 304; the GraphQL
// read of the main head's CI cannot be conditional, and it is the one
// request a poll of an open pull request adds (spec 4.8).
func TestAPollOfAnUnchangedOrMergedPullRequestCountsOnlyTheReadOfTheMainHead(t *testing.T) {
	t.Parallel()
	gh := githubtest.New(t)
	s, err := store.Open(filepath.Join(t.TempDir(), "istari.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	c := vcs.NewClient(gh.URL, vcs.StaticToken(gh.Token))
	w := vcs.NewWatcher(c, s, vcs.WatcherOptions{})
	ticket := "gh:" + githubtest.Repo + "#3"
	pr, err := c.OpenPullRequest(ctx, vcs.NewPullRequest{Repo: githubtest.Repo, Ticket: ticket, Head: "istari/3/x", Base: "main", Title: "X"})
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Track(ctx, ticket, githubtest.Repo, pr); err != nil {
		t.Fatal(err)
	}
	gh.SetHeadSHA(pr.Number, "abc123")
	gh.SetChecks("abc123", githubtest.Check{Name: "test", Status: "completed", Conclusion: "success"})
	poll := func(what string, want ...string) {
		t.Helper()
		if err := w.Poll(ctx); err != nil {
			t.Fatalf("Poll: %v", err)
		}
		before := len(gh.Counted())
		if err := w.Poll(ctx); err != nil {
			t.Fatalf("Poll: %v", err)
		}
		if got := gh.Counted()[before:]; !slices.Equal(got, want) {
			t.Errorf("counted requests of a second poll of %s = %v, want %v", what, got, want)
		}
	}
	poll("an unchanged pull request", "POST /graphql")
	gh.HumanMerge(pr.Number, "alex")
	poll("a merged pull request")
}

func TestTwoPullRequestsOfOneRepositoryShareOneReadOfTheMainHead(t *testing.T) {
	t.Parallel()
	gh, _, w, ticket, _ := watchFixture(t)
	c := vcs.NewClient(gh.URL, vcs.StaticToken(gh.Token))
	other := "gh:" + githubtest.Repo + "#5"
	pr, err := c.OpenPullRequest(ctx, vcs.NewPullRequest{Repo: githubtest.Repo, Ticket: other, Head: "istari/5/y", Base: "main", Title: "Y"})
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Track(ctx, other, githubtest.Repo, pr); err != nil {
		t.Fatal(err)
	}
	gh.SetMainHead("m1")
	gh.SetStatus("m1", "failure")
	before := len(gh.Counted())
	mustPoll(t, w)
	if n := slices.Index(gh.Counted()[before:], "POST /graphql"); n < 0 || slices.Contains(gh.Counted()[before+n+1:], "POST /graphql") {
		t.Fatalf("counted requests of the poll = %v, want one POST /graphql", gh.Counted()[before:])
	}
	for _, tk := range []string{ticket, other} {
		if tr, _ := w.PullRequestOf(ctx, tk); tr.MainChecks != "failure" || tr.MainSHA != "m1" {
			t.Fatalf("%s: main = %q at %q, want failure at m1", tk, tr.MainChecks, tr.MainSHA)
		}
	}
}

func TestAPollRefusedForTheRateLimitSaysLater(t *testing.T) {
	t.Parallel()
	gh := githubtest.New(t)
	c := vcs.NewClient(gh.URL, vcs.StaticToken(gh.Token))
	pr, err := c.OpenPullRequest(ctx, vcs.NewPullRequest{Repo: githubtest.Repo, Ticket: "gh:" + githubtest.Repo + "#3", Head: "istari/3/x", Base: "main", Title: "X"})
	if err != nil {
		t.Fatal(err)
	}
	gh.SetRateLimit(0, time.Date(2026, 11, 25, 20, 20, 0, 0, time.UTC))
	if _, err := c.Status(ctx, githubtest.Repo, pr.Number); !errors.Is(err, ratelimit.ErrRateLimited) {
		t.Errorf("Status while the quota is spent: %v, want ErrRateLimited", err)
	}
}

func TestADismissedReviewAndCommitStatusesAreSeen(t *testing.T) {
	t.Parallel()
	gh := githubtest.New(t)
	s, err := store.Open(filepath.Join(t.TempDir(), "istari.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	c := vcs.NewClient(gh.URL, vcs.StaticToken(gh.Token))
	w := vcs.NewWatcher(c, s, vcs.WatcherOptions{})
	ticket := "gh:" + githubtest.Repo + "#3"
	pr, _ := c.OpenPullRequest(ctx, vcs.NewPullRequest{Repo: githubtest.Repo, Ticket: ticket, Head: "istari/3/x", Base: "main", Title: "X"})
	if err := w.Track(ctx, ticket, githubtest.Repo, pr); err != nil {
		t.Fatal(err)
	}
	gh.SetHeadSHA(pr.Number, "def456")
	gh.SetStatus("def456", "failure") // a repository with commit statuses only
	gh.AddReview(pr.Number, "alex", "CHANGES_REQUESTED")
	if err := w.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	gh.DismissReviews(pr.Number)
	if err := w.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	var got []string
	events, _ := s.Read(ctx, "", store.Filter{Ticket: ticket, TypePrefix: "vcs."}, 0)
	for _, e := range events {
		var p struct{ Checks, Review string }
		if err := json.Unmarshal(e.Payload, &p); err != nil {
			t.Fatal(err)
		}
		got = append(got, e.Type+":"+p.Checks+p.Review)
	}
	if want := "vcs.tracked: vcs.head_read: vcs.checks:failure vcs.review:changes_requested vcs.main_checks_read:success vcs.review:none"; strings.Join(got, " ") != want {
		t.Fatalf("events = %s, want %s", strings.Join(got, " "), want)
	}
}

func TestAPullRequestCanBeUpdatedAndKeepsItsTicketLink(t *testing.T) {
	t.Parallel()
	gh := githubtest.New(t)
	c := vcs.NewClient(gh.URL, vcs.StaticToken(gh.Token))
	ticket := "gh:" + githubtest.Repo + "#3"
	pr, _ := c.OpenPullRequest(ctx, vcs.NewPullRequest{Repo: githubtest.Repo, Ticket: ticket, Head: "istari/3/x", Base: "main", Title: "X", Body: "old"})
	if err := c.UpdatePullRequest(ctx, vcs.NewPullRequest{Repo: githubtest.Repo, Ticket: ticket, Title: "Y", Body: "new"}, pr.Number); err != nil {
		t.Fatal(err)
	}
	got := gh.Issue(pr.Number)
	if got.Title != "Y" || !strings.Contains(got.Body, "new") || !strings.Contains(got.Body, "Closes #3") || !strings.Contains(got.Body, "Ticket: "+ticket) {
		t.Fatalf("after update: %q %q", got.Title, got.Body)
	}
}

func TestChecksOfACommitOlderThanTheLastPushAreNotTaken(t *testing.T) {
	t.Parallel()
	gh := githubtest.New(t)
	s, err := store.Open(filepath.Join(t.TempDir(), "istari.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	c := vcs.NewClient(gh.URL, vcs.StaticToken(gh.Token))
	w := vcs.NewWatcher(c, s, vcs.WatcherOptions{})
	ticket := "gh:" + githubtest.Repo + "#3"
	pr, err := c.OpenPullRequest(ctx, vcs.NewPullRequest{Repo: githubtest.Repo, Ticket: ticket, Head: "istari/3/x", Base: "main", Title: "X"})
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Track(ctx, ticket, githubtest.Repo, pr); err != nil {
		t.Fatal(err)
	}
	gh.SetHeadSHA(pr.Number, "old111")
	gh.SetChecks("old111", githubtest.Check{Name: "test", Status: "completed", Conclusion: "success"})
	if err := w.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	if err := w.Pushed(ctx, ticket, "new222"); err != nil { // the rework round pushed
		t.Fatal(err)
	}
	if err := w.Poll(ctx); err != nil { // GitHub still shows the old head
		t.Fatal(err)
	}
	if tr, _ := w.PullRequestOf(ctx, ticket); tr.Checks != "" {
		t.Fatalf("after the push the old commit's checks are taken: %+v", tr)
	}
	gh.SetHeadSHA(pr.Number, "new222")
	gh.SetChecks("new222", githubtest.Check{Name: "test", Status: "completed", Conclusion: "failure"})
	if err := w.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	if tr, _ := w.PullRequestOf(ctx, ticket); tr.Checks != "failure" || tr.SHA != "new222" {
		t.Fatalf("the pushed commit's checks: %+v", tr)
	}
}

func TestAPullRequestIsFoundByItsURL(t *testing.T) {
	t.Parallel()
	if pr, ok := vcs.PullRequestAt("https://github.com/acme/web/pull/42"); !ok || pr.Number != 42 {
		t.Fatalf("PullRequestAt = %+v, %v", pr, ok)
	}
	for _, url := range []string{"", "https://github.com/acme/web/issues/42", "https://github.com/acme/web/pull/x", "https://github.com/acme/web/pull/0"} {
		if _, ok := vcs.PullRequestAt(url); ok {
			t.Errorf("%q is taken for a pull request", url)
		}
	}
}

func TestADraftPullRequestIsReadyForReviewAfterMarkReady(t *testing.T) {
	t.Parallel()
	gh := githubtest.New(t)
	c := vcs.NewClient(gh.URL, vcs.StaticToken(gh.Token))
	pr, err := c.OpenPullRequest(ctx, vcs.NewPullRequest{Repo: githubtest.Repo, Ticket: "gh:" + githubtest.Repo + "#3", Head: "istari/3/x", Base: "main", Title: "X", Draft: true})
	if err != nil {
		t.Fatal(err)
	}
	if !gh.Issue(pr.Number).Draft {
		t.Fatal("the pull request was not opened as a draft")
	}
	if err := c.MarkReady(ctx, githubtest.Repo, pr.Number); err != nil {
		t.Fatalf("MarkReady: %v", err)
	}
	if gh.Issue(pr.Number).Draft {
		t.Fatal("the pull request is still a draft")
	}
	if err := c.MarkReady(ctx, githubtest.Repo, pr.Number); err != nil {
		t.Fatalf("MarkReady on a ready pull request: %v", err)
	}
	if err := c.MarkReady(ctx, githubtest.Repo, 999); err == nil {
		t.Fatal("MarkReady on a missing pull request succeeded")
	}
}

func TestMarkReadyWorksOnGitHubEnterprise(t *testing.T) {
	t.Parallel()
	gh := githubtest.New(t, githubtest.Prefix("/api/v3"))
	c := vcs.NewClient(gh.URL, vcs.StaticToken(gh.Token))
	pr, err := c.OpenPullRequest(ctx, vcs.NewPullRequest{Repo: githubtest.Repo, Ticket: "gh:" + githubtest.Repo + "#3", Head: "istari/3/x", Base: "main", Title: "X", Draft: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.MarkReady(ctx, githubtest.Repo, pr.Number); err != nil {
		t.Fatalf("MarkReady: %v", err)
	}
	if gh.Issue(pr.Number).Draft {
		t.Fatal("the pull request is still a draft")
	}
}

func TestAReviewIsPublishedThroughAShortOutageAndUnavailableAfterALongOne(t *testing.T) {
	t.Parallel()
	gh := githubtest.New(t)
	c := vcs.NewClient(gh.URL, vcs.StaticToken(gh.Token)).WithBackoff([]time.Duration{time.Millisecond, time.Millisecond, time.Millisecond})
	pr, err := c.OpenPullRequest(ctx, vcs.NewPullRequest{Repo: githubtest.Repo, Ticket: "gh:" + githubtest.Repo + "#3", Head: "istari/3/x", Base: "main", Title: "X"})
	if err != nil {
		t.Fatal(err)
	}
	review := vcs.Review{Standards: vcs.Axis{Summary: "0 findings"}, Spec: vcs.Axis{Summary: "0 findings"}}
	gh.FailNext(2)
	if err := c.PublishReview(ctx, githubtest.Repo, pr.Number, review); err != nil {
		t.Fatalf("PublishReview after two 500s: %v", err)
	}
	gh.FailNext(4)
	if err := c.PublishReview(ctx, githubtest.Repo, pr.Number, review); !errors.Is(err, tickets.ErrUnavailable) {
		t.Fatalf("PublishReview during an outage: %v, want ErrUnavailable", err)
	}
	gh.FailNextWith(1, http.StatusUnprocessableEntity)
	if err := c.PublishReview(ctx, githubtest.Repo, pr.Number, review); err == nil || errors.Is(err, tickets.ErrUnavailable) {
		t.Fatalf("PublishReview answered 422: %v, want a plain error", err)
	}
	if got := len(gh.Issue(pr.Number).Reviews); got != 1 {
		t.Fatalf("%d reviews, want the one published through the short outage", got)
	}
}

func TestAReviewIsPublishedWithTheTwoAxesApartAndUnranked(t *testing.T) {
	t.Parallel()
	gh := githubtest.New(t)
	c := vcs.NewClient(gh.URL, vcs.StaticToken(gh.Token))
	pr, err := c.OpenPullRequest(ctx, vcs.NewPullRequest{Repo: githubtest.Repo, Ticket: "gh:" + githubtest.Repo + "#3", Head: "istari/3/x", Base: "main", Title: "X"})
	if err != nil {
		t.Fatal(err)
	}
	err = c.PublishReview(ctx, githubtest.Repo, pr.Number, vcs.Review{
		Standards: vcs.Axis{Summary: "1 finding: Get has no doc comment", Findings: []string{"cache.go:3: Get has no doc comment"}},
		Spec:      vcs.Axis{Summary: "0 findings"},
	})
	if err != nil {
		t.Fatalf("PublishReview: %v", err)
	}
	reviews := gh.Issue(pr.Number).Reviews
	if len(reviews) != 1 || reviews[0].State != "COMMENTED" {
		t.Fatalf("reviews = %+v, want one comment review: the verdict is istari's, not GitHub's", reviews)
	}
	body := reviews[0].Body
	standards, spec := strings.Index(body, "## Standards"), strings.Index(body, "## Spec")
	if standards < 0 || spec < standards {
		t.Fatalf("body = %q, want the section Standards, then Spec", body)
	}
	if !strings.Contains(body[standards:spec], "cache.go:3: Get has no doc comment") || !strings.Contains(body[spec:], "0 findings") {
		t.Fatalf("body = %q, want each axis with its own findings", body)
	}
}

// noCIFixture is a tracked pull request in a repository without CI, watched
// with a clock the test moves.
func noCIFixture(t *testing.T) (gh *githubtest.Server, s store.Store, w *vcs.Watcher, ticket string, pr vcs.Opened, now *time.Time) {
	t.Helper()
	gh = githubtest.New(t)
	db, err := store.Open(filepath.Join(t.TempDir(), "istari.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	clock := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	now = &clock
	c := vcs.NewClient(gh.URL, vcs.StaticToken(gh.Token))
	w = vcs.NewWatcher(c, db, vcs.WatcherOptions{Clock: func() time.Time { return *now }})
	ticket = "gh:" + githubtest.Repo + "#3"
	pr, err = c.OpenPullRequest(ctx, vcs.NewPullRequest{Repo: githubtest.Repo, Ticket: ticket, Head: "istari/3/x", Base: "main", Title: "X"})
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Track(ctx, ticket, githubtest.Repo, pr); err != nil {
		t.Fatal(err)
	}
	return gh, db, w, ticket, pr, now
}

// checksEvents lists the ticket's vcs.checks events as checks@sha, joined
// by spaces.
func checksEvents(t *testing.T, s store.Store, ticket string) string {
	t.Helper()
	ref, err := tickets.ParseRef(ticket)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Join(checkEvents(t, s, ref), " ")
}

func TestAFailedCheckRunsLogComesBackWithItsCheckCommitAndRun(t *testing.T) {
	t.Parallel()
	gh := githubtest.New(t)
	c := vcs.NewClient(gh.URL, vcs.StaticToken(gh.Token))
	gh.SetChecks("abc123",
		githubtest.Check{Name: "lint", Status: "completed", Conclusion: "success", Log: "all fine"},
		githubtest.Check{Name: "test", Status: "completed", Conclusion: "failure", Log: "=== RUN   TestX\n--- FAIL: TestX (0.00s)\n    x_test.go:9: got 1, want 2\nFAIL\n"},
	)
	f, err := c.FailureLog(ctx, githubtest.Repo, "abc123")
	if err != nil {
		t.Fatalf("FailureLog: %v", err)
	}
	if f.Check != "test" || f.Commit != "abc123" || f.URL == "" || f.Cut {
		t.Fatalf("failure = %+v", f)
	}
	if !strings.Contains(f.Output, "--- FAIL: TestX") || !strings.Contains(f.Output, "got 1, want 2") || strings.Contains(f.Output, "all fine") {
		t.Fatalf("output = %q", f.Output)
	}
}

func TestALogLargerThanTheLimitIsCutToItsEnd(t *testing.T) {
	t.Parallel()
	gh := githubtest.New(t)
	c := vcs.NewClient(gh.URL, vcs.StaticToken(gh.Token))
	log := "first line of setup\n" + strings.Repeat("ok  \tsome/package\t0.1s\n", vcs.MaxFailureLog/20) + "--- FAIL: TestX (0.00s)\n    x_test.go:9: got 1, want 2\nFAIL\n"
	gh.SetChecks("abc123", githubtest.Check{Name: "test", Status: "completed", Conclusion: "failure", Log: log})
	f, err := c.FailureLog(ctx, githubtest.Repo, "abc123")
	if err != nil {
		t.Fatalf("FailureLog: %v", err)
	}
	if !f.Cut || len(f.Output) > vcs.MaxFailureLog {
		t.Fatalf("cut = %v, %d bytes; want the end, at most %d bytes", f.Cut, len(f.Output), vcs.MaxFailureLog)
	}
	if !strings.HasSuffix(f.Output, "got 1, want 2\nFAIL\n") || strings.Contains(f.Output, "first line of setup") || !strings.HasPrefix(f.Output, "ok  \t") {
		t.Fatalf("output is not the end of the log cut at a line: %q…%q", f.Output[:40], f.Output[len(f.Output)-40:])
	}
}

func TestARerunRerunsOnlyTheFailedJobsOfACommit(t *testing.T) {
	t.Parallel()
	gh := githubtest.New(t)
	c := vcs.NewClient(gh.URL, vcs.StaticToken(gh.Token))
	gh.SetChecks("abc123",
		githubtest.Check{Name: "lint", Status: "completed", Conclusion: "success"},
		githubtest.Check{Name: "test", Status: "completed", Conclusion: "failure", Rerun: "success"},
	)
	jobs, err := c.RerunFailed(ctx, githubtest.Repo, "abc123")
	if err != nil {
		t.Fatalf("RerunFailed: %v", err)
	}
	if len(jobs) != 1 || jobs[0] != "test" || gh.Reruns() != 1 {
		t.Fatalf("rerun jobs = %v, the fake saw %d reruns; want only test, once", jobs, gh.Reruns())
	}
	if _, err := c.FailureLog(ctx, githubtest.Repo, "abc123"); err == nil {
		t.Fatal("FailureLog after a green rerun found a failed check; want none")
	}
}

func TestARerunGitHubRefusesIsAnError(t *testing.T) {
	t.Parallel()
	gh := githubtest.New(t)
	c := vcs.NewClient(gh.URL, vcs.StaticToken(gh.Token))
	gh.SetChecks("abc123", githubtest.Check{Name: "test", Status: "completed", Conclusion: "failure"}) // no Rerun: GitHub refuses
	if _, err := c.RerunFailed(ctx, githubtest.Repo, "abc123"); err == nil || !strings.Contains(err.Error(), "test") {
		t.Fatalf("RerunFailed error = %v, want one that names the job", err)
	}
}

// redHead tracks a pull request whose head has the checks given, with a
// journal on the watcher.
func redHead(t *testing.T, checks ...githubtest.Check) (*githubtest.Server, store.Store, *vcs.Watcher, *journal.Journal, tickets.Ref) {
	t.Helper()
	gh := githubtest.New(t)
	s, err := store.Open(filepath.Join(t.TempDir(), "istari.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	c := vcs.NewClient(gh.URL, vcs.StaticToken(gh.Token))
	j := journal.New(nil, s, nil)
	w := vcs.NewWatcher(c, s, vcs.WatcherOptions{Journal: j})
	ticket := "gh:" + githubtest.Repo + "#3"
	pr, err := c.OpenPullRequest(ctx, vcs.NewPullRequest{Repo: githubtest.Repo, Ticket: ticket, Head: "istari/3/x", Base: "main", Title: "X"})
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Track(ctx, ticket, githubtest.Repo, pr); err != nil {
		t.Fatal(err)
	}
	gh.SetHeadSHA(pr.Number, "abc123")
	gh.SetChecks("abc123", checks...)
	ref, err := tickets.ParseRef(ticket)
	if err != nil {
		t.Fatal(err)
	}
	return gh, s, w, j, ref
}

// checkEvents are the vcs.checks events of the ticket, as "checks@sha".
func checkEvents(t *testing.T, s store.Store, ref tickets.Ref) []string {
	t.Helper()
	events, err := s.Read(ctx, "", store.Filter{Ticket: ref.String(), TypePrefix: vcs.EventChecks}, 0)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range events {
		var p struct{ Checks, SHA string }
		if err := json.Unmarshal(e.Payload, &p); err != nil {
			t.Fatal(err)
		}
		got = append(got, p.Checks+"@"+p.SHA)
	}
	return got
}

func TestAPullRequestWithoutChecksTenMinutesAfterItsPushHasNoCI(t *testing.T) {
	t.Parallel()
	gh, s, w, ticket, pr, now := noCIFixture(t)
	gh.SetHeadSHA(pr.Number, "abc123") // no check runs, no statuses
	*now = now.Add(9*time.Minute + 59*time.Second)
	if err := w.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	if tr, _ := w.PullRequestOf(ctx, ticket); tr.Checks != "" {
		t.Fatalf("before 10 minutes: checks %q, want none read yet", tr.Checks)
	}
	*now = now.Add(time.Second)
	if err := w.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	if tr, _ := w.PullRequestOf(ctx, ticket); tr.Checks != "none" || tr.SHA != "abc123" {
		t.Fatalf("after 10 minutes: %+v, want checks none of abc123", tr)
	}
	if err := w.Poll(ctx); err != nil { // nothing new
		t.Fatal(err)
	}
	if got, want := checksEvents(t, s, ticket), "none@abc123"; got != want {
		t.Fatalf("checks events = %s, want %s", got, want)
	}
}

func TestAPushRestartsTheNoCIWindowAndLaterChecksReplaceNone(t *testing.T) {
	t.Parallel()
	gh, s, w, ticket, pr, now := noCIFixture(t)
	gh.SetHeadSHA(pr.Number, "old111")
	*now = now.Add(10 * time.Minute)
	if err := w.Poll(ctx); err != nil { // old111 has no CI
		t.Fatal(err)
	}
	*now = now.Add(time.Hour)
	if err := w.Pushed(ctx, ticket, "new222"); err != nil {
		t.Fatal(err)
	}
	gh.SetHeadSHA(pr.Number, "new222")
	*now = now.Add(9 * time.Minute)
	if err := w.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	if tr, _ := w.PullRequestOf(ctx, ticket); tr.Checks != "" {
		t.Fatalf("9 minutes after the push: checks %q, want none read yet", tr.Checks)
	}
	*now = now.Add(time.Minute)
	if err := w.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	gh.SetChecks("new222", githubtest.Check{Name: "test", Status: "in_progress"}) // CI was added
	if err := w.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	gh.SetChecks("new222", githubtest.Check{Name: "test", Status: "completed", Conclusion: "success"})
	if err := w.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	if got, want := checksEvents(t, s, ticket), "none@old111 none@new222 pending@new222 success@new222"; got != want {
		t.Fatalf("checks events = %s, want %s", got, want)
	}
}

func TestAPullRequestTrackedBeforeTheNoCIWindowExistedStartsItsWindowAtTheFirstPoll(t *testing.T) {
	t.Parallel()
	gh, s, w, _, _, now := noCIFixture(t)
	ticket := "gh:" + githubtest.Repo + "#4"
	pr, err := vcs.NewClient(gh.URL, vcs.StaticToken(gh.Token)).OpenPullRequest(ctx, vcs.NewPullRequest{Repo: githubtest.Repo, Ticket: ticket, Head: "istari/4/y", Base: "main", Title: "Y"})
	if err != nil {
		t.Fatal(err)
	}
	legacy, err := json.Marshal(map[string]any{"ticket": ticket, "repo": githubtest.Repo, "number": pr.Number}) // stored with no pushed key
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Append(ctx, store.Event{Type: "vcs.tracked", At: *now, Actor: "system", Ticket: ticket},
		store.Change{Kind: "pull_request", ID: ticket, Data: legacy}); err != nil {
		t.Fatal(err)
	}
	gh.SetHeadSHA(pr.Number, "leg444") // no check runs, no statuses
	*now = now.Add(time.Hour)
	if err := w.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	if tr, _ := w.PullRequestOf(ctx, ticket); tr.Checks != "" {
		t.Fatalf("first poll: checks %q, want none read yet", tr.Checks)
	}
	*now = now.Add(9 * time.Minute)
	if err := w.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	if tr, _ := w.PullRequestOf(ctx, ticket); tr.Checks != "" {
		t.Fatalf("9 minutes after the first poll: checks %q, want none read yet", tr.Checks)
	}
	*now = now.Add(time.Minute)
	if err := w.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	if got, want := checksEvents(t, s, ticket), "none@leg444"; got != want {
		t.Fatalf("checks events = %s, want %s", got, want)
	}
}

// storedEntries are the journal entries of the ticket in istari's log.
func storedEntries(t *testing.T, j *journal.Journal, ref tickets.Ref) []journal.Entry {
	t.Helper()
	entries, err := j.Stored(ctx, ref)
	if err != nil {
		t.Fatal(err)
	}
	return entries
}

func TestARedHeadGetsOneCIEntryWithItsFailureOutput(t *testing.T) {
	t.Parallel()
	_, s, w, j, ref := redHead(t, githubtest.Check{Name: "test", Status: "completed", Conclusion: "failure", Log: "--- FAIL: TestX (0.00s)\n    x_test.go:9: got 1, want 2\n"})
	for range 2 { // the second poll sees the same red head
		if err := w.Poll(ctx); err != nil {
			t.Fatalf("Poll: %v", err)
		}
	}
	entries := storedEntries(t, j, ref)
	if len(entries) != 1 || entries[0].Kind != journal.CI {
		t.Fatalf("journal = %+v, want one ci entry", entries)
	}
	if ci := entries[0].CI; ci.Check != "test" || ci.Commit != "abc123" || !strings.Contains(ci.Output, "--- FAIL: TestX") {
		t.Fatalf("ci entry = %+v", ci)
	}
	if got := checkEvents(t, s, ref); len(got) != 1 || got[0] != "failure@abc123" {
		t.Fatalf("vcs.checks events = %v, want the failure once", got)
	}
}

func TestAHeadIsReadRedOnlyOnceItsRunHasFinished(t *testing.T) {
	t.Parallel()
	gh, s, w, j, ref := redHead(t,
		githubtest.Check{Name: "test", Status: "completed", Conclusion: "failure", Log: "--- FAIL: TestFlaky"},
		githubtest.Check{Name: "race", Status: "in_progress"},
	)
	mustPoll(t, w)
	if got := checkEvents(t, s, ref); len(got) != 1 || got[0] != "pending@abc123" {
		t.Fatalf("vcs.checks events while race runs = %v, want pending only", got)
	}
	if entries := storedEntries(t, j, ref); len(entries) != 0 {
		t.Fatalf("journal while race runs = %+v, want no ci entry", entries)
	}
	gh.SetChecks("abc123",
		githubtest.Check{Name: "test", Status: "completed", Conclusion: "failure", Log: "--- FAIL: TestFlaky"},
		githubtest.Check{Name: "race", Status: "completed", Conclusion: "success"},
	)
	mustPoll(t, w)
	mustPoll(t, w)
	if got := checkEvents(t, s, ref); len(got) != 2 || got[1] != "failure@abc123" {
		t.Fatalf("vcs.checks events = %v, want pending, then the failure once", got)
	}
	if entries := storedEntries(t, j, ref); len(entries) != 1 || entries[0].Kind != journal.CI {
		t.Fatalf("journal = %+v, want one ci entry", entries)
	}
}

func TestALogThatCannotBeReadIsSaidSoAndTheFailureStillCounts(t *testing.T) {
	t.Parallel()
	_, s, w, j, ref := redHead(t, githubtest.Check{Name: "test", Status: "completed", Conclusion: "failure"}) // no log: 404
	if err := w.Poll(ctx); err != nil {
		t.Fatalf("Poll: %v", err)
	}
	entries := storedEntries(t, j, ref)
	if len(entries) != 1 || entries[0].CI == nil || !strings.Contains(entries[0].CI.Error, "404") || entries[0].CI.Commit != "abc123" {
		t.Fatalf("journal = %+v, want a ci entry that says the log could not be read and why", entries)
	}
	if !strings.Contains(journal.Text(entries[0]), "could not be read") {
		t.Fatalf("entry text = %s", journal.Text(entries[0]))
	}
	if got := checkEvents(t, s, ref); len(got) != 1 || got[0] != "failure@abc123" {
		t.Fatalf("vcs.checks events = %v, want the failure, so rework starts", got)
	}
}

func TestAFailureOfCommitStatusesOnlyHasNoLogToRead(t *testing.T) {
	t.Parallel()
	gh := githubtest.New(t)
	c := vcs.NewClient(gh.URL, vcs.StaticToken(gh.Token))
	gh.SetStatus("def456", "failure")
	if _, err := c.FailureLog(ctx, githubtest.Repo, "def456"); err == nil || !strings.Contains(err.Error(), "commit status") {
		t.Fatalf("FailureLog error = %v, want one that says a commit status has no log", err)
	}
}

func TestARedHeadAnsweredUnrelatedIsRerunOnceAndItsNewResultRead(t *testing.T) {
	t.Parallel()
	gh, s, w, j, ref := redHead(t, githubtest.Check{Name: "test", Status: "completed", Conclusion: "failure", Log: "--- FAIL: TestFlaky", Rerun: "success"})
	mustPoll(t, w)
	if err := w.Unrelated(ctx, ref.String(), "the known ETXTBSY flake"); err != nil {
		t.Fatalf("Unrelated: %v", err)
	}
	started, err := w.Rerun(ctx, ref.String())
	if err != nil || started != core.RerunStarted {
		t.Fatalf("Rerun = %v, %v; want started (notes: %q)", started, err, notesOf(t, j, ref))
	}
	if again, err := w.Rerun(ctx, ref.String()); err != nil || again != core.RerunNone {
		t.Fatalf("second Rerun = %v, %v; want none: one rerun per head", again, err)
	}
	if gh.Reruns() != 1 {
		t.Fatalf("the fake saw %d reruns, want 1", gh.Reruns())
	}
	mustPoll(t, w)
	if got := checkEvents(t, s, ref); len(got) != 2 || got[1] != "success@abc123" {
		t.Fatalf("vcs.checks events = %v, want the failure, then the rerun's success on the same head", got)
	}
	entries := storedEntries(t, j, ref)
	if len(entries) != 2 || entries[1].Kind != journal.Note {
		t.Fatalf("journal = %+v, want the ci entry and a note of the rerun", entries)
	}
	if note := entries[1].Text; !strings.Contains(note, "the known ETXTBSY flake") || !strings.Contains(note, "test") || !strings.Contains(note, "abc123") {
		t.Fatalf("rerun note = %q, want the reason, the job and the commit", note)
	}
}

func TestARerunThatFailsTooGetsItsOwnCIEntry(t *testing.T) {
	t.Parallel()
	_, s, w, j, ref := redHead(t, githubtest.Check{Name: "test", Status: "completed", Conclusion: "failure", Log: "--- FAIL: TestFlaky", Rerun: "failure"})
	mustPoll(t, w)
	if err := w.Unrelated(ctx, ref.String(), "flaky"); err != nil {
		t.Fatalf("Unrelated: %v", err)
	}
	if started, err := w.Rerun(ctx, ref.String()); err != nil || started != core.RerunStarted {
		t.Fatalf("Rerun = %v, %v; want started (notes: %q)", started, err, notesOf(t, j, ref))
	}
	mustPoll(t, w)
	mustPoll(t, w) // the same red rerun: no third entry
	if got := checkEvents(t, s, ref); len(got) != 2 || got[1] != "failure@abc123" {
		t.Fatalf("vcs.checks events = %v, want the failure twice", got)
	}
	var cis []journal.Entry
	for _, e := range storedEntries(t, j, ref) {
		if e.Kind == journal.CI {
			cis = append(cis, e)
		}
	}
	if len(cis) != 2 || cis[0].CI.Rerun || !cis[1].CI.Rerun || cis[1].CI.Commit != "abc123" {
		t.Fatalf("ci entries = %+v, want the first failure and the rerun's", cis)
	}
	if text := journal.Text(cis[1]); !strings.Contains(text, "the rerun failed too") {
		t.Fatalf("rerun entry text = %q, want it to say the rerun failed too", text)
	}
}

func TestARedRerunIsReportedAnsweredRedOnce(t *testing.T) {
	t.Parallel()
	_, _, w, j, ref := redHead(t, githubtest.Check{Name: "test", Status: "completed", Conclusion: "failure", Rerun: "failure"})
	mustPoll(t, w)
	if got, err := w.Rerun(ctx, ref.String()); err != nil || got != core.RerunNone {
		t.Fatalf("Rerun of an unanswered red head = %v, %v; want none", got, err)
	}
	if err := w.Unrelated(ctx, ref.String(), "flaky"); err != nil {
		t.Fatalf("Unrelated: %v", err)
	}
	if got, err := w.Rerun(ctx, ref.String()); err != nil || got != core.RerunStarted {
		t.Fatalf("Rerun = %v, %v; want started (notes: %q)", got, err, notesOf(t, j, ref))
	}
	mustPoll(t, w) // the rerun is red too
	if got, err := w.Rerun(ctx, ref.String()); err != nil || got != core.RerunRed {
		t.Fatalf("Rerun after the red rerun = %v, %v; want red, as answered", got, err)
	}
	if got, err := w.Rerun(ctx, ref.String()); err != nil || got != core.RerunNone {
		t.Fatalf("Rerun again without a new answer = %v, %v; want none", got, err)
	}
}

// failingReruns answers the first n rerun POSTs with a server error and
// sends every other request on to GitHub.
type failingReruns struct {
	mu sync.Mutex // serializes n: the client may send from several goroutines
	n  int        // rerun POSTs still to fail
}

func (f *failingReruns) RoundTrip(r *http.Request) (*http.Response, error) {
	f.mu.Lock()
	fail := r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/rerun") && f.n > 0
	if fail {
		f.n--
	}
	f.mu.Unlock()
	if fail {
		return &http.Response{StatusCode: http.StatusInternalServerError, Body: io.NopCloser(strings.NewReader(`{"message":"Internal Server Error"}`)), Header: http.Header{}, Request: r}, nil
	}
	return http.DefaultTransport.RoundTrip(r)
}

// rerunWatcher is a watcher of the red head whose client meets a server
// error on the first n rerun POSTs.
func rerunWatcher(gh *githubtest.Server, s store.Store, j *journal.Journal, n int) *vcs.Watcher {
	c := vcs.NewClient(gh.URL, vcs.StaticToken(gh.Token)).WithTransport(&failingReruns{n: n}).WithBackoff([]time.Duration{time.Millisecond, time.Millisecond})
	return vcs.NewWatcher(c, s, vcs.WatcherOptions{Journal: j})
}

func TestARerunThatMeetsOneServerErrorIsTriedAgainAndStarts(t *testing.T) {
	t.Parallel()
	gh, s, _, j, ref := redHead(t, githubtest.Check{Name: "test", Status: "completed", Conclusion: "failure", Rerun: "success"})
	w := rerunWatcher(gh, s, j, 1)
	mustPoll(t, w)
	if err := w.Unrelated(ctx, ref.String(), "flaky"); err != nil {
		t.Fatalf("Unrelated: %v", err)
	}
	if got, err := w.Rerun(ctx, ref.String()); err != nil || got != core.RerunStarted {
		t.Fatalf("Rerun = %v, %v; want started (notes: %q)", got, err, notesOf(t, j, ref))
	}
	if gh.Reruns() != 1 {
		t.Fatalf("the fake saw %d reruns, want 1", gh.Reruns())
	}
}

func TestARerunThatMeetsServerErrorsOnEveryTryIsAnErrorAndUsesUpNoAttempt(t *testing.T) {
	t.Parallel()
	gh, s, _, j, ref := redHead(t, githubtest.Check{Name: "test", Status: "completed", Conclusion: "failure", Rerun: "success"})
	w := rerunWatcher(gh, s, j, 3) // the first try and both retries
	mustPoll(t, w)
	if err := w.Unrelated(ctx, ref.String(), "flaky"); err != nil {
		t.Fatalf("Unrelated: %v", err)
	}
	if got, err := w.Rerun(ctx, ref.String()); err == nil {
		t.Fatalf("Rerun = %v, nil; want an error while GitHub answers 500 (notes: %q)", got, notesOf(t, j, ref))
	}
	if got, err := w.Rerun(ctx, ref.String()); err != nil || got != core.RerunStarted {
		t.Fatalf("Rerun once GitHub answers = %v, %v; want started (notes: %q)", got, err, notesOf(t, j, ref))
	}
	if gh.Reruns() != 1 {
		t.Fatalf("the fake saw %d reruns, want 1", gh.Reruns())
	}
	notes := notesOf(t, j, ref)
	if len(notes) != 1 || !strings.Contains(notes[0], "(1 of 2)") {
		t.Fatalf("notes = %q, want one note of the first rerun attempt", notes)
	}
}

func TestARerunWhoseFailedChecksCannotBeReadIsAnErrorAndUsesUpNoAttempt(t *testing.T) {
	t.Parallel()
	gh, _, w, j, ref := redHead(t, githubtest.Check{Name: "test", Status: "completed", Conclusion: "failure", Rerun: "success"})
	mustPoll(t, w)
	if err := w.Unrelated(ctx, ref.String(), "flaky"); err != nil {
		t.Fatalf("Unrelated: %v", err)
	}
	gh.FailNext(1) // the read of the check runs
	if got, err := w.Rerun(ctx, ref.String()); err == nil {
		t.Fatalf("Rerun = %v, nil; want an error while GitHub answers 500 (notes: %q)", got, notesOf(t, j, ref))
	}
	if got, err := w.Rerun(ctx, ref.String()); err != nil || got != core.RerunStarted {
		t.Fatalf("Rerun once GitHub answers = %v, %v; want started (notes: %q)", got, err, notesOf(t, j, ref))
	}
	if notes := notesOf(t, j, ref); len(notes) != 1 || !strings.Contains(notes[0], "(1 of 2)") {
		t.Fatalf("notes = %q, want one note of the first rerun attempt", notes)
	}
}

func TestAThirdUnrelatedAnswerOnARedHeadGitHubWouldNotRerunIsSpent(t *testing.T) {
	t.Parallel()
	gh, _, w, j, ref := redHead(t, githubtest.Check{Name: "test", Status: "completed", Conclusion: "failure"}) // no Rerun: GitHub refuses
	mustPoll(t, w)
	for i, reason := range []string{"flaky", "flaky again"} {
		if err := w.Unrelated(ctx, ref.String(), reason); err != nil {
			t.Fatalf("Unrelated %d: %v", i+1, err)
		}
		if got, err := w.Rerun(ctx, ref.String()); err != nil || got != core.RerunRed {
			t.Fatalf("Rerun %d refused by GitHub = %v, %v; want red as answered, so the unrelated round starts", i+1, got, err)
		}
	}
	if err := w.Unrelated(ctx, ref.String(), "still flaky"); err != nil {
		t.Fatalf("third Unrelated: %v", err)
	}
	if got, err := w.Rerun(ctx, ref.String()); err != nil || got != core.RerunSpent {
		t.Fatalf("Rerun after the third answer = %v, %v; want spent", got, err)
	}
	if gh.Reruns() != 0 {
		t.Fatalf("the fake saw %d reruns, want none", gh.Reruns())
	}
	notes := notesOf(t, j, ref)
	if len(notes) != 3 {
		t.Fatalf("notes = %q, want two refused reruns and the spent answer", notes)
	}
	if spent := notes[2]; !strings.Contains(spent, "abc123") || !strings.Contains(spent, "still flaky") || !strings.Contains(spent, "not rerun again") {
		t.Fatalf("spent note = %q, want the head, the reason and that it is not rerun again", spent)
	}
}

func TestARedHeadIsRerunTwiceAndTheThirdAnswerIsSpentEvenAfterARestart(t *testing.T) {
	t.Parallel()
	gh, s, w, j, ref := redHead(t, githubtest.Check{Name: "test", Status: "completed", Conclusion: "failure", Log: "--- FAIL: TestFlaky", Rerun: "failure"})
	mustPoll(t, w)
	for i := range 2 {
		if err := w.Unrelated(ctx, ref.String(), "flaky"); err != nil {
			t.Fatalf("Unrelated %d: %v", i+1, err)
		}
		if got, err := w.Rerun(ctx, ref.String()); err != nil || got != core.RerunStarted {
			t.Fatalf("Rerun %d = %v, %v; want started (notes: %q)", i+1, got, err, notesOf(t, j, ref))
		}
		mustPoll(t, w) // the rerun is red again
		// istari restarts: a new watcher on the same store
		w = vcs.NewWatcher(vcs.NewClient(gh.URL, vcs.StaticToken(gh.Token)), s, vcs.WatcherOptions{Journal: j})
	}
	if err := w.Unrelated(ctx, ref.String(), "still flaky"); err != nil {
		t.Fatalf("third Unrelated: %v", err)
	}
	if got, err := w.Rerun(ctx, ref.String()); err != nil || got != core.RerunSpent {
		t.Fatalf("Rerun after the third answer = %v, %v; want spent", got, err)
	}
	if gh.Reruns() != 2 {
		t.Fatalf("the fake saw %d reruns, want 2", gh.Reruns())
	}
	pr, err := w.PullRequestOf(ctx, ref.String())
	if err != nil || pr.Reruns != 2 {
		t.Fatalf("tracked = %+v, %v; want the head rerun twice", pr, err)
	}
	notes := notesOf(t, j, ref)
	if spent := notes[len(notes)-1]; !strings.Contains(spent, "abc123") || !strings.Contains(spent, "`test`") || !strings.Contains(spent, "not rerun again") {
		t.Fatalf("spent note = %q, want the head, the failed check and that it is not rerun again", spent)
	}
}

// notesOf are the texts of the ticket's journal notes.
func notesOf(t *testing.T, j *journal.Journal, ref tickets.Ref) []string {
	t.Helper()
	var notes []string
	for _, e := range storedEntries(t, j, ref) {
		if e.Kind == journal.Note {
			notes = append(notes, e.Text)
		}
	}
	return notes
}

func TestOnlyARedHeadCanBeAnsweredUnrelatedAndOnlyAnAnsweredOneRerun(t *testing.T) {
	t.Parallel()
	_, _, w, _, ref := redHead(t, githubtest.Check{Name: "test", Status: "completed", Conclusion: "success"})
	mustPoll(t, w)
	if err := w.Unrelated(ctx, ref.String(), "flaky"); !errors.Is(err, vcs.ErrNotRed) {
		t.Fatalf("Unrelated on a green head = %v, want %v", err, vcs.ErrNotRed)
	}
	_, _, w, _, ref = redHead(t, githubtest.Check{Name: "test", Status: "completed", Conclusion: "failure", Rerun: "success"})
	mustPoll(t, w)
	if started, err := w.Rerun(ctx, ref.String()); err != nil || started != core.RerunNone {
		t.Fatalf("Rerun without an answer = %v, %v; want none", started, err)
	}
}

// watchFixture is a tracked pull request of ticket #3 that istari pushed h1
// to, on main at m1.
func watchFixture(t *testing.T) (*githubtest.Server, store.Store, *vcs.Watcher, string, int) {
	t.Helper()
	gh := githubtest.New(t)
	s, err := store.Open(filepath.Join(t.TempDir(), "istari.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	c := vcs.NewClient(gh.URL, vcs.StaticToken(gh.Token))
	w := vcs.NewWatcher(c, s, vcs.WatcherOptions{})
	ticket := "gh:" + githubtest.Repo + "#3"
	pr, err := c.OpenPullRequest(ctx, vcs.NewPullRequest{Repo: githubtest.Repo, Ticket: ticket, Head: "istari/3/x", Base: "main", Title: "X"})
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Track(ctx, ticket, githubtest.Repo, pr); err != nil {
		t.Fatal(err)
	}
	if err := w.Pushed(ctx, ticket, "h1"); err != nil {
		t.Fatal(err)
	}
	gh.SetHeadSHA(pr.Number, "h1")
	gh.SetBaseSHA(pr.Number, "m1")
	return gh, s, w, ticket, pr.Number
}

// conflicts returns the vcs.conflicted events of a ticket as head@base:state.
func conflicts(t *testing.T, s store.Store, ticket string) []string {
	t.Helper()
	events, err := s.Read(ctx, "", store.Filter{Ticket: ticket, TypePrefix: vcs.EventConflict}, 0)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range events {
		var p struct{ Head, Base, State string }
		if err := json.Unmarshal(e.Payload, &p); err != nil {
			t.Fatal(err)
		}
		out = append(out, p.Head+"@"+p.Base+":"+p.State)
	}
	return out
}

func mustPoll(t *testing.T, w *vcs.Watcher) {
	t.Helper()
	if err := w.Poll(ctx); err != nil {
		t.Fatalf("Poll: %v", err)
	}
}

func TestAPullRequestInConflictIsRecordedOnce(t *testing.T) {
	t.Parallel()
	gh, s, w, ticket, n := watchFixture(t)
	gh.SetMergeable(n, new(false), "dirty")
	mustPoll(t, w)
	mustPoll(t, w) // nothing new
	if got := conflicts(t, s, ticket); len(got) != 1 || got[0] != "h1@m1:dirty" {
		t.Fatalf("conflicts = %v, want one at h1@m1", got)
	}
	if tr, _ := w.PullRequestOf(ctx, ticket); tr.Mergeable != vcs.MergeableDirty || tr.MergeHead != "h1" {
		t.Fatalf("tracked = %+v, want dirty at h1", tr)
	}
}

func TestAnUnknownMergeableRecordsNothingUntilGitHubAnswers(t *testing.T) {
	t.Parallel()
	gh, s, w, ticket, n := watchFixture(t)
	gh.SetMergeable(n, nil, "unknown") // GitHub is still computing
	mustPoll(t, w)
	if got := conflicts(t, s, ticket); len(got) != 0 {
		t.Fatalf("conflicts = %v, want none while mergeable is null", got)
	}
	if tr, _ := w.PullRequestOf(ctx, ticket); tr.Mergeable != "" {
		t.Fatalf("tracked = %+v, want no reading", tr)
	}
	gh.SetMergeable(n, new(false), "dirty")
	mustPoll(t, w)
	if got := conflicts(t, s, ticket); len(got) != 1 || got[0] != "h1@m1:dirty" {
		t.Fatalf("conflicts = %v, want one at h1@m1 once GitHub answered", got)
	}
}

func TestAPushForgetsTheConflictAndAMovedBaseIsANewOne(t *testing.T) {
	t.Parallel()
	gh, s, w, ticket, n := watchFixture(t)
	gh.SetMergeable(n, new(false), "dirty")
	mustPoll(t, w)
	if err := w.Pushed(ctx, ticket, "h2"); err != nil { // the conflict round merged main
		t.Fatal(err)
	}
	if tr, _ := w.PullRequestOf(ctx, ticket); tr.Mergeable != "" {
		t.Fatalf("after the push: %+v, want the reading forgotten", tr)
	}
	mustPoll(t, w) // GitHub still shows h1 as dirty: stale
	if tr, _ := w.PullRequestOf(ctx, ticket); tr.Mergeable != "" {
		t.Fatalf("the replaced head's reading is taken: %+v", tr)
	}
	gh.SetHeadSHA(n, "h2")
	gh.SetMergeable(n, new(true), "clean")
	mustPoll(t, w)
	if tr, _ := w.PullRequestOf(ctx, ticket); tr.Mergeable != vcs.MergeableClean || tr.MergeHead != "h2" {
		t.Fatalf("after the clean reading: %+v, want clean at h2", tr)
	}
	gh.SetBaseSHA(n, "m2") // another ticket merged into main
	gh.SetMergeable(n, new(false), "dirty")
	mustPoll(t, w)
	if got := conflicts(t, s, ticket); len(got) != 2 || got[1] != "h2@m2:dirty" {
		t.Fatalf("conflicts = %v, want h1@m1, then h2@m2", got)
	}
}

func TestThePRWatchRecordsTheNamesOfTheChecksThatStillRun(t *testing.T) {
	t.Parallel()
	gh, s, w, ticket, _ := watchFixture(t)
	ref, err := tickets.ParseRef(ticket)
	if err != nil {
		t.Fatal(err)
	}
	running := func() []string {
		t.Helper()
		tr, err := w.PullRequestOf(ctx, ticket)
		if err != nil {
			t.Fatal(err)
		}
		return tr.Running
	}
	gh.SetChecks("h1",
		githubtest.Check{Name: "lint", Status: "completed", Conclusion: "success"},
		githubtest.Check{Name: "race", Status: "in_progress"},
	)
	mustPoll(t, w)
	if got := running(); !slices.Equal(got, []string{"race"}) {
		t.Fatalf("while race runs and lint has finished, the running checks are %v, want [race]", got)
	}
	gh.SetCheck("h1", "race", "completed", "success")
	mustPoll(t, w)
	if got := running(); len(got) != 0 {
		t.Fatalf("after race finished, the running checks are %v, want none", got)
	}
	if got := checkEvents(t, s, ref); !slices.Equal(got, []string{"pending@h1", "success@h1"}) {
		t.Fatalf("vcs.checks events = %v, want pending, then success", got)
	}
}

func TestThePRWatchRecordsTheCIStateOfTheMainHead(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		set    func(gh *githubtest.Server)
		checks string
	}{
		{"green checks", func(gh *githubtest.Server) {
			gh.SetChecks("m1", githubtest.Check{Name: "race", Status: "completed", Conclusion: "success"})
		}, "success"},
		{"a red check", func(gh *githubtest.Server) {
			gh.SetChecks("m1", githubtest.Check{Name: "race", Status: "completed", Conclusion: "failure"})
		}, "failure"},
		{"a commit status in error", func(gh *githubtest.Server) { gh.SetStatus("m1", "error") }, "failure"},
		{"a check that still runs", func(gh *githubtest.Server) {
			gh.SetChecks("m1",
				githubtest.Check{Name: "lint", Status: "completed", Conclusion: "success"},
				githubtest.Check{Name: "race", Status: "in_progress"})
		}, "pending"},
		{"no checks", func(*githubtest.Server) {}, vcs.ChecksNone},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			gh, _, w, ticket, _ := watchFixture(t)
			gh.SetMainHead("m1")
			tc.set(gh)
			mustPoll(t, w)
			if tr, _ := w.PullRequestOf(ctx, ticket); tr.MainChecks != tc.checks || tr.MainSHA != "m1" {
				t.Fatalf("main = %q at %q, want %q at m1", tr.MainChecks, tr.MainSHA, tc.checks)
			}
		})
	}
}

func TestAPollReadsTheMainHeadOnlyForARepositoryWithATicketThatWantsIt(t *testing.T) {
	t.Parallel()
	gh, s, _, ticket, _ := watchFixture(t)
	wants := false
	w := vcs.NewWatcher(vcs.NewClient(gh.URL, vcs.StaticToken(gh.Token)), s, vcs.WatcherOptions{
		ReadMain: func(_ context.Context, tk string) bool { return wants && tk == ticket },
	})
	gh.SetMainHead("m1")
	gh.SetChecks("m1", githubtest.Check{Name: "race", Status: "completed", Conclusion: "failure"})
	before := len(gh.Counted())
	mustPoll(t, w)
	if got := gh.Counted()[before:]; slices.Contains(got, "POST /graphql") {
		t.Fatalf("with no ticket that wants it, the poll read the main head: %v", got)
	}
	if tr, _ := w.PullRequestOf(ctx, ticket); tr.MainChecks != "" {
		t.Fatalf("with no ticket that wants it, main = %q, want none read", tr.MainChecks)
	}
	wants = true
	mustPoll(t, w)
	if tr, _ := w.PullRequestOf(ctx, ticket); tr.MainChecks != "failure" || tr.MainSHA != "m1" {
		t.Fatalf("with a ticket that wants it, main = %q at %q, want failure at m1", tr.MainChecks, tr.MainSHA)
	}
}

func TestAFailedReadOfTheMainHeadRecordsItsCauseAndAGoodReadClearsIt(t *testing.T) {
	t.Parallel()
	gh, _, w, ticket, _ := watchFixture(t)
	gh.SetMainHead("m1")
	gh.SetChecks("m1", githubtest.Check{Name: "race", Status: "completed", Conclusion: "failure"})
	mustPoll(t, w)
	gh.FailMainHead("boom")
	if err := w.Poll(ctx); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("Poll = %v, want the error boom", err)
	}
	tr, _ := w.PullRequestOf(ctx, ticket)
	if !strings.Contains(tr.MainError, "boom") || tr.MainChecks != "failure" || tr.MainSHA != "m1" {
		t.Fatalf("after a failed read: main = %q at %q, error %q; want failure at m1 and the error boom", tr.MainChecks, tr.MainSHA, tr.MainError)
	}
	gh.FailMainHead("")
	mustPoll(t, w)
	if tr, _ := w.PullRequestOf(ctx, ticket); tr.MainError != "" || tr.MainChecks != "failure" {
		t.Fatalf("after a good read: main = %q, error %q; want failure and no error", tr.MainChecks, tr.MainError)
	}
}
