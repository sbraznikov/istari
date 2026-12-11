package githubtest

import (
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Check is one check run of a commit.
type Check struct {
	Name, Status, Conclusion string // status: queued, in_progress, completed
	// Log is the log of the check's Actions job; "" serves none (404), as
	// GitHub does for a check that is no Actions job or whose log expired.
	Log string
	// Rerun is the conclusion the check reaches when its job is rerun; ""
	// refuses the rerun (403), as GitHub does for a workflow run too old.
	Rerun string

	id int64
}

// Review is one review of a pull request.
type Review struct {
	User, State string // APPROVED, CHANGES_REQUESTED, COMMENTED
	Body        string
	CommitID    string // the pull request's head when the review was given
}

// EnableApp makes the fake a GitHub App host: requests signed with the App's
// key get installation tokens for the repository.
func (s *Server) EnableApp(appID int64, key *rsa.PublicKey, installation int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.appID, s.appKey, s.installation = appID, key, installation
}

// InstallationTokens returns the installation tokens the fake issued.
func (s *Server) InstallationTokens() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for t := range s.issued {
		out = append(out, t)
	}
	return out
}

// SetHeadSHA sets the head commit of a pull request.
func (s *Server) SetHeadSHA(n int, sha string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.issues[n].HeadSHA = sha
}

// SetBaseSHA sets the base commit of a pull request.
func (s *Server) SetBaseSHA(n int, sha string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.issues[n].BaseSHA = sha
}

// SetMergeable sets what GitHub says about merging a pull request into its
// base: mergeable nil is null (not computed yet), state its mergeable_state.
func (s *Server) SetMergeable(n int, mergeable *bool, state string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.issues[n].Mergeable, s.issues[n].MergeState = mergeable, state
}

// SetChecks sets the check runs of a commit.
func (s *Server) SetChecks(sha string, checks ...Check) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range checks {
		s.nextID++
		checks[i].id = s.nextID
	}
	s.checks[sha] = checks
}

// SetCheck sets the status and conclusion of a commit's check by name, as a
// job of a running workflow finishes; the check keeps its id.
func (s *Server) SetCheck(sha, name, status, conclusion string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for k := range s.checks[sha] {
		if c := &s.checks[sha][k]; c.Name == name {
			c.Status, c.Conclusion = status, conclusion
		}
	}
}

// jobLogs serves an Actions job's log as plain text; a check run's id is its
// job's id, as on GitHub.
func (s *Server) jobLogs(w http.ResponseWriter, r *http.Request) {
	for _, checks := range s.checks {
		for _, c := range checks {
			if strconv.FormatInt(c.id, 10) == r.PathValue("id") && c.Log != "" {
				w.Header().Set("Content-Type", "text/plain")
				w.Write([]byte(c.Log))
				return
			}
		}
	}
	s.write(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
}

// rerunJob reruns an Actions job: its check takes the conclusion of Rerun at
// once, the fake has no queue. Like GitHub it refuses while a check of the
// same commit still runs, the fake's stand-in for the same workflow run.
func (s *Server) rerunJob(w http.ResponseWriter, r *http.Request) {
	for _, checks := range s.checks {
		for k := range checks {
			c := &checks[k]
			if strconv.FormatInt(c.id, 10) != r.PathValue("id") {
				continue
			}
			if slices.ContainsFunc(checks, func(o Check) bool { return o.Status != "completed" }) {
				s.write(w, http.StatusForbidden, map[string]string{"message": "The workflow run containing this job is already running"})
				return
			}
			if c.Rerun == "" {
				s.write(w, http.StatusForbidden, map[string]string{"message": "Unable to retry this workflow run because it was created over a month ago"})
				return
			}
			s.reruns++
			c.Status, c.Conclusion = "completed", c.Rerun
			w.WriteHeader(http.StatusCreated)
			return
		}
	}
	s.write(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
}

// Reruns returns how many jobs were rerun through the API.
func (s *Server) Reruns() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reruns
}

// AddReview adds a review of the pull request's current head.
func (s *Server) AddReview(n int, user, state string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := s.issues[n]
	i.Reviews = append(i.Reviews, Review{User: user, State: state, CommitID: i.HeadSHA})
}

// File is one changed file of a pull request.
type File struct {
	Path                 string
	Previous             string // a renamed file's old path
	Additions, Deletions int
}

// SetPullFiles sets the changed files of a pull request.
func (s *Server) SetPullFiles(n int, files ...File) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.issues[n].Files = files
}

