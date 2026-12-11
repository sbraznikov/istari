package vcs

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/sbraznikov/istari/internal/core"
	"github.com/sbraznikov/istari/internal/github/ratelimit"
	"github.com/sbraznikov/istari/internal/tickets"
)

// Client talks to GitHub for pull requests, checks and reviews.
type Client struct {
	base    string
	tokens  Tokens
	http    *http.Client
	backoff []time.Duration
}

// NewClient returns a client with its own ratelimit.Transport; baseURL ""
// means api.github.com.
func NewClient(baseURL string, tokens Tokens) *Client {
	if baseURL == "" {
		baseURL = "https://api.github.com"
	}
	return &Client{base: strings.TrimSuffix(baseURL, "/"), tokens: tokens,
		http: &http.Client{Timeout: 30 * time.Second, Transport: ratelimit.New(ratelimit.Options{})}, backoff: tickets.DefaultBackoff}
}

// WithTransport returns a copy of the client that sends its requests through
// rt: the daemon shares one ratelimit.Transport among its GitHub clients
// (#208).
func (c *Client) WithTransport(rt http.RoundTripper) *Client {
	out := *c
	out.http = &http.Client{Timeout: c.http.Timeout, Transport: rt}
	return &out
}

// WithBackoff sets the waits before each retry of a write that met a server
// error, a rate limit or a network error (spec section 5); its length is the
// number of retries.
func (c *Client) WithBackoff(waits []time.Duration) *Client {
	c.backoff = waits
	return c
}

// Tokens returns the client's token source.
func (c *Client) Tokens() Tokens { return c.tokens }

// NewPullRequest is a pull request to open for a ticket.
type NewPullRequest struct {
	Repo, Ticket, Head, Base, Title, Body string
	Draft                                 bool // opened as a draft, until review
}

// Opened is an opened pull request.
type Opened struct {
	Number int    `json:"number"`
	URL    string `json:"html_url"`
}

// PullRequestAt reads a pull request's number from its URL
// (…/pull/<number>), as the journal records it.
func PullRequestAt(url string) (Opened, bool) {
	i := strings.LastIndex(url, "/pull/")
	if i < 0 {
		return Opened{}, false
	}
	n, err := strconv.Atoi(url[i+len("/pull/"):])
	if err != nil || n <= 0 {
		return Opened{}, false
	}
	return Opened{Number: n, URL: url}, true
}

// OpenPullRequest opens a pull request that links to its ticket: the body
// ends with "Closes #<n>" for an issue of the same repository and names the
// ticket (spec section 7.7: the link to the ticket is set by code).
func (c *Client) OpenPullRequest(ctx context.Context, p NewPullRequest) (Opened, error) {
	ref, err := tickets.ParseRef(p.Ticket)
	if err != nil {
		return Opened{}, err
	}
	var pr Opened
	err = c.do(ctx, p.Repo, http.MethodPost, "/repos/"+p.Repo+"/pulls", map[string]any{"title": p.Title, "body": linked(p, ref), "head": p.Head, "base": p.Base, "draft": p.Draft}, &pr)
	return pr, err
}

// UpdatePullRequest sets a pull request's title and body; the link to its
// ticket is kept.
func (c *Client) UpdatePullRequest(ctx context.Context, p NewPullRequest, n int) error {
	ref, err := tickets.ParseRef(p.Ticket)
	if err != nil {
		return err
	}
	return c.do(ctx, p.Repo, http.MethodPatch, fmt.Sprintf("/repos/%s/pulls/%d", p.Repo, n), map[string]string{"title": p.Title, "body": linked(p, ref)}, nil)
}

// SetSection sets the section "## <title>" of a pull request's body to
// text and keeps the rest of the body. A body without the section gets it
// before the link to the ticket.
func (c *Client) SetSection(ctx context.Context, repo string, n int, title, text string) error {
	var pr struct {
		Body string `json:"body"`
	}
	path := fmt.Sprintf("/repos/%s/pulls/%d", repo, n)
	if err := c.do(ctx, repo, http.MethodGet, path, nil, &pr); err != nil {
		return err
	}
	return c.do(ctx, repo, http.MethodPatch, path, map[string]string{"body": WithSection(pr.Body, title, text)}, nil)
}

