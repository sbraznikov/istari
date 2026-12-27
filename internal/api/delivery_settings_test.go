package api_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sbraznikov/istari/internal/api"
	"github.com/sbraznikov/istari/internal/core"
	"github.com/sbraznikov/istari/internal/runner"
	"github.com/sbraznikov/istari/internal/tickets"
	"github.com/sbraznikov/istari/internal/tickets/github"
	"github.com/sbraznikov/istari/internal/tickets/github/githubtest"
	"github.com/sbraznikov/istari/internal/tickets/journal"
)

func TestRecoverRestoresTheRecordedDeliverySelection(t *testing.T) {
	t.Parallel()
	gh := githubtest.New(t)
	gh.Seed("Direct ticket", checkedSplitBody, "alex", "istari:planning")
	tracker := github.New(github.Options{BaseURL: gh.URL, Token: gh.Token})
	want := core.DeliverySettings{Mode: "direct", TargetBranch: "dev", TargetCITimeout: time.Hour}
	entry := journal.Entry{Kind: journal.Note, Actor: "system", Text: "Delivery settings selected", Delivery: &want}
	body, err := journal.Render(entry)
	if err != nil {
		t.Fatal(err)
	}
	ref := tickets.Ref{Provider: "gh", Repo: githubtest.Repo, Number: 1}
	if _, err := tracker.Comment(context.Background(), ref, body); err != nil {
		t.Fatal(err)
	}
	f := recoverSplit(t, gh, gh.URL)
	root := t.TempDir()
	remote := filepath.Join(root, "remote.git")
	seed := filepath.Join(root, "seed")
	git := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "user.name=test", "-c", "user.email=test@example.com", "-C", dir}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git(root, "init", "--bare", "-b", "main", remote)
	git(root, "clone", remote, seed)
	git(seed, "commit", "--allow-empty", "-m", "main base")
	git(seed, "push", "origin", "main")
	git(seed, "checkout", "-b", "dev")
	git(seed, "commit", "--allow-empty", "-m", "dev base")
	base := git(seed, "rev-parse", "HEAD")
	git(seed, "push", "origin", "dev")
	ws := runner.NewWorkspaces(f.store, runner.WorkspaceOptions{DataDir: t.TempDir(), Remote: func(string) string { return remote }})
	for range 2 {
		f.do(t, "recover", "", api.ActorRequest{Actor: human})
		tk, err := f.tickets.Get(context.Background(), ref.String())
		if err != nil || tk.Delivery != want {
			t.Fatalf("delivery = %+v, %v; want %+v", tk.Delivery, err, want)
		}
		w, err := ws.Ensure(context.Background(), tk)
		if err != nil {
			t.Fatal(err)
		}
		if head := git(w.Dir, "rev-parse", "HEAD"); head != base {
			t.Fatalf("recovered HEAD = %s, want dev base %s", head, base)
		}
		if err := os.RemoveAll(w.Dir); err != nil {
			t.Fatal(err)
		}
	}
}
