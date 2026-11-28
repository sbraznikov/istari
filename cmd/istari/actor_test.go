package main_test

import (
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sbraznikov/istari/internal/exectest"
	"github.com/sbraznikov/istari/internal/tickets/github/githubtest"
)

// noLogin is a PATH whose gh gives no login: it is not signed in.
func noLogin(t *testing.T) []string {
	t.Helper()
	dir := t.TempDir()
	exectest.Write(t, filepath.Join(dir, "gh"), "#!/bin/sh\necho 'You are not logged into any GitHub hosts.' >&2\nexit 1\n")
	return []string{"PATH=" + dir + string(os.PathListSeparator) + os.Getenv("PATH")}
}

func TestActorAndISTARIACTORReplaceTheTrackerLogin(t *testing.T) {
	t.Parallel()
	d := startDaemon(t, newDataDir(t)) //nolint:forbidigo // no project and no due timer: no loop pass acts on the ticket
	ref := "gh:acme/web#1"
	createTicket(t, d, ref)
	// A gh with another login, and one with none: neither is asked.
	for _, gh := range [][]string{{"PATH=" + fakeGHAs(t, "unused", "bob")}, noLogin(t)} {
		for _, c := range []struct {
			name, want string
			env, args  []string
		}{
			{"--actor", "human:kim", nil, []string{"ticket", "pause", ref, "--actor", "human:kim"}},
			{"ISTARI_ACTOR", "human:lee", []string{"ISTARI_ACTOR=human:lee"}, []string{"ticket", "resume", ref}},
		} {
			before := len(actors(t, d, ref))
			if _, stderr, code := istariEnv(t, t.TempDir(), d.config, append(gh, c.env...), c.args...); code != 0 {
				t.Fatalf("%s: istari %v: exit %d: %s", c.name, c.args, code, stderr)
			}
			if got := actors(t, d, ref)[before:]; len(got) == 0 || slices.ContainsFunc(got, func(a string) bool { return a != c.want }) {
				t.Fatalf("%s: the actors of the events = %v, want only %s", c.name, got, c.want)
			}
		}
	}
}

func TestWithNoTrackerLoginAHumanCommandFailsNamingActorAndISTARIACTOR(t *testing.T) {
	t.Parallel()
	d := startDaemon(t, newDataDir(t)) //nolint:forbidigo // no loop pass is part of the test
	_, stderr, code := istariEnv(t, t.TempDir(), d.config, noLogin(t), "gate", "approve", "t_1")
	if code != 1 {
		t.Fatalf("gate approve with no login: exit %d, want 1: %s", code, stderr)
	}
	for _, want := range []string{"gh auth login", "--actor", "ISTARI_ACTOR"} {
		if !strings.Contains(stderr, want) {
			t.Errorf("stderr = %q, want it to name %q", stderr, want)
		}
	}
	if u, err := user.Current(); err == nil && strings.Contains(stderr, "human:"+u.Username) {
		t.Errorf("stderr = %q, names the local user name %s", stderr, u.Username)
	}
}

// An agent's command carries its run token: the daemon knows the agent, and
// the CLI asks gh for no login.
func TestAnAgentsCommandsNeedNoTrackerLogin(t *testing.T) {
	t.Parallel()
	gh := githubtest.New(t)
	n := gh.Seed("Quotas", "We should add quotas.\n", "alex") // a trusted author's raw ticket: it is refined
	ref := fmt.Sprintf("gh:%s#%d", githubtest.Repo, n)
	dataDir := newDataDir(t)
	log := filepath.Join(t.TempDir(), "agent.log")
	bin := t.TempDir()
	exectest.Write(t, filepath.Join(bin, "claude"), fmt.Sprintf(askingRefiner, binary, log))
	config := filepath.Join(t.TempDir(), "config.toml")
	cfg := fmt.Sprintf("[daemon]\ndata_dir = %q\n\n[[project]]\nname = \"web\"\nrepo = %q\n", dataDir, githubtest.Repo)
	if err := os.WriteFile(config, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	// gh gives the tracker token, and no login.
	d := startSteppedDaemon(t, dataDir, config, "GITHUB_SERVER_URL=file://"+gitServer(t), "PATH="+bin+string(os.PathListSeparator)+fakeGHAs(t, gh.Token, ""), "GITHUB_API_URL="+gh.URL)
	d.step(t, "sync")
	d.step(t, "pipeline") // the refine task and its run
	endedRuns(t, d, log, "refiner", 1)
	for deadline := time.Now().Add(30 * time.Second); len(d.eventTypes(t, ref, "task.completed")) == 0; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			out, _ := os.ReadFile(log)
			t.Fatalf("the refine task did not complete\nagent log:\n%s\ndaemon:\n%s", out, d.stderr)
		}
	}
	var tk struct{ Hold string }
	if d.mustCLI(t, &tk, "ticket", "show", ref); tk.Hold != "needs_input" {
		out, _ := os.ReadFile(log)
		t.Fatalf("after the refiner's questions the hold is %q, want needs_input\nagent log:\n%s", tk.Hold, out)
	}
}

