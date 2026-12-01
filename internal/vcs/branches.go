package vcs

import (
	"context"
	"os"
	"strings"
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

// DeleteBranch removes branch from the remote.
func DeleteBranch(ctx context.Context, r Remote, branch string) error {
	p, err := r.private(ctx)
	if err != nil {
		return err
	}
	_, err = pushGit(ctx, p, authEnv(r.Token), "push", "--porcelain", r.URL, ":refs/heads/"+branch)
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