func (s *Server) listPullFiles(w http.ResponseWriter, r *http.Request) {
	i := s.pull(w, r)
	if i == nil {
		return
	}
	var all []map[string]any
	for _, f := range i.Files {
		file := map[string]any{"filename": f.Path, "additions": f.Additions, "deletions": f.Deletions,
			"changes": f.Additions + f.Deletions, "status": "modified"}
		if f.Previous != "" {
			file["status"], file["previous_filename"] = "renamed", f.Previous
		}
		all = append(all, file)
	}
	s.page(w, r, all)
}

// AddTeamMember makes login an active member of the team org/slug.
func (s *Server) AddTeamMember(org, slug, login string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.teams[org+"/"+slug] = append(s.teams[org+"/"+slug], login)
}

// teamMembership answers a user's membership of a team: active, or 404.
func (s *Server) teamMembership(w http.ResponseWriter, r *http.Request) {
	if !slices.Contains(s.teams[r.PathValue("org")+"/"+r.PathValue("team")], r.PathValue("user")) {
		s.write(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
		return
	}
	s.write(w, http.StatusOK, map[string]string{"state": "active", "role": "member"})
}

// DeletedBranches returns the branches deleted through the API.
func (s *Server) DeletedBranches() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.deletedBranches...)
}

// appAuth reports whether r carries a valid JWT of the App.
func (s *Server) appAuth(r *http.Request) bool {
	jwt, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || s.appKey == nil {
		return false
	}
	parts := strings.Split(jwt, ".")
	if len(parts) != 3 {
		return false
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return false
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if rsa.VerifyPKCS1v15(s.appKey, crypto.SHA256, sum[:], sig) != nil {
		return false
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return false
	}
	var claims struct {
		Iss json.RawMessage `json:"iss"`
		Exp int64           `json:"exp"`
	}
	if json.Unmarshal(payload, &claims) != nil || strings.Trim(string(claims.Iss), `"`) != strconv.FormatInt(s.appID, 10) {
		return false
	}
	return time.Now().Unix() < claims.Exp
}

// tokenOK reports whether a request's token may use the REST API.
func (s *Server) tokenOK(r *http.Request) bool {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		return false
	}
	if token == s.Token {
		return true
	}
	until, issued := s.issued[token]
	return issued && time.Now().Before(until)
}

func (s *Server) repoInstallation(w http.ResponseWriter, r *http.Request) {
	s.write(w, http.StatusOK, map[string]any{"id": s.installation})
}

func (s *Server) accessToken(w http.ResponseWriter, r *http.Request) {
	if r.PathValue("id") != strconv.FormatInt(s.installation, 10) {
		s.write(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
		return
	}
	s.nextID++
	token := fmt.Sprintf("ghs_fake%d", s.nextID)
	expires := time.Now().Add(time.Hour)
	s.issued[token] = expires
	s.write(w, http.StatusCreated, map[string]any{"token": token, "expires_at": expires.UTC().Format(time.RFC3339)})
}

func (s *Server) createPull(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Title, Body, Head, Base string
		Draft                   bool
	}
	if !s.decode(w, r, &req) {
		return
	}
	for _, i := range s.issues {
		if i.PullRequest && i.Branch == req.Head && i.State == "open" {
			s.write(w, http.StatusUnprocessableEntity, map[string]string{"message": "A pull request already exists for " + req.Head})
			return
		}
	}
	i := s.add(req.Title, req.Body, s.TokenUser)
	i.PullRequest, i.Branch, i.Base, i.Draft = true, req.Head, req.Base, req.Draft
	s.write(w, http.StatusCreated, s.pullJSON(i))
}