// With no --actor, a human acts as human:<tracker login>, the login gh
// gives, and not as the local user name (spec section 2, #320).
func TestGateApproveWithNoActorActsAsTheTrackerLogin(t *testing.T) {
	t.Parallel()
	w := newApprovalWait(t)
	w.gh.SetPermission("bob", "write")
	id := w.approveGate(t)
	if id == "" {
		t.Fatalf("gate list shows no approve gate of %s awaiting approval\n%s", w.ref, w.d.stderr)
	}
	asBob := []string{"PATH=" + fakeGHAs(t, "unused", "bob")}
	if _, stderr, code := istariEnv(t, t.TempDir(), w.d.config, asBob, "gate", "approve", id); code != 0 {
		t.Fatalf("gate approve with no --actor: exit %d: %s", code, stderr)
	}
	var approved []struct{ Actor string }
	w.d.mustCLI(t, &approved, "tail", "--ticket", w.ref.String(), "--type", "gate.approved")
	if len(approved) != 1 || approved[0].Actor != "human:bob" {
		t.Fatalf("gate.approved events = %+v, want one by human:bob", approved)
	}
}

// actors returns the actor of each event of ticket ref.
func actors(t *testing.T, d *daemon, ref string) []string {
	t.Helper()
	var events []struct{ Actor string }
	d.mustCLI(t, &events, "tail", "--ticket", ref)
	var all []string
	for _, e := range events {
		all = append(all, e.Actor)
	}
	return all
}

// exhausted returns a daemon whose ticket gh:acme/web#1 is on hold for
// attempts_exhausted, with its task t_1 failed three times.
func exhausted(t *testing.T) (*daemon, string) {
	t.Helper()
	d := startDaemon(t, newDataDir(t)) //nolint:forbidigo // no project and no due timer: no loop pass decides the outcome
	ref := "gh:acme/web#1"
	createTicket(t, d, ref)
	d.createTask(t, "t_1", "implementer")
	for range 3 {
		var l lease
		d.mustCLI(t, &l, "task", "claim", "t_1", "--actor", "agent:a")
		d.mustCLI(t, nil, "task", "fail", "t_1", "--actor", "agent:a", "--token", l.Token, "--reason", "red")
	}
	d.call(t, "ticket.hold", map[string]any{"actor": "system", "ref": ref, "reason": "attempts_exhausted"}, nil)
	return d, ref
}

func TestTicketRetryWithNoActorActsAsTheTrackerLogin(t *testing.T) {
	t.Parallel()
	d, ref := exhausted(t)
	before := len(actors(t, d, ref))
	asBob := []string{"PATH=" + fakeGHAs(t, "unused", "bob")}
	if _, stderr, code := istariEnv(t, t.TempDir(), d.config, asBob, "ticket", "retry", ref); code != 0 {
		t.Fatalf("ticket retry with no --actor: exit %d: %s", code, stderr)
	}
	if got := actors(t, d, ref)[before:]; len(got) == 0 || slices.ContainsFunc(got, func(a string) bool { return a != "human:bob" }) {
		t.Fatalf("the actors of the retry's events = %v, want only human:bob", got)
	}
}
