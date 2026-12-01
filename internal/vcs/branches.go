package vcs

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/sbraznikov/istari/internal/core"
)

// Remote is a repository on the code host as istari reaches it for branch
// work: its URL, istari's private bare repository git runs in, and the token.
type Remote struct {
	URL     string
	Private string
	Token   string
}

// RemoteBranches returns the branches of the remote and its default branch.
func RemoteBranches(ctx context.Context, r Remote) (branches []string, defaultBranch string, err error) {
	p, err := r.private(ctx)
	if err != nil {
		return nil, "", err
	}
	out, err := pushGit(ctx, p, authEnv(r.Token), "ls-remote", "--symref", r.URL, "HEAD", "refs/heads/*")
	if err != nil {
		return nil, "", err
	}
	for _, line := range strings.Split(out, "\n") {
		if rest, ok := strings.CutPrefix(line, "ref: refs/heads/"); ok {
			defaultBranch, _, _ = strings.Cut(rest, "\t")
			continue
		}
		if _, ref, ok := strings.Cut(line, "\t"); ok {
			if name, ok := strings.CutPrefix(ref, "refs/heads/"); ok {
				branches = append(branches, name)
			}
		}
	}
	return branches, defaultBranch, nil
}

// DeleteBranch removes a ticket branch, istari/…, from the remote. A branch
// that the remote does not have counts as removed. Any other branch and the
// remote's default branch are refused (spec section 12).
func DeleteBranch(ctx context.Context, r Remote, branch string) error {
	refuse := func(why string) error {
		return &core.Error{Code: CodePushRefused, Message: fmt.Sprintf("istari deletes only ticket branches; %s is %s", branch, why)}
	}
	if !strings.HasPrefix(branch, "istari/") {
		return refuse("not one")
	}
	_, defaultBranch, err := RemoteBranches(ctx, r)
	if err != nil {
		return err
	}
	if branch == defaultBranch {
		return refuse("the default branch")
	}
	p, err := r.private(ctx)
	if err != nil {
		return err
	}
	ref := "refs/heads/" + branch
	_, err = pushGit(ctx, p, authEnv(r.Token), "push", "--porcelain", r.URL, ":"+ref)
	if err == nil {
		return nil
	}
	if out, lsErr := pushGit(ctx, p, authEnv(r.Token), "ls-remote", r.URL, ref); lsErr == nil && out == "" {
		return nil
	}
	return err
}

// private returns the push spec git runs in, with the private repository
// made when it is not there yet, as Push makes it.
func (r Remote) private(ctx context.Context) (PushSpec, error) {
	p := PushSpec{URL: r.URL, Private: r.Private, Token: r.Token}
	if _, err := os.Stat(p.Private); err == nil {
		return p, nil
	}
	if err := os.MkdirAll(p.Private, 0o700); err != nil {
		return p, err
	}
	_, err := pushGit(ctx, p, nil, "init", "-q", "--bare")
	return p, err
}