func (s *Server) pullJSON(i *Issue) map[string]any {
	return map[string]any{
		"number": i.Number, "node_id": pullNodeID(i.Number), "draft": i.Draft,
		"state": i.State, "merged": i.Merged, "title": i.Title, "body": i.Body, "merge_commit_sha": mergeCommit(i),
		"mergeable": i.Mergeable, "mergeable_state": mergeableState(i), // GitHub computes them lazily: null until then
		"html_url": fmt.Sprintf("https://github.com/%s/pull/%d", Repo, i.Number),
		"head":     map[string]any{"ref": i.Branch, "sha": i.HeadSHA, "repo": map[string]any{"full_name": Repo}},
		"base":     map[string]any{"ref": i.Base, "sha": i.BaseSHA},
		"user":     map[string]string{"login": i.Author},
	}
}

func mergeableState(i *Issue) string {
	if i.MergeState == "" {
		return "unknown"
	}
	return i.MergeState
}

// mergeCommit is a pull request's merge_commit_sha: null while it is not
// merged.
func mergeCommit(i *Issue) any {
	if i.MergeCommit == "" {
		return nil
	}
	return i.MergeCommit
}

// pullNodeID is a pull request's GraphQL node id.
func pullNodeID(n int) string { return fmt.Sprintf("PR_fake%d", n) }

// SetMainHead sets the head commit of the default branch. Its CI comes from
// the check runs and the commit status of sha. Without SetMainHead, the head
// of the default branch has green CI.
func (s *Server) SetMainHead(sha string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.mainHead = sha
}

// FailMainHead makes each query of the head of the default branch fail with
// msg in GitHub's "errors" list, until FailMainHead("") clears it.
func (s *Server) FailMainHead(msg string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.mainFail = msg
}

// rollup is GitHub's statusCheckRollup state of a commit: the check runs and
// the commit status together; nil when the commit has neither.
func (s *Server) rollup(sha string) any {
	var states []string
	for _, c := range s.checks[sha] {
		switch {
		case c.Status != "completed":
			states = append(states, "PENDING")
		case c.Conclusion == "success" || c.Conclusion == "neutral" || c.Conclusion == "skipped":
			states = append(states, "SUCCESS")
		default:
			states = append(states, "FAILURE")
		}
	}
	if st, ok := s.statuses[sha]; ok {
		states = append(states, strings.ToUpper(st))
	}
	if len(states) == 0 {
		return nil
	}
	for _, worst := range []string{"ERROR", "FAILURE", "PENDING"} {
		if slices.Contains(states, worst) {
			return map[string]string{"state": worst}
		}
	}
	return map[string]string{"state": "SUCCESS"}
}

// defaultBranchRef answers the query for the head of the default branch and
// the statusCheckRollup of its commit.
func (s *Server) defaultBranchRef(w http.ResponseWriter) {
	oid, rollup := s.mainHead, s.rollup(s.mainHead)
	if oid == "" {
		oid, rollup = fmt.Sprintf("%040x", s.commits), map[string]string{"state": "SUCCESS"}
	}
	target := map[string]any{"oid": oid, "statusCheckRollup": rollup}
	s.write(w, http.StatusOK, map[string]any{"data": map[string]any{"repository": map[string]any{"defaultBranchRef": map[string]any{"target": target}}}})
}

// graphql serves what istari asks of GitHub's GraphQL API: the mutation
// markPullRequestReadyForReview and the query of the default branch's head.
// Like GitHub, it answers 200 with an "errors" list when the request fails.
func (s *Server) graphql(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Query     string
		Variables struct{ ID string }
	}
	if !s.decode(w, r, &req) {
		return
	}
	fail := func(msg string) {
		s.write(w, http.StatusOK, map[string]any{"errors": []map[string]string{{"message": msg}}})
	}
	if strings.Contains(req.Query, "defaultBranchRef") {
		if s.mainFail != "" {
			fail(s.mainFail)
			return
		}
		s.defaultBranchRef(w)
		return
	}
	if !strings.Contains(req.Query, "markPullRequestReadyForReview") {
		fail("the fake knows only markPullRequestReadyForReview and defaultBranchRef")
		return
	}
	for _, i := range s.issues {
		if i.PullRequest && pullNodeID(i.Number) == req.Variables.ID {
			if !i.Draft {
				fail("Pull request is not in draft")
				return
			}
			i.Draft = false
			s.write(w, http.StatusOK, map[string]any{"data": map[string]any{"markPullRequestReadyForReview": map[string]any{"pullRequest": map[string]any{"isDraft": false}}}})
			return
		}
	}
	fail("Could not resolve to a node with the global id of '" + req.Variables.ID + "'")
}

