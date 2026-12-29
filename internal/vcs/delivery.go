package vcs

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
)

// ErrTargetChanged requires a new candidate on the remote target.
var ErrTargetChanged = errors.New("delivery: target changed")

// ErrPublicationUnknown requires reconciliation without another push.
var ErrPublicationUnknown = errors.New("delivery: publication cannot be confirmed")

// ErrPublicationDeferred means a fresh guard refused publication before any push.
var ErrPublicationDeferred = errors.New("delivery: publication deferred")

// ErrPublicationRefused is a definite remote rejection that permits a human retry.
var ErrPublicationRefused = errors.New("delivery: publication refused")

// Publication identifies an exact candidate for daemon publication (spec section 4.8).
type Publication struct {
	// BeforePush rechecks daemon policy and journals intent after the final fetch.
	// nil means the caller has already authorized and journaled this operation.
	BeforePush                    func(context.Context) error
	Worktree, URL, Private, Token string
	Target, Base, Candidate       string
}

// CommitChecks reads check runs and commit statuses for the exact SHA.
func (c *Client) CommitChecks(ctx context.Context, repo, sha string) (string, error) {
	runs, err := c.checkRuns(ctx, repo, sha)
	if err != nil {
		return "", err
	}
	var status struct {
		State      string `json:"state"`
		TotalCount int    `json:"total_count"`
	}
	if err := c.do(ctx, repo, http.MethodGet, fmt.Sprintf("/repos/%s/commits/%s/status", repo, sha), nil, &status); err != nil {
		return "", err
	}
	pending := false
	failed := status.TotalCount > 0 && (status.State == "failure" || status.State == "error")
	for _, run := range runs {
		failed = failed || run.state() == "failure"
		pending = pending || run.state() == "pending"
	}
	switch {
	case failed:
		return "failure", nil
	case pending || (status.TotalCount > 0 && status.State != "success"):
		return "pending", nil
	case len(runs) > 0 || status.TotalCount > 0:
		return "success", nil
	default:
		return ChecksNone, nil
	}
}

func (p Publication) pushSpec() PushSpec {
	return PushSpec{Worktree: p.Worktree, URL: p.URL, Private: p.Private, Token: p.Token, Own: strings.TrimPrefix(p.Target, "refs/heads/")}
}

// PublicationTarget fetches and returns the current target in a private repository.
func PublicationTarget(ctx context.Context, p Publication) (string, error) {
	if !strings.HasPrefix(p.Target, "refs/heads/") {
		return "", fmt.Errorf("delivery: use a full target branch ref")
	}
	if err := os.MkdirAll(p.Private, 0o700); err != nil {
		return "", err
	}
	spec := p.pushSpec()
	if _, err := pushGit(ctx, spec, nil, "init", "-q", "--bare"); err != nil {
		return "", err
	}
	if _, err := pushGit(ctx, spec, authEnv(p.Token), "fetch", "--no-tags", p.URL, p.Target); err != nil {
		return "", err
	}
	return pushGit(ctx, spec, nil, "rev-parse", "FETCH_HEAD")
}

// ConfirmPublication proves that the remote contains the exact candidate.
func ConfirmPublication(ctx context.Context, p Publication) (string, bool, error) {
	head, err := PublicationTarget(ctx, p)
	if err != nil {
		return "", false, err
	}
	if head == p.Candidate {
		return head, true, nil
	}
	_, err = pushGit(ctx, p.pushSpec(), nil, "merge-base", "--is-ancestor", p.Candidate, head)
	return head, err == nil, nil
}

// Publish fast-forwards the target to an exact candidate and confirms the remote.
// The caller must journal intent before this call (spec section 4.8).
func Publish(ctx context.Context, p Publication) (string, error) {
	head, err := PublicationTarget(ctx, p)
	if err != nil {
		return "", err
	}
	spec := p.pushSpec()
	if _, err := pushGit(ctx, spec, nil, "fetch", "--no-tags", p.Worktree, p.Candidate); err != nil {
		return "", err
	}
	parents, err := pushGit(ctx, spec, nil, "rev-list", "--parents", "-n", "1", p.Candidate)
	if err != nil {
		return "", err
	}
	if parents != p.Candidate+" "+p.Base {
		return "", fmt.Errorf("delivery: candidate must have the recorded base as its sole parent")
	}
	if head != p.Base {
		return "", ErrTargetChanged
	}
	if p.BeforePush != nil {
		if err := p.BeforePush(ctx); err != nil {
			return "", err
		}
	}
	output, pushErr := pushGit(ctx, spec, authEnv(p.Token), "push", "--porcelain", p.URL, p.Candidate+":"+p.Target)
	remote, confirmed, err := ConfirmPublication(ctx, p)
	if err != nil {
		return "", fmt.Errorf("delivery: remote read failed: %v: %w", err, ErrPublicationUnknown)
	}
	if confirmed {
		return remote, nil
	}
	if remote != p.Base {
		return "", ErrTargetChanged
	}
	if pushErr != nil {
		// Porcelain is Git's protocol output, not the text of an error.
		for line := range strings.Lines(output) {
			fields := strings.SplitN(line, "\t", 3)
			if len(fields) == 3 && fields[0] == "!" && strings.HasPrefix(fields[2], "[remote rejected]") {
				return "", fmt.Errorf("delivery: %v: %w", pushErr, ErrPublicationRefused)
			}
		}
		return "", pushErr
	}
	return "", ErrPublicationUnknown
}