// WithSection is body with the section "## <title>" set to text: in its
// place, or else before the ticket link that linked writes, or else at the
// end of a body without the link.
func WithSection(body, title, text string) string {
	lines := strings.Split(strings.TrimRight(body, "\n"), "\n")
	isLink := func(l string) bool { return strings.HasPrefix(l, "Closes #") || strings.HasPrefix(l, "Ticket: ") }
	start, end := -1, len(lines)
	for i, l := range lines {
		heading, ok := strings.CutPrefix(strings.TrimSpace(l), "#")
		switch {
		case start < 0 && ok && strings.EqualFold(strings.TrimSpace(strings.TrimLeft(heading, "#")), title):
			start = i
		case start >= 0 && (ok || isLink(l)):
			end = i
		}
		if start >= 0 && end < len(lines) {
			break
		}
	}
	if start < 0 {
		// No section yet: it goes before the ticket link at the body's end.
		start = len(lines)
		for start > 0 && (isLink(lines[start-1]) || strings.TrimSpace(lines[start-1]) == "") {
			start--
		}
		end = start
	}
	before := strings.TrimRight(strings.Join(lines[:start], "\n"), "\n")
	after := strings.TrimLeft(strings.Join(lines[end:], "\n"), "\n")
	out := strings.TrimLeft(before+"\n\n## "+title+"\n\n"+strings.TrimSpace(text), "\n")
	if after != "" {
		out += "\n\n" + after
	}
	return out
}

// linked is a pull request's body with its ticket link.
func linked(p NewPullRequest, ref tickets.Ref) string {
	body := strings.TrimSpace(p.Body)
	if ref.Provider == "gh" && strings.EqualFold(ref.Repo, p.Repo) {
		body += fmt.Sprintf("\n\nCloses #%d", ref.Number)
	}
	return strings.TrimSpace(body + "\n\nTicket: " + p.Ticket)
}

// Status is what a pull request's checks and reviews say.
type Status struct {
	HeadSHA string
	Checks  string   // "", pending, success or failure; pending while any check runs
	Running []string // the names of the checks that still run on the head
	Review  string   // none, approved or changes_requested
	By      string   // who gave the deciding review
	Merged  bool
	Closed  bool
	BaseSHA string
	// Mergeable is GitHub's answer whether the pull request merges into its
	// base: nil while GitHub has not computed it (null). MergeableState is
	// its mergeable_state; dirty means conflicts.
	Mergeable      *bool
	MergeableState string
}

// ReviewNone is the review state of a pull request without a deciding review.
const ReviewNone = "none"