func (s *Server) updatePull(w http.ResponseWriter, r *http.Request) {
	i := s.pull(w, r)
	if i == nil {
		return
	}
	var req struct{ Title, Body *string }
	if !s.decode(w, r, &req) {
		return
	}
	if req.Title != nil {
		i.Title = *req.Title
	}
	if req.Body != nil {
		i.Body = *req.Body
	}
	s.write(w, http.StatusOK, s.pullJSON(i))
}

func (s *Server) checkRuns(w http.ResponseWriter, r *http.Request) {
	var runs []map[string]any
	for _, c := range s.checks[r.PathValue("sha")] {
		runs = append(runs, map[string]any{"id": c.id, "name": c.Name, "status": c.Status, "conclusion": c.Conclusion,
			"html_url": fmt.Sprintf("https://github.com/%s/runs/%d", Repo, c.id)})
	}
	if runs == nil {
		runs = []map[string]any{}
	}
	s.write(w, http.StatusOK, map[string]any{"total_count": len(runs), "check_runs": runs})
}

func (s *Server) reviews(w http.ResponseWriter, r *http.Request) {
	i := s.pull(w, r)
	if i == nil {
		return
	}
	var all []map[string]any
	for k, rv := range i.Reviews {
		all = append(all, map[string]any{"id": k + 1, "user": map[string]any{"login": rv.User}, "state": rv.State, "commit_id": rv.CommitID})
	}
	s.page(w, r, all)
}

// FailReviews makes the next n reviews of a pull request answer status.
func (s *Server) FailReviews(n, status int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failReviews, s.failReviewsWith = n, status
}

func (s *Server) createReview(w http.ResponseWriter, r *http.Request) {
	i := s.pull(w, r)
	if i == nil {
		return
	}
	if s.failReviews > 0 {
		s.failReviews--
		s.write(w, s.failReviewsWith, map[string]string{"message": http.StatusText(s.failReviewsWith)})
		return
	}
	var req struct{ Body, Event string }
	if !s.decode(w, r, &req) {
		return
	}
	state, ok := map[string]string{"COMMENT": "COMMENTED", "APPROVE": "APPROVED", "REQUEST_CHANGES": "CHANGES_REQUESTED"}[req.Event]
	if !ok {
		s.write(w, http.StatusUnprocessableEntity, map[string]string{"message": "Unprocessable event " + req.Event})
		return
	}
	i.Reviews = append(i.Reviews, Review{User: s.TokenUser, State: state, Body: req.Body, CommitID: i.HeadSHA})
	s.write(w, http.StatusOK, map[string]any{"id": len(i.Reviews), "state": state})
}

// RefuseMerge makes every merge of a pull request answer status with
// message, as GitHub refuses one in conflict (405, 409) or whose required
// checks are red or missing (405); RefuseMerge(n, 0, "") lifts it.
func (s *Server) RefuseMerge(n, status int, message string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.issues[n].MergeRefusal, s.issues[n].MergeRefusalMessage = status, message
}

func (s *Server) mergePull(w http.ResponseWriter, r *http.Request) {
	i := s.pull(w, r)
	if i == nil {
		return
	}
	if i.MergeRefusal != 0 {
		s.write(w, i.MergeRefusal, map[string]string{"message": i.MergeRefusalMessage})
		return
	}
	var req struct {
		Method string `json:"merge_method"`
	}
	if !s.decode(w, r, &req) {
		return
	}
	i.Merged, i.MergeMethod, i.MergeCommit, i.State = true, req.Method, "merge-"+i.HeadSHA, "closed"
	s.write(w, http.StatusOK, map[string]any{"merged": true, "sha": i.MergeCommit})
}

// SetBehind sets how many commits of the base branch a pull request's head
// does not contain.
func (s *Server) SetBehind(n, commits int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.issues[n].BehindBy = commits
}

// RefuseUpdate makes every update of a pull request's branch answer 422 with
// message, as GitHub refuses one in conflict; RefuseUpdate(n, "") lifts it.
func (s *Server) RefuseUpdate(n int, message string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.issues[n].UpdateRefusal = message
}

// Updates returns the pull requests whose branch was updated through the
// API, in order.
func (s *Server) Updates() []int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.updates)
}

