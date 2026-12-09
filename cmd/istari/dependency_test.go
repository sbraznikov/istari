package main_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sbraznikov/istari/internal/exectest"
	"github.com/sbraznikov/istari/internal/tickets/github/githubtest"
)

// dependencyFiler works on acme/web#1 only. As the role %[4]s it files the
// ticket in %[3]s in acme/component with istari ticket create, once over all
// its runs. As the planner it plans; as the implementer it only ends its run.
const dependencyFiler = `#!/bin/sh
[ "$1" = "--version" ] && { echo "0.0.0 (fake)"; exit 0; }
istari=%[1]q
log=%[2]q
case "$ISTARI_TICKET" in gh:acme/web#*) ;; *) exit 1 ;; esac
if [ "$ISTARI_ROLE" = %[4]q ] && [ ! -e "$log.filed" ]; then
  touch "$log.filed"
  "$istari" ticket create --repo acme/component --file %[3]q >> "$log" 2>&1
  echo "create exit $?" >> "$log"
fi
if [ "$ISTARI_ROLE" = planner ]; then
  "$istari" plan submit --file - >> "$log" 2>&1 <<'PLAN'
summary: Use the component
slices: [the use]
seams: [{name: use.txt, catches: the use, misses: nothing}]
zone: [use.txt (new)]
PLAN
  "$istari" complete "planned" >> "$log" 2>&1
fi
echo '{"type":"result","subtype":"success","is_error":false,"session_id":"s1","num_turns":1,"result":"ok","total_cost_usd":0.01,"usage":{"input_tokens":1,"output_tokens":1}}'
`

// siblingDaemon is pipelineDaemon for a project web of acme/web and
// acme/component, whose agent is dependencyFiler, filing as the role filer.
// It returns once the plan task is completed and the implement task created.
func siblingDaemon(t *testing.T, filer string) (d *daemon, gh *githubtest.Server, creator string, log string) {
	t.Helper()
	const pipeline = planImplementPipeline
	server := gitServer(t)
	component := filepath.Join(server, "acme", "component.git")
	git(t, server, "init", "-q", "--bare", "-b", "main", component)
	seed := filepath.Join(server, "seed")
	if err := os.MkdirAll(filepath.Join(seed, ".istari"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(seed, ".istari", "pipeline.toml"), []byte(pipeline), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, seed, "add", ".")
	git(t, seed, "commit", "-q", "-m", "pipeline")
	git(t, seed, "push", "-q", "origin", "main")
	git(t, seed, "push", "-q", component, "main")

	gh = githubtest.New(t, githubtest.Siblings("acme/component"))
	gh.SetFile("go.mod", "module x\n")
	gh.SetFile(".istari/pipeline.toml", pipeline)
	creator = fmt.Sprintf("gh:%s#%d", githubtest.Repo, gh.Seed("Use the component", strings.SplitN(conforming, "\n", 2)[1], "alex"))
	dep := filepath.Join(t.TempDir(), "dep.md")
	if err := os.WriteFile(dep, []byte(strings.Replace(conforming, "`acme/web`", "`acme/component`", 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	dataDir := newDataDir(t)
	log = filepath.Join(t.TempDir(), "agent.log")
	bin := t.TempDir()
	exectest.Write(t, filepath.Join(bin, "claude"), fmt.Sprintf(dependencyFiler, binary, log, dep, filer))
	config := filepath.Join(t.TempDir(), "config.toml")
	cfg := fmt.Sprintf("[daemon]\ndata_dir = %q\n\n[[project]]\nname = \"web\"\n\n[[project.repos]]\nrepo = %q\nprimary = true\n\n[[project.repos]]\nrepo = \"acme/component\"\nlink = \"none\"\n", dataDir, githubtest.Repo)
	if err := os.WriteFile(config, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	d = startSteppedDaemon(t, dataDir, config, "GITHUB_SERVER_URL=file://"+server,
		"PATH="+bin+string(os.PathListSeparator)+fakeGH(t, gh.Token), "GITHUB_API_URL="+gh.URL)
	d.step(t, "sync")     // the ticket, admitted
	d.step(t, "pipeline") // the task of its first stage
	endedRuns(t, d, log, "planner", 1)
	d.waitForEvents(t, creator, "task.completed", 1)
	return d, gh, creator, log
}

// dependencyTicket is the ref of the ticket dependencyFiler files: the issue
// numbers of the fake are unique over its repositories.
const dependencyTicket = 2

// filed checks that the agent's ticket create succeeded, pauses the filed
// ticket, which stays ready (the pipeline does not start it), and returns its
// ref.
func filed(t *testing.T, d *daemon, log string) string {
	t.Helper()
	if out, _ := os.ReadFile(log); !strings.Contains(string(out), "create exit 0") {
		t.Fatalf("the agent's ticket create failed:\n%s", out)
	}
	ref := fmt.Sprintf("gh:acme/component#%d", dependencyTicket)
	d.mustCLI(t, nil, "ticket", "pause", ref)
	return ref
}

type shownTicket struct {
	State, Hold string
	Needs       []string
}

func TestADependencyTicketAnImplementerFilesHoldsItsCreatorUntilItIsDone(t *testing.T) {
	t.Parallel()
	d, gh, creator, log := siblingDaemon(t, "implementer")
	d.step(t, "pipeline") // the plan accepted: the implement task
	endedRuns(t, d, log, "implementer", 1)
	depRef := filed(t, d, log)
	d.step(t, "pipeline")
	var tk shownTicket
	d.mustCLI(t, &tk, "ticket", "show", creator)
	if tk.Hold != "waiting_dependency" || len(tk.Needs) != 1 || tk.Needs[0] != depRef {
		t.Fatalf("the creator is %s, hold %q, needs %v; want held waiting_dependency on %s", tk.State, tk.Hold, tk.Needs, depRef)
	}

	gh.HumanClose(dependencyTicket, "alex", "completed")
	d.mustCLI(t, nil, "sync")
	var dep shownTicket
	if d.mustCLI(t, &dep, "ticket", "show", depRef); dep.State != "done" {
		t.Fatalf("the dependency ticket a human closed as completed is %s, want done", dep.State)
	}
	d.step(t, "pipeline")
	var after shownTicket // a fresh value: ticket show leaves out an empty hold
	d.mustCLI(t, &after, "ticket", "show", creator)
	// The fake's later runs of the implement task failed: the engine can now
	// hold the creator for its attempts, but not for the done need.
	if after.Hold == "waiting_dependency" {
		t.Fatalf("after %s is done the creator is still held waiting_dependency", depRef)
	}
}

func TestATicketAPlannerFilesInASiblingRepositoryIsNoNeedOfItsCreator(t *testing.T) {
	t.Parallel()
	d, _, creator, log := siblingDaemon(t, "planner")
	depRef := filed(t, d, log)
	d.step(t, "pipeline")
	var tk shownTicket
	d.mustCLI(t, &tk, "ticket", "show", creator)
	if tk.Hold == "waiting_dependency" || len(tk.Needs) != 0 {
		t.Fatalf("the creator is %s, hold %q, needs %v; want no need of %s: only an implementer's ticket is one", tk.State, tk.Hold, tk.Needs, depRef)
	}
}