// checkRun is one check run of a commit; an Actions job's id is its check
// run's id.
type checkRun struct {
	ID         int64  `json:"id"`
	Name       string `json:"name"`
	URL        string `json:"html_url"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
}

// state is the run's part in a commit's checks: pending, success or failure.
func (r checkRun) state() string {
	switch {
	case r.Status != "completed":
		return "pending"
	case r.Conclusion == "success" || r.Conclusion == "neutral" || r.Conclusion == "skipped":
		return "success"
	default: // failure, cancelled, timed_out, action_required, stale
		return "failure"
	}
}

// checkRuns lists every check run of a commit.
func (c *Client) checkRuns(ctx context.Context, repo, sha string) ([]checkRun, error) {
	var all []checkRun
	for page := 1; ; page++ {
		var runs struct {
			CheckRuns []checkRun `json:"check_runs"`
		}
		if err := c.do(ctx, repo, http.MethodGet, fmt.Sprintf("/repos/%s/commits/%s/check-runs?per_page=100&page=%d", repo, sha, page), nil, &runs); err != nil {
			return nil, err
		}
		all = append(all, runs.CheckRuns...)
		if len(runs.CheckRuns) < 100 {
			return all, nil
		}
	}
}

// checks sums up a commit's check runs and its combined status: pending if
// any still runs, failure if all finished and any failed, success if all
// passed, "" if there are none. A head is red only once its runs have
// finished: while a job still runs there is nothing to rerun (spec 4.3).
// running names the check runs that have not completed and the pending
// commit-status contexts.
func (c *Client) checks(ctx context.Context, repo, sha string) (state string, running []string, err error) {
	add := func(s string) {
		switch {
		case s == "pending" || state == "pending":
			state = "pending"
		case s == "failure" || state == "failure":
			state = "failure"
		case s == "success":
			state = "success"
		}
	}
	runs, err := c.checkRuns(ctx, repo, sha)
	if err != nil {
		return "", nil, err
	}
	for _, r := range runs {
		add(r.state())
		if r.state() == "pending" {
			running = append(running, r.Name)
		}
	}
	var combined struct {
		State      string `json:"state"`
		TotalCount int    `json:"total_count"`
		Statuses   []struct {
			Context string `json:"context"`
			State   string `json:"state"`
		} `json:"statuses"`
	}
	if err := c.do(ctx, repo, http.MethodGet, fmt.Sprintf("/repos/%s/commits/%s/status", repo, sha), nil, &combined); err != nil {
		return "", nil, err
	}
	if combined.TotalCount > 0 {
		if combined.State == "error" {
			combined.State = "failure"
		}
		add(combined.State)
	}
	for _, st := range combined.Statuses {
		if st.State == "pending" {
			running = append(running, st.Context)
		}
	}
	return state, running, nil
}

// Status reads the pull request's head, its checks and its reviews.
func (c *Client) Status(ctx context.Context, repo string, n int) (Status, error) {
	var pr struct {
		State  string `json:"state"`
		Merged bool   `json:"merged"`
		Head   struct {
			SHA string `json:"sha"`
		} `json:"head"`
		Base struct {
			SHA string `json:"sha"`
		} `json:"base"`
		Mergeable      *bool  `json:"mergeable"`
		MergeableState string `json:"mergeable_state"`
	}
	if err := c.do(ctx, repo, http.MethodGet, fmt.Sprintf("/repos/%s/pulls/%d", repo, n), nil, &pr); err != nil {
		return Status{}, err
	}
	s := Status{HeadSHA: pr.Head.SHA, Merged: pr.Merged, Closed: pr.State == "closed",
		BaseSHA: pr.Base.SHA, Mergeable: pr.Mergeable, MergeableState: pr.MergeableState}
	if s.HeadSHA != "" {
		checks, running, err := c.checks(ctx, repo, s.HeadSHA)
		if err != nil {
			return Status{}, err
		}
		s.Checks, s.Running = checks, running
	}
	var reviews []struct {
		State string `json:"state"`
		User  struct {
			Login string `json:"login"`
		} `json:"user"`
	}
	if err := c.do(ctx, repo, http.MethodGet, fmt.Sprintf("/repos/%s/pulls/%d/reviews?per_page=100", repo, n), nil, &reviews); err != nil {
		return Status{}, err
	}
	latest := map[string]string{} // a reviewer's latest deciding review counts
	var order []string
	for _, r := range reviews {
		if r.State != "APPROVED" && r.State != "CHANGES_REQUESTED" && r.State != "DISMISSED" {
			continue
		}
		if _, seen := latest[r.User.Login]; !seen {
			order = append(order, r.User.Login)
		}
		latest[r.User.Login] = r.State
	}
	s.Review = ReviewNone
	for _, who := range order {
		switch latest[who] {
		case "CHANGES_REQUESTED":
			s.Review, s.By = "changes_requested", who
		case "APPROVED":
			if s.Review == ReviewNone {
				s.Review, s.By = "approved", who
			}
		}
	}
	return s, nil
}

// Axis is one axis of a review: its summary line and its findings.
type Axis struct {
	Summary  string
	Findings []string
}

// Review is the report istari publishes on a pull request (spec 7.6): the
// axes Standards and Spec apart, neither ranked against the other.
type Review struct {
	Standards, Spec Axis
}

// PublishReview posts the review as a comment review: the verdict is
// istari's, so the review neither approves nor requests changes.
func (c *Client) PublishReview(ctx context.Context, repo string, n int, r Review) error {
	var b strings.Builder
	for _, a := range []struct {
		name string
		axis Axis
	}{{"Standards", r.Standards}, {"Spec", r.Spec}} {
		fmt.Fprintf(&b, "## %s\n\n%s\n", a.name, a.axis.Summary)
		for _, f := range a.axis.Findings {
			b.WriteString("\n- " + f)
		}
		b.WriteString("\n\n")
	}
	body := map[string]string{"body": strings.TrimSpace(b.String()), "event": "COMMENT"}
	return c.do(ctx, repo, http.MethodPost, fmt.Sprintf("/repos/%s/pulls/%d/reviews", repo, n), body, nil)
}

// ErrMergeRefused is a merge GitHub refused: the pull request is in
// conflict, or a required check is red or missing (spec section 4.8). It is
// not retried blindly; a server error is no refusal.
var ErrMergeRefused = errors.New("merge refused")

// Merge merges the pull request with the method (squash, merge or rebase)
// and deletes its branch.
func (c *Client) Merge(ctx context.Context, repo string, n int, method string) error {
	var pr struct {
		Head struct {
			Ref  string `json:"ref"`
			Repo struct {
				FullName string `json:"full_name"`
			} `json:"repo"`
		} `json:"head"`
	}
	if err := c.do(ctx, repo, http.MethodGet, fmt.Sprintf("/repos/%s/pulls/%d", repo, n), nil, &pr); err != nil {
		return err
	}
	if err := c.do(ctx, repo, http.MethodPut, fmt.Sprintf("/repos/%s/pulls/%d/merge", repo, n), map[string]string{"merge_method": method}, nil); err != nil {
		if s := status(err); s == http.StatusMethodNotAllowed || s == http.StatusConflict {
			return fmt.Errorf("%w: %w", ErrMergeRefused, err)
		}
		return err
	}
	if !strings.EqualFold(pr.Head.Repo.FullName, repo) {
		return nil // a fork's branch is not ours to delete
	}
	err := c.do(ctx, repo, http.MethodDelete, "/repos/"+repo+"/git/refs/heads/"+pr.Head.Ref, nil, nil)
	if err != nil && strings.Contains(err.Error(), ": 422 ") {
		return nil // deleted already, e.g. by the repository's auto-delete
	}
	return err
}

// MergeCommit is the merge commit of a merged pull request, "" while it is
// not merged: before the merge GitHub's merge_commit_sha is a test merge.
func (c *Client) MergeCommit(ctx context.Context, repo string, n int) (string, error) {
	var pr struct {
		Merged bool   `json:"merged"`
		Commit string `json:"merge_commit_sha"`
	}
	if err := c.do(ctx, repo, http.MethodGet, fmt.Sprintf("/repos/%s/pulls/%d", repo, n), nil, &pr); err != nil {
		return "", err
	}
	if !pr.Merged {
		return "", nil
	}
	return pr.Commit, nil
}

// Release is the tag of the oldest published release of the repository
// that contains the commit sha, "" while there is none (spec section 4.4).
// A release counts when it is not a draft and not a prerelease; its tag
// contains sha when GitHub compares the tag with sha as identical or behind.
func (c *Client) Release(ctx context.Context, repo, sha string) (string, error) {
	type release struct {
		Tag        string    `json:"tag_name"`
		Draft      bool      `json:"draft"`
		Prerelease bool      `json:"prerelease"`
		Published  time.Time `json:"published_at"`
	}
	var published []release
	err := c.pages(ctx, repo, "/repos/"+repo+"/releases", func(data []byte) error {
		var page []release
		if err := json.Unmarshal(data, &page); err != nil {
			return err
		}
		for _, r := range page {
			if !r.Draft && !r.Prerelease && !r.Published.IsZero() {
				published = append(published, r)
			}
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	slices.SortStableFunc(published, func(a, b release) int { return a.Published.Compare(b.Published) })
	for _, r := range published {
		var cmp struct {
			Status string `json:"status"`
		}
		if err := c.do(ctx, repo, http.MethodGet, fmt.Sprintf("/repos/%s/compare/%s...%s", repo, url.PathEscape(r.Tag), sha), nil, &cmp); err != nil {
			return "", err
		}
		if cmp.Status == "identical" || cmp.Status == "behind" {
			return r.Tag, nil
		}
	}
	return "", nil
}

// UpdateBranch merges the base branch into the pull request's branch when
// the branch is behind it (spec 4.9, merge queue). head is the pull request's
// head GitHub compared with the base; updated tells whether GitHub was asked
// to update it. GitHub makes the merge commit later: the PR watch reads the
// new head. A conflict is ErrMergeRefused; code does not resolve it.
func (c *Client) UpdateBranch(ctx context.Context, repo string, n int) (head string, updated bool, err error) {
	var pr struct {
		Head struct {
			SHA string `json:"sha"`
		} `json:"head"`
		Base struct {
			Ref string `json:"ref"`
		} `json:"base"`
	}
	if err := c.do(ctx, repo, http.MethodGet, fmt.Sprintf("/repos/%s/pulls/%d", repo, n), nil, &pr); err != nil {
		return "", false, err
	}
	var cmp struct {
		BehindBy int `json:"behind_by"`
	}
	if err := c.do(ctx, repo, http.MethodGet, fmt.Sprintf("/repos/%s/compare/%s...%s", repo, url.PathEscape(pr.Base.Ref), pr.Head.SHA), nil, &cmp); err != nil {
		return "", false, err
	}
	if cmp.BehindBy == 0 {
		return pr.Head.SHA, false, nil
	}
	if err := c.do(ctx, repo, http.MethodPut, fmt.Sprintf("/repos/%s/pulls/%d/update-branch", repo, n), map[string]string{}, nil); err != nil {
		if status(err) == http.StatusUnprocessableEntity {
			return "", false, fmt.Errorf("%w: %w", ErrMergeRefused, err)
		}
		return "", false, err
	}
	return pr.Head.SHA, true, nil
}

// MarkReady marks a draft pull request ready for review; a pull request
// that is no draft is left as it is. GitHub's REST API cannot end a draft,
// so this goes through its GraphQL API.
func (c *Client) MarkReady(ctx context.Context, repo string, n int) error {
	var pr struct {
		NodeID string `json:"node_id"`
		Draft  bool   `json:"draft"`
	}
	if err := c.do(ctx, repo, http.MethodGet, fmt.Sprintf("/repos/%s/pulls/%d", repo, n), nil, &pr); err != nil {
		return err
	}
	if !pr.Draft {
		return nil
	}
	var res struct {
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	query := `mutation($id: ID!) { markPullRequestReadyForReview(input: {pullRequestId: $id}) { pullRequest { isDraft } } }`
	if err := c.request(ctx, repo, http.MethodPost, c.graphqlURL(), map[string]any{"query": query, "variables": map[string]string{"id": pr.NodeID}}, &res); err != nil {
		return err
	}
	if len(res.Errors) > 0 {
		return fmt.Errorf("github: mark pull request %d ready: %s", n, res.Errors[0].Message)
	}
	return nil
}

// MainChecks reads the head of the repository's default branch and the CI
// state of that commit, its check runs and commit statuses together, with
// one GraphQL request: pending, success, failure, or ChecksNone when the
// head has neither.
func (c *Client) MainChecks(ctx context.Context, repo string) (sha, state string, err error) {
	owner, name, _ := strings.Cut(repo, "/")
	var res struct {
		Data struct {
			Repository struct {
				DefaultBranchRef struct {
					Target struct {
						OID    string `json:"oid"`
						Rollup *struct {
							State string `json:"state"`
						} `json:"statusCheckRollup"`
					} `json:"target"`
				} `json:"defaultBranchRef"`
			} `json:"repository"`
		} `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	query := `query($owner: String!, $name: String!) { repository(owner: $owner, name: $name) { defaultBranchRef { target { oid ... on Commit { statusCheckRollup { state } } } } } }`
	if err := c.request(ctx, repo, http.MethodPost, c.graphqlURL(), map[string]any{"query": query, "variables": map[string]string{"owner": owner, "name": name}}, &res); err != nil {
		return "", "", err
	}
	if len(res.Errors) > 0 {
		return "", "", fmt.Errorf("github: read the CI of the default branch of %s: %s", repo, res.Errors[0].Message)
	}
	target := res.Data.Repository.DefaultBranchRef.Target
	if target.OID == "" {
		return "", "", fmt.Errorf("github: %s has no default branch head", repo)
	}
	if target.Rollup == nil {
		return target.OID, ChecksNone, nil
	}
	switch target.Rollup.State {
	case "SUCCESS":
		return target.OID, "success", nil
	case "FAILURE", "ERROR":
		return target.OID, "failure", nil
	default: // PENDING, EXPECTED
		return target.OID, "pending", nil
	}
}