// updateBranch merges the base branch into the pull request's branch: the
// head moves to a new commit that contains the base.
func (s *Server) updateBranch(w http.ResponseWriter, r *http.Request) {
	i := s.pull(w, r)
	if i == nil {
		return
	}
	if i.UpdateRefusal != "" {
		s.write(w, http.StatusUnprocessableEntity, map[string]string{"message": i.UpdateRefusal})
		return
	}
	s.updates = append(s.updates, i.Number)
	i.HeadSHA, i.BehindBy = fmt.Sprintf("%s-update%d", i.HeadSHA, len(s.updates)), 0
	s.write(w, http.StatusAccepted, map[string]string{"message": "Updating pull request branch.", "url": fmt.Sprintf("https://github.com/%s/pull/%d", Repo, i.Number)})
}

// Release is one release of the repository.
type Release struct {
	Tag string
	// Commits are the commits its tag contains, oldest first; the last is
	// the tag's own commit.
	Commits           []string
	Draft, Prerelease bool

	published time.Time
}

// AddRelease adds a release, published one minute after the one added
// before it; a draft has no publish time, as on GitHub.
func (s *Server) AddRelease(rel Release) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !rel.Draft {
		rel.published = s.now.Add(time.Duration(len(s.releases)+1) * time.Minute)
	}
	s.releases = append(s.releases, rel)
}

// listReleases lists the releases newest first, as GitHub does.
func (s *Server) listReleases(w http.ResponseWriter, r *http.Request) {
	var all []map[string]any
	for k := len(s.releases) - 1; k >= 0; k-- {
		rel := s.releases[k]
		var published any
		if !rel.published.IsZero() {
			published = rel.published.UTC().Format(time.RFC3339)
		}
		all = append(all, map[string]any{"id": k + 1, "tag_name": rel.Tag, "draft": rel.Draft, "prerelease": rel.Prerelease, "published_at": published})
	}
	s.page(w, r, all)
}

// compareTag answers the comparison of a release's tag with a commit:
// identical for the tag's own commit, behind for an older commit it
// contains, diverged for one it does not.
func compareTag(rel Release, head string) map[string]any {
	status := "diverged"
	switch {
	case len(rel.Commits) > 0 && rel.Commits[len(rel.Commits)-1] == head:
		status = "identical"
	case slices.Contains(rel.Commits, head):
		status = "behind"
	}
	return map[string]any{"status": status}
}

// compare answers how far the head of basehead ("<base>...<head>") is
// behind its base: as far as the pull request with that head is. A base
// that is a release's tag is compared with compareTag.
func (s *Server) compare(w http.ResponseWriter, r *http.Request) {
	base, head, ok := strings.Cut(r.PathValue("basehead"), "...")
	if !ok {
		s.write(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
		return
	}
	for _, rel := range s.releases {
		if rel.Tag == base {
			s.write(w, http.StatusOK, compareTag(rel, head))
			return
		}
	}
	behind := 0
	for _, i := range s.issues {
		if i.PullRequest && i.HeadSHA == head {
			behind = i.BehindBy
		}
	}
	s.write(w, http.StatusOK, map[string]any{"behind_by": behind, "ahead_by": 1})
}

func (s *Server) deleteRef(w http.ResponseWriter, r *http.Request) {
	s.deletedBranches = append(s.deletedBranches, strings.TrimPrefix(r.PathValue("ref"), "heads/"))
	w.WriteHeader(http.StatusNoContent)
}

// SetStatus sets the combined commit status of a commit (pending, success,
// failure or error), as a repository without check runs reports CI.
func (s *Server) SetStatus(sha, state string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.statuses[sha] = state
}

// DismissReviews dismisses every review of a pull request.
func (s *Server) DismissReviews(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for k := range s.issues[n].Reviews {
		s.issues[n].Reviews[k].State = "DISMISSED"
	}
}

func (s *Server) combinedStatus(w http.ResponseWriter, r *http.Request) {
	state, ok := s.statuses[r.PathValue("sha")]
	count := 1
	if !ok {
		state, count = "pending", 0
	}
	s.write(w, http.StatusOK, map[string]any{"state": state, "total_count": count})
}

// IssueCount returns how many issues and pull requests exist.
func (s *Server) IssueCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.issues)
}
