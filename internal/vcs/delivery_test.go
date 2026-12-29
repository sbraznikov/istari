package vcs_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/sbraznikov/istari/internal/vcs"
)

func TestPublicationRefusesATargetMovedAfterTheFinalFetch(t *testing.T) {
	t.Parallel()
	root, remote, work, spec := pushFixture(t)
	base := git(t, work, "rev-parse", "origin/main")
	candidate := git(t, work, "rev-parse", "HEAD")
	git(t, work, "checkout", "-b", "concurrent", base)
	git(t, work, "commit", "--allow-empty", "-m", "concurrent work")
	concurrent := git(t, work, "rev-parse", "HEAD")
	git(t, work, "push", "origin", "HEAD:concurrent")
	git(t, work, "checkout", "istari/7/x")
	hook := "#!/bin/sh\nunset GIT_QUARANTINE_PATH GIT_OBJECT_DIRECTORY GIT_ALTERNATE_OBJECT_DIRECTORIES\ngit update-ref refs/heads/main " + concurrent + "\n"
	if err := os.WriteFile(filepath.Join(remote, "hooks", "pre-receive"), []byte(hook), 0o755); err != nil {
		t.Fatal(err)
	}
	_, err := vcs.Publish(context.Background(), vcs.Publication{Worktree: work, URL: remote, Private: spec.Private, Target: "refs/heads/main", Base: base, Candidate: candidate})
	if !errors.Is(err, vcs.ErrTargetChanged) {
		t.Fatalf("concurrent publication = %v, want target changed", err)
	}
	if got := git(t, remote, "rev-parse", "main"); got != concurrent {
		t.Errorf("remote = %s, want concurrent work %s", got, concurrent)
	}
	if got := git(t, root, "--git-dir", remote, "show", "-s", "--format=%s", "main"); got != "concurrent work" {
		t.Errorf("remote work = %s, want concurrent work", got)
	}
}

func TestPublicationRechecksAuthorizationAfterTheFinalFetch(t *testing.T) {
	t.Parallel()
	_, remote, work, spec := pushFixture(t)
	base := git(t, work, "rev-parse", "origin/main")
	candidate := git(t, work, "rev-parse", "HEAD")
	called := 0
	_, err := vcs.Publish(context.Background(), vcs.Publication{Worktree: work, URL: remote, Private: spec.Private, Target: "refs/heads/main", Base: base, Candidate: candidate, BeforePush: func(context.Context) error {
		called++
		return vcs.ErrPublicationDeferred
	}})
	if !errors.Is(err, vcs.ErrPublicationDeferred) || called != 1 {
		t.Fatalf("fresh authorization = %d calls, %v, want one refusal", called, err)
	}
	if got := git(t, remote, "rev-parse", "main"); got != base {
		t.Errorf("deferred publication = %s, want unchanged %s", got, base)
	}
}