// graphqlURL is the GraphQL endpoint next to the REST base: /graphql on
// api.github.com, /api/graphql on GitHub Enterprise (REST at /api/v3).
func (c *Client) graphqlURL() string {
	if b, ok := strings.CutSuffix(c.base, "/v3"); ok {
		return b + "/graphql"
	}
	return c.base + "/graphql"
}

func (c *Client) do(ctx context.Context, repo, method, path string, body, out any) error {
	return c.request(ctx, repo, method, c.base+path, body, out)
}

// request sends one API request. A write that meets a server error, a rate
// limit or a network error is tried again after each wait of the backoff; what
// still fails so is tickets.ErrUnavailable (spec section 5).
func (c *Client) request(ctx context.Context, repo, method, url string, body, out any) error {
	var payload []byte
	if body != nil {
		var err error
		if payload, err = json.Marshal(body); err != nil {
			return fmt.Errorf("vcs: %s %s: encoding the body: %w", method, url, err)
		}
	}
	var data []byte
	send := func() error {
		var err error
		data, err = c.send(ctx, repo, method, url, payload)
		return err
	}
	var err error
	if method == http.MethodGet {
		err = send()
	} else {
		err = tickets.RetryWrite(ctx, c.backoff, func(err error) bool { return errors.Is(err, errTransient) }, send)
	}
	if err != nil {
		return err
	}
	if out != nil && len(data) > 0 {
		return json.Unmarshal(data, out)
	}
	return nil
}

