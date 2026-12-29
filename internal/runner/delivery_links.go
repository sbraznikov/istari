package runner

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os/exec"
	"path"
	"path/filepath"
	"strings"

	"github.com/sbraznikov/istari/internal/core"
	"github.com/sbraznikov/istari/internal/pipeline"
	"github.com/sbraznikov/istari/internal/project"
	"github.com/sbraznikov/istari/internal/tickets"
	"github.com/sbraznikov/istari/internal/tickets/journal"
)

// ErrLinkUnrestored requires the implementer to restore a component release.
var ErrLinkUnrestored = errors.New("delivery: component link requires restoration")

// RestoreDeliveryLinks restores completed soft needs before publication.
// A source commit returns changed and requires new checks, review and approval.
func (c *Checkpoints) RestoreDeliveryLinks(ctx context.Context, tk core.Ticket, candidate journal.CandidateEntry) (bool, error) {
	ref, err := tickets.ParseRef(tk.Ref)
	if err != nil {
		return false, err
	}
	var needs []tickets.Ref
	for _, need := range tk.Soft {
		n, err := tickets.ParseRef(need)
		if err != nil {
			return false, err
		}
		if n.Repo != ref.Repo {
			needs = append(needs, n)
		}
	}
	if len(needs) == 0 {
		return false, nil
	}
	ws, err := c.ws.Get(ctx, tk.Ref)
	if err != nil {
		return false, err
	}
	siblings, err := c.ws.Siblings(ctx, tk.Ref)
	if err != nil {
		return false, err
	}
	dir := ws.Dir + "-links"
	remove, err := c.ws.Scratch(ctx, tk.Ref, dir)
	if err != nil {
		return false, err
	}
	defer remove()
	if _, err := gitOut(ctx, dir, "reset", "--hard", candidate.Candidate); err != nil {
		return false, err
	}
	type restoration struct{ path, sha string }
	var restorations []restoration
	for _, need := range needs {
		componentDir := ""
		for _, sibling := range siblings {
			if sibling.Repo == need.Repo {
				componentDir = sibling.Dir
				break
			}
		}
		if componentDir == "" {
			return false, fmt.Errorf("configure the sibling checkout for %s: %w", need.Repo, ErrLinkUnrestored)
		}
		main, err := gitOut(ctx, componentDir, "rev-parse", "HEAD")
		if err != nil {
			return false, err
		}
		path, err := c.submoduleLink(ctx, dir, need.Repo)
		if err != nil {
			return false, err
		}
		if path != "" {
			entry, err := gitOut(ctx, dir, "ls-tree", candidate.Candidate, "--", path)
			if err != nil {
				return false, err
			}
			fields := strings.Fields(entry)
			if len(fields) < 3 || fields[0] != "160000" {
				return false, fmt.Errorf("restore submodule %s: %w", path, ErrLinkUnrestored)
			}
			if isAncestor(ctx, componentDir, fields[2], main) {
				continue
			}
			restorations = append(restorations, restoration{path: path, sha: main})
			continue
		}
		link := project.DetectLink(dir, componentDir, ref.Repo, need.Repo)
		if link.Link == project.LinkPath {
			continue // Siblings restored the detached checkout to component main.
		}
		entries, err := c.journal.Stored(ctx, need)
		if err != nil {
			return false, err
		}
		version := ""
		for _, entry := range entries {
			if v, ok := pipeline.ReleasedVersion(entry.Text); ok {
				version = v
			}
		}
		matchesRelease := strings.TrimSpace(strings.TrimLeft(link.Version, "^~v=")) == strings.TrimPrefix(version, "v")
		if link.Link != project.LinkPackage || version == "" || !matchesRelease {
			return false, fmt.Errorf("restore the released package version for %s and submit a new candidate: %w", need.Repo, ErrLinkUnrestored)
		}
	}
	if len(restorations) == 0 {
		return false, nil
	}
	if err := OnBranch(ctx, ws, ws.Dir); err != nil {
		return false, err
	}
	head, err := gitOut(ctx, ws.Dir, "rev-parse", "HEAD")
	if err != nil {
		return false, err
	}
	dirty, err := gitOut(ctx, ws.Dir, "status", "--porcelain")
	if err != nil {
		return false, err
	}
	if head != candidate.SourceHead || dirty != "" {
		return false, fmt.Errorf("checkpoint and submit the changed source before link restoration: %w", ErrLinkUnrestored)
	}
	for _, restore := range restorations {
		if _, err := gitOut(ctx, ws.Dir, "update-index", "--cacheinfo", "160000,"+restore.sha+","+restore.path); err != nil {
			return false, err
		}
	}
	cmd := exec.CommandContext(ctx, "git", "-c", "core.hooksPath=/dev/null", "-c", "commit.gpgsign=false", "commit", "-m", "Restore component main links\n\nTicket: "+tk.Ref)
	cmd.Dir = ws.Dir
	cmd.Env = append(checkEnv(), "GIT_AUTHOR_NAME=istari", "GIT_AUTHOR_EMAIL=istari@localhost", "GIT_COMMITTER_NAME=istari", "GIT_COMMITTER_EMAIL=istari@localhost")
	if out, err := cmd.CombinedOutput(); err != nil {
		return false, fmt.Errorf("delivery: commit link restoration: %v: %s", err, out)
	}
	err = c.journal.Append(ctx, ref, journal.Entry{Kind: journal.Note, Actor: "system", Text: "Component links restored. A new candidate requires checks, full review and approval."})
	return true, err
}

func (c *Checkpoints) submoduleLink(ctx context.Context, dir, repo string) (string, error) {
	if !hasRef(ctx, dir, "HEAD:.gitmodules") {
		return "", nil
	}
	cmd := exec.CommandContext(ctx, "git", "config", "--file", filepath.Join(dir, ".gitmodules"), "--get-regexp", `^submodule\..*\.url$`)
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("delivery: read submodule links: %w", err)
	}
	for line := range strings.Lines(string(out)) {
		key, remote, ok := strings.Cut(strings.TrimSpace(line), " ")
		if !ok {
			continue
		}
		if strings.HasPrefix(remote, "./") || strings.HasPrefix(remote, "../") {
			parent, err := gitOut(ctx, dir, "remote", "get-url", "origin")
			if err != nil {
				return "", err
			}
			if strings.Contains(parent, "://") {
				u, err := url.Parse(parent)
				if err != nil {
					return "", fmt.Errorf("delivery: resolve submodule remote: %w", err)
				}
				u.Path = path.Join(u.Path, remote)
				remote = u.String()
			} else if host, repoPath, ok := strings.Cut(parent, ":"); ok {
				remote = host + ":" + path.Join(repoPath, remote)
			} else {
				remote = filepath.Join(parent, remote)
			}
		}
		remote = strings.TrimSuffix(remote, ".git")
		if remote != strings.TrimSuffix(c.ws.remote(repo), ".git") && !strings.HasSuffix(remote, "/"+repo) && !strings.HasSuffix(remote, ":"+repo) {
			continue
		}
		return gitOut(ctx, dir, "config", "--file", filepath.Join(dir, ".gitmodules"), "--get", strings.TrimSuffix(key, ".url")+".path")
	}
	return "", nil
}