// errTransient marks a server error, a rate limit or a network error: the
// host's passing trouble, not a refusal of the request.
var errTransient = errors.New("transient")

type transientError struct{ error }

func (e transientError) Is(target error) bool { return target == errTransient }
func (e transientError) Unwrap() error        { return e.error }

// statusError is an answer other than 2xx; it keeps the status for callers
// that tell one refusal from another.
type statusError struct {
	status int
	error
}

func (e statusError) Unwrap() error { return e.error }

// status returns the HTTP status of a GitHub answer err carries; 0 for none.
func status(err error) int {
	if se, ok := errors.AsType[statusError](err); ok {
		return se.status
	}
	return 0
}

// send makes a request and returns the body of its answer; an answer other
// than 2xx is an error that names GitHub's message.
func (c *Client) send(ctx context.Context, repo, method, url string, payload []byte) ([]byte, error) {
	data, _, err := c.sendAs(ctx, repo, method, url, "application/vnd.github+json", payload)
	return data, err
}

// sendAs is send with the media type accept; it also returns the answer's
// headers.
func (c *Client) sendAs(ctx context.Context, repo, method, url, accept string, payload []byte) ([]byte, http.Header, error) {
	token, err := c.tokens.Token(ctx, repo)
	if err != nil {
		return nil, nil, err
	}
	var reader io.Reader
	if payload != nil {
		reader = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, reader)
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", accept)
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	res, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, nil, err
		}
		return nil, nil, transientError{err}
	}
	defer res.Body.Close()
	data, _ := io.ReadAll(res.Body)
	if res.StatusCode/100 != 2 {
		var e struct{ Message string }
		json.Unmarshal(data, &e) //nolint:errcheck // a body that is not GitHub's JSON error leaves the message empty; the status still says what failed
		err := fmt.Errorf("github: %s %s: %d %s", method, strings.TrimPrefix(url, c.base), res.StatusCode, e.Message)
		limited := ratelimit.RateLimited(res)
		if limited {
			err = fmt.Errorf("%w: %w", err, ratelimit.ErrRateLimited)
		}
		err = statusError{res.StatusCode, err}
		if limited || tickets.TransientStatus(res.StatusCode, res.Header) {
			return nil, nil, transientError{err}
		}
		return nil, nil, err
	}
	return data, res.Header, nil
}

// CodePushRefused refuses a push outside the agent's own ticket branch.
const CodePushRefused = "push_refused"

// PushSpec is one push of an agent's work.
type PushSpec struct {
	Worktree string // the agent's worktree: where the commits are
	URL      string // the repository's own URL, as istari knows it
	Private  string // istari's private bare repository the push is made from
	Own      string // the ticket's branch
	Target   string // the branch asked for
	Force    bool   // with a lease on what istari last pushed or saw, on its own push the remote took, or on a remote branch the pushed commit contains
	Token    string
}

// Push pushes the worktree's HEAD to the ticket's own branch, for an agent
// (spec section 2.1: only branches of its ticket). Any other target is
// refused. The worktree shares its config with the agent, so the push is not
// made from it: istari fetches the commits into a private repository of its
// own and pushes from there to the repository's URL, with no hooks and the
// token in git's environment, not its arguments. A forced push leases on what
// istari itself last pushed or saw, on its own push that was cut short after
// the remote took it, or on the remote branch as it is now when the pushed
// commit already contains it, so work pushed by someone else is never
// overwritten.
func Push(ctx context.Context, p PushSpec) error {
	refuse := func(format string, args ...any) error {
		return &core.Error{Code: CodePushRefused, Message: fmt.Sprintf(format, args...)}
	}
	if p.Target != p.Own {
		return refuse("an agent pushes only to its ticket branch %s, not %s", p.Own, p.Target)
	}
	run := func(env []string, args ...string) (string, error) { return pushGit(ctx, p, env, args...) }
	if _, err := os.Stat(p.Private); err != nil {
		if err := os.MkdirAll(p.Private, 0o700); err != nil {
			return err
		}
		if _, err := run(nil, "init", "-q", "--bare"); err != nil {
			return err
		}
	}
	work := "refs/istari/push/" + p.Own
	seen := "refs/istari/seen/" + p.Own
	// The last push's commit: when it is not the seen one, that push was cut
	// short, and the remote may have taken it.
	tried, _ := run(nil, "rev-parse", "--verify", "-q", work) // "" when nothing was pushed from here
	if _, err := run(nil, "fetch", "-q", "--no-tags", p.Worktree, "+HEAD:"+work); err != nil {
		return err
	}
	auth := authEnv(p.Token)
	args := []string{"push", "--porcelain"}
	if p.Force {
		current, _ := RemoteHead(ctx, p) // "" when the branch is unknown or the remote does not answer
		expected, err := run(nil, "rev-parse", "--verify", "-q", seen)
		switch {
		case err != nil:
			// Nothing pushed from here yet: lease on the branch as it is now.
			expected = current
		case tried != "" && tried != expected && current == tried:
			// istari's own push, cut short after the remote took it.
			expected = tried
		}
		if current != "" && current != expected {
			// Someone else moved the branch. A commit that contains it
			// overwrites nothing; a commit missing here is not contained.
			if _, err := run(nil, "merge-base", "--is-ancestor", current, work); err == nil {
				expected = current
			}
		}
		args = append(args, "--force-with-lease=refs/heads/"+p.Own+":"+expected)
	}
	args = append(args, p.URL, work+":refs/heads/"+p.Own)
	if _, err := run(auth, args...); err != nil {
		return err
	}
	_, err := run(nil, "update-ref", seen, work)
	return err
}

// RemoteHead returns the commit of the ticket's branch on the remote, ""
// when the remote has no such branch.
func RemoteHead(ctx context.Context, p PushSpec) (string, error) {
	out, err := pushGit(ctx, p, authEnv(p.Token), "ls-remote", p.URL, "refs/heads/"+p.Own)
	if err != nil {
		return "", err
	}
	head, _, _ := strings.Cut(out, "\t")
	return head, nil
}

// pushGit runs git in istari's private repository of a push, without hooks
// and with the token kept out of what it reports. When ctx ends, git ends
// with the helpers it started (a remote helper, a local receive-pack).
func pushGit(ctx context.Context, p PushSpec, env []string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-c", "core.hooksPath=/dev/null"}, args...)...)
	cmd.Dir = p.Private
	cmd.Env = append(cleanEnv(), env...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 5 * time.Second
	out, err := cmd.CombinedOutput()
	msg := strings.TrimSpace(string(out))
	if p.Token != "" {
		msg = strings.ReplaceAll(msg, p.Token, "***")
	}
	if err != nil {
		return msg, &core.Error{Code: CodePushRefused, Message: fmt.Sprintf("git %s: %s", args[0], msg)}
	}
	return msg, nil
}

// authEnv gives git the token as a header through its environment.
func authEnv(token string) []string {
	if token == "" {
		return nil
	}
	basic := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + token))
	return []string{"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=http.extraheader", "GIT_CONFIG_VALUE_0=AUTHORIZATION: basic " + basic}
}

// cleanEnv is the daemon's environment without git's own variables or any
// user or system git config.
func cleanEnv() []string {
	var env []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "GIT_") {
			env = append(env, kv)
		}
	}
	return append(env, "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0")
}
